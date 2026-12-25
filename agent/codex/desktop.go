package codex

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"path/filepath"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/gorilla/websocket"
)

var _ core.DesktopController = (*Agent)(nil)

// A short-lived local connection joins the CLI's existing daemon. Only explicit
// continuation may resume a thread. There is no alternate server or remote URL.
type desktopRPC struct {
	ws   *websocket.Conn
	seq  int
	home string
}

func (a *Agent) desktopCall(ctx context.Context, action func(*desktopRPC) error) error {
	a.mu.RLock()
	home := resolveCodexHomeDir(a.codexHome)
	a.mu.RUnlock()
	if home == "" {
		return fmt.Errorf("codex: missing local home")
	}
	path := filepath.Join(home, "app-server-control", "app-server-control.sock")
	d := websocket.Dialer{HandshakeTimeout: 3 * time.Second, NetDialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", path)
	}}
	ws, _, err := d.DialContext(ctx, "ws://localhost/", nil)
	if err != nil {
		return fmt.Errorf("codex: connect to desktop daemon: %w", err)
	}
	defer func() {
		if ctx.Err() == nil {
			if err := ws.WriteControl(websocket.CloseMessage, websocket.FormatCloseMessage(websocket.CloseNormalClosure, ""), time.Now().Add(time.Second)); err != nil {
				slog.Debug("codex: desktop close handshake", "error", err)
			}
		}
		if err := ws.Close(); err != nil {
			slog.Debug("codex: desktop socket closed", "error", err)
		}
	}()
	stop := context.AfterFunc(ctx, func() {
		if err := ws.Close(); err != nil {
			slog.Debug("codex: cancel desktop socket", "error", err)
		}
	})
	defer stop()
	deadline, ok := ctx.Deadline()
	if !ok {
		deadline = time.Now().Add(15 * time.Second)
	}
	ws.SetReadLimit(32 << 20)
	if err := ws.SetReadDeadline(deadline); err != nil {
		return fmt.Errorf("codex: desktop read deadline: %w", err)
	}
	if err := ws.SetWriteDeadline(deadline); err != nil {
		return fmt.Errorf("codex: desktop write deadline: %w", err)
	}
	rpc := &desktopRPC{ws: ws, home: home}
	init := map[string]any{"clientInfo": map[string]string{"name": "cc_connect", "version": "1"}, "capabilities": map[string]bool{"experimentalApi": true}}
	if err := rpc.call("initialize", init, nil); err != nil {
		return err
	}
	if err := ws.WriteJSON(map[string]string{"method": "initialized"}); err != nil {
		return fmt.Errorf("codex: desktop initialized: %w", err)
	}
	return action(rpc)
}

func (c *desktopRPC) call(method string, params any, out any) error {
	c.seq++
	if err := c.ws.WriteJSON(map[string]any{"id": c.seq, "method": method, "params": params}); err != nil {
		return fmt.Errorf("codex: write %s: %w", method, err)
	}
	for {
		var r struct {
			ID     json.RawMessage
			Method string
			Result json.RawMessage
			Error  *struct{ Code int }
		}
		if err := c.ws.ReadJSON(&r); err != nil {
			return fmt.Errorf("codex: read %s: %w", method, err)
		}
		// Never respond to approval prompts or forward arbitrary server events.
		if r.Method != "" || string(r.ID) != fmt.Sprint(c.seq) {
			continue
		}
		if r.Error != nil {
			return fmt.Errorf("codex: %s RPC code %d", method, r.Error.Code)
		}
		if len(r.Result) == 0 || string(r.Result) == "null" {
			return fmt.Errorf("codex: missing %s response", method)
		}
		if out != nil {
			if err := json.Unmarshal(r.Result, out); err != nil {
				return fmt.Errorf("codex: decode %s: %w", method, err)
			}
		}
		return nil
	}
}

type desktopThread struct {
	ID, Name, Preview, Cwd             string
	Ephemeral                          bool
	CanAcceptDirectInput               *bool
	ParentThreadID, AttachedToThreadID string
	Status                             struct {
		Type        string
		ActiveFlags []string
	}
}

func (t desktopThread) root() bool {
	return t.ID != "" && !t.Ephemeral && t.ParentThreadID == "" && t.AttachedToThreadID == ""
}

func (c *desktopRPC) list(archived bool, id string) ([]desktopThread, error) {
	params := map[string]any{"currentAccountOnly": true, "useStateDbOnly": true, "sourceKinds": []string{"cli", "vscode", "exec", "appServer"}, "modelProviders": []string{}, "limit": 100, "sortKey": "updated_at", "archived": archived}
	if id != "" {
		params["includedThreadIds"] = []string{id}
	}
	seen := map[string]bool{}
	var result []desktopThread
	for {
		var page struct {
			Data       []desktopThread
			NextCursor string
		}
		if err := c.call("thread/list", params, &page); err != nil {
			return nil, err
		}
		for _, t := range page.Data {
			if t.root() && !seen[t.ID] && (id == "" || t.ID == id) {
				seen[t.ID] = true
				result = append(result, t)
			}
		}
		if id != "" || page.NextCursor == "" {
			return result, nil
		}
		if page.NextCursor == params["cursor"] {
			return nil, fmt.Errorf("codex: repeated desktop cursor")
		}
		params["cursor"] = page.NextCursor
	}
}

func (a *Agent) DesktopSessions(ctx context.Context, archived bool) ([]core.DesktopSession, error) {
	var rows []core.DesktopSession
	err := a.desktopCall(ctx, func(c *desktopRPC) error {
		list, err := c.list(archived, "")
		if err != nil {
			return err
		}
		for _, t := range list {
			title := t.Name
			if title == "" {
				title = t.Preview
			}
			rows = append(rows, core.DesktopSession{ID: t.ID, Title: title, Dir: t.Cwd, Active: t.Status.Type == "active"})
		}
		return nil
	})
	return rows, err
}

type desktopItem struct {
	Type, Text string
	Content    []struct{ Type, Text string }
}

type desktopTurnRow struct {
	ID, Status string
	Items      []desktopItem
}

// Recheck the account-scoped index on the same socket as the read or mutation.
// Only user and assistant text from summary items can leave the host.
func (c *desktopRPC) read(id string, archived bool, offset int) (core.DesktopTurn, error) {
	var t core.DesktopTurn
	if id == "" || offset < 0 || offset >= 100 {
		return t, core.ErrDesktopStale
	}
	threads, err := c.list(archived, id)
	if err != nil {
		return t, err
	}
	if len(threads) != 1 {
		return t, core.ErrDesktopStale
	}
	params := map[string]any{"threadId": id, "sortDirection": "desc", "limit": offset + 1, "itemsView": "summary", "deferImages": true}
	var page struct{ Data []desktopTurnRow }
	if err := c.call("thread/turns/list", params, &page); err != nil {
		return t, err
	}
	if len(page.Data) <= offset {
		return t, core.ErrDesktopStale
	}
	row := page.Data[offset]
	t.ID, t.Status = row.ID, row.Status
	t.Active = !archived && offset == 0 && threads[0].Status.Type == "active" && row.Status == "inProgress"
	t.Waiting = t.Active && len(threads[0].Status.ActiveFlags) > 0
	for _, item := range row.Items {
		switch item.Type {
		case "userMessage":
			for _, part := range item.Content {
				if part.Type == "text" && isUserPrompt(part.Text) {
					t.Question = part.Text
				}
			}
		case "agentMessage":
			if item.Text != "" {
				t.Answer = item.Text
			}
		}
	}
	return t, nil
}

func (a *Agent) DesktopRead(ctx context.Context, id string, archived bool, offset int) (core.DesktopTurn, error) {
	var turn core.DesktopTurn
	err := a.desktopCall(ctx, func(c *desktopRPC) error {
		var err error
		turn, err = c.read(id, archived, offset)
		return err
	})
	return turn, err
}

func (a *Agent) withDesktopTurn(ctx context.Context, id, turn string, fn func(*desktopRPC) error) error {
	return a.desktopCall(ctx, func(c *desktopRPC) error {
		current, err := c.read(id, false, 0)
		if err != nil {
			return err
		}
		if !current.Active || turn == "" || current.ID != turn {
			return core.ErrDesktopStale
		}
		return fn(c)
	})
}

func desktopInput(text string, images []core.ImageAttachment) ([]map[string]string, error) {
	var input []map[string]string
	if text != "" {
		input = append(input, map[string]string{"type": "text", "text": text})
	}
	for _, img := range images {
		mime := http.DetectContentType(img.Data)
		if !strings.HasPrefix(mime, "image/") {
			return nil, fmt.Errorf("codex: invalid desktop image type")
		}
		input = append(input, map[string]string{"type": "image", "url": "data:" + mime + ";base64," + base64.StdEncoding.EncodeToString(img.Data)})
	}
	if len(input) == 0 {
		return nil, fmt.Errorf("codex: empty desktop input")
	}
	return input, nil
}

func (a *Agent) DesktopSteer(ctx context.Context, id, turn, text string, images []core.ImageAttachment) error {
	input, err := desktopInput(text, images)
	if err != nil {
		return err
	}
	return a.withDesktopTurn(ctx, id, turn, func(c *desktopRPC) error {
		var result struct{ TurnID string }
		params := map[string]any{"threadId": id, "expectedTurnId": turn, "input": input}
		if err := c.call("turn/steer", params, &result); err != nil {
			return err
		}
		if result.TurnID != turn {
			return fmt.Errorf("codex: desktop steer acknowledgement mismatch")
		}
		return nil
	})
}

func (a *Agent) DesktopInterrupt(ctx context.Context, id, turn string) error {
	return a.withDesktopTurn(ctx, id, turn, func(c *desktopRPC) error {
		return c.call("turn/interrupt", map[string]string{"threadId": id, "turnId": turn}, nil)
	})
}
