package claudecode

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

var _ core.BusySteerSender = (*claudeSession)(nil)

const (
	// busySteerAckWait bounds how long a steered message may take to show up in
	// the CLI's own queue records before its delivery is reported as unknown.
	busySteerAckWait = 10 * time.Second
	// busySteerSettleWait bounds how long the end of a turn waits for those
	// records to say whether the turn read the message.
	busySteerSettleWait = 3 * time.Second
	busySteerPoll       = 50 * time.Millisecond
	// busySteerResultSlack absorbs clock and pipe jitter between a queue record
	// and the moment the turn's result event is read here.
	busySteerResultSlack = 500 * time.Millisecond
)

// steeredInput is a user message written to stdin while a turn was running.
type steeredInput struct {
	text        string
	attachments bool // the CLI records no content for multi-part messages
}

type steeredState int

const (
	steeredUnseen  steeredState = iota // no record yet
	steeredQueued                      // in the CLI's queue
	steeredRead                        // read by the running turn
	steeredStarted                     // opened a turn of its own after the result
)

// SupportsBusySteer: stream-json input accepts user messages at any time.
func (cs *claudeSession) SupportsBusySteer() bool { return true }

// SendBusySteer writes a user message while a turn is running. The CLI hands it
// to the model at the next tool boundary or, when the turn ends first, runs it
// as a turn of its own right after the result. handleResult folds such a turn
// into the running one, so the engine always sees a single terminal event.
//
// A successful write is not taken as acceptance: the CLI records every input it
// queues in the session transcript, and that record is the acknowledgement.
func (cs *claudeSession) SendBusySteer(ctx context.Context, text, messageID string, images []core.ImageAttachment, files []core.FileAttachment) (core.SteerResult, error) {
	reject := func(reason string) (core.SteerResult, error) {
		return core.SteerResult{}, &core.SteerNotAcceptedError{Err: errors.New("claudecode: " + reason)}
	}
	if err := ctx.Err(); err != nil {
		return core.SteerResult{}, &core.SteerNotAcceptedError{Err: err}
	}
	if !cs.alive.Load() {
		return reject("session process is not running")
	}
	if strings.HasPrefix(strings.TrimSpace(text), "/") {
		// CLI slash commands only run at the start of a turn.
		return reject("slash commands cannot join a running turn")
	}
	path := cs.transcriptPath()
	if path == "" {
		return reject("no session transcript to confirm delivery")
	}

	cs.steerMu.Lock()
	if !cs.turnActive.Load() {
		cs.steerMu.Unlock()
		return reject("no turn is running")
	}
	if len(cs.steered) == 0 {
		cs.steerSince = time.Now()
		cs.steerOffset = 0
		if st, err := os.Stat(path); err == nil {
			cs.steerOffset = st.Size()
		}
	}
	input := &steeredInput{text: text, attachments: len(images)+len(files) > 0}
	cs.steered = append(cs.steered, input)
	sent := append([]*steeredInput(nil), cs.steered...)
	since, offset := cs.steerSince, cs.steerOffset
	cs.steerMu.Unlock()

	if err := cs.Send(text, messageID, images, files); err != nil {
		cs.steerMu.Lock()
		for i, s := range cs.steered {
			if s == input {
				cs.steered = append(cs.steered[:i:i], cs.steered[i+1:]...)
				break
			}
		}
		cs.steerMu.Unlock()
		// The CLI only acts on complete lines, so a failed write is not input.
		return core.SteerResult{}, &core.SteerNotAcceptedError{Err: err}
	}

	deadline := time.NewTimer(busySteerAckWait)
	defer deadline.Stop()
	tick := time.NewTicker(busySteerPoll)
	defer tick.Stop()
	for {
		switch steeredStates(path, offset, since, cs.lastResult(), sent)[len(sent)-1] {
		case steeredQueued, steeredRead:
			return core.SteerResult{Disposition: core.SteerQueued}, nil
		case steeredStarted:
			return core.SteerResult{Disposition: core.SteerStarted, ContinuesTurn: true}, nil
		}
		select {
		case <-tick.C:
		case <-deadline.C:
			return core.SteerResult{Disposition: core.SteerUnconfirmed}, fmt.Errorf("claudecode: no queue record within %s", busySteerAckWait)
		case <-ctx.Done():
			return core.SteerResult{Disposition: core.SteerUnconfirmed}, ctx.Err()
		case <-cs.done:
			return core.SteerResult{Disposition: core.SteerUnconfirmed}, errors.New("claudecode: process exited before confirming the message")
		}
	}
}

func (cs *claudeSession) lastResult() time.Time {
	if ns := cs.lastResultAt.Load(); ns > 0 {
		return time.Unix(0, ns)
	}
	return time.Time{}
}

// endTurn is called when a turn's result is read. It reports whether the CLI is
// already running another turn for a steered message; otherwise the turn is
// marked as finished. No steered message can slip in between: SendBusySteer
// registers under the same lock and only while turnActive is set.
func (cs *claudeSession) endTurn() (followUp bool) {
	resultAt := time.Now()
	cs.lastResultAt.Store(resultAt.UnixNano())
	var deadline <-chan time.Time
	for {
		cs.steerMu.Lock()
		sent, since, offset := append([]*steeredInput(nil), cs.steered...), cs.steerSince, cs.steerOffset
		if len(sent) == 0 {
			cs.turnActive.Store(false)
			cs.steerMu.Unlock()
			return false
		}
		cs.steerMu.Unlock()

		var open []*steeredInput
		settled := true
		for i, st := range steeredStates(cs.transcriptPath(), offset, since, resultAt, sent) {
			switch st {
			case steeredStarted:
				followUp = true
			case steeredRead:
			default:
				open = append(open, sent[i])
				settled = false
			}
		}
		if deadline == nil {
			timer := time.NewTimer(busySteerSettleWait)
			defer timer.Stop()
			deadline = timer.C
		}
		expired := false
		if !settled && !followUp {
			select {
			case <-time.After(busySteerPoll):
				continue
			case <-deadline:
				expired = true
				slog.Warn("claudeSession: steered message outcome unknown; treating the turn as finished",
					"session_id", cs.CurrentSessionID(), "open", len(open))
			case <-cs.ctx.Done():
				expired = true
			}
		}
		if expired {
			open = nil
		}
		cs.steerMu.Lock()
		// Messages registered meanwhile stay; the follow-up turn, or the next
		// pass of this loop, settles them.
		cs.steered = append(open, cs.steered[min(len(sent), len(cs.steered)):]...)
		cs.steerMu.Unlock()
		if followUp {
			return true
		}
	}
}

// mergeTurnEnd reports two consecutive turns as one: the text of both in order,
// and the usage of both.
func mergeTurnEnd(first, last core.Event) core.Event {
	if strings.TrimSpace(first.Content) != "" && last.Type == core.EventResult {
		if strings.TrimSpace(last.Content) == "" {
			last.Content = first.Content
		} else {
			last.Content = first.Content + "\n\n" + last.Content
		}
	}
	last.InputTokens += first.InputTokens
	last.OutputTokens += first.OutputTokens
	last.CacheCreationInputTokens += first.CacheCreationInputTokens
	last.CacheReadInputTokens += first.CacheReadInputTokens
	return last
}

// steeredStates replays the CLI's queue-operation records written since the
// first steered message. "remove" means the running turn read the message;
// "dequeue" after the result means it opened a new turn. A "dequeue" before the
// result means it was merged into the prompt of the turn that just ended.
func steeredStates(path string, offset int64, since, resultAt time.Time, sent []*steeredInput) []steeredState {
	states := make([]steeredState, len(sent))
	if path == "" {
		return states
	}
	f, err := os.Open(path)
	if err != nil {
		return states
	}
	defer func() { _ = f.Close() }()
	if _, err := f.Seek(offset, io.SeekStart); err != nil {
		return states
	}

	type entry struct {
		content *string
		sent    int // index in sent, or -1
	}
	var queue []entry
	claim := func(content *string) int {
		for i, m := range sent {
			if states[i] != steeredUnseen {
				continue
			}
			if (content == nil && m.attachments) || (content != nil && !m.attachments && strings.TrimSpace(*content) == strings.TrimSpace(m.text)) {
				states[i] = steeredQueued
				return i
			}
		}
		return -1
	}

	r := bufio.NewReader(f)
	for {
		line, err := r.ReadString('\n')
		if err != nil {
			return states // a partial last line is read on the next poll
		}
		if !strings.Contains(line, `"queue-operation"`) {
			continue
		}
		var rec struct {
			Type      string    `json:"type"`
			Operation string    `json:"operation"`
			Timestamp time.Time `json:"timestamp"`
			Content   *string   `json:"content"`
		}
		if json.Unmarshal([]byte(line), &rec) != nil || rec.Type != "queue-operation" {
			continue
		}
		switch rec.Operation {
		case "enqueue":
			e := entry{content: rec.Content, sent: -1}
			// Records are stamped in milliseconds.
			if !rec.Timestamp.Before(since.Truncate(time.Millisecond)) {
				e.sent = claim(rec.Content)
			}
			queue = append(queue, e)
		case "remove":
			// A multi-part message is enqueued without content but removed with
			// its text: without an exact match, take the first such entry.
			at := -1
			for i, q := range queue {
				if q.content != nil && rec.Content != nil && *q.content == *rec.Content {
					at = i
					break
				}
				if q.content == nil && at < 0 {
					at = i
				}
			}
			if at >= 0 {
				if i := queue[at].sent; i >= 0 {
					states[i] = steeredRead
				}
				queue = append(queue[:at], queue[at+1:]...)
			}
		case "dequeue":
			if len(queue) == 0 {
				continue
			}
			if i := queue[0].sent; i >= 0 {
				if resultAt.IsZero() || resultAt.Before(since) || rec.Timestamp.Before(resultAt.Add(-busySteerResultSlack)) {
					states[i] = steeredRead
				} else {
					states[i] = steeredStarted
				}
			}
			queue = queue[1:]
		}
	}
}
