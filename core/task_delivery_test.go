package core

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type outcomePlatform struct {
	*stubPlatformEngine
	sendErr error
}

func (p *outcomePlatform) Send(ctx context.Context, replyCtx any, content string) error {
	if p.sendErr != nil {
		return p.sendErr
	}
	return p.stubPlatformEngine.Send(ctx, replyCtx, content)
}

func TestTaskDeliveryOutcomeFollowsFinalSend(t *testing.T) {
	for _, tc := range []struct {
		name string
		err  error
		want string
	}{
		{name: "delivered", want: "delivered"},
		{name: "definite failure", err: errors.New("platform rejected"), want: "failed"},
		{name: "uncertain delivery", err: ErrMaybeDelivered, want: "unknown"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &outcomePlatform{stubPlatformEngine: &stubPlatformEngine{n: "test"}, sendErr: tc.err}
			e := NewEngine("delivery", &cujAgent{}, []Platform{p}, t.TempDir()+"/sessions.json", LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			const key, id = "test:user", "delivery-id"
			e.ReceiveMessage(p, &Message{SessionKey: key, Platform: "test", UserID: "user", MessageID: id, Content: "hello", ReplyCtx: "ctx"})
			active := e.sessions.GetOrCreateActive(key)
			deadline := time.Now().Add(3 * time.Second)
			for time.Now().Before(deadline) {
				status, ok := e.taskStatuses.Get(key, id)
				if ok && status.Phase == TaskCompleted && !active.Busy() {
					if string(status.Delivery) != tc.want {
						t.Fatalf("delivery = %q, want %q", status.Delivery, tc.want)
					}
					if tc.err == nil {
						e.ReceiveMessage(p, &Message{SessionKey: key, Platform: "test", UserID: "user", MessageID: "status-id", Content: "/status", ReplyCtx: "ctx"})
						joined := strings.Join(p.getSent(), "\n")
						if !strings.Contains(joined, "Latest task `delivery-id`: completed; delivery: platform accepted") {
							t.Fatalf("text /status omitted receipt: %s", joined)
						}
						card := fmt.Sprint(e.renderStatusCardForActor(key, "user", "user"))
						if !strings.Contains(card, "Latest task `delivery-id`: completed; delivery: platform accepted") {
							t.Fatalf("card /status omitted receipt: %s", card)
						}
						if other := fmt.Sprint(e.renderStatusCardForActor(key, "other", "other")); strings.Contains(other, "delivery-id") {
							t.Fatalf("other actor saw task receipt: %s", other)
						}
					}
					return
				}
				time.Sleep(10 * time.Millisecond)
			}
			t.Fatal("timed out waiting for completed turn")
		})
	}
}

func TestTaskDeliveryPendingBecomesUnknownAfterRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "tasks.json")
	store := NewTaskStatusStore(path)
	store.TransitionForActor("chat", "id", "alice", TaskReceived)
	store.Transition("chat", "id", TaskRunning)
	store.Transition("chat", "id", TaskCompleted)
	store.Close()

	restarted := NewTaskStatusStore(path)
	status, ok := restarted.Get("chat", "id")
	if !ok || status.Delivery != DeliveryUnknown {
		t.Fatalf("interrupted final send = %+v, found=%v; want unknown delivery", status, ok)
	}
	if _, ok := restarted.LatestForActor("chat", "bob"); ok {
		t.Fatal("another actor saw the task receipt")
	}
}

func TestPartialChunkFailureHasUnknownDelivery(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	calls := 0
	err := sendChunksWithStatusFooterErr(context.Background(), p, "ctx",
		strings.Repeat("x", maxPlatformMessageLen+100), "", func(Platform, any, string) error {
			calls++
			if calls == 2 {
				return errors.New("second chunk rejected")
			}
			return nil
		})
	if calls != 2 || deliveryOutcomeForSend(err) != DeliveryUnknown {
		t.Fatalf("partial send calls=%d, err=%v, outcome=%q", calls, err, deliveryOutcomeForSend(err))
	}
}
