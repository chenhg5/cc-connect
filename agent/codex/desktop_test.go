//go:build !windows

package codex

import (
	"context"
	"errors"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/gorilla/websocket"
)

type desktopMap = map[string]any

// Use a fresh socket for every test. Never read a developer's real tasks.
func desktopFixture(t *testing.T, handle func(string, desktopMap) desktopMap) *Agent {
	t.Helper()
	home, err := os.MkdirTemp("", "pc-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(home); err != nil {
			t.Error(err)
		}
	})
	dir := filepath.Join(home, "app-server-control")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("unix", filepath.Join(dir, "app-server-control.sock"))
	if err != nil {
		t.Fatal(err)
	}
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		up := websocket.Upgrader{}
		ws, err := up.Upgrade(w, r, nil)
		if err != nil {
			t.Error(err)
			return
		}
		defer func() {
			if err := ws.Close(); err != nil {
				t.Errorf("close desktop fixture websocket: %v", err)
			}
		}()
		for {
			var req struct {
				ID     int
				Method string
				Params desktopMap
			}
			if err := ws.ReadJSON(&req); err != nil {
				return
			}
			if req.Method == "initialized" {
				continue
			}
			result := desktopMap{}
			if req.Method != "initialize" {
				result = handle(req.Method, req.Params)
			}
			if err := ws.WriteJSON(desktopMap{"method": "turn/started", "params": desktopMap{}}); err != nil {
				return
			}
			if err := ws.WriteJSON(desktopMap{"id": req.ID, "result": result}); err != nil {
				return
			}
		}
	})}
	go func() {
		if err := srv.Serve(listener); !errors.Is(err, http.ErrServerClosed) {
			t.Error(err)
		}
	}()
	t.Cleanup(func() {
		if err := srv.Close(); err != nil {
			t.Error(err)
		}
	})
	return &Agent{codexHome: home}
}

func TestDesktopAccountScopeAndPagination(t *testing.T) {
	a := desktopFixture(t, func(m string, p desktopMap) desktopMap {
		if m != "thread/list" || p["currentAccountOnly"] != true || p["archived"] != true || p["cwd"] != nil {
			t.Errorf("invalid request %s %v", m, p)
		}
		if p["cursor"] == nil {
			return desktopMap{"data": []desktopMap{{"id": "a", "cwd": "/work/a", "name": "first"}, {"id": "child", "parentThreadId": "a"}}, "nextCursor": "next"}
		}
		if p["cursor"] != "next" {
			t.Error("lost cursor")
		}
		return desktopMap{"data": []desktopMap{{"id": "b", "cwd": "/work/b", "preview": "second"}, {"id": "a"}, {"id": "tmp", "ephemeral": true}}}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rows, err := a.DesktopSessions(ctx, true)
	if err != nil || len(rows) != 2 || rows[1].Title != "second" || rows[1].Dir != "/work/b" {
		t.Fatalf("%v %v", rows, err)
	}
}

func TestDesktopSteerAndInterruptPinTurn(t *testing.T) {
	var mutations atomic.Int32
	a := desktopFixture(t, func(m string, p desktopMap) desktopMap {
		switch m {
		case "thread/list":
			if p["currentAccountOnly"] != true || p["includedThreadIds"] == nil {
				t.Error("missing account check")
			}
			return desktopMap{"data": []desktopMap{{"id": "mine", "status": desktopMap{"type": "active"}}}}
		case "thread/turns/list":
			if p["threadId"] != "mine" || p["itemsView"] != "summary" {
				t.Error("unexpected read")
			}
			items := []desktopMap{{"type": "agentMessage", "text": "progress"}, {"type": "reasoning", "text": "private"}}
			return desktopMap{"data": []desktopMap{{"id": "current", "status": "inProgress", "items": items}}}
		case "turn/steer":
			mutations.Add(1)
			input := p["input"].([]any)
			if p["threadId"] != "mine" || p["expectedTurnId"] != "current" || len(input) != 2 || input[0].(desktopMap)["text"] != "edit" || !strings.HasPrefix(input[1].(desktopMap)["url"].(string), "data:image/png;base64,") {
				t.Error("bad steering request")
			}
			return desktopMap{"turnId": "current"}
		case "turn/interrupt":
			mutations.Add(1)
			if p["threadId"] != "mine" || p["turnId"] != "current" {
				t.Error("bad interrupt request")
			}
		default:
			t.Errorf("unexpected method %s", m)
		}
		return desktopMap{}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	turn, err := a.DesktopRead(ctx, "mine", false, 0)
	if err != nil || !turn.Active || turn.Answer != "progress" {
		t.Fatalf("%v %v", turn, err)
	}
	if err := a.DesktopInterrupt(ctx, "other", "current"); !errors.Is(err, core.ErrDesktopStale) {
		t.Error(err)
	}
	if err := a.DesktopSteer(ctx, "mine", "stale", "edit", nil); !errors.Is(err, core.ErrDesktopStale) {
		t.Error(err)
	}
	if err := a.DesktopInterrupt(ctx, "mine", "stale"); !errors.Is(err, core.ErrDesktopStale) {
		t.Error(err)
	}
	if mutations.Load() != 0 {
		t.Fatal("stale action sent")
	}
	if err := a.DesktopSteer(ctx, "mine", "current", "edit", []core.ImageAttachment{{Data: []byte("\x89PNG\r\n\x1a\n")}}); err != nil {
		t.Fatal(err)
	}
	if err := a.DesktopInterrupt(ctx, "mine", "current"); err != nil {
		t.Fatal(err)
	}
	if mutations.Load() != 2 {
		t.Fatalf("mutations: %d", mutations.Load())
	}
}

func TestDesktopBrowsingOnlySendsReadRPCs(t *testing.T) {
	a := desktopFixture(t, func(m string, p desktopMap) desktopMap {
		switch m {
		case "thread/list":
			return desktopMap{"data": []desktopMap{{"id": "thread", "status": desktopMap{"type": "active"}}}}
		case "thread/turns/list":
			return desktopMap{"data": []desktopMap{{"id": "turn", "status": "inProgress"}}}
		default:
			t.Errorf("unexpected desktop RPC %q while browsing", m)
			return desktopMap{}
		}
	})
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if _, err := a.DesktopSessions(ctx, false); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		turn, err := a.DesktopRead(ctx, "thread", false, 0)
		if err != nil || !turn.Active || turn.ID != "turn" {
			t.Fatalf("turn %v, err %v", turn, err)
		}
	}
}

func TestDesktopHistoryVisibleItemsAndTurnPagination(t *testing.T) {
	a := desktopFixture(t, func(method string, p desktopMap) desktopMap {
		switch method {
		case "thread/list":
			return desktopMap{"data": []desktopMap{{"id": "mine", "status": desktopMap{"type": "active", "activeFlags": []string{"waitingOnApproval"}}}}}
		case "thread/turns/list":
			if p["limit"] != float64(3) || p["sortDirection"] != "desc" {
				t.Error(p)
			}
			return desktopMap{"data": []desktopMap{{"id": "a", "status": "inProgress"}, {"id": "b", "status": "failed"}, {"id": "c", "status": "completed"}}, "nextCursor": "older"}
		case "thread/items/list":
			if p["deferImages"] != true || p["sortDirection"] != "asc" || p["deferOutput"] == nil {
				t.Error(p)
			}
			row := func(item desktopMap) desktopMap { return desktopMap{"turnId": p["turnId"], "item": item} }
			if p["cursor"] == "page2" {
				return desktopMap{"data": []desktopMap{row(desktopMap{"type": "agentMessage", "text": "answer end"})}}
			}
			return desktopMap{"data": []desktopMap{
				row(desktopMap{"type": "userMessage", "content": []desktopMap{{"type": "text", "text": "question"}}}),
				row(desktopMap{"type": "reasoning", "text": "private"}),
				row(desktopMap{"type": "commandExecution", "text": "private"}),
				row(desktopMap{"type": "agentMessage", "text": "progress"}),
			}, "nextCursor": "page2"}
		default:
			t.Errorf("unexpected %s", method)
		}
		return nil
	})
	turns, more, err := a.DesktopHistory(context.Background(), "mine", false, 0)
	if err != nil || len(turns) != 3 || !more || !turns[0].Waiting || turns[1].Status != "failed" || turns[0].Transcript != "👤 question\n💬 progress\n💬 answer end" {
		t.Fatal(turns, more, err)
	}
}

func TestDesktopContinuePolicyAndTurnRace(t *testing.T) {
	var started, reads atomic.Int32
	var changed, replace atomic.Bool
	a := desktopFixture(t, func(method string, p desktopMap) desktopMap {
		thread := desktopMap{"id": "mine", "cwd": "/work", "status": desktopMap{"type": "idle"}, "canAcceptDirectInput": true}
		switch method {
		case "thread/list":
			return desktopMap{"data": []desktopMap{thread}}
		case "thread/turns/list":
			turn := "old"
			if replace.Load() && reads.Add(1) > 1 {
				turn = "replacement"
			}
			return desktopMap{"data": []desktopMap{{"id": turn, "status": "completed"}}}
		case "thread/resume":
			if len(p) != 2 || p["threadId"] != "mine" || p["excludeTurns"] != true {
				t.Error("overridden session settings")
			}
			sandbox := "readOnly"
			if changed.Load() {
				sandbox = "dangerFullAccess"
			}
			return desktopMap{"thread": thread, "cwd": "/work", "approvalPolicy": "on-request", "sandbox": desktopMap{"type": sandbox}}
		case "turn/start":
			if len(p) != 2 || p["threadId"] != "mine" || len(p["input"].([]any)) != 2 {
				t.Error("unexpected start params")
			}
			started.Add(1)
			return desktopMap{"turn": desktopMap{"id": "next"}}
		default:
			t.Error(method)
		}
		return nil
	})
	send := func(policy string) (string, error) {
		return a.DesktopContinue(context.Background(), core.DesktopSession{ID: "mine", Dir: "/work"}, "old", policy, "test", []core.ImageAttachment{{Data: []byte("\x89PNG\r\n\x1a\n")}})
	}
	_, err := send("")
	var review *core.DesktopPolicyReview
	if !errors.As(err, &review) || started.Load() != 0 || !strings.Contains(review.Policy, "readOnly") {
		t.Fatal(err)
	}
	original := review.Policy
	changed.Store(true)
	if _, err = send(original); !errors.As(err, &review) || started.Load() != 0 {
		t.Fatal("policy change accepted")
	}
	changed.Store(false)
	replace.Store(true)
	if _, err = send(original); !errors.Is(err, core.ErrDesktopStale) || started.Load() != 0 {
		t.Fatal("replaced turn accepted")
	}
	replace.Store(false)
	if id, err := send(original); err != nil || id != "next" || started.Load() != 1 {
		t.Fatal(id, err)
	}
}
