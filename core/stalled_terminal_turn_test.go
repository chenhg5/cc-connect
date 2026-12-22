package core

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type stalledTurnPlatform struct {
	cujStreamingPlatform
	delivered chan string
	release   chan struct{}
}

func (p *stalledTurnPlatform) SendPreviewStart(ctx context.Context, rc any, content string) (any, error) {
	handle, err := p.cujStreamingPlatform.SendPreviewStart(ctx, rc, content)
	p.delivered <- content
	<-p.release
	return handle, err
}

type stalledTurnAgent struct {
	*queuingAgentSession
	sent   chan stalledTurnPrompt
	closed atomic.Bool
}

func newStalledTurnAgent(id string) *stalledTurnAgent {
	return &stalledTurnAgent{queuingAgentSession: newQueuingSession(id), sent: make(chan stalledTurnPrompt, 4)}
}

type stalledTurnPrompt struct {
	id        string
	delivered func()
}

func (s *stalledTurnAgent) Send(prompt, id string, images []ImageAttachment, files []FileAttachment) error {
	return s.SendWithTerminalDelivery(prompt, id, images, files, nil)
}

func (s *stalledTurnAgent) SendWithTerminalDelivery(_, id string, _ []ImageAttachment, _ []FileAttachment, delivered func()) error {
	s.sent <- stalledTurnPrompt{id, delivered}
	return nil
}

func (s *stalledTurnAgent) Alive() bool  { return !s.closed.Load() }
func (s *stalledTurnAgent) Close() error { s.closed.Store(true); return nil }

func TestStalledTerminalTurn(t *testing.T) {
	cases := []struct {
		name         string
		terminal     string
		blockPreview bool
		wantRecycle  bool
		disabled     bool
	}{
		{name: "current-result-delivered", terminal: "current answer", blockPreview: true, wantRecycle: true},
		{name: "disabled", terminal: "current answer", blockPreview: true, disabled: true},
		{name: "earlier-result-delivered-late", terminal: "earlier answer", blockPreview: true},
		{name: "no-terminal-while-handler-waits", blockPreview: true},
		{name: "quiet-active-loop"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p := &stalledTurnPlatform{
					cujStreamingPlatform: cujStreamingPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}},
					delivered:            make(chan string, 1),
					release:              make(chan struct{}),
				}
				old, fresh := newStalledTurnAgent("original"), newStalledTurnAgent("replacement")
				var starts atomic.Int32
				agent := &controllableAgent{startSessionFn: func(context.Context, string) (AgentSession, error) {
					if starts.Add(1) == 1 {
						return old, nil
					}
					return fresh, nil
				}}
				e := NewEngine("test", agent, []Platform{p}, "", LangEnglish)
				// Use the optional setter so this exact fixture runs on the pre-fix engine.
				if settings, ok := any(e).(interface{ SetRecoverStalledTerminalTurn(bool) }); ok {
					settings.SetRecoverStalledTerminalTurn(!tc.disabled)
				}
				defer func() {
					close(p.release)
					_ = e.Stop()
				}()
				key := "test:synthetic-stall"
				send := func(id string) {
					e.ReceiveMessage(p, &Message{SessionKey: key, Platform: "test", UserID: "fixture-user", MessageID: id, Content: id, ReplyCtx: id})
				}
				send("first")
				synctest.Wait()
				var first stalledTurnPrompt
				select {
				case first = <-old.sent:
				default:
					t.Fatal("original prompt did not reach the agent")
				}
				if tc.blockPreview {
					const reply = "current answer text delivered to the synthetic platform"
					old.events <- Event{Type: EventText, Content: reply}
					synctest.Wait()
					select {
					case got := <-p.delivered:
						if got != reply {
							t.Fatalf("preview = %q, want %q", got, reply)
						}
					default:
						t.Fatal("preview did not reach the platform")
					}
				}
				if tc.terminal != "" {
					time.Sleep(time.Second)
					old.events <- Event{Type: EventResult, Content: tc.terminal, Done: true}
					if tc.terminal == "current answer" && first.delivered != nil {
						first.delivered()
					}
					if len(old.events) != 1 {
						t.Fatal("terminal event was not left in the engine channel")
					}
				}
				// The synthetic clock drives the timeout guards without waiting in real time.
				time.Sleep(3 * time.Minute)
				send("second")
				synctest.Wait()
				secondSent := ""
				select {
				case next := <-fresh.sent:
					secondSent = next.id
				default:
				}
				if tc.wantRecycle {
					if !old.closed.Load() || secondSent != "second" {
						t.Fatalf("terminal result was delivered but lock stayed busy: recycled=%v replacement received=%q replies=%v",
							old.closed.Load(), secondSent, p.getSent())
					}
					return
				}
				if old.closed.Load() || secondSent != "" {
					t.Fatalf("recycled a turn with no terminal result of its own: recycled=%v replacement received=%q replies=%v",
						old.closed.Load(), secondSent, p.getSent())
				}
			})
		})
	}
}
