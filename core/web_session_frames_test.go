package core

import (
	"context"
	"testing"
	"time"
)

// Frames sent for a message from the web carry the session the user picked,
// so the web chat can keep output of different sessions apart.
func TestBridge_FramesCarryPickedSessionID(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	bp := bs.NewPlatform("test-proj")
	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)
	bp.handler = func(p Platform, msg *Message) {
		if err := p.Reply(context.TODO(), msg.ReplyCtx, "pong"); err != nil {
			t.Errorf("Reply: %v", err)
		}
		if err := p.(CardSender).SendCard(context.TODO(), msg.ReplyCtx, NewCard().Markdown("c").Build()); err != nil {
			t.Errorf("SendCard: %v", err)
		}
	}

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "web", []string{"text", "card"})

	send := func(sessionID string) {
		m := map[string]any{
			"type": "message", "msg_id": "m-" + sessionID, "session_key": "web:u1:u1",
			"user_id": "u1", "content": "ping", "reply_ctx": "web:u1:u1",
		}
		if sessionID != "" {
			m["session_id"] = sessionID
		}
		mustWriteJSON(t, conn, m)
	}

	send("s3")
	for _, want := range []string{"reply", "card"} {
		f := readMsg(t, conn)
		if f["type"] != want || f["session_id"] != "s3" {
			t.Fatalf("frame = %v, want %s tagged with session_id s3", f, want)
		}
	}

	send("")
	for range 2 {
		f := readMsg(t, conn)
		if _, ok := f["session_id"]; ok {
			t.Fatalf("frame %v has session_id, want none when no session was picked", f)
		}
	}
}

// A streaming preview keeps the picked session on its handle, so updates
// and deletes of that preview are tagged too.
func TestBridge_PreviewHandleKeepsSessionID(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	bp := bs.NewPlatform("test-proj")
	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "web", []string{"text", "preview", "update_message", "delete_message"})

	a := bs.getAdapter("web")
	rc := newBridgeReplyCtx(a, "web:u1:u1", "web:u1:u1")
	rc.SessionID = "s3"
	type result struct {
		h   any
		err error
	}
	done := make(chan result, 1)
	go func() {
		h, err := bp.SendPreviewStart(context.Background(), rc, "…")
		done <- result{h, err}
	}()

	start := readMsg(t, conn)
	if start["type"] != "preview_start" || start["session_id"] != "s3" {
		t.Fatalf("preview_start = %v, want session_id s3", start)
	}
	mustWriteJSON(t, conn, map[string]any{"type": "preview_ack", "ref_id": start["ref_id"], "preview_handle": "h1"})
	var r result
	select {
	case r = <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("preview_ack was not processed")
	}
	if r.err != nil {
		t.Fatalf("SendPreviewStart: %v", r.err)
	}

	if err := bp.UpdateMessage(context.Background(), r.h, "more"); err != nil {
		t.Fatalf("UpdateMessage: %v", err)
	}
	if f := readMsg(t, conn); f["type"] != "update_message" || f["session_id"] != "s3" {
		t.Fatalf("update_message = %v, want session_id s3", f)
	}
	if err := bp.DeletePreviewMessage(context.Background(), r.h); err != nil {
		t.Fatalf("DeletePreviewMessage: %v", err)
	}
	if f := readMsg(t, conn); f["type"] != "delete_message" || f["session_id"] != "s3" {
		t.Fatalf("delete_message = %v, want session_id s3", f)
	}
}

// Card clicks carry the session the card was shown in: commands and answers
// run in that session, and a navigation card comes back tagged with it.
func TestBridge_CardActionKeepsSessionID(t *testing.T) {
	bs, wsURL := startTestBridge(t, "")
	bp := bs.NewPlatform("test-proj")
	e := NewEngine("test-proj", &stubAgent{}, []Platform{bp}, "", LangEnglish)
	bs.RegisterEngine("test-proj", e, bp)
	got := make(chan *Message, 2)
	bp.handler = func(_ Platform, msg *Message) { got <- msg }
	bp.SetCardNavigationHandler(func(string, string) *Card { return NewCard().Markdown("nav").Build() })

	conn := dialWS(t, wsURL, nil)
	register(t, conn, "web", []string{"text", "card"})

	for _, action := range []string{"cmd:/stop", "perm:allow", "act:/stop"} {
		mustWriteJSON(t, conn, map[string]any{
			"type": "card_action", "session_key": "web:u1:u1", "session_id": "s3",
			"action": action, "reply_ctx": "web:u1:u1",
		})
		select {
		case msg := <-got:
			rc, _ := msg.ReplyCtx.(*bridgeReplyCtx)
			if msg.TargetSessionID != "s3" || rc == nil || rc.SessionID != "s3" {
				t.Fatalf("%s: TargetSessionID=%q reply session=%v, want s3", action, msg.TargetSessionID, rc)
			}
		case <-time.After(2 * time.Second):
			t.Fatalf("%s was not dispatched", action)
		}
	}

	mustWriteJSON(t, conn, map[string]any{
		"type": "card_action", "session_key": "web:u1:u1", "session_id": "s3",
		"action": "nav:/list", "reply_ctx": "web:u1:u1",
	})
	if f := readMsg(t, conn); f["type"] != "card" || f["session_id"] != "s3" {
		t.Fatalf("nav card = %v, want session_id s3", f)
	}
}

// A web turn started while its session was not active keeps running under
// its side-run key. After the user switches to that session, /stop (with or
// without the session picked in the web) must still stop it.
func TestTargetSession_StopAfterSwitchStopsWebTurn(t *testing.T) {
	for _, picked := range []bool{false, true} {
		e, p, _, key, older, _ := newWebTargetEngine(t)
		sideKey := key + webSideRunMarker + older.ID
		putWaitingState(e, p, sideKey, "req-web", "cb-web")
		if _, err := e.sessions.SwitchSession(key, older.ID); err != nil {
			t.Fatalf("switch: %v", err)
		}

		msg := &Message{SessionKey: key, Content: "/stop", ReplyCtx: "ctx"}
		if picked {
			msg.TargetSessionID = older.ID
		}
		e.ReceiveMessage(p, msg)

		sent := waitForPlatformSend(p, 1, 2*time.Second)
		if len(sent) == 0 || sent[len(sent)-1] != e.i18n.T(MsgExecutionStopped) {
			t.Fatalf("picked=%v: reply = %q, want the stopped notice", picked, sent)
		}
		e.interactiveMu.Lock()
		_, left := e.interactiveStates[sideKey]
		e.interactiveMu.Unlock()
		if left {
			t.Fatalf("picked=%v: the web turn of the now-active session is still running", picked)
		}
	}
}

// A permission click from the web reaches the prompt of the session it was
// shown in, even after that session became the active one.
func TestHandlePendingPermission_TargetSessionAfterSwitch(t *testing.T) {
	e, p, _, key, older, _ := newWebTargetEngine(t)
	side := putWaitingState(e, p, key+webSideRunMarker+older.ID, "req-web", "cb-web")
	active := putWaitingState(e, p, key, "req-active", "cb-active")
	if _, err := e.sessions.SwitchSession(key, older.ID); err != nil {
		t.Fatalf("switch: %v", err)
	}

	msg := &Message{SessionKey: key, ReplyCtx: "ctx", TargetSessionID: older.ID}
	if !e.handlePendingPermission(p, msg, "allow", "") {
		t.Fatal("expected the answer to be handled")
	}
	if side.calls != 1 || side.lastID != "req-web" || active.calls != 0 {
		t.Fatalf("calls: side=(%d,%q) active=%d, want the picked session's prompt answered", side.calls, side.lastID, active.calls)
	}
}

// Plain text typed in the chat (e.g. from Telegram, or in the web with the
// active session in view) belongs to the current conversation; it must not
// answer a web side run's prompt the user cannot see there.
func TestHandlePendingPermission_PlainTextSkipsHiddenWebRun(t *testing.T) {
	e, p, _, key, older, _ := newWebTargetEngine(t)
	side := putWaitingState(e, p, key+webSideRunMarker+older.ID, "req-web", "cb-web")

	for _, text := range []string{"ok", "fix the bug"} {
		msg := &Message{SessionKey: key, Content: text, ReplyCtx: "ctx"}
		if e.handlePendingPermission(p, msg, text, "") {
			t.Fatalf("%q was taken as an answer to the hidden web run", text)
		}
	}
	if side.calls != 0 {
		t.Fatalf("hidden web run's prompt answered %d times, want 0", side.calls)
	}
}

// After a /switch to the picked session, a typed answer to its web turn's
// async question still goes to that turn, not the plain chat key.
func TestTargetSession_AsyncAnswerAfterSwitch(t *testing.T) {
	e, p, _, key, older, _ := newWebTargetEngine(t)
	sideKey := key + webSideRunMarker + older.ID
	qs := append(testQuestions(), testQuestions()...)
	state := &interactiveState{
		platform:       p,
		replyCtx:       "ctx",
		baseSessionKey: key,
		pendingUserInput: &pendingUserInput{
			id:        "q1",
			questions: qs,
			answers:   make([]string, len(qs)),
		},
	}
	e.interactiveMu.Lock()
	e.interactiveStates[sideKey] = state
	e.interactiveMu.Unlock()
	if _, err := e.sessions.SwitchSession(key, older.ID); err != nil {
		t.Fatalf("switch: %v", err)
	}

	e.ReceiveMessage(p, &Message{SessionKey: key, Content: "1", ReplyCtx: "ctx", TargetSessionID: older.ID})

	deadline := time.Now().Add(2 * time.Second)
	for {
		state.mu.Lock()
		cur := state.pendingUserInput.current
		state.mu.Unlock()
		if cur == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("the web turn's question was not answered (current = %d)", cur)
		}
		time.Sleep(10 * time.Millisecond)
	}
}
