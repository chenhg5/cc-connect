package codex

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

var _ core.DesktopConversation = (*Agent)(nil)

// Use summaries only to locate turns. Display items from the visible history
// in order, including follow-ups that were sent while the turn was running.
func (a *Agent) DesktopHistory(ctx context.Context, id string, archived bool, offset int) ([]core.DesktopTurn, bool, error) {
	var turns []core.DesktopTurn
	more := false
	err := a.desktopCall(ctx, func(c *desktopRPC) error {
		if id == "" || offset < 0 {
			return core.ErrDesktopStale
		}
		threads, err := c.list(archived, id)
		if err != nil {
			return err
		}
		if len(threads) != 1 {
			return core.ErrDesktopStale
		}
		params := map[string]any{"threadId": id, "sortDirection": "desc", "itemsView": "summary", "deferImages": true}
		index := 0
		for {
			params["limit"] = min(50, offset+3-index)
			var page struct {
				Data       []desktopTurnRow
				NextCursor string
			}
			if err := c.call("thread/turns/list", params, &page); err != nil {
				return err
			}
			for _, row := range page.Data {
				index++
				if index <= offset {
					continue
				}
				if len(turns) == 3 {
					more = true
					return nil
				}
				t := core.DesktopTurn{ID: row.ID, Status: row.Status}
				t.Active = !archived && index == 1 && threads[0].Status.Type == "active" && row.Status == "inProgress"
				t.Waiting = t.Active && len(threads[0].Status.ActiveFlags) > 0
				if err := c.readDesktopItems(id, &t); err != nil {
					return err
				}
				turns = append(turns, t)
			}
			if page.NextCursor == "" {
				return nil
			}
			if len(turns) == 3 {
				more = true
				return nil
			}
			if params["cursor"] == page.NextCursor || len(page.Data) == 0 {
				return fmt.Errorf("codex: invalid turns cursor")
			}
			params["cursor"] = page.NextCursor
		}
	})
	return turns, more, err
}

func (c *desktopRPC) readDesktopItems(id string, t *core.DesktopTurn) error {
	if t.ID == "" {
		return core.ErrDesktopStale
	}
	params := map[string]any{"threadId": id, "turnId": t.ID, "sortDirection": "asc", "limit": 100, "deferImages": true,
		"deferOutput": map[string]bool{"commandExecution": true, "mcpToolCall": true}}
	var out []string
	for {
		var page struct {
			Data []struct {
				Item   desktopItem
				TurnID string
			}
			NextCursor string
		}
		if err := c.call("thread/items/list", params, &page); err != nil {
			return err
		}
		for _, entry := range page.Data {
			if entry.TurnID != t.ID {
				return core.ErrDesktopStale
			}
			item := entry.Item
			switch item.Type {
			case "userMessage":
				for _, part := range item.Content {
					switch part.Type {
					case "text":
						if isUserPrompt(part.Text) {
							out = append(out, "👤 "+part.Text)
							t.Question = part.Text
						}
					case "image", "localImage":
						out = append(out, "👤 🖼")
					}
				}
			case "agentMessage":
				if item.Text != "" {
					out = append(out, "💬 "+item.Text)
					t.Answer = item.Text
				}
			}
		}
		if page.NextCursor == "" {
			break
		}
		if params["cursor"] == page.NextCursor {
			return fmt.Errorf("codex: repeated item cursor")
		}
		params["cursor"] = page.NextCursor
	}
	t.Transcript = strings.Join(out, "\n")
	return nil
}

type desktopSettings struct {
	Cwd                     string         `json:"cwd"`
	ApprovalPolicy          any            `json:"approvalPolicy"`
	Sandbox                 map[string]any `json:"sandbox"`
	ActivePermissionProfile any            `json:"activePermissionProfile,omitempty"`
	ApprovalsReviewer       string         `json:"approvalsReviewer,omitempty"`
}

// Read only the context for the expected last turn. Missing, custom or
// unrecognized policies require an explicit decision, never a mode fallback.
func (c *desktopRPC) matchesDesktopPolicy(id, turn string, settings desktopSettings) bool {
	if settings.ActivePermissionProfile != nil || settings.ApprovalsReviewer != "" && settings.ApprovalsReviewer != "user" {
		return false
	}
	path := findSessionFileInCodexHome(c.home, id)
	if !strings.HasSuffix(filepath.Base(path), "-"+id+".jsonl") {
		return false
	}
	f, err := os.Open(path)
	if err != nil {
		return false
	}
	defer func() {
		if err := f.Close(); err != nil {
			slog.Warn("codex: failed to close desktop session file", "error", err)
		}
	}()
	scanner := bufio.NewScanner(f)
	scanner.Buffer(make([]byte, 64*1024), maxCodexJSONLLineSize)
	for scanner.Scan() {
		var line struct {
			Type    string
			Payload struct {
				ID       string `json:"turn_id"`
				Cwd      string
				Approval any            `json:"approval_policy"`
				Sandbox  map[string]any `json:"sandbox_policy"`
			}
		}
		if !strings.Contains(scanner.Text(), `"turn_context"`) || json.Unmarshal(scanner.Bytes(), &line) != nil || line.Type != "turn_context" || line.Payload.ID != turn {
			continue
		}
		previous := line.Payload
		if previous.Cwd != settings.Cwd || !reflect.DeepEqual(previous.Approval, settings.ApprovalPolicy) {
			return false
		}
		return reflect.DeepEqual(normalizeDesktopSandbox(previous.Sandbox), normalizeDesktopSandbox(settings.Sandbox))
	}
	return false
}

func normalizeDesktopSandbox(policy map[string]any) map[string]any {
	out := map[string]any{}
	for k, v := range policy {
		switch k {
		case "type":
			switch v {
			case "read-only":
				v = "readOnly"
			case "workspace-write":
				v = "workspaceWrite"
			case "danger-full-access":
				v = "dangerFullAccess"
			}
		case "network_access":
			k = "networkAccess"
		case "writable_roots":
			k = "writableRoots"
		case "exclude_tmpdir_env_var":
			k = "excludeTmpdirEnvVar"
		case "exclude_slash_tmp":
			k = "excludeSlashTmp"
		}
		if v == false && (k == "networkAccess" || k == "excludeTmpdirEnvVar" || k == "excludeSlashTmp") {
			continue
		}
		if a, ok := v.([]any); ok && k == "writableRoots" && len(a) == 0 {
			continue
		}
		out[k] = v
	}
	return out
}

// Attach to the existing shared server, with no settings from the bot.
// Recheck the turn and effective permissions even after confirmation.
func (a *Agent) DesktopContinue(ctx context.Context, s core.DesktopSession, expected, approved, text string, images []core.ImageAttachment) (string, error) {
	input, err := desktopInput(text, images)
	if err != nil {
		return "", err
	}
	var turnID string
	err = a.desktopCall(ctx, func(c *desktopRPC) error {
		checkIdle := func() error {
			t, err := c.read(s.ID, false, 0)
			if err != nil {
				return err
			}
			if t.ID == "" || t.ID != expected || t.Active || (t.Status != "completed" && t.Status != "interrupted" && t.Status != "failed") {
				return core.ErrDesktopStale
			}
			return nil
		}
		if err := checkIdle(); err != nil {
			return err
		}
		var r struct {
			Thread desktopThread
			desktopSettings
		}
		if err := c.call("thread/resume", map[string]any{"threadId": s.ID, "excludeTurns": true}, &r); err != nil {
			return err
		}
		if !r.Thread.root() || r.Thread.ID != s.ID || r.Thread.Status.Type != "idle" || r.Thread.CanAcceptDirectInput == nil || !*r.Thread.CanAcceptDirectInput ||
			r.Cwd == "" || r.Cwd != s.Dir || r.Sandbox["type"] == nil || r.ApprovalPolicy == nil {
			return core.ErrDesktopStale
		}
		effective, err := json.Marshal(r.desktopSettings)
		if err != nil {
			return fmt.Errorf("codex: encode desktop settings: %w", err)
		}
		if approved != string(effective) && (approved != "" || !c.matchesDesktopPolicy(s.ID, expected, r.desktopSettings)) {
			return &core.DesktopPolicyReview{Policy: string(effective)}
		}
		if err := checkIdle(); err != nil {
			return err
		}
		var result struct{ Turn desktopTurnRow }
		if err := c.call("turn/start", map[string]any{"threadId": s.ID, "input": input}, &result); err != nil {
			return err
		}
		if result.Turn.ID == "" || result.Turn.ID == expected {
			return fmt.Errorf("codex: invalid desktop start acknowledgement")
		}
		turnID = result.Turn.ID
		return nil
	})
	return turnID, err
}
