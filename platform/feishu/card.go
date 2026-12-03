package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// Compile-time assertion: the task-card ticker relies on this optional
// interface. If the method signature ever drifts, the ticker silently degrades
// to full retries (the bug that froze cards), so fail the build instead.
var _ core.TaskCardTickerSender = (*interactivePlatform)(nil)

func plainText(content string) map[string]any {
	return map[string]any{"tag": "plain_text", "content": content}
}

// mutedMarkdown lowers the contrast of the process panel's secondary content
// (a light overlay effect) while keeping it readable, matching the panel
// title's grey. Only the unified process panel uses it.
func mutedMarkdown(content string) string {
	if strings.TrimSpace(content) == "" {
		return content
	}
	return "<font color='grey'>" + content + "</font>"
}

// trackCardActionMsg remembers the card message for a session so RefreshCard
// can patch it in place. Expired entries are pruned on every write and the map
// is capped so a long-running process cannot grow it without bound.
func (p *Platform) trackCardActionMsg(sessionKey, messageID string) {
	now := time.Now()
	p.cardActionMsgMu.Lock()
	defer p.cardActionMsgMu.Unlock()
	if p.cardActionMsgIDs == nil {
		p.cardActionMsgIDs = make(map[string]string)
	}
	if p.cardActionMsgAt == nil {
		p.cardActionMsgAt = make(map[string]time.Time)
	}
	for key, at := range p.cardActionMsgAt {
		if now.Sub(at) > cardActionMsgTTL {
			delete(p.cardActionMsgAt, key)
			delete(p.cardActionMsgIDs, key)
		}
	}
	for len(p.cardActionMsgIDs) >= cardActionMsgMax {
		oldestKey := ""
		var oldestAt time.Time
		for key, at := range p.cardActionMsgAt {
			if oldestKey == "" || at.Before(oldestAt) {
				oldestKey, oldestAt = key, at
			}
		}
		if oldestKey == "" {
			break
		}
		delete(p.cardActionMsgAt, oldestKey)
		delete(p.cardActionMsgIDs, oldestKey)
	}
	p.cardActionMsgIDs[sessionKey] = messageID
	p.cardActionMsgAt[sessionKey] = now
}

// ReplyCard sends a structured card as a reply to the original message.
func (p *interactivePlatform) ReplyCard(ctx context.Context, rctx any, card *core.Card) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("%s: invalid reply context type %T", p.tag(), rctx)
	}

	cardJSON := renderCard(card, rc.sessionKey)
	if !p.shouldUseThreadOrReplyAPI(rc) {
		if rc.chatID == "" {
			return fmt.Errorf("%s: chatID is empty, cannot send card", p.tag())
		}
		return p.createMessage(ctx, rc.chatID, larkim.MsgTypeInteractive, cardJSON, "send card")
	}
	return p.replyMessage(ctx, rc, larkim.MsgTypeInteractive, cardJSON)
}

// SendCard sends a structured card as a new message to the chat.
func (p *interactivePlatform) SendCard(ctx context.Context, rctx any, card *core.Card) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("%s: invalid reply context type %T", p.tag(), rctx)
	}
	if rc.chatID == "" {
		return fmt.Errorf("%s: chatID is empty, cannot send card", p.tag())
	}

	if !p.noReplyToTrigger && p.shouldReplyInThread(rc) {
		return p.ReplyCard(ctx, rctx, card)
	}

	cardJSON := renderCard(card, rc.sessionKey)
	return p.createMessage(ctx, rc.chatID, larkim.MsgTypeInteractive, cardJSON, "send card")
}

// RefreshCard updates a previously rendered card in-place using the Patch API.
// It looks up the messageID stored from the most recent card action callback
// for the given session key and patches that message with the new card content.
func (p *interactivePlatform) RefreshCard(ctx context.Context, sessionKey string, card *core.Card) error {
	p.cardActionMsgMu.Lock()
	msgID := p.cardActionMsgIDs[sessionKey]
	if msgID != "" && p.cardActionMsgAt != nil {
		// Touch the entry so an actively refreshed card does not expire.
		p.cardActionMsgAt[sessionKey] = time.Now()
	}
	p.cardActionMsgMu.Unlock()

	if msgID == "" {
		return fmt.Errorf("%s: no tracked card messageID for session %q", p.tag(), sessionKey)
	}

	cardJSON := renderCard(card, sessionKey)
	req := larkim.NewPatchMessageReqBuilder().
		MessageId(msgID).
		Body(larkim.NewPatchMessageReqBodyBuilder().
			Content(cardJSON).
			Build()).
		Build()
	return p.withTransientRetry(ctx, "refresh card", func() error {
		return p.withFreshTenantAccessTokenRetry(ctx, "refresh card", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
			resp, err := client.Im.Message.Patch(ctx, req, options...)
			if err != nil {
				return fmt.Errorf("%s: refresh card: %w", p.tag(), err)
			}
			if !resp.Success() {
				return fmt.Errorf("%s: refresh card code=%d msg=%s", p.tag(), resp.Code, resp.Msg)
			}
			return nil
		})
	})
}

// renderCardMap converts a core.Card into the Feishu Interactive Card map
// using the v1 format. Used both for message API (via renderCard) and
// callback responses (CardActionTriggerResponse).
func renderCardMap(card *core.Card, sessionKey string) map[string]any {
	result := map[string]any{
		"config": map[string]any{
			"wide_screen_mode": true,
		},
	}
	if card == nil {
		return result
	}

	if card.Header != nil && card.Header.Title != "" {
		color := card.Header.Color
		if color == "" {
			color = "blue"
		}
		result["header"] = map[string]any{
			"title":    plainText(card.Header.Title),
			"template": color,
		}
	}
	if transformed, ok := renderDeleteModeCheckerCard(card, result); ok {
		return transformed
	}

	var elements []map[string]any
	for _, elem := range card.Elements {
		switch e := elem.(type) {
		case core.CardMarkdown:
			elements = append(elements, map[string]any{
				"tag":     "markdown",
				"content": e.Content,
			})
		case core.CardCollapsible:
			panelElements := make([]map[string]any, 0, len(e.Rows)+len(e.Lines)+1)
			if e.Body != "" {
				panelElements = append(panelElements, map[string]any{
					"tag":     "markdown",
					"content": e.Body,
				})
			}
			for _, line := range e.Lines {
				panelElements = append(panelElements, map[string]any{
					"tag":  "div",
					"text": map[string]any{"tag": "plain_text", "content": line},
				})
			}
			for _, row := range e.Rows {
				text := strings.TrimSpace(row.Text)
				name := strings.TrimSpace(row.Name)
				if name == "" {
					if text != "" {
						if row.Time != "" {
							text = "[" + row.Time + "] " + text
						}
						panelElements = append(panelElements, map[string]any{
							"tag":     "markdown",
							"content": text,
						})
					}
					continue
				}
				name = rowStatusName(row.Status, name)
				if row.Time != "" {
					name = name + " " + row.Time
				}
				// Two short fields render side by side (v1 div.fields), giving
				// the process panel a "tool | what it did" row layout. plain_text
				// keeps agent/user text literal (no <at>, links or markdown).
				panelElements = append(panelElements, map[string]any{
					"tag": "div",
					"fields": []map[string]any{
						{
							"is_short": true,
							"text":     map[string]any{"tag": "plain_text", "content": name},
						},
						{
							"is_short": true,
							"text":     map[string]any{"tag": "plain_text", "content": text},
						},
					},
				})
			}
			elements = append(elements, map[string]any{
				"tag":      "collapsible_panel",
				"expanded": e.Expanded,
				"header": map[string]any{
					"title": map[string]any{"tag": "plain_text", "content": e.Title},
				},
				"background_color": "grey",
				"border":           map[string]any{"color": "grey"},
				"vertical_spacing": "8px",
				// This renderer emits Card JSON 1.0, whose collapsible_panel
				// only accepts one or four padding values ([0,28]px). The
				// 2.0-style two-value shorthand "4px 8px" is rejected by the
				// message API with 230099 / ErrCode 10002 / invalid padding.
				"padding":  "4px 8px 4px 8px",
				"elements": panelElements,
			})
		case core.CardDivider:
			elements = append(elements, map[string]any{
				"tag": "hr",
			})
		case core.CardActions:
			var actions []map[string]any
			for _, btn := range e.Buttons {
				btnType := btn.Type
				if btnType == "" {
					btnType = "default"
				}
				valMap := map[string]string{"action": btn.Value}
				if sessionKey != "" {
					valMap["session_key"] = sessionKey
				}
				for k, v := range btn.Extra {
					valMap[k] = v
				}
				action := map[string]any{
					"tag":   "button",
					"text":  plainText(btn.Text),
					"type":  btnType,
					"value": valMap,
				}
				if e.Layout == core.CardActionLayoutEqualColumns {
					action["width"] = "fill"
				}
				actions = append(actions, action)
			}
			if len(actions) > 0 {
				if e.Layout == core.CardActionLayoutEqualColumns {
					columns := make([]map[string]any, 0, len(actions))
					for _, action := range actions {
						columns = append(columns, map[string]any{
							"tag":              "column",
							"width":            "weighted",
							"weight":           1,
							"vertical_align":   "center",
							"horizontal_align": "center",
							"elements":         []map[string]any{action},
						})
					}
					columnSet := map[string]any{
						"tag":     "column_set",
						"columns": columns,
					}
					if len(actions) == 2 {
						columnSet["flex_mode"] = "bisect"
					}
					elements = append(elements, columnSet)
				} else {
					elements = append(elements, map[string]any{
						"tag":     "action",
						"actions": actions,
					})
				}
			}
		case core.CardListItem:
			btnType := e.BtnType
			if btnType == "" {
				btnType = "default"
			}
			valMap := map[string]string{"action": e.BtnValue}
			if sessionKey != "" {
				valMap["session_key"] = sessionKey
			}
			for k, v := range e.Extra {
				valMap[k] = v
			}
			elements = append(elements, map[string]any{
				"tag":       "column_set",
				"flex_mode": "none",
				"columns": []map[string]any{
					{
						"tag":            "column",
						"width":          "weighted",
						"weight":         5,
						"vertical_align": "center",
						"elements": []map[string]any{
							{
								"tag":     "markdown",
								"content": e.Text,
							},
						},
					},
					{
						"tag":            "column",
						"width":          "auto",
						"vertical_align": "center",
						"elements": []map[string]any{
							{
								"tag":   "button",
								"text":  plainText(e.BtnText),
								"type":  btnType,
								"value": valMap,
							},
						},
					},
				},
			})
		case core.CardSelect:
			var options []map[string]any
			for _, opt := range e.Options {
				options = append(options, map[string]any{
					"text":  plainText(opt.Text),
					"value": opt.Value,
				})
			}
			selectElem := map[string]any{
				"tag":         "select_static",
				"placeholder": plainText(e.Placeholder),
				"options":     options,
			}
			if sessionKey != "" {
				selectElem["value"] = map[string]string{"session_key": sessionKey}
			}
			if e.InitValue != "" {
				selectElem["initial_option"] = e.InitValue
			}
			elements = append(elements, map[string]any{
				"tag":     "action",
				"actions": []map[string]any{selectElem},
			})
		case core.CardFooter:
			if strings.TrimSpace(e.Text) != "" {
				elements = append(elements, map[string]any{
					"tag":      "note",
					"elements": []map[string]any{plainText(e.Text)},
				})
			}
			if e.Button != nil {
				btn := *e.Button
				btnType := btn.Type
				if btnType == "" {
					btnType = "default"
				}
				valMap := map[string]string{"action": btn.Value}
				if sessionKey != "" {
					valMap["session_key"] = sessionKey
				}
				for k, v := range btn.Extra {
					valMap[k] = v
				}
				elements = append(elements, map[string]any{
					"tag": "action",
					"actions": []map[string]any{
						{"tag": "button", "text": plainText(btn.Text), "type": btnType, "value": valMap},
					},
				})
			}
		case core.CardNote:
			elements = append(elements, map[string]any{
				"tag":      "note",
				"elements": []map[string]any{plainText(e.Text)},
			})
		}
	}

	if len(elements) == 0 {
		elements = []map[string]any{{"tag": "markdown", "content": " "}}
	}

	result["elements"] = elements
	return result
}

type deleteModeCheckerRow struct {
	id      string
	text    string
	checked bool
}

func renderDeleteModeCheckerCard(card *core.Card, base map[string]any) (map[string]any, bool) {
	if card == nil {
		return nil, false
	}

	formRowElements := make([]map[string]any, 0)
	notes := make([]core.CardNote, 0)
	navRows := make([]core.CardActions, 0)
	submitText := ""
	cancelText := ""

	for _, elem := range card.Elements {
		switch e := elem.(type) {
		case core.CardListItem:
			id, selectable, ok := parseDeleteModeListItemAction(e.BtnValue)
			if !ok {
				return nil, false
			}
			text := normalizeDeleteModeCheckerText(e.Text)
			if !selectable {
				formRowElements = append(formRowElements, map[string]any{
					"tag":     "markdown",
					"content": "▶ " + text,
				})
				continue
			}
			row := deleteModeCheckerRow{
				id:      id,
				text:    text,
				checked: strings.Contains(e.Text, "☑"),
			}
			formRowElements = append(formRowElements, map[string]any{
				"tag":     "checker",
				"name":    deleteModeCheckerName(row.id),
				"checked": row.checked,
				"text": map[string]any{
					"tag":     "lark_md",
					"content": row.text,
				},
			})
		case core.CardNote:
			notes = append(notes, e)
		case core.CardActions:
			remaining := make([]core.CardButton, 0, len(e.Buttons))
			for _, btn := range e.Buttons {
				switch btn.Value {
				case "act:/delete-mode confirm":
					submitText = btn.Text
				case "act:/delete-mode cancel":
					cancelText = btn.Text
				default:
					remaining = append(remaining, btn)
				}
			}
			if len(remaining) > 0 {
				navRows = append(navRows, core.CardActions{Buttons: remaining, Layout: e.Layout})
			}
		case core.CardMarkdown, core.CardDivider, core.CardSelect:
			return nil, false
		}
	}

	if len(formRowElements) == 0 || submitText == "" {
		return nil, false
	}

	elements := make([]map[string]any, 0, len(notes)+1+len(navRows))
	for _, n := range notes {
		if n.Text == "" {
			continue
		}
		if n.Tag == "delete-mode-selected-count" {
			continue
		}
		elements = append(elements, map[string]any{
			"tag":      "note",
			"elements": []map[string]any{plainText(n.Text)},
		})
	}
	formElements := append([]map[string]any{}, formRowElements...)

	buttonColumns := []map[string]any{
		{
			"tag":            "column",
			"width":          "auto",
			"vertical_align": "center",
			"elements": []map[string]any{
				{
					"tag":              "button",
					"text":             plainText(submitText),
					"type":             "danger",
					"name":             "delete_mode_submit",
					"form_action_type": "submit",
					"value":            map[string]string{"action": "act:/delete-mode form-submit"},
				},
			},
		},
	}
	if cancelText != "" {
		buttonColumns = append(buttonColumns, map[string]any{
			"tag":            "column",
			"width":          "auto",
			"vertical_align": "center",
			"elements": []map[string]any{
				{
					"tag":   "button",
					"text":  plainText(cancelText),
					"type":  "default",
					"name":  "delete_mode_cancel",
					"value": map[string]string{"action": "act:/delete-mode cancel"},
				},
			},
		})
	}
	formElements = append(formElements, map[string]any{
		"tag":              "column_set",
		"horizontal_align": "left",
		"columns":          buttonColumns,
	})

	elements = append(elements, map[string]any{
		"tag":      "form",
		"name":     "delete_mode_form",
		"elements": formElements,
	})

	for _, row := range navRows {
		actions := make([]map[string]any, 0, len(row.Buttons))
		for _, btn := range row.Buttons {
			btnType := btn.Type
			if btnType == "" {
				btnType = "default"
			}
			valMap := map[string]string{"action": btn.Value}
			for k, v := range btn.Extra {
				valMap[k] = v
			}
			action := map[string]any{
				"tag":   "button",
				"text":  plainText(btn.Text),
				"type":  btnType,
				"value": valMap,
			}
			if row.Layout == core.CardActionLayoutEqualColumns {
				action["width"] = "fill"
			}
			actions = append(actions, action)
		}
		if len(actions) > 0 {
			elements = append(elements, map[string]any{
				"tag":     "action",
				"actions": actions,
			})
		}
	}

	base["elements"] = elements
	return base, true
}

func normalizeDeleteModeCheckerText(text string) string {
	trimmed := strings.TrimSpace(text)
	for _, prefix := range []string{"☑ ▶", "◻ ▶", "▶", "☑", "◻"} {
		if strings.HasPrefix(trimmed, prefix) {
			trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, prefix))
			break
		}
	}
	return trimmed
}

func parseDeleteModeListItemAction(action string) (id string, selectable bool, ok bool) {
	const (
		togglePrefix = "act:/delete-mode toggle "
		noopPrefix   = "act:/delete-mode noop "
	)
	switch {
	case strings.HasPrefix(action, togglePrefix):
		id = strings.TrimSpace(strings.TrimPrefix(action, togglePrefix))
		return id, true, id != ""
	case strings.HasPrefix(action, noopPrefix):
		id = strings.TrimSpace(strings.TrimPrefix(action, noopPrefix))
		return id, false, id != ""
	default:
		return "", false, false
	}
}

// rowStatusName prefixes a tool step with its lifecycle icon.
func rowStatusName(status, name string) string {
	switch status {
	case "running":
		return "⏳ " + name
	case "done":
		return "✅ " + name
	case "failed":
		return "❌ " + name
	case "stopped":
		return "⏹ " + name
	}
	return name
}

// mutedRowStatusName uses monochrome glyphs so the status inherits the
// process panel's grey font. Emoji keep their own colours and would break the
// low-contrast overlay.
func mutedRowStatusName(status, name string) string {
	switch status {
	case "running":
		return "◐　" + name
	case "done":
		return "✓　" + name
	case "failed":
		return "✕　" + name
	case "stopped":
		return "■　" + name
	}
	if name == "👤" {
		return "›"
	}
	return name
}

// v2Button renders a Card JSON 2.0 button with a callback behavior.
func v2Button(btn core.CardButton, sessionKey string) map[string]any {
	btnType := btn.Type
	if btnType == "" {
		btnType = "default"
	}
	valMap := map[string]string{"action": btn.Value}
	if sessionKey != "" {
		valMap["session_key"] = sessionKey
	}
	for k, v := range btn.Extra {
		valMap[k] = v
	}
	return map[string]any{
		"tag":   "button",
		"text":  plainText(btn.Text),
		"type":  btnType,
		"value": valMap,
		"behaviors": []map[string]any{
			{"type": "callback", "value": valMap},
		},
	}
}

// renderCardMapV2 converts a core.Card into the Feishu Card JSON 2.0 format.
// It is used by the unified task card: 2.0 markdown renders tables, headings
// and code blocks that the legacy 1.0 markdown element cannot.
func renderCardMapV2(card *core.Card, sessionKey string) map[string]any {
	result := map[string]any{
		"schema": "2.0",
		"config": map[string]any{
			"update_multi":               true,
			"enable_forward_interaction": true,
		},
	}
	if card == nil {
		result["body"] = map[string]any{"elements": []map[string]any{}}
		return result
	}
	if card.Header != nil && card.Header.Title != "" {
		color := card.Header.Color
		if color == "" {
			color = "blue"
		}
		header := map[string]any{
			"template": color,
			"title":    plainText(card.Header.Title),
		}
		if len(card.Header.Tags) > 0 {
			tags := make([]map[string]any, 0, len(card.Header.Tags))
			for _, tag := range card.Header.Tags {
				tagColor := tag.Color
				if tagColor == "" {
					tagColor = "neutral"
				}
				tags = append(tags, map[string]any{
					"tag":   "text_tag",
					"text":  plainText(tag.Text),
					"color": tagColor,
				})
			}
			header["text_tag_list"] = tags
		}
		result["header"] = header
	}
	var elements []map[string]any
	for _, elem := range card.Elements {
		switch e := elem.(type) {
		case core.CardMarkdown:
			elements = append(elements, map[string]any{"tag": "markdown", "content": e.Content})
		case core.CardCollapsible:
			panelElements := make([]map[string]any, 0, len(e.Rows)+len(e.Lines)+2)
			if e.Body != "" {
				panelElements = append(panelElements, map[string]any{"tag": "markdown", "content": mutedMarkdown(e.Body)})
			}
			// Two-column rows keep every summary (and every wrapped line)
			// aligned at the same x, including when the tool name changes
			// width. Each row costs five nested elements, so cap the column
			// layout well below the single-card element limit; long panels
			// fall back to the one-element line that cannot trigger 11310.
			columnRows := 0
			panelNodes := 0
			for _, row := range e.Rows {
				if strings.TrimSpace(row.Name) != "" {
					columnRows++
				}
				// Every row (step or narrative) renders as a column_set when
				// the column layout is active, so each costs five nested
				// elements; the budget must count both kinds.
				panelNodes += 5
			}
			useColumns := columnRows > 0 && columnRows <= maxColumnProcessRows && panelNodes <= maxColumnProcessNodes
			for _, line := range e.Lines {
				panelElements = append(panelElements, map[string]any{
					"tag":  "div",
					"text": map[string]any{"tag": "plain_text", "content": line},
				})
			}
			for _, row := range e.Rows {
				text := strings.TrimSpace(row.Text)
				name := strings.TrimSpace(row.Name)
				if name == "" {
					if text == "" {
						continue
					}
					// Narrative rows share the step grid (time column + text
					// column) and the same "time　·" prefix, so interleaved
					// prose lines align with step summaries instead of
					// dropping back to the card's left edge as "[0:12] text".
					prefix := "·"
					if row.Time != "" {
						prefix = row.Time + "　·"
					}
					if useColumns {
						panelElements = append(panelElements, map[string]any{
							"tag":       "column_set",
							"flex_mode": "none",
							"columns": []map[string]any{
								{
									"tag": "column", "width": "weighted", "weight": 1,
									"vertical_align": "top",
									"elements": []map[string]any{{
										"tag":  "div",
										"text": map[string]any{"tag": "lark_md", "content": mutedMarkdown(prefix)},
									}},
								},
								{
									"tag": "column", "width": "weighted", "weight": 4,
									"vertical_align": "top",
									"elements": []map[string]any{{
										"tag":  "div",
										"text": map[string]any{"tag": "lark_md", "content": mutedMarkdown(text)},
									}},
								},
							},
						})
						continue
					}
					panelElements = append(panelElements, map[string]any{
						"tag":  "div",
						"text": map[string]any{"tag": "lark_md", "content": mutedMarkdown(prefix + "　" + text)},
					})
					continue
				}
				var prefix strings.Builder
				if row.Time != "" {
					prefix.WriteString(row.Time + "　")
				}
				// Plain text, not an inline-code chip: Feishu code spans keep
				// their own colour, which would break the panel's uniform
				// low-contrast grey.
				prefix.WriteString(mutedRowStatusName(row.Status, core.CardPlainText(name)))
				if useColumns {
					// The summary lives in its own column, so every row starts
					// at the same x and a wrapped line (e.g. a trailing Chinese
					// label after "for kw ...") is indented under the command
					// instead of falling back to the card's left edge.
					summary := core.CardPlainText(text)
					if summary == "" {
						summary = " "
					}
					panelElements = append(panelElements, map[string]any{
						"tag":       "column_set",
						"flex_mode": "none",
						"columns": []map[string]any{
							{
								"tag": "column", "width": "weighted", "weight": 1,
								"vertical_align": "top",
								"elements": []map[string]any{{
									"tag":  "div",
									"text": map[string]any{"tag": "lark_md", "content": mutedMarkdown(prefix.String())},
								}},
							},
							{
								"tag": "column", "width": "weighted", "weight": 4,
								"vertical_align": "top",
								"elements": []map[string]any{{
									"tag":  "div",
									"text": map[string]any{"tag": "lark_md", "content": mutedMarkdown(summary)},
								}},
							},
						},
					})
					continue
				}
				// Fallback for long panels: one element per step. Feishu rejects
				// cards whose element count exceeds the limit (11310); a
				// multi-column row costs ~5 nested elements, so long panels use
				// the compact single line instead.
				line := prefix.String()
				if text != "" {
					line += "　" + core.CardPlainText(text)
				}
				panelElements = append(panelElements, map[string]any{
					"tag":  "div",
					"text": map[string]any{"tag": "lark_md", "content": mutedMarkdown(line)},
				})
			}
			title := mutedMarkdown(e.Title)
			if e.TitleMarkdown != "" {
				// Raw markdown lets the caller colour the status segment;
				// Title stays plain text for non-Feishu renderers.
				title = e.TitleMarkdown
			}
			elements = append(elements, map[string]any{
				"tag":      "collapsible_panel",
				"expanded": e.Expanded,
				// Markdown title (Feishu 7.32+) lets the panel title use the
				// same muted grey as its content; plain_text cannot carry a
				// colour. Only the panel header, not the card header, changes.
				"header": map[string]any{"title": map[string]any{
					"tag": "markdown", "content": title,
				}},
				"background_color": "grey",
				"border":           map[string]any{"color": "grey"},
				"vertical_spacing": "8px",
				"padding":          "9px 12px 9px 12px",
				"elements":         panelElements,
			})
		case core.CardDivider:
			elements = append(elements, map[string]any{"tag": "hr"})
		case core.CardActions:
			var actions []map[string]any
			for _, btn := range e.Buttons {
				actions = append(actions, v2Button(btn, sessionKey))
			}
			if len(actions) == 0 {
				continue
			}
			if e.Layout == core.CardActionLayoutEqualColumns && len(actions) > 1 {
				columns := make([]map[string]any, 0, len(actions))
				for _, action := range actions {
					columns = append(columns, map[string]any{
						"tag":              "column",
						"width":            "weighted",
						"weight":           1,
						"vertical_align":   "center",
						"horizontal_align": "center",
						"elements":         []map[string]any{action},
					})
				}
				elements = append(elements, map[string]any{"tag": "column_set", "columns": columns})
			} else {
				elements = append(elements, actions...)
			}
		case core.CardFooter:
			columns := make([]map[string]any, 0, 2)
			hasText := strings.TrimSpace(e.Text) != ""
			if hasText {
				columns = append(columns, map[string]any{
					"tag": "column", "width": "weighted", "weight": 1, "vertical_align": "center",
					"elements": []map[string]any{{"tag": "markdown", "content": "<font color='grey'>" + strings.TrimSpace(e.Text) + "</font>"}},
				})
			}
			if e.Button != nil {
				if !hasText {
					// Keep a button-only footer right-aligned.
					columns = append(columns, map[string]any{
						"tag": "column", "width": "weighted", "weight": 5, "vertical_align": "center",
						"elements": []map[string]any{{"tag": "markdown", "content": " "}},
					})
				}
				columns = append(columns, map[string]any{
					"tag": "column", "width": "auto", "vertical_align": "center",
					"elements": []map[string]any{v2Button(*e.Button, sessionKey)},
				})
			}
			if len(columns) > 0 {
				elements = append(elements, map[string]any{"tag": "column_set", "flex_mode": "none", "columns": columns})
			}
		case core.CardNote:
			elements = append(elements, map[string]any{"tag": "markdown", "content": e.Text})
		}
	}
	result["body"] = map[string]any{"elements": elements}
	return result
}

// maxTaskCardJSONBytes mirrors the rich card's payload budget: beyond this the
// message API rejects the whole card.
const maxTaskCardJSONBytes = 28000

// maxColumnProcessRows caps the two-column process layout. Each row costs a
// column_set, two columns and two text elements (three of which Feishu counts
// as nested elements); keeping the row count low leaves headroom under the
// per-card element limit that produced error 11310 on a 23-step panel.
const maxColumnProcessRows = 14

// maxColumnProcessNodes is the nested-element budget for the column layout.
// It counts named rows and narrative rows, because Feishu's
// 11310 limit applies to the whole panel tree (the previous 23-step incident
// was ~161 nodes). 90 leaves room for the card header/body/footer.
const maxColumnProcessNodes = 90

// renderCard converts a core.Card into the Feishu Interactive Card JSON string.
// If the card exceeds the API payload budget, the oldest process rows are
// dropped first; the body (the user-facing answer) is never truncated here.
func renderCard(card *core.Card, sessionKey string) string {
	render := renderCardMap
	if card != nil && card.Version == "2.0" {
		render = renderCardMapV2
	}
	b, err := json.Marshal(render(card, sessionKey))
	if err != nil {
		slog.Error("feishu: renderCard marshal failed", "error", err)
		return `{"config":{"wide_screen_mode":true},"elements":[]}`
	}
	for len(b) > maxTaskCardJSONBytes && dropOldestProcessRow(card) {
		b, err = json.Marshal(render(card, sessionKey))
		if err != nil {
			slog.Error("feishu: renderCard marshal failed", "error", err)
			return `{"config":{"wide_screen_mode":true},"elements":[]}`
		}
	}
	return string(b)
}

// dropOldestProcessRow removes one row from the first structured process panel
// so an oversized card still fits the message API limit. Plain narrative rows
// are dropped before tool steps and user inserts; an empty panel is removed.
func dropOldestProcessRow(card *core.Card) bool {
	if card == nil {
		return false
	}
	for i, el := range card.Elements {
		panel, ok := el.(core.CardCollapsible)
		if !ok || len(panel.Rows) == 0 {
			continue
		}
		drop := 0
		for j, row := range panel.Rows {
			if row.Name == "" && !strings.HasPrefix(strings.TrimSpace(row.Text), "👤") {
				drop = j
				break
			}
		}
		panel.Rows = append(panel.Rows[:drop], panel.Rows[drop+1:]...)
		if len(panel.Rows) == 0 {
			card.Elements = append(card.Elements[:i], card.Elements[i+1:]...)
		} else {
			card.Elements[i] = panel
		}
		return true
	}
	return false
}

// feishuTaskCardHandle identifies a live task card so it can be patched later.
type feishuTaskCardHandle struct {
	messageID  string
	chatID     string
	sessionKey string
}

// TaskCardMessageID exposes the message id for log correlation.
func (h *feishuTaskCardHandle) TaskCardMessageID() string {
	if h == nil {
		return ""
	}
	return h.messageID
}

// SendTaskCard posts a progress card and returns a handle for in-place updates.
func (p *interactivePlatform) SendTaskCard(ctx context.Context, rctx any, card *core.Card) (any, error) {
	rc, ok := rctx.(replyContext)
	if !ok {
		return nil, fmt.Errorf("%s: invalid reply context type %T", p.tag(), rctx)
	}

	cardJSON := renderCard(card, rc.sessionKey)
	var msgID string
	var err error
	if p.shouldUseThreadOrReplyAPI(rc) {
		msgID, err = p.replyMessageReturningID(ctx, rc, larkim.MsgTypeInteractive, cardJSON)
	} else {
		if rc.chatID == "" {
			return nil, fmt.Errorf("%s: chatID is empty, cannot send task card", p.tag())
		}
		var threadID string
		msgID, threadID, err = p.createMessageReturningID(ctx, rc.chatID, larkim.MsgTypeInteractive, cardJSON, "task card")
		if err == nil && p.unifiedCard.Load() && threadID != "" && !rc.skipThreadRoot {
			// Create deliberately posts a new top-level card, so its thread
			// must not be attributed to the trigger message. The session
			// binding below is the useful fact.
			p.rememberThreadRootFromSession(threadID, rc.sessionKey)
		}
	}
	if err != nil {
		return nil, err
	}
	if msgID == "" {
		return nil, fmt.Errorf("%s: task card message id is empty", p.tag())
	}
	return &feishuTaskCardHandle{messageID: msgID, chatID: rc.chatID, sessionKey: rc.sessionKey}, nil
}

// buildTaskCardPatch renders the card and builds the PATCH request.
func (p *interactivePlatform) buildTaskCardPatch(handle any, card *core.Card) (*larkim.PatchMessageReq, error) {
	h, ok := handle.(*feishuTaskCardHandle)
	if !ok {
		return nil, fmt.Errorf("%s: invalid task card handle %T", p.tag(), handle)
	}
	cardJSON := renderCard(card, h.sessionKey)
	return larkim.NewPatchMessageReqBuilder().
		MessageId(h.messageID).
		Body(larkim.NewPatchMessageReqBodyBuilder().
			Content(cardJSON).
			Build()).
		Build(), nil
}

// patchTaskCard performs one PATCH attempt (plus a tenant-token refresh retry).
func (p *interactivePlatform) patchTaskCard(ctx context.Context, req *larkim.PatchMessageReq) error {
	return p.withFreshTenantAccessTokenRetry(ctx, "update task card", func(client *lark.Client, options ...larkcore.RequestOptionFunc) error {
		resp, err := client.Im.Message.Patch(ctx, req, options...)
		if err != nil {
			return fmt.Errorf("%s: update task card: %w", p.tag(), err)
		}
		if !resp.Success() {
			return fmt.Errorf("%s: update task card code=%d msg=%s", p.tag(), resp.Code, resp.Msg)
		}
		return nil
	})
}

// UpdateTaskCard patches a previously sent task card in place (full retries,
// used for terminal delivery).
func (p *interactivePlatform) UpdateTaskCard(ctx context.Context, handle any, card *core.Card) error {
	req, err := p.buildTaskCardPatch(handle, card)
	if err != nil {
		return err
	}
	return p.withTransientRetry(ctx, "update task card", func() error {
		return p.patchTaskCard(ctx, req)
	})
}

// UpdateTaskCardOnce is the ticker path: a single PATCH attempt so the card's
// own 15s/30s backoff controls the cadence instead of being retried internally.
func (p *interactivePlatform) UpdateTaskCardOnce(ctx context.Context, handle any, card *core.Card) error {
	req, err := p.buildTaskCardPatch(handle, card)
	if err != nil {
		return err
	}
	return p.patchTaskCard(ctx, req)
}

// AddAckReaction marks an inbound message as acknowledged with an emoji
// reaction, so no extra text bubble is needed.
func (p *Platform) AddAckReaction(rctx any) {
	rc, ok := rctx.(replyContext)
	if !ok || rc.messageID == "" {
		return
	}
	go p.addReaction(rc.messageID)
}
