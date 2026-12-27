package weixin

import (
	"context"
	"encoding/json"
	"github.com/chenhg5/cc-connect/core"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type reviewReceiptAgent struct{}

func (*reviewReceiptAgent) Name() string { return "review-receipt" }
func (*reviewReceiptAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return &reviewReceiptSession{events: make(chan core.Event, 2)}, nil
}
func (*reviewReceiptAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*reviewReceiptAgent) Stop() error { return nil }

type reviewReceiptSession struct{ events chan core.Event }

func (s *reviewReceiptSession) Send(string, string, []core.ImageAttachment, []core.FileAttachment) error {
	s.events <- core.Event{Type: core.EventResult, Content: strings.Repeat("x", 4000), Done: true}
	return nil
}
func (s *reviewReceiptSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *reviewReceiptSession) Events() <-chan core.Event                             { return s.events }
func (s *reviewReceiptSession) CurrentSessionID() string                              { return "receipt-test" }
func (s *reviewReceiptSession) Alive() bool                                           { return true }
func (s *reviewReceiptSession) Close() error                                          { close(s.events); return nil }

type reviewReceiptPlatform struct{ *Platform }

func (*reviewReceiptPlatform) StartTyping(context.Context, any) func() { return func() {} }

func TestReviewAdapterPartialSendMustRemainUnknown(t *testing.T) {
	f := newLongDeliveryEndpoint(t, "generic", nil)
	p := &reviewReceiptPlatform{f.platform}
	dir := t.TempDir()
	e := core.NewEngine("receipt", &reviewReceiptAgent{}, []core.Platform{p}, filepath.Join(dir, "sessions.json"), core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	t.Cleanup(func() { _ = e.Stop() })
	e.ReceiveMessage(p, &core.Message{SessionKey: "weixin:fixture-peer", Platform: "weixin", UserID: "fixture-peer", MessageID: "provider-1", Content: "reply", ReplyCtx: f.replyContext("send_inbound")})
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		b, err := os.ReadFile(filepath.Join(dir, "sessions-task-status.json"))
		var records []core.TaskStatus
		if err == nil && json.Unmarshal(b, &records) == nil {
			for _, r := range records {
				if r.MessageID == "provider-1" && r.Phase == core.TaskCompleted && r.Delivery != core.DeliveryPending {
					requests := f.snapshot()
					if len(requests) != 3 || checkLongDeliveryEnvelope(t, requests[0]) != strings.Repeat("x", 3800) {
						t.Fatalf("unexpected partial HTTP journey: requests=%d", len(requests))
					}
					if r.Delivery != core.DeliveryUnknown {
						t.Fatalf("API accepted first 3800 characters then rejected remainder: receipt=%s want=unknown", r.Delivery)
					}
					return
				}
			}
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("no terminal delivery receipt")
}
