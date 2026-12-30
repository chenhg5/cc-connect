package core

import (
	"fmt"
	"testing"
)

func TestQueueMessage_QuietQueueNoticeSkipsQueuedAckButKeepsQueueFull(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	sess := newQueuingSession("qs-quiet")
	agent := &controllableAgent{nextSession: sess}
	e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)

	key := "test:quiet-user"
	state := &interactiveState{agentSession: sess, platform: p, replyCtx: "ctx"}
	e.interactiveMu.Lock()
	e.interactiveStates[key] = state
	e.interactiveMu.Unlock()

	for i := 0; i < defaultMaxQueuedMessages; i++ {
		msg := &Message{SessionKey: key, Content: fmt.Sprintf("msg-%d", i), ReplyCtx: fmt.Sprintf("ctx-%d", i), QuietQueueNotice: true}
		if !e.queueMessageForBusySession(p, msg, key) {
			t.Fatalf("expected msg-%d to be queued", i)
		}
	}
	state.mu.Lock()
	depth := len(state.pendingMessages)
	state.mu.Unlock()
	if depth != defaultMaxQueuedMessages {
		t.Fatalf("queue depth = %d, want %d", depth, defaultMaxQueuedMessages)
	}
	if sent := p.getSent(); len(sent) != 0 {
		t.Fatalf("quiet messages produced %d queued acks, want 0: %v", len(sent), sent)
	}

	overflow := &Message{SessionKey: key, Content: "msg-overflow", ReplyCtx: "ctx-overflow", QuietQueueNotice: true}
	if !e.queueMessageForBusySession(p, overflow, key) {
		t.Fatal("expected overflow to be handled with a queue-full reply")
	}
	if sent := p.getSent(); len(sent) != 1 {
		t.Fatalf("platform replies = %d, want 1 queue-full notice", len(sent))
	}
}
