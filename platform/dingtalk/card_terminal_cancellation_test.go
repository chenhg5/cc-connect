package dingtalk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync/atomic"
	"testing"
	"time"
)

// A terminal transition must cancel the reserved operation, even when that
// operation has a different, still-live caller context and is waiting for a token.
func TestDingTalkCardTerminalCancellationBeforeWire(t *testing.T) {
	for _, group := range []bool{false, true} {
		for _, operation := range []string{"update", "finalize"} {
			for _, stop := range []string{"update", "finalize", "complete"} {
				t.Run(fmt.Sprintf("group_%t/%s/%s", group, operation, stop), func(t *testing.T) {
					f := newCardContractEndpoint(t, "nested", "", 0)
					f.platform.cardThrottleMs = int(time.Hour / time.Millisecond)
					f.platform.cardFinalPreviewMessage = true
					card, err := f.platform.CreateStreamingCard(context.Background(), cardContractContext(group, "webhook"))
					if err != nil {
						t.Fatal(err)
					}
					c := card.(*aiCard)
					var attempts atomic.Int32
					transport := f.platform.httpClient.Transport
					f.platform.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
						attempts.Add(1)
						return transport.RoundTrip(r)
					})
					f.platform.tokenMu.Lock()
					locked := true
					result, finished := make(chan error, 1), make(chan struct{})
					go func() {
						defer close(finished)
						if operation == "update" {
							result <- card.Update(context.Background(), "reserved draft")
						} else {
							result <- card.Finalize(context.Background(), "reserved final")
						}
					}()
					t.Cleanup(func() {
						if locked {
							f.platform.tokenMu.Unlock()
						}
						waitCardContractBoundary(t, finished)
						retireCardContractTimer(c)
					})
					waitCardContractFlight(t, c)
					if stop != "complete" {
						ctx, cancel := context.WithCancel(context.Background())
						cancel()
						if stop == "update" {
							err = card.Update(ctx, "canceled replacement")
						} else {
							err = card.Finalize(ctx, "canceled final")
						}
						if !errors.Is(err, context.Canceled) || !card.Failed() {
							t.Fatalf("terminal cancellation: err=%v failed=%v", err, card.Failed())
						}
					}
					if attempts.Load() != 0 || len(f.snapshot()) != 1 {
						t.Fatal("reserved operation reached HTTP while token was locked")
					}
					f.platform.tokenMu.Unlock()
					locked = false
					waitCardContractBoundary(t, finished)
					err = <-result
					if stop == "complete" {
						want := int32(1)
						if operation == "finalize" {
							want++ // final preview
						}
						if err != nil || card.Failed() || attempts.Load() != want {
							t.Fatalf("uncanceled control: err=%v failed=%v attempts=%d want=%d", err, card.Failed(), attempts.Load(), want)
						}
						requests := f.snapshot()
						checkCardContractStream(t, requests[1], "reserved "+map[string]string{"update": "draft", "finalize": "final"}[operation], operation == "finalize")
						return
					}
					if operation == "finalize" && !errors.Is(err, context.Canceled) {
						t.Fatalf("reserved finalization did not return cancellation: %v", err)
					}
					if err := card.Update(context.Background(), "late draft"); err != nil {
						t.Fatal(err)
					}
					if err := card.Finalize(context.Background(), "late final"); err != nil {
						t.Fatal(err)
					}
					if attempts.Load() != 0 || len(f.snapshot()) != 1 {
						t.Fatalf("retired card emitted HTTP: attempts=%d wire=%d", attempts.Load(), len(f.snapshot()))
					}
				})
			}
		}
	}
}

func TestDingTalkCardTerminalCancellationAbortsActiveRequest(t *testing.T) {
	for _, group := range []bool{false, true} {
		t.Run(fmt.Sprintf("group_%t", group), func(t *testing.T) {
			f := newCardContractEndpoint(t, "nested", "", 0)
			f.platform.cardFinalPreviewMessage = true
			card, err := f.platform.CreateStreamingCard(context.Background(), cardContractContext(group, "webhook"))
			if err != nil {
				t.Fatal(err)
			}
			g := newCardContractGate(t, f, context.Background(), true)
			finished := make(chan struct{})
			go func() {
				defer close(finished)
				_ = card.Update(context.Background(), "already accepted prefix")
			}()
			t.Cleanup(func() { g.unblock(); waitCardContractBoundary(t, finished) })
			waitCardContractBoundary(t, g.entered)
			ctx, cancel := context.WithCancel(context.Background())
			cancel()
			if err := card.Finalize(ctx, "canceled final"); !errors.Is(err, context.Canceled) {
				t.Fatal(err)
			}
			// The response remains held: only cancellation of the older request's
			// own derived context can release it. Its original caller is still live.
			waitCardContractBoundary(t, finished)
			if !card.Failed() || g.attempts.Load() != 1 || len(f.snapshot()) != 2 {
				t.Fatalf("terminal cancellation replayed or revived card: failed=%v attempts=%d wire=%d", card.Failed(), g.attempts.Load(), len(f.snapshot()))
			}
		})
	}
}

func waitCardContractFlight(t *testing.T, c *aiCard) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		c.mu.Lock()
		started := c.inFlight
		c.mu.Unlock()
		if started {
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("public card operation did not reserve its flight")
}
