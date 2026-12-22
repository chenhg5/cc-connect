package core

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

type receiptPlatform struct {
	*stubPlatformEngine
	ids        []string
	attempts   []string
	failAt     int
	beforeSend func()
}

func (p *receiptPlatform) SendWithMessageID(_ context.Context, _ any, content string) (string, error) {
	if p.beforeSend != nil {
		p.beforeSend()
	}
	index := len(p.attempts)
	p.attempts = append(p.attempts, content)
	if index == p.failAt {
		return "", ErrMaybeDelivered
	}
	return p.ids[index], nil
}

func TestFinalDeliveryReceiptParts(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source string
		want   string
	}{
		{"missing", "", ""},
		{"bounded", "input-1", "input-1"},
		{"byte limit", strings.Repeat("é", 128), strings.Repeat("é", 128)},
		{"too long", strings.Repeat("é", 128) + "x", ""},
		{"invalid encoding", "\xff", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &Engine{ctx: context.Background(), agent: &stubAgent{}}
			p := &receiptPlatform{
				stubPlatformEngine: &stubPlatformEngine{n: "test"},
				ids:                []string{"output-1", "output-2"},
				failAt:             -1,
			}
			out := make(chan FinalDeliveryReceipt, 2)
			e.SetFinalDeliveryReceipts(out)
			body := strings.Repeat("x", maxPlatformMessageLen) + "\nsecond"
			if e.sendFinalText(p, nil, body, "", tc.source, "", nil) != nil {
				t.Fatal("final send failed")
			}
			if want := SplitMessageCodeFenceAware(body, maxPlatformMessageLen); !slices.Equal(p.attempts, want) {
				t.Fatalf("sent %d parts, want same %d parts as legacy split", len(p.attempts), len(want))
			}
			if len(out) != 2 {
				t.Fatalf("received %d receipts, want two", len(out))
			}
			first, second := <-out, <-out
			if first.ResponseID == "" || first.ResponseID != second.ResponseID {
				t.Fatalf("inconsistent response IDs: %#v %#v", first, second)
			}
			for index, receipt := range []FinalDeliveryReceipt{first, second} {
				if receipt.PartIndex != index+1 || receipt.PartCount != 2 ||
					receipt.MessageID != p.ids[index] || receipt.SourceMessageID != tc.want {
					t.Fatalf("unexpected receipt: %#v", receipt)
				}
			}
		})
	}
}

func TestFinalDeliveryReceiptFromResult(t *testing.T) {
	p := &receiptPlatform{
		stubPlatformEngine: &stubPlatformEngine{n: "test"},
		ids:                []string{"output-1", "output-2"},
		failAt:             -1,
	}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
	out := make(chan FinalDeliveryReceipt, 2)
	e.SetFinalDeliveryReceipts(out)
	prepared := make(chan FinalDeliveryPreparation, 2)
	e.SetFinalDeliveryPreparer(func(_ context.Context, response FinalDeliveryPreparation) (string, error) {
		prepared <- response
		return "prepared", nil
	})
	p.beforeSend = func() {
		if len(prepared) != 1 {
			t.Error("preparation must run once before the first send")
		}
	}
	const sessionKey = "test:user"
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("synthetic-session")
	state := &interactiveState{agentSession: agentSession, platform: p, replyCtx: "synthetic-context"}
	e.interactiveStates[sessionKey] = state
	body := strings.Repeat("x", maxPlatformMessageLen) + "\nsecond"
	agentSession.events <- Event{Type: EventText, Content: body}
	agentSession.events <- Event{Type: EventResult, Done: true}
	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "input", time.Now(), nil, nil, state.replyCtx, 0)
	if len(p.attempts) != 2 || len(out) != 2 {
		t.Fatalf("final result sent %d parts and emitted %d receipts, want two of each", len(p.attempts), len(out))
	}
	first, second := <-out, <-out
	if first.ResponseID == "" || first.ResponseID != second.ResponseID ||
		first.SourceMessageID != "input" || second.SourceMessageID != "input" {
		t.Fatalf("final parts did not retain their input and response IDs: %#v %#v", first, second)
	}
	if first.Metadata != "prepared" || second.Metadata != first.Metadata ||
		first.PartIndex != 1 || second.PartIndex != 2 || first.PartCount != 2 || second.PartCount != 2 {
		t.Fatalf("final parts did not retain shared preparation and part numbers: %#v %#v", first, second)
	}
	request := <-prepared
	if request.ResponseID != first.ResponseID || request.Text != body || request.SourceMessageID != "input" || request.Platform != "test" {
		t.Fatalf("preparation was not scoped to this final response: %#v", request)
	}
}

func TestFinalDeliveryPreparationFallback(t *testing.T) {
	for _, outcome := range []string{"failure", "panic", "timeout", "late result", "invalid text"} {
		t.Run(outcome, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := &Engine{ctx: context.Background(), agent: &stubAgent{}}
				out := make(chan FinalDeliveryReceipt, 4)
				e.SetFinalDeliveryReceipts(out)
				late := make(chan struct{})
				e.SetFinalDeliveryPreparer(func(ctx context.Context, _ FinalDeliveryPreparation) (string, error) {
					deadline, bounded := ctx.Deadline()
					if !bounded || time.Until(deadline) != finalDeliveryPreparationTimeout {
						t.Error("preparation did not receive its deadline")
					}
					switch outcome {
					case "failure":
						return "discard on error", errors.New("synthetic preparation error")
					case "panic":
						panic("synthetic preparation panic")
					case "timeout":
						<-ctx.Done()
						return "discard at deadline", nil
					case "late result":
						<-late
						return "discard late metadata", nil
					default:
						return "\xff", nil
					}
				})
				body := strings.Repeat("x", maxPlatformMessageLen) + "\nsecond"
				p := &receiptPlatform{
					stubPlatformEngine: &stubPlatformEngine{n: "test"},
					ids:                []string{"first", "second", "next"},
					failAt:             -1,
				}
				if e.sendFinalText(p, nil, body, "", "input", "", nil) != nil {
					t.Fatal("ordinary final delivery failed")
				}
				close(late)
				synctest.Wait()
				e.SetFinalDeliveryPreparer(nil)
				if e.sendFinalText(p, nil, "next body", "", "next input", "", nil) != nil {
					t.Fatal("next delivery failed")
				}
				wantParts := append(SplitMessageCodeFenceAware(body, maxPlatformMessageLen), "next body")
				if !slices.Equal(p.attempts, wantParts) || len(out) != 3 {
					t.Fatalf("ordinary body or receipt count changed: %d parts, %d receipts", len(p.attempts), len(out))
				}
				first, second, next := <-out, <-out, <-out
				if first.Metadata != "" || second.Metadata != "" || next.Metadata != "" ||
					first.MessageID != "first" || second.MessageID != "second" || next.MessageID != "next" ||
					first.ResponseID == "" || second.ResponseID != first.ResponseID || next.ResponseID == first.ResponseID {
					t.Fatalf("basic receipts changed or retained stale preparation: %#v %#v %#v", first, second, next)
				}
			})
		})
	}
}

func TestFinalDeliveryPreparationHonorsCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		e := &Engine{ctx: ctx}
		started := make(chan struct{})
		e.SetFinalDeliveryPreparer(func(ctx context.Context, _ FinalDeliveryPreparation) (string, error) {
			close(started)
			<-ctx.Done()
			return "discard on cancellation", nil
		})
		result := make(chan string, 1)
		go func() {
			result <- e.prepareFinalDelivery(FinalDeliveryPreparation{})
		}()
		<-started
		cancel()
		if metadata := <-result; metadata != "" {
			t.Fatalf("cancelled preparation retained metadata: %q", metadata)
		}
	})
}

func TestFinalDeliveryReceiptEncodedBudget(t *testing.T) {
	for _, tc := range []struct {
		name     string
		extra    int
		secondID string
		keep     bool
	}{
		{"exactly at the limit", 0, "n", true},
		{"one byte over", 1, "n", false},
		{"second receipt over", 0, "nn", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &Engine{ctx: context.Background(), agent: &stubAgent{}}
			p := &receiptPlatform{
				stubPlatformEngine: &stubPlatformEngine{n: "test"},
				ids:                []string{"m", tc.secondID},
				failAt:             -1,
			}
			out := make(chan FinalDeliveryReceipt, 2)
			e.SetFinalDeliveryReceipts(out)
			var metadata string
			e.SetFinalDeliveryPreparer(func(_ context.Context, response FinalDeliveryPreparation) (string, error) {
				// This sample includes both multibyte UTF-8 and JSON escape expansion.
				const sample = "é\"\\<"
				encoded, err := json.Marshal(FinalDeliveryReceipt{
					ResponseID: response.ResponseID, PartIndex: 1, PartCount: 2,
					Platform: response.Platform, MessageID: "m", SourceMessageID: response.SourceMessageID,
					Metadata: sample,
				})
				if err != nil {
					return "", err
				}
				metadata = sample + strings.Repeat("x", finalDeliveryReceiptBudget+tc.extra-len(encoded))
				return metadata, nil
			})
			body := strings.Repeat("x", maxPlatformMessageLen) + "\nsecond"
			if e.sendFinalText(p, nil, body, "", "input", "", nil) != nil ||
				len(out) != 2 || !slices.Equal(p.attempts, SplitMessageCodeFenceAware(body, maxPlatformMessageLen)) {
				t.Fatal("expected both basic receipts and the original body")
			}
			first, second := <-out, <-out
			if len(metadata) >= finalDeliveryReceiptBudget {
				t.Fatal("test metadata must fit on its own")
			}
			for index, receipt := range []FinalDeliveryReceipt{first, second} {
				encoded, err := json.Marshal(receipt)
				if err != nil || len(encoded) > finalDeliveryReceiptBudget {
					t.Fatalf("emitted %d encoded bytes: %v", len(encoded), err)
				}
				if receipt.ResponseID == "" || receipt.ResponseID != first.ResponseID || receipt.Platform != "test" ||
					receipt.PartIndex != index+1 || receipt.PartCount != 2 || receipt.MessageID != p.ids[index] ||
					receipt.SourceMessageID != "input" {
					t.Fatalf("basic receipt changed: %#v", receipt)
				}
				if tc.keep && (receipt.Metadata != metadata || len(encoded) != finalDeliveryReceiptBudget) {
					t.Fatalf("metadata at the exact budget was not retained, size %d", len(encoded))
				}
				if !tc.keep && receipt.Metadata != "" {
					t.Fatal("metadata was retained on a response with an over-budget part")
				}
			}
		})
	}
}

func TestFinalDeliveryReceiptPreservesNormalDelivery(t *testing.T) {
	e := &Engine{ctx: context.Background(), agent: &stubAgent{}}
	base := &stubPlatformEngine{n: "test"}
	p := &receiptPlatform{stubPlatformEngine: base, ids: []string{"output-1", ""}, failAt: -1}
	var legacy []string
	fallback := func(_ Platform, _ any, content string) error {
		legacy = append(legacy, content)
		return nil
	}
	if e.sendFinalText(p, nil, "disabled", "", "input", "", fallback) != nil {
		t.Fatal("legacy delivery failed")
	}
	out := make(chan FinalDeliveryReceipt, 1)
	e.SetFinalDeliveryReceipts(out)
	if e.sendFinalText(base, nil, "unsupported", "", "input", "", fallback) != nil {
		t.Fatal("platform without the optional capability could not send")
	}
	if e.sendFinalText(p, nil, "status", "footer", "input", "", fallback) != nil {
		t.Fatal("legacy footer delivery failed")
	}
	if !slices.Equal(legacy, []string{"disabled", "unsupported", "status\n\n*footer*"}) || len(p.attempts) != 0 || len(out) != 0 {
		t.Fatalf("legacy delivery changed: %v, attempts %v", legacy, p.attempts)
	}
	out <- FinalDeliveryReceipt{} // Simulate an observer that has stopped reading.
	if e.sendFinalText(p, nil, "full queue", "", "input", "", fallback) != nil {
		t.Fatal("full receipt queue blocked ordinary delivery")
	}
	<-out
	if e.sendFinalText(p, nil, "missing provider ID", "", "input", "", fallback) != nil || len(out) != 0 {
		t.Fatal("an unconfirmed ID produced a receipt or disrupted delivery")
	}
}

func TestFinalDeliveryReceiptAmbiguousFailure(t *testing.T) {
	for _, tc := range []struct{ name, metadata string }{
		{"basic receipts", ""},
		{"prepared receipts", "prepared"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := &Engine{ctx: context.Background(), agent: &stubAgent{}}
			out := make(chan FinalDeliveryReceipt, 3)
			e.SetFinalDeliveryReceipts(out)
			if tc.metadata != "" {
				e.SetFinalDeliveryPreparer(func(context.Context, FinalDeliveryPreparation) (string, error) {
					return tc.metadata, nil
				})
			}
			p := &receiptPlatform{
				stubPlatformEngine: &stubPlatformEngine{n: "test"},
				ids:                []string{"output-1"},
				failAt:             1,
			}
			body := strings.Repeat("x", 2*maxPlatformMessageLen) + "\nthird"
			if err := e.sendFinalText(p, nil, body, "", "input", "", nil); !errors.Is(err, ErrMaybeDelivered) {
				t.Fatal("ambiguous result was reported as success")
			}
			if len(p.attempts) != 2 || len(out) != 1 {
				t.Fatalf("expected only the confirmed part: %d attempts, %d receipts", len(p.attempts), len(out))
			}
			receipt := <-out
			if receipt.MessageID != "output-1" || receipt.Metadata != tc.metadata ||
				receipt.PartIndex != 1 || receipt.PartCount != 3 {
				t.Fatalf("first confirmed part changed: %#v", receipt)
			}
		})
	}
}

type failingReceiptPlatform struct {
	*stubPlatformEngine
	send func(context.Context) (string, error)
}

func (p *failingReceiptPlatform) SendWithMessageID(ctx context.Context, _ any, _ string) (string, error) {
	return p.send(ctx)
}

func TestFinalDeliverySendOutcome(t *testing.T) {
	for _, tc := range []struct {
		name    string
		failAt  int
		timeout bool
		want    TaskDelivery
	}{
		{"first part rejected", 1, false, DeliveryFailed},
		{"second part rejected", 2, false, DeliveryUnknown},
		{"deadline with provider error", 1, true, DeliveryUnknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				e := &Engine{ctx: context.Background(), agent: &stubAgent{}}
				out := make(chan FinalDeliveryReceipt, 2)
				e.SetFinalDeliveryReceipts(out)
				calls := 0
				p := &failingReceiptPlatform{stubPlatformEngine: &stubPlatformEngine{n: "test"}}
				p.send = func(ctx context.Context) (string, error) {
					calls++
					if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) != platformSendTimeout {
						t.Fatal("missing per-part send deadline")
					}
					if calls < tc.failAt {
						return "confirmed", nil
					}
					if tc.timeout {
						<-ctx.Done()
					}
					return "", errors.New("provider error")
				}
				body := strings.Repeat("x", maxPlatformMessageLen+1)
				err := e.sendFinalText(p, nil, body, "", "input", "", nil)
				if deliveryOutcomeForSend(err) != tc.want || calls != tc.failAt || len(out) != tc.failAt-1 {
					t.Fatalf("outcome=%s, attempts=%d, receipts=%d, error=%v", deliveryOutcomeForSend(err), calls, len(out), err)
				}
			})
		})
	}
}

func TestFinalDeliveryReceiptClosedObserver(t *testing.T) {
	e := &Engine{ctx: context.Background(), agent: &stubAgent{}}
	out := make(chan FinalDeliveryReceipt, 1)
	e.SetFinalDeliveryReceipts(out)
	close(out)
	p := &receiptPlatform{stubPlatformEngine: &stubPlatformEngine{n: "test"}, ids: []string{"id"}, failAt: -1}
	if err := e.sendFinalText(p, nil, "reply", "", "input", "", nil); err != nil || len(p.attempts) != 1 {
		t.Fatalf("closed observer disrupted delivery: %v, attempts %v", err, p.attempts)
	}
}
