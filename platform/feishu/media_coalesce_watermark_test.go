package feishu

import (
	"context"
	"runtime"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// The failed per-image admission must survive the optional text/image coalescer.
func TestReviewOldImageCannotBorrowTextCoalescingTimestamp(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitOff, 0)
	a := &reviewImageRecordingAgent{watermarkRecordingAgent: watermarkRecordingAgent{sent: make(chan string, 8)}, images: make(chan int, 8)}
	e := core.NewEngine("review-coalesce", a, nil, "", core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	t.Cleanup(func() { _ = e.Stop() })
	h.p.handler = func(p core.Platform, m *core.Message) { h.received <- m; e.ReceiveMessage(p, m) }
	h.engage("ou_a")
	awaitWatermarkAgentSend(t, a.sent)
	<-a.images
	h.p.inboundCoalesceWindow = time.Minute
	t.Cleanup(h.p.flushInboundCoalesced)
	h.send("ou_a", "om_accepted_new_text", "text", `{"text":"@_user_1 newer"}`, true, true)
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.p.inboundCoalesceMu.Lock()
		batch := h.p.inboundCoalesce[awThreadKey]
		buffered := batch != nil && len(batch.messages) == 1 && batch.messages[0].MessageID == "om_accepted_new_text"
		h.p.inboundCoalesceMu.Unlock()
		if buffered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("newer text was not buffered before old image arrived")
		}
		runtime.Gosched()
	}
	h.now -= 4
	// Address the bot explicitly so this test does not depend on the
	// independently asynchronous thread-engagement callback.
	h.send("ou_a", "om_old_new_id", "image", awImageContent, true, true)
	first, second := h.expect(), h.expect()
	if first.MessageID != "om_accepted_new_text" || second.MessageID != "om_old_new_id" {
		t.Fatalf("expected text then isolated replay, got %s then %s", first.MessageID, second.MessageID)
	}
	if len(first.Images) != 0 || len(second.Images) != 1 || second.UserMessageTimeMs != h.now {
		t.Fatalf("replay joined newer text or lost its original time: text=%+v replay=%+v", first, second)
	}
	id := awaitWatermarkAgentSend(t, a.sent)
	n := <-a.images
	if id != "om_accepted_new_text" || n != 0 {
		t.Fatalf("Engine accepted stale image: agent_id=%s agent_images=%d old_time=%d", id, n, h.now)
	}
	select {
	case id := <-a.sent:
		t.Fatalf("stale image reached agent: %s", id)
	case <-time.After(100 * time.Millisecond):
	}
}

type reviewImageRecordingAgent struct {
	watermarkRecordingAgent
	images chan int
}

func (a *reviewImageRecordingAgent) StartSession(c context.Context, k string) (core.AgentSession, error) {
	s, e := a.watermarkRecordingAgent.StartSession(c, k)
	if e != nil {
		return nil, e
	}
	return &reviewImageRecordingSession{AgentSession: s, images: a.images}, nil
}

type reviewImageRecordingSession struct {
	core.AgentSession
	images chan int
}

func (s *reviewImageRecordingSession) Send(text, id string, images []core.ImageAttachment, files []core.FileAttachment) error {
	s.images <- len(images)
	return s.AgentSession.Send(text, id, images, files)
}
