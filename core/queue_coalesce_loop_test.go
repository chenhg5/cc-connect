package core

import (
	"context"
	"strings"
	"testing"
	"time"
)

// End-to-end through the event loop: while turn 1 runs, two messages of the
// same thread are queued. Turn 1's reply is withheld, the two queued messages
// and the withheld reply reach the agent as one turn, and only that turn's
// answer is posted. With notice disabled no queued text receipt is sent, but
// the platform acknowledgement (OnAccepted) still fires.
func TestCoalesceLoop_WithholdsOutdatedReplyAndMergesQueue(t *testing.T) {
	env := newReceiptAckEnv(t, nil)
	env.engine.SetCoalesceQueuedMessages(true)
	env.engine.SetQueuedNotice(false)
	send := func(id, content string, ts int64) {
		env.engine.ReceiveMessage(env.plat, &Message{
			SessionKey: coalesceThreadKey, Platform: "test", UserID: "u-" + id, UserName: "u-" + id,
			MessageID: id, Content: content, ReplyCtx: id, UserMessageTimeMs: ts,
			OnAccepted: func() { _ = env.plat.Reply(context.Background(), id, "receipt:"+id) },
		})
	}

	send("m1", "first task", 1000)
	env.awaitStartup()
	close(env.startup.release)
	env.awaitSendCount(1)

	send("m2", "status changed", 2000)
	send("m3", "step already done", 3000)
	env.assertReceipts("m1", "m2", "m3")
	if env.sentContains(env.engine.i18n.T(MsgMessageQueued)) {
		t.Fatal("queued text receipt must not be sent when notice is disabled")
	}

	env.startup.session.events <- Event{Type: EventResult, Content: "outdated answer", Done: true}
	env.awaitSendCount(2)
	env.startup.session.sendMu.Lock()
	prompt := env.startup.session.sendCalls[1]
	calls := len(env.startup.session.sendCalls)
	env.startup.session.sendMu.Unlock()
	for _, want := range []string{"[cc-connect held_reply]", "outdated answer", "coalesced=2", "status changed", "step already done", "message_id=m3"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("merged prompt missing %q:\n%s", want, prompt)
		}
	}

	env.startup.session.events <- Event{Type: EventResult, Content: "fresh answer", Done: true}
	env.awaitVisible("fresh answer")
	time.Sleep(100 * time.Millisecond)
	if env.sentContains("outdated answer") {
		t.Fatalf("withheld reply must not be posted; sent=%v", env.plat.getSent())
	}
	env.startup.session.sendMu.Lock()
	defer env.startup.session.sendMu.Unlock()
	if len(env.startup.session.sendCalls) != calls {
		t.Fatalf("queued messages must be delivered as one turn, got %d sends", len(env.startup.session.sendCalls))
	}
}

// With the defaults (coalescing off), the same sequence keeps the existing
// one-message-per-turn behaviour and posts every reply.
func TestCoalesceLoop_DefaultKeepsOneTurnPerMessage(t *testing.T) {
	env := newReceiptAckEnv(t, nil)
	send := func(id, content string, ts int64) {
		env.engine.ReceiveMessage(env.plat, &Message{
			SessionKey: coalesceThreadKey, Platform: "test", UserID: "u-" + id, UserName: "u-" + id,
			MessageID: id, Content: content, ReplyCtx: id, UserMessageTimeMs: ts,
		})
	}

	send("m1", "first task", 1000)
	env.awaitStartup()
	close(env.startup.release)
	env.awaitSendCount(1)
	send("m2", "second", 2000)
	send("m3", "third", 3000)
	env.awaitVisible(env.engine.i18n.T(MsgMessageQueued))

	env.startup.session.events <- Event{Type: EventResult, Content: "answer one", Done: true}
	env.awaitVisible("answer one")
	env.awaitSendCount(2)
	env.startup.session.events <- Event{Type: EventResult, Content: "answer two", Done: true}
	env.awaitVisible("answer two")
	env.awaitSendCount(3)
	env.startup.session.sendMu.Lock()
	defer env.startup.session.sendMu.Unlock()
	if p := env.startup.session.sendCalls[1]; p != "second" {
		t.Fatalf("second turn prompt = %q, want the single queued message", p)
	}
}
