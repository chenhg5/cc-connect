package core

import (
	"encoding/json"
	"strings"
	"testing"
	"time"
)

// cardProgressEnv installs a live interactive state backed by a controllable
// agent session and a payload-capable "card"-style platform, so progress-card
// payloads can be captured and inspected.
func cardProgressEnv(t *testing.T, sessionKey string) (*Engine, *stubCompactProgressPlatform, *controllableAgentSession, *interactiveState, *Session) {
	t.Helper()
	p := &stubCompactProgressPlatform{
		stubPlatformEngine: stubPlatformEngine{n: "feishu"},
		style:              "card",
		supportPayload:     true,
	}
	e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangChinese)
	session := e.sessions.GetOrCreateActive(sessionKey)
	agentSession := newControllableSession("s-" + sessionKey)
	state := &interactiveState{
		agentSession: agentSession,
		platform:     p,
		replyCtx:     progressHintReplyCtx{style: progressStyleCard, payload: true},
	}
	e.interactiveStates[sessionKey] = state
	return e, p, agentSession, state, session
}

func lastProgressPayload(t *testing.T, p *stubCompactProgressPlatform) ProgressCardPayload {
	t.Helper()
	all := append(append([]string(nil), p.getPreviewStarts()...), p.getPreviewEdits()...)
	if len(all) == 0 {
		t.Fatal("no card updates captured")
	}
	last := all[len(all)-1]
	if !strings.HasPrefix(last, ProgressCardPayloadPrefix) {
		t.Fatalf("last card update is not a payload: %.120q", last)
	}
	var payload ProgressCardPayload
	if err := json.Unmarshal([]byte(strings.TrimPrefix(last, ProgressCardPayloadPrefix)), &payload); err != nil {
		t.Fatalf("payload parse: %v", err)
	}
	return payload
}

// CUJ: the user stops a running turn (/stop or the client's stop action). The
// stop branch used to freeze or discard only the text preview and leave the
// progress card in its running state forever, even though the idle and
// deadline timeout branches finalize the card as failed. The stop branch must
// give the card the same terminal treatment.
func TestStopFinalizesProgressCard(t *testing.T) {
	sessionKey := "feishu:stop-finalizes-card"
	e, p, agentSession, state, session := cardProgressEnv(t, sessionKey)

	go func() {
		agentSession.events <- Event{Type: EventThinking}
		agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "go build ./..."}
		// Stop exactly like the stop paths do: markStopped closes stopCh.
		time.Sleep(20 * time.Millisecond)
		state.markStopped()
	}()

	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m-stop-terminal", time.Now(), nil, nil, state.replyCtx, 0)

	payload := lastProgressPayload(t, p)
	if payload.State == ProgressCardStateRunning {
		t.Fatalf("card state = %q after stop, want a terminal state", payload.State)
	}
	if payload.State != ProgressCardStateFailed {
		t.Fatalf("card state = %q after stop, want %q", payload.State, ProgressCardStateFailed)
	}
	_ = e
}

// CUJ: the agent process dies mid-turn (killed, crashed) so the event channel
// closes with no terminal event. EventError finalizes the progress card, but
// the channel-closed path did not, so the card stayed in its running state
// even though the turn had already ended as TaskFailed.
func TestChannelClosedFinalizesProgressCard(t *testing.T) {
	sessionKey := "feishu:channel-closed-finalizes-card"
	e, p, agentSession, state, session := cardProgressEnv(t, sessionKey)

	go func() {
		agentSession.events <- Event{Type: EventThinking}
		agentSession.events <- Event{Type: EventToolUse, ToolName: "Bash", ToolInput: "go build ./..."}
		// The agent process exits; no terminal event follows.
		_ = agentSession.Close()
	}()

	e.processInteractiveEvents(state, session, e.sessions, sessionKey, "m-channel-closed-terminal", time.Now(), nil, nil, state.replyCtx, 0)

	payload := lastProgressPayload(t, p)
	if payload.State == ProgressCardStateRunning {
		t.Fatalf("card state = %q after the agent died, want a terminal state", payload.State)
	}
	if payload.State != ProgressCardStateFailed {
		t.Fatalf("card state = %q after the agent died, want %q", payload.State, ProgressCardStateFailed)
	}
	_ = e
}
