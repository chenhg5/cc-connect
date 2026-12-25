package core

import (
	"testing"
	"time"
)

type permissionReviewResponse struct {
	requestID string
	behavior  string
}

type permissionReviewTestSession struct {
	*controllableAgentSession
	responses chan permissionReviewResponse
}

func (s *permissionReviewTestSession) RespondPermission(id string, result PermissionResult) error {
	s.responses <- permissionReviewResponse{requestID: id, behavior: result.Behavior}
	return nil
}

func TestPermissionReview_CombinesManagedPolicyAndHook(t *testing.T) {
	for _, tt := range []struct {
		name       string
		managed    bool
		hookReview bool
		want       string
	}{
		{name: "managed_only", managed: true, want: "deny"},
		{name: "hook_only", hookReview: true, want: "deny"},
		{name: "both", managed: true, hookReview: true, want: "deny"},
		{name: "neither", want: "allow"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			for _, route := range []string{"foreground", "idle", "internal"} {
				t.Run(route, func(t *testing.T) {
					p := &cujReviewCardPlatform{cujPermissionCardPlatform: &cujPermissionCardPlatform{
						stubPlatformEngine: stubPlatformEngine{n: "card"}, cards: make(chan *Card, 4),
					}}
					e := NewEngine("permission-review", &stubAgent{}, []Platform{p}, "", LangEnglish)
					t.Cleanup(func() { _ = e.Stop() })
					reviewer := "requester"
					if tt.managed {
						reviewer = "reviewer"
						e.SetPermissionReview([]string{"card:" + reviewer}, time.Minute)
					}

					const key = "card:group"
					const requestID = "review-request"
					session := e.sessions.GetOrCreateActive(key)
					as := &permissionReviewTestSession{
						controllableAgentSession: newControllableSession("review-session"),
						responses:                make(chan permissionReviewResponse, 4),
					}
					state := &interactiveState{
						agentSession:   as,
						platform:       p,
						replyCtx:       "ctx",
						baseSessionKey: key,
						currentActorID: "requester",
						approveAll:     true,
					}
					e.interactiveStates[key] = state
					as.events <- Event{
						Type: EventPermissionRequest, RequestID: requestID, ToolName: "Read",
						ToolInput: "example.txt", PermissionRequiresReview: tt.hookReview,
					}

					switch route {
					case "foreground":
						as.events <- Event{Type: EventResult, Content: "done", Done: true}
						done := make(chan struct{})
						lockGen, _ := session.TryLock()
						go func() {
							defer close(done)
							defer session.Unlock(lockGen)
							e.processInteractiveEvents(state, session, e.sessions, key, "", time.Now(), nil, nil, state.replyCtx, lockGen)
						}()
						t.Cleanup(func() {
							e.cancel()
							<-done
						})

						if tt.want == "deny" {
							denyPermissionReviewCard(t, e, p, as, key, reviewer)
						}
					case "idle":
						e.startIdleUnsolicitedReader(state, session, e.sessions, key, "")
						t.Cleanup(func() { e.stopUnsolicitedReader(state) })
					case "internal":
						as.events <- Event{Type: EventResult, Content: "done", Done: true}
						lockGen, _ := session.TryLock()
						defer session.Unlock(lockGen)
						unlocked := false
						e.processCompressEvents(state, session, e.sessions, key, p, state.replyCtx, &unlocked, false, lockGen, 0)
					}

					select {
					case got := <-as.responses:
						if got.requestID != requestID || got.behavior != tt.want {
							t.Fatalf("agent response = %+v, want %s for %s", got, tt.want, requestID)
						}
					case <-time.After(3 * time.Second):
						t.Fatal("no permission response reached the agent")
					}
				})
			}
		})
	}
}

func denyPermissionReviewCard(t *testing.T, e *Engine, p *cujReviewCardPlatform, as *permissionReviewTestSession, key, reviewer string) {
	t.Helper()
	select {
	case got := <-as.responses:
		t.Fatalf("agent received %q before human review", got.behavior)
	case card := <-p.cards:
		for _, element := range card.Elements {
			actions, ok := element.(CardActions)
			if !ok {
				continue
			}
			for _, button := range actions.Buttons {
				if binding := button.Extra["perm_request_id"]; button.Value == "perm:deny" && binding != "" {
					content := "perm:" + binding + ":deny"
					e.handlePendingPermission(p, &Message{
						SessionKey: key, Platform: p.Name(), ReplyCtx: "ctx", UserID: reviewer,
						Content: content, IsPermissionResponse: true,
					}, content, key)
					return
				}
			}
		}
		t.Fatal("permission card did not contain a request-bound deny button")
	case <-time.After(3 * time.Second):
		t.Fatal("no human review prompt was shown")
	}
}
