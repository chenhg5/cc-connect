package core

import (
	"errors"
	"strings"
	"testing"
)

var errTestSteerRejected = errors.New("rejected")

// A muted cron or timer job runs in the user's session with a platform that
// discards everything. A message steered into it must still get an answer.
func TestBusySteer_MutedJobAnswersTheUser(t *testing.T) {
	env := newBusySteerCUJEnv(t, "")
	env.send("scheduled task")
	env.input("scheduled task")
	env.awaitSteerReady()
	env.e.interactiveMu.Lock()
	state := env.e.interactiveStates["test:steer-user"]
	env.e.interactiveMu.Unlock()
	state.mu.Lock()
	state.platform = &mutePlatform{Platform: env.p, kind: "cron", jobID: "job"}
	state.mu.Unlock()

	env.send("what is the status?")
	got := <-env.s.steers
	<-env.s.steerInputs
	if !strings.HasPrefix(got, mutedJobSteerNote) || !strings.HasSuffix(got, "what is the status?") {
		t.Fatalf("steered prompt = %q", got)
	}
	env.s.ack <- SteerResult{Disposition: SteerQueued}
	env.visible(env.e.i18n.T(MsgSteerQueued))
	env.finish("here is the status")
	env.visible("here is the status")
}

func TestBusySteer_RejectedMessageKeepsJobMuted(t *testing.T) {
	env := newBusySteerCUJEnv(t, "")
	env.send("scheduled task")
	env.input("scheduled task")
	env.awaitSteerReady()
	env.e.interactiveMu.Lock()
	state := env.e.interactiveStates["test:steer-user"]
	env.e.interactiveMu.Unlock()
	mute := &mutePlatform{Platform: env.p, kind: "cron", jobID: "job"}
	state.mu.Lock()
	state.platform = mute
	state.mu.Unlock()

	env.send("later please")
	<-env.s.steers
	<-env.s.steerInputs
	env.s.ackErr <- &SteerNotAcceptedError{Err: errTestSteerRejected}
	env.visible(env.e.i18n.T(MsgSteerFallbackQueue))
	env.s.events <- Event{Type: EventResult, Content: "muted report", Done: true}
	env.input("later please") // delivered once, without the note
	env.finish("answer in the next turn")
	env.visible("answer in the next turn")
	for _, sent := range env.p.getSent() {
		if strings.Contains(sent, "muted report") {
			t.Fatalf("muted output was delivered: %q", sent)
		}
	}
}
