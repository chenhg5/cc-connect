package core

import "testing"

type queueOnlyAgentSession struct{ *receiptAgentSession }

func (s *queueOnlyAgentSession) SendMidTurn(prompt, id string, images []ImageAttachment, files []FileAttachment) error {
	return s.Send(prompt, id, images, files)
}

func TestBusyMessageQueueOnlyPreservesIndependentReply(t *testing.T) {
	sess := newMidTurnSession("queue-only")
	e, p, state, _ := setupBusySession(t, sess)
	msg := busyMessage("answer this message separately")
	msg.QueueOnly = true
	e.ReceiveMessage(p, msg)
	if sess.midTurns != 0 {
		t.Fatalf("injected %d messages; want an independent queued turn", sess.midTurns)
	}
	state.mu.Lock()
	defer state.mu.Unlock()
	if len(state.pendingMessages) != 1 || state.pendingMessages[0].messageID != msg.MessageID || state.pendingMessages[0].replyCtx != msg.ReplyCtx {
		t.Fatalf("queued message lost reply correlation: %#v", state.pendingMessages)
	}
}
