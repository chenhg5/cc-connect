package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/url"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
)

const (
	docCommentEventType  = "drive.notice.comment_add_v1"
	docCommentDedupTTL   = 10 * time.Minute
	docCommentAPITimeout = 10 * time.Second
)

// docCommentEvent holds the normalized fields parsed from a Feishu
// drive.notice.comment_add_v1 webhook / WebSocket event payload.
type docCommentEvent struct {
	EventID      string
	FileToken    string
	FileType     string
	CommentID    string
	ReplyID      string
	NoticeType   string
	IsMentioned  bool
	Visibility   string
	FromOpenID   string
	FromUserType string
	ToOpenID     string
}

type docCommentDetail struct {
	DocTitle     string
	DocURL       string
	Quote        string
	CommentText  string
	FetchWarning string
}

type feishuUserIDField struct {
	OpenID string
}

func (u *feishuUserIDField) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		return nil
	}
	if strings.HasPrefix(trimmed, "\"") {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		u.OpenID = strings.TrimSpace(s)
		return nil
	}
	var obj struct {
		OpenID string `json:"open_id"`
	}
	if err := json.Unmarshal(data, &obj); err != nil {
		return err
	}
	u.OpenID = strings.TrimSpace(obj.OpenID)
	return nil
}

// parseDocCommentEvent parses both nested (event.notice_meta.*) and flattened
// (event.*) payload shapes of drive.notice.comment_add_v1.
func parseDocCommentEvent(raw []byte) (docCommentEvent, error) {
	var envelope struct {
		Header struct {
			EventID   string `json:"event_id"`
			EventType string `json:"event_type"`
		} `json:"header"`
		EventID string `json:"event_id"`
		Event   struct {
			NoticeMeta *struct {
				FileType     string            `json:"file_type"`
				FileToken    string            `json:"file_token"`
				FromUserID   feishuUserIDField `json:"from_user_id"`
				ToUserID     feishuUserIDField `json:"to_user_id"`
				FromOpenID   string            `json:"from_open_id"`
				ToOpenID     string            `json:"to_open_id"`
				FromUserType string            `json:"from_user_type"`
				NoticeType   string            `json:"notice_type"`
			} `json:"notice_meta"`
			FileType     string            `json:"file_type"`
			FileToken    string            `json:"file_token"`
			FromUserID   feishuUserIDField `json:"from_user_id"`
			ToUserID     feishuUserIDField `json:"to_user_id"`
			FromOpenID   string            `json:"from_open_id"`
			ToOpenID     string            `json:"to_open_id"`
			FromUserType string            `json:"from_user_type"`
			NoticeType   string            `json:"notice_type"`
			CommentID    string            `json:"comment_id"`
			ReplyID      string            `json:"reply_id"`
			IsMentioned  bool              `json:"is_mentioned"`
			Visibility   string            `json:"visibility"`
		} `json:"event"`
	}

	if err := json.Unmarshal(raw, &envelope); err != nil {
		return docCommentEvent{}, fmt.Errorf("decode doc comment event: %w", err)
	}

	firstNonEmpty := func(vals ...string) string {
		for _, v := range vals {
			if s := strings.TrimSpace(v); s != "" {
				return s
			}
		}
		return ""
	}

	ev := docCommentEvent{
		EventID:     firstNonEmpty(envelope.Header.EventID, envelope.EventID),
		CommentID:   strings.TrimSpace(envelope.Event.CommentID),
		ReplyID:     strings.TrimSpace(envelope.Event.ReplyID),
		IsMentioned: envelope.Event.IsMentioned,
		Visibility:  strings.TrimSpace(envelope.Event.Visibility),
	}

	var metaFileToken, metaFileType, metaFromOpenID, metaToOpenID, metaFromUserType, metaNoticeType string
	if envelope.Event.NoticeMeta != nil {
		m := envelope.Event.NoticeMeta
		metaFileToken = m.FileToken
		metaFileType = m.FileType
		metaFromOpenID = firstNonEmpty(m.FromUserID.OpenID, m.FromOpenID)
		metaToOpenID = firstNonEmpty(m.ToUserID.OpenID, m.ToOpenID)
		metaFromUserType = m.FromUserType
		metaNoticeType = m.NoticeType
	}

	ev.FileToken = firstNonEmpty(metaFileToken, envelope.Event.FileToken)
	ev.FileType = firstNonEmpty(metaFileType, envelope.Event.FileType, "docx")
	ev.FromOpenID = firstNonEmpty(metaFromOpenID, envelope.Event.FromUserID.OpenID, envelope.Event.FromOpenID)
	ev.ToOpenID = firstNonEmpty(metaToOpenID, envelope.Event.ToUserID.OpenID, envelope.Event.ToOpenID)
	ev.FromUserType = firstNonEmpty(metaFromUserType, envelope.Event.FromUserType)
	ev.NoticeType = firstNonEmpty(metaNoticeType, envelope.Event.NoticeType)

	if ev.FileToken == "" || ev.CommentID == "" {
		return ev, fmt.Errorf("missing file_token or comment_id in doc comment event")
	}
	return ev, nil
}

// ensureDocCommentSubscription registers the durable bot subscription for
// drive.notice.comment_add_v1 so Feishu pushes comment notices over the
// existing WebSocket connection.
func (p *Platform) ensureDocCommentSubscription(ctx context.Context) {
	if p.client == nil {
		return
	}
	subCtx, cancel := context.WithTimeout(ctx, docCommentAPITimeout)
	defer cancel()

	resp, err := p.client.Post(
		subCtx,
		"/open-apis/drive/v1/user/subscription",
		map[string]any{"event_type": docCommentEventType},
		larkcore.AccessTokenTypeTenant,
	)
	if err != nil {
		slog.Warn(p.tag()+": failed to register doc comment subscription", "error", err)
		return
	}
	var result struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
	}
	if err := json.Unmarshal(resp.RawBody, &result); err != nil {
		slog.Warn(p.tag()+": failed to parse doc comment subscription response", "error", err)
		return
	}
	if result.Code != 0 {
		slog.Warn(p.tag()+": doc comment subscription returned non-zero code", "code", result.Code, "msg", result.Msg)
		return
	}
	slog.Info(p.tag()+": doc comment subscription active", "event_type", docCommentEventType)
}

func (p *Platform) onDocCommentNotice(ctx context.Context, raw []byte) error {
	if !p.enableDocComment {
		return nil
	}

	ev, err := parseDocCommentEvent(raw)
	if err != nil {
		slog.Warn(p.tag()+": ignoring malformed doc comment event", "error", err)
		return nil
	}

	// Deduplicate by event_id (fallback to comment_id:reply_id if event_id absent).
	dedupKey := ev.EventID
	if dedupKey == "" {
		dedupKey = ev.FileToken + ":" + ev.CommentID + ":" + ev.ReplyID
	}
	if p.docCommentDedup != nil && p.docCommentDedup.IsDuplicate(dedupKey) {
		slog.Debug(p.tag()+": duplicate doc comment event ignored", "event_id", dedupKey)
		return nil
	}

	botOpenID := p.getBotOpenID()
	if ev.FromOpenID == "" {
		slog.Debug(p.tag()+": doc comment event without from_open_id ignored", "event_id", ev.EventID)
		return nil
	}
	// Never react to the bot's own comments to avoid reply loops.
	if botOpenID != "" && ev.FromOpenID == botOpenID {
		slog.Debug(p.tag()+": ignoring self doc comment event", "event_id", ev.EventID)
		return nil
	}
	// If to_open_id is present and doesn't match this bot, ignore.
	if botOpenID != "" && ev.ToOpenID != "" && ev.ToOpenID != botOpenID {
		slog.Debug(p.tag()+": ignoring doc comment notice for another receiver",
			"event_id", ev.EventID, "to_open_id", ev.ToOpenID, "bot_open_id", botOpenID)
		return nil
	}
	// Only wake on @bot mentions or replies to comment threads the bot participates in.
	if !ev.IsMentioned && ev.NoticeType != "add_reply" {
		slog.Debug(p.tag()+": ignoring non-mention non-reply doc comment notice",
			"event_id", ev.EventID, "notice_type", ev.NoticeType)
		return nil
	}
	if !core.AllowList(p.allowFrom, ev.FromOpenID) {
		slog.Debug(p.tag()+": doc comment from unauthorized user ignored",
			"user", ev.FromOpenID, "file_token", ev.FileToken)
		return nil
	}

	handler := p.getHandler()
	if handler == nil {
		return nil
	}

	var detail docCommentDetail
	if p.docCommentFetcher != nil {
		detail = p.docCommentFetcher(ctx, ev.FileToken, ev.FileType, ev.CommentID, ev.ReplyID)
	} else {
		detail = p.fetchDocCommentDetail(ctx, ev.FileToken, ev.FileType, ev.CommentID, ev.ReplyID)
	}

	userName := ev.FromOpenID
	if p.client != nil {
		userName = p.resolveUserName(ev.FromOpenID)
	}
	sessionKey := p.platformName + ":doc:" + ev.FileToken + ":" + ev.CommentID
	content := formatDocCommentPrompt(ev, detail, userName)

	slog.Info(p.tag()+": dispatching doc comment event",
		"event_id", ev.EventID,
		"file_token", ev.FileToken,
		"file_type", ev.FileType,
		"comment_id", ev.CommentID,
		"reply_id", ev.ReplyID,
		"from", ev.FromOpenID,
		"is_mentioned", ev.IsMentioned,
		"session_key", sessionKey,
	)

	handler(p.dispatchPlatform(), &core.Message{
		SessionKey: sessionKey,
		Platform:   p.platformName,
		MessageID:  ev.EventID,
		Content:    content,
		UserID:     ev.FromOpenID,
		UserName:   userName,
		ReplyCtx: replyContext{
			chatID:        ev.FromOpenID,
			sessionKey:    sessionKey,
			receiveIDType: "open_id",
		},
	})
	return nil
}

func (p *Platform) fetchDocCommentDetail(ctx context.Context, fileToken, fileType, commentID, replyID string) docCommentDetail {
	var detail docCommentDetail
	if p.client == nil {
		detail.FetchWarning = "feishu client unavailable"
		return detail
	}

	apiCtx, cancel := context.WithTimeout(ctx, docCommentAPITimeout)
	defer cancel()

	// 1. Best-effort document metadata (title + URL).
	metaResp, err := p.client.Post(
		apiCtx,
		"/open-apis/drive/v1/metas/batch_query?user_id_type=open_id",
		map[string]any{
			"request_docs": []map[string]string{
				{"doc_token": fileToken, "doc_type": fileType},
			},
			"with_url": true,
		},
		larkcore.AccessTokenTypeTenant,
	)
	if err == nil && metaResp != nil {
		var mr struct {
			Code int `json:"code"`
			Data struct {
				Metas []struct {
					Title string `json:"title"`
					URL   string `json:"url"`
				} `json:"metas"`
			} `json:"data"`
		}
		if json.Unmarshal(metaResp.RawBody, &mr) == nil && mr.Code == 0 && len(mr.Data.Metas) > 0 {
			detail.DocTitle = strings.TrimSpace(mr.Data.Metas[0].Title)
			detail.DocURL = strings.TrimSpace(mr.Data.Metas[0].URL)
		}
	}

	// 2. Fetch comment body + quote via batch_query using bot tenant_access_token.
	qPath := fmt.Sprintf("/open-apis/drive/v1/files/%s/comments/batch_query?file_type=%s&user_id_type=open_id",
		url.PathEscape(fileToken), url.QueryEscape(fileType))
	cResp, err := p.client.Post(
		apiCtx,
		qPath,
		map[string]any{"comment_ids": []string{commentID}},
		larkcore.AccessTokenTypeTenant,
	)
	if err != nil {
		detail.FetchWarning = fmt.Sprintf("拉取评论正文失败（%v），已降级为仅传文档与评论标识", err)
		return detail
	}

	type replyElement struct {
		Type    string `json:"type"`
		TextRun *struct {
			Text string `json:"text"`
		} `json:"text_run"`
		DocsLink *struct {
			URL string `json:"url"`
		} `json:"docs_link"`
		Person *struct {
			UserID string `json:"user_id"`
		} `json:"person"`
	}
	type commentReply struct {
		ReplyID string `json:"reply_id"`
		Content *struct {
			Elements []replyElement `json:"elements"`
		} `json:"content"`
	}
	extractReplyText := func(r commentReply) string {
		if r.Content == nil {
			return ""
		}
		var sb strings.Builder
		for _, el := range r.Content.Elements {
			switch {
			case el.TextRun != nil:
				sb.WriteString(el.TextRun.Text)
			case el.DocsLink != nil:
				sb.WriteString(el.DocsLink.URL)
			case el.Person != nil && el.Person.UserID != "":
				sb.WriteString("@")
				sb.WriteString(el.Person.UserID)
			}
		}
		return strings.TrimSpace(sb.String())
	}

	var cr struct {
		Code int    `json:"code"`
		Msg  string `json:"msg"`
		Data struct {
			Items []struct {
				CommentID string `json:"comment_id"`
				Quote     string `json:"quote"`
				ReplyList *struct {
					Replies []commentReply `json:"replies"`
				} `json:"reply_list"`
			} `json:"items"`
		} `json:"data"`
	}
	if err := json.Unmarshal(cResp.RawBody, &cr); err != nil {
		detail.FetchWarning = fmt.Sprintf("解析评论响应失败（%v），已降级", err)
		return detail
	}
	if cr.Code != 0 {
		detail.FetchWarning = fmt.Sprintf("机器人无权读取该文档评论正文（code=%d, msg=%s），已降级", cr.Code, cr.Msg)
		return detail
	}

	if len(cr.Data.Items) > 0 {
		item := cr.Data.Items[0]
		detail.Quote = strings.TrimSpace(item.Quote)
		if item.ReplyList != nil && len(item.ReplyList.Replies) > 0 {
			for _, r := range item.ReplyList.Replies {
				if replyID != "" && r.ReplyID == replyID {
					detail.CommentText = extractReplyText(r)
					break
				}
			}
			if detail.CommentText == "" {
				last := item.ReplyList.Replies[len(item.ReplyList.Replies)-1]
				detail.CommentText = extractReplyText(last)
			}
		}
	}

	// 3. If specific reply_id wasn't found in batch_query, fall back to replies list.
	if detail.CommentText == "" && replyID != "" {
		rPath := fmt.Sprintf("/open-apis/drive/v1/files/%s/comments/%s/replies?file_type=%s&page_size=50&user_id_type=open_id",
			url.PathEscape(fileToken), url.PathEscape(commentID), url.QueryEscape(fileType))
		rResp, rErr := p.client.Get(apiCtx, rPath, nil, larkcore.AccessTokenTypeTenant)
		if rErr == nil && rResp != nil {
			var rr struct {
				Code int `json:"code"`
				Data struct {
					Items []commentReply `json:"items"`
				} `json:"data"`
			}
			if json.Unmarshal(rResp.RawBody, &rr) == nil && rr.Code == 0 {
				for _, r := range rr.Data.Items {
					if r.ReplyID == replyID {
						detail.CommentText = extractReplyText(r)
						break
					}
				}
			}
		}
	}

	if detail.CommentText == "" {
		detail.FetchWarning = "未能直接读取评论正文，请使用 lark-cli 读取"
	}
	return detail
}

func formatDocCommentPrompt(ev docCommentEvent, detail docCommentDetail, userName string) string {
	var sb strings.Builder
	sb.WriteString("[飞书云文档评论唤醒]\n")
	if detail.DocTitle != "" {
		sb.WriteString(fmt.Sprintf("- 文档标题：%s\n", detail.DocTitle))
	}
	if detail.DocURL != "" {
		sb.WriteString(fmt.Sprintf("- 文档链接：%s\n", detail.DocURL))
	}
	sb.WriteString(fmt.Sprintf("- 文档标识：token=%s, type=%s\n", ev.FileToken, ev.FileType))
	sb.WriteString(fmt.Sprintf("- 评论标识：comment_id=%s", ev.CommentID))
	if ev.ReplyID != "" {
		sb.WriteString(fmt.Sprintf(", reply_id=%s", ev.ReplyID))
	}
	sb.WriteString(fmt.Sprintf(", notice_type=%s, is_mentioned=%v\n", ev.NoticeType, ev.IsMentioned))

	author := ev.FromOpenID
	if userName != "" && userName != ev.FromOpenID {
		author = fmt.Sprintf("%s (%s)", userName, ev.FromOpenID)
	}
	sb.WriteString(fmt.Sprintf("- 评论人：%s\n", author))

	if detail.Quote != "" {
		sb.WriteString(fmt.Sprintf("- 引用原文：%s\n", detail.Quote))
	}
	if detail.CommentText != "" {
		sb.WriteString(fmt.Sprintf("- 评论内容：%s\n", detail.CommentText))
	} else {
		sb.WriteString(fmt.Sprintf("- 评论内容：（%s）\n", detail.FetchWarning))
		sb.WriteString(fmt.Sprintf("  可运行：`lark-cli drive +batch-query-comments --as user --token %s --type %s --comment-ids %s`\n",
			ev.FileToken, ev.FileType, ev.CommentID))
	}

	sb.WriteString("\n请结合文档上下文处理该评论：如需在文档评论区回复，请使用 `lark-cli drive +add-reply`（全文评论用 `+add-comment`）；你本轮的直接文本回复将自动发送到评论人私聊。")
	return sb.String()
}
