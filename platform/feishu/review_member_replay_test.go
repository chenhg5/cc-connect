package feishu

import (
	"github.com/chenhg5/cc-connect/core"
	"path/filepath"
	"testing"
	"time"
)

func TestReviewCoalescedProviderMemberIsDurablyClaimed(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	h := newAttachmentWaitHarness(t, attachmentWaitOff, 0)
	a := &reviewImageRecordingAgent{watermarkRecordingAgent: watermarkRecordingAgent{sent: make(chan string, 8)}, images: make(chan int, 8)}
	e := core.NewEngine("first", a, nil, path, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	t.Cleanup(func() { _ = e.Stop() })
	h.p.handler = func(p core.Platform, m *core.Message) { h.received <- m; e.ReceiveMessage(p, m) }
	h.engage("ou_a")
	awaitWatermarkAgentSend(t, a.sent)
	<-a.images
	h.p.imageBatchWindow = time.Minute
	h.p.inboundCoalesceWindow = time.Minute
	h.send("ou_a", "om_image_member", "image", awImageContent, true, true)
	originalImageTime := h.now
	wait := func(ready func() bool) {
		t.Helper()
		deadline := time.Now().Add(3 * time.Second)
		for !ready() {
			if time.Now().After(deadline) {
				t.Fatal("buffer boundary timeout")
			}
			time.Sleep(time.Millisecond)
		}
	}
	wait(func() bool {
		h.p.imageBatchMu.Lock()
		defer h.p.imageBatchMu.Unlock()
		return h.p.imageBatch[awThreadKey] != nil
	})
	h.send("ou_a", "om_text_canonical", "text", `{"text":"@_user_1 inspect"}`, true, true)
	wait(func() bool {
		h.p.inboundCoalesceMu.Lock()
		defer h.p.inboundCoalesceMu.Unlock()
		b := h.p.inboundCoalesce[awThreadKey]
		return b != nil && len(b.messages) == 2
	})
	h.p.flushInboundCoalesced()
	m := h.expect()
	id := awaitWatermarkAgentSend(t, a.sent)
	images := <-a.images
	if m.MessageID != "om_text_canonical" || id != m.MessageID || images != 1 {
		t.Fatalf("first merge id=%s agent=%s images=%d", m.MessageID, id, images)
	}
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	second := newAttachmentWaitHarness(t, attachmentWaitOff, 0)
	a2 := &reviewImageRecordingAgent{watermarkRecordingAgent: watermarkRecordingAgent{sent: make(chan string, 8)}, images: make(chan int, 8)}
	e2 := core.NewEngine("second", a2, nil, path, core.LangEnglish)
	e2.SetSkipGit(true)
	e2.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	t.Cleanup(func() { _ = e2.Stop() })
	second.p.handler = func(p core.Platform, m *core.Message) { second.received <- m; e2.ReceiveMessage(p, m) }
	second.now = originalImageTime - 1
	second.send("ou_a", "om_image_member", "image", awImageContent, true, true)
	second.expect()
	select {
	case id := <-a2.sent:
		n := <-a2.images
		t.Fatalf("previously executed coalesced member replayed after restart: agent_id=%s images=%d", id, n)
	case <-time.After(200 * time.Millisecond):
	}
}
