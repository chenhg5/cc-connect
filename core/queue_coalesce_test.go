package core

import (
	"strings"
	"testing"
)

const coalesceThreadKey = "test:chat1:root:root1"

func newCoalesceEngine(on bool) *Engine {
	e := &Engine{}
	e.coalesceQueuedThread = on
	return e
}

func qm(id, key, user, content string, t int64) queuedMessage {
	return queuedMessage{messageID: id, msgSessionKey: key, userID: user, userName: user, msgPlatform: "test", content: content, userMessageTimeMs: t}
}

func TestCoalesceOffPopsOne(t *testing.T) {
	e := newCoalesceEngine(false)
	st := &interactiveState{pendingMessages: []queuedMessage{qm("m1", coalesceThreadKey, "a", "one", 1), qm("m2", coalesceThreadKey, "b", "two", 2)}}
	turn := e.popQueuedTurnLocked(st)
	if len(turn.batch) != 1 || turn.msg.messageID != "m1" || turn.prompt != "one" || len(st.pendingMessages) != 1 {
		t.Fatalf("got batch=%d id=%s prompt=%q left=%d", len(turn.batch), turn.msg.messageID, turn.prompt, len(st.pendingMessages))
	}
}

func TestCoalesceMergesSameThread(t *testing.T) {
	e := newCoalesceEngine(true)
	st := &interactiveState{pendingMessages: []queuedMessage{
		qm("m1", coalesceThreadKey, "a", "one", 1),
		qm("m2", coalesceThreadKey, "b", "two", 3),
		qm("m3", coalesceThreadKey, "c", "three", 2),
		qm("m4", "test:chat1:root:root2", "d", "other", 4),
	}}
	turn := e.popQueuedTurnLocked(st)
	q, prompt := turn.msg, turn.prompt
	if len(turn.batch) != 3 {
		t.Fatalf("batch=%d", len(turn.batch))
	}
	if q.messageID != "m3" || q.userID != "c" {
		t.Fatalf("reply target should be the last queued message, got %s/%s", q.messageID, q.userID)
	}
	if q.userMessageTimeMs != 3 {
		t.Fatalf("time=%d, want newest create time", q.userMessageTimeMs)
	}
	if len(st.pendingMessages) != 1 || st.pendingMessages[0].messageID != "m4" {
		t.Fatalf("other thread must stay queued: %+v", st.pendingMessages)
	}
	for _, want := range []string{"coalesced=3", "message 1/3 (message_id=m1)", "message 3/3 (message_id=m3)", "one", "two", "three"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
	if strings.Index(prompt, "one") > strings.Index(prompt, "three") {
		t.Fatalf("order not preserved:\n%s", prompt)
	}
	if q.content != "one\n\ntwo\n\nthree" {
		t.Fatalf("content=%q", q.content)
	}
}

func TestCoalesceIncludesSenderHeaders(t *testing.T) {
	e := newCoalesceEngine(true)
	e.injectSender = true
	st := &interactiveState{pendingMessages: []queuedMessage{
		qm("m1", coalesceThreadKey, "user-a", "one", 1),
		qm("m2", coalesceThreadKey, "user-b", "two", 2),
	}}
	prompt := e.popQueuedTurnLocked(st).prompt
	for _, want := range []string{"sender_id=user-a", "sender_id=user-b"} {
		if !strings.Contains(prompt, want) {
			t.Fatalf("prompt missing %q:\n%s", want, prompt)
		}
	}
}

func TestCoalesceSkipsStaleMessages(t *testing.T) {
	e := newCoalesceEngine(true)
	st := &interactiveState{
		lastCompletedUserMessageTimeMs: 5,
		pendingMessages: []queuedMessage{
			qm("m1", coalesceThreadKey, "a", "one", 6),
			qm("m2", coalesceThreadKey, "b", "stale", 4),
			qm("m3", coalesceThreadKey, "c", "three", 7),
		},
	}
	turn := e.popQueuedTurnLocked(st)
	if len(turn.batch) != 2 || strings.Contains(turn.prompt, "stale") || len(st.pendingMessages) != 0 {
		t.Fatalf("stale message must be skipped: batch=%d left=%d prompt=%q", len(turn.batch), len(st.pendingMessages), turn.prompt)
	}
}

func TestCoalesceSkipsNonThreadSessions(t *testing.T) {
	e := newCoalesceEngine(true)
	key := "test:chat1:user1"
	st := &interactiveState{pendingMessages: []queuedMessage{qm("m1", key, "a", "one", 1), qm("m2", key, "a", "two", 2)}}
	turn := e.popQueuedTurnLocked(st)
	if len(turn.batch) != 1 || turn.msg.messageID != "m1" || len(st.pendingMessages) != 1 {
		t.Fatalf("non-thread session must keep one-by-one: batch=%d id=%s", len(turn.batch), turn.msg.messageID)
	}
}

func TestCoalesceSingleIsUnchanged(t *testing.T) {
	e := newCoalesceEngine(true)
	st := &interactiveState{pendingMessages: []queuedMessage{qm("m1", coalesceThreadKey, "a", "one", 1)}}
	turn := e.popQueuedTurnLocked(st)
	if len(turn.batch) != 1 || turn.msg.messageID != "m1" || turn.prompt != "one" || len(st.pendingMessages) != 0 {
		t.Fatalf("single message must be unchanged: batch=%d prompt=%q", len(turn.batch), turn.prompt)
	}
}

func TestHoldReplyWhenThreadMessageQueued(t *testing.T) {
	e := newCoalesceEngine(true)
	st := &interactiveState{pendingMessages: []queuedMessage{qm("m2", coalesceThreadKey, "b", "newer", 2)}}
	if !e.holdReplyForQueuedThread(st, "outdated reply") {
		t.Fatal("reply should be withheld when a thread message is queued")
	}
	turn := e.popQueuedTurnLocked(st)
	if len(turn.batch) != 1 || st.heldReply != "" || turn.heldReply != "outdated reply" {
		t.Fatalf("batch=%d state.heldReply=%q turn.heldReply=%q", len(turn.batch), st.heldReply, turn.heldReply)
	}
	if !strings.HasPrefix(turn.prompt, "[cc-connect held_reply]") || !strings.Contains(turn.prompt, "outdated reply") || !strings.HasSuffix(turn.prompt, "newer") {
		t.Fatalf("prompt should carry the withheld reply before the new message:\n%s", turn.prompt)
	}
}

func TestHoldReplyNotWhenOffEmptyOrNonThread(t *testing.T) {
	if newCoalesceEngine(false).holdReplyForQueuedThread(&interactiveState{pendingMessages: []queuedMessage{qm("m2", coalesceThreadKey, "b", "x", 2)}}, "r") {
		t.Fatal("must not withhold when coalescing is off")
	}
	e := newCoalesceEngine(true)
	if e.holdReplyForQueuedThread(&interactiveState{}, "r") {
		t.Fatal("must not withhold with an empty queue")
	}
	if e.holdReplyForQueuedThread(&interactiveState{pendingMessages: []queuedMessage{qm("m2", "test:chat1:user1", "b", "x", 2)}}, "r") {
		t.Fatal("must not withhold outside thread sessions")
	}
	if e.holdReplyForQueuedThread(&interactiveState{pendingMessages: []queuedMessage{qm("m2", coalesceThreadKey, "b", "x", 2)}}, "  ") {
		t.Fatal("must not withhold an empty reply")
	}
	stale := &interactiveState{lastCompletedUserMessageTimeMs: 5, pendingMessages: []queuedMessage{qm("m2", coalesceThreadKey, "b", "x", 2)}}
	if e.holdReplyForQueuedThread(stale, "r") {
		t.Fatal("must not withhold for a stale queued message")
	}
}

func TestHoldReplyCappedInARow(t *testing.T) {
	e := newCoalesceEngine(true)
	st := &interactiveState{}
	for i := 0; i < maxHeldRepliesInARow; i++ {
		st.pendingMessages = []queuedMessage{qm("m", coalesceThreadKey, "b", "x", 2)}
		if !e.holdReplyForQueuedThread(st, "r") {
			t.Fatalf("hold #%d should succeed", i+1)
		}
		e.popQueuedTurnLocked(st)
	}
	st.pendingMessages = []queuedMessage{qm("m", coalesceThreadKey, "b", "x", 2)}
	if e.holdReplyForQueuedThread(st, "r") {
		t.Fatal("reply after the cap must be posted, not withheld")
	}
	if st.heldReplies != 0 {
		t.Fatalf("counter should reset after a posted reply, got %d", st.heldReplies)
	}
}

func TestQueuedNoticeToggle(t *testing.T) {
	for _, on := range []bool{true, false} {
		p := &stubPlatformEngine{n: "test"}
		sess := newQueuingSession("qs1")
		e := NewEngine("test", &controllableAgent{nextSession: sess}, []Platform{p}, "", LangEnglish)
		e.SetQueuedNotice(on)
		key := coalesceThreadKey
		e.interactiveStates[key] = &interactiveState{agentSession: sess, platform: p, replyCtx: "ctx"}
		if !e.queueMessageForBusySession(p, &Message{SessionKey: key, Content: "hi", ReplyCtx: "c"}, key) {
			t.Fatal("message should be queued")
		}
		got := false
		for _, s := range p.getSent() {
			if s == e.i18n.T(MsgMessageQueued) {
				got = true
			}
		}
		if got != on {
			t.Fatalf("notice=%v but receipt sent=%v (sent=%v)", on, got, p.getSent())
		}
		if n := len(e.interactiveStates[key].pendingMessages); n != 1 {
			t.Fatalf("message must still be queued, got %d", n)
		}
	}
}

// A reply withheld for a queued message that is gone before its turn starts
// (e.g. recalled) is posted when the queue drains empty, not lost.
func TestHeldReplyPostedWhenQueueEmpties(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	e.SetCoalesceQueuedMessages(true)
	session := e.sessions.GetOrCreateActive(coalesceThreadKey)
	lockGen, ok := session.TryLock()
	if !ok {
		t.Fatal("could not lock session")
	}
	state := &interactiveState{platform: p, replyCtx: "ctx", pendingMessages: []queuedMessage{qm("m2", coalesceThreadKey, "b", "newer", 2)}}
	if !e.holdReplyForQueuedThread(state, "kept reply") {
		t.Fatal("reply should be withheld")
	}
	state.pendingMessages = nil // the queued message was recalled

	if !e.drainPendingMessages(state, session, e.sessions, coalesceThreadKey, lockGen) {
		t.Fatal("drainPendingMessages did not release the session lock")
	}
	sent := p.getSent()
	if len(sent) != 1 || sent[0] != "kept reply" {
		t.Fatalf("sent=%q, want the withheld reply", sent)
	}
	if state.heldReply != "" || state.heldReplies != 0 {
		t.Fatalf("held state not cleared: %q/%d", state.heldReply, state.heldReplies)
	}
}
