package feishu

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func testCardLabels() core.ProcessCardLabels {
	return core.ProcessCardLabels{
		Running:    "In progress",
		Completed:  "Completed",
		Stopped:    "Stopped",
		Failed:     "Failed",
		Silent:     "Ended (no reply)",
		StopButton: "Stop",
	}
}

// captureSeams records every streamer seam call without touching the network.
type captureSeams struct {
	created []string
	updated []string
	sent    []string
	deleted []string
}

func (c *captureSeams) seams() *processCardSeams {
	return &processCardSeams{
		create: func(_ context.Context, cardJSON string) (*feishuPreviewHandle, error) {
			c.created = append(c.created, cardJSON)
			return &feishuPreviewHandle{cardID: fmt.Sprintf("card-%d", len(c.created))}, nil
		},
		update: func(_ context.Context, _ *feishuPreviewHandle, cardJSON string) error {
			c.updated = append(c.updated, cardJSON)
			return nil
		},
		send: func(_ context.Context, _ replyContext, content string) (string, error) {
			c.sent = append(c.sent, content)
			return fmt.Sprintf("msg-%d", len(c.sent)), nil
		},
		delete: func(_ context.Context, messageID string) error {
			c.deleted = append(c.deleted, messageID)
			return nil
		},
	}
}

func mustStartStreamer(t *testing.T, c *captureSeams, turnID string) *processCardStreamer {
	t.Helper()
	st := newProcessCardStreamerWithSeams(c.seams())
	if err := st.Start(context.Background(), replyContext{chatID: "oc_chat", sessionKey: "feishu:oc_chat:ou_1"}, turnID, "Codebuddy", "Process messages", testCardLabels()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	return st
}

func TestProcessCardStreamer_Lifecycle(t *testing.T) {
	c := &captureSeams{}
	st := mustStartStreamer(t, c, "turn-1")
	if len(c.created) != 1 {
		t.Fatalf("create calls = %d, want 1", len(c.created))
	}
	if err := st.Append(context.Background(), "step one"); err != nil {
		t.Fatalf("Append 1: %v", err)
	}
	if err := st.Append(context.Background(), "step two"); err != nil {
		t.Fatalf("Append 2: %v", err)
	}
	if len(c.updated) != 2 {
		t.Fatalf("update calls = %d, want 2", len(c.updated))
	}
	if err := st.Finish(context.Background(), core.FinishCompleted); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if len(c.updated) != 3 {
		t.Fatalf("update calls after finish = %d, want 3", len(c.updated))
	}
}

func TestProcessCardStreamer_StopButtonCarriesTurnID(t *testing.T) {
	c := &captureSeams{}
	_ = mustStartStreamer(t, c, "turn-42")
	if !strings.Contains(c.created[0], "turn-42") {
		t.Fatalf("start card missing turn id:\n%s", c.created[0])
	}
	if !strings.Contains(c.created[0], "cmd:/stop") {
		t.Fatalf("start card missing stop action:\n%s", c.created[0])
	}
}

// P0-1 regression: Start must send a card_id REFERENCE, not the inline card
// JSON — otherwise later updateCardEntity calls do not affect the visible msg.
func TestProcessCardStreamer_SendsCardIDReference(t *testing.T) {
	c := &captureSeams{}
	_ = mustStartStreamer(t, c, "turn-1")
	if len(c.sent) != 1 || !strings.Contains(c.sent[0], `"card_id":"card-1"`) {
		t.Fatalf("Start did not send card_id reference: %v", c.sent)
	}
}

// P0-2 regression: the stop button value must carry the real session key (not
// the chat id) so cmd:/stop routes to the correct interactive state.
func TestProcessCardStreamer_ButtonUsesSessionKey(t *testing.T) {
	c := &captureSeams{}
	_ = mustStartStreamer(t, c, "turn-1")
	if want := "feishu:oc_chat:ou_1"; !strings.Contains(c.created[0], want) {
		t.Fatalf("button card missing session_key %q: %s", want, c.created[0])
	}
}

// P0-3 regression: the stop button must live inside a column_set (Feishu Card
// 2.0 forbids a bare column in body.elements).
func TestProcessCardStreamer_ButtonWrappedInColumnSet(t *testing.T) {
	c := &captureSeams{}
	_ = mustStartStreamer(t, c, "turn-1")
	if !strings.Contains(c.created[0], `"tag":"column_set"`) {
		t.Fatalf("button not wrapped in column_set: %s", c.created[0])
	}
}

// The card title shows the localized status label without a sequence number,
// and stays stable across working/append/finish.
func TestProcessCardStreamer_TitleHasNoSequenceNumber(t *testing.T) {
	c := &captureSeams{}
	st := mustStartStreamer(t, c, "turn-1")
	ctx := context.Background()
	if !strings.Contains(c.created[0], `"content":"Codebuddy · In progress"`) {
		t.Fatalf("working card title wrong: %s", c.created[0])
	}
	if err := st.Append(ctx, "step"); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if !strings.Contains(c.updated[0], `"content":"Codebuddy · In progress"`) {
		t.Fatalf("append card title changed: %s", c.updated[0])
	}
	if err := st.Finish(ctx, core.FinishCompleted); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if !strings.Contains(c.updated[1], `"content":"Codebuddy · Completed"`) {
		t.Fatalf("final card title wrong: %s", c.updated[1])
	}
	if strings.Contains(c.updated[1], `"content":"Codebuddy · Completed 1"`) {
		t.Fatalf("final card title still has sequence number: %s", c.updated[1])
	}
	if strings.Contains(c.updated[1], "Completed · In progress") {
		t.Fatalf("status suffix duplicated: %s", c.updated[1])
	}
}

// A completed card that has process entries keeps its Typing first row intact
// and appends the DONE emoji after the last entry; the header title keeps the
// localized text label. The row order is Typing, entries, DONE.
func TestProcessCardStreamer_CompletedWithEntriesKeepsTypingAndAppendsDone(t *testing.T) {
	c := &captureSeams{}
	st := mustStartStreamer(t, c, "turn-1")
	ctx := context.Background()
	if !strings.Contains(c.created[0], `"content":":Typing:"`) {
		t.Fatalf("working card first row is not Typing emoji: %s", c.created[0])
	}
	if !strings.Contains(c.created[0], `"content":"Codebuddy · In progress"`) {
		t.Fatalf("working card header title changed: %s", c.created[0])
	}
	if err := st.Append(ctx, "step one"); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := st.Append(ctx, "step two"); err != nil {
		t.Fatalf("Append 2: %v", err)
	}
	if err := st.Finish(ctx, core.FinishCompleted); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	final := c.updated[len(c.updated)-1]
	typing := strings.Index(final, `"content":":Typing:"`)
	step1 := strings.Index(final, `"content":"step one"`)
	step2 := strings.Index(final, `"content":"step two"`)
	done := strings.Index(final, `"content":":DONE:"`)
	if typing < 0 || step1 < 0 || step2 < 0 || done < 0 {
		t.Fatalf("completed multi-entry card missing Typing/entries/DONE: %s", final)
	}
	if !(typing < step1 && step1 < step2 && step2 < done) {
		t.Fatalf("completed card row order must be Typing, entries, DONE: %s", final)
	}
	if !strings.Contains(final, `"content":"Codebuddy · Completed"`) {
		t.Fatalf("completed card header title changed: %s", final)
	}
	if !strings.Contains(final, `"template":"green"`) {
		t.Fatalf("completed card template wrong: %s", final)
	}
}

// A completed single-row card (no process entries) swaps Typing for DONE.
func TestProcessCardStreamer_CompletedSingleRowSwapsTypingForDone(t *testing.T) {
	c := &captureSeams{}
	st := mustStartStreamer(t, c, "turn-1")
	if err := st.Finish(context.Background(), core.FinishCompleted); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	final := c.updated[len(c.updated)-1]
	if !strings.Contains(final, `"content":":DONE:"`) {
		t.Fatalf("completed single-row card missing DONE emoji: %s", final)
	}
	if strings.Contains(final, `"content":":Typing:"`) {
		t.Fatalf("completed single-row card still shows Typing: %s", final)
	}
	if !strings.Contains(final, `"content":"Codebuddy · Completed"`) {
		t.Fatalf("completed card header title changed: %s", final)
	}
}

// Localized status labels reach the header, first row, and stop button.
func TestProcessCardStreamer_LocalizedLabels(t *testing.T) {
	labels := core.ProcessCardLabels{
		Running:    "\u9032\u884c\u4e2d",
		Completed:  "\u5b8c\u4e86",
		Stopped:    "\u505c\u6b62\u3057\u307e\u3057\u305f",
		Failed:     "\u5931\u6557",
		Silent:     "\u7d42\u4e86\uff08\u8fd4\u4fe1\u306a\u3057\uff09",
		StopButton: "\u505c\u6b62",
	}
	c := &captureSeams{}
	st := newProcessCardStreamerWithSeams(c.seams())
	ctx := context.Background()
	if err := st.Start(ctx, replyContext{chatID: "oc_chat", sessionKey: "k"}, "turn-1", "Codebuddy", "panel", labels); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !strings.Contains(c.created[0], labels.Running) || !strings.Contains(c.created[0], labels.StopButton) {
		t.Fatalf("start card missing localized running/stop labels: %s", c.created[0])
	}
	if strings.Contains(c.created[0], "\u8fdb\u884c\u4e2d") {
		t.Fatalf("start card leaked default Chinese label: %s", c.created[0])
	}
	if err := st.Finish(ctx, core.FinishFailed); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if !strings.Contains(c.updated[0], labels.Failed) {
		t.Fatalf("failed card missing localized label: %s", c.updated[0])
	}
}

// Appending a segment that would overflow the card must seal the CURRENT card
// without that segment, open a fresh card (no sequence number in the title)
// and put the segment there — never send an oversized update to the old card.
func TestProcessCardStreamer_SealPutsOverflowSegmentOnNewCard(t *testing.T) {
	c := &captureSeams{}
	st := mustStartStreamer(t, c, "turn-1")
	ctx := context.Background()
	big := strings.Repeat("a", 16000)
	if err := st.Append(ctx, big); err != nil {
		t.Fatalf("Append big: %v", err)
	}
	overflow := strings.Repeat("b", 16000)
	if err := st.Append(ctx, overflow); err != nil {
		t.Fatalf("Append overflow: %v", err)
	}
	if len(c.created) != 2 {
		t.Fatalf("create calls = %d, want 2", len(c.created))
	}
	if !strings.Contains(c.created[1], `"content":"Codebuddy · In progress"`) {
		t.Fatalf("second card title wrong: %.200s", c.created[1])
	}
	if strings.Contains(c.created[1], `"content":"Codebuddy · In progress 2"`) {
		t.Fatalf("second card title still has sequence number: %.200s", c.created[1])
	}
	if len(c.updated) != 3 {
		t.Fatalf("update calls = %d, want 3", len(c.updated))
	}
	if strings.Contains(c.updated[1], "bbbbbbbb") {
		t.Fatalf("sealed card1 update contains overflow segment")
	}
	if len(c.updated[1]) > maxRichCardJSONBytes {
		t.Fatalf("sealed card1 JSON = %d bytes, exceeds budget %d", len(c.updated[1]), maxRichCardJSONBytes)
	}
	if !strings.Contains(c.updated[2], "bbbbbbbb") {
		t.Fatalf("new card2 update missing overflow segment")
	}
}

// FinishSilent deletes the card message(s) so a NO_REPLY turn leaves nothing
// visible in the chat.
func TestProcessCardStreamer_SilentFinishDeletesMessage(t *testing.T) {
	c := &captureSeams{}
	st := mustStartStreamer(t, c, "turn-1")
	ctx := context.Background()
	if err := st.Append(ctx, "draft"); err != nil {
		t.Fatalf("Append: %v", err)
	}
	updatesBefore := len(c.updated)
	if err := st.Finish(ctx, core.FinishSilent); err != nil {
		t.Fatalf("FinishSilent: %v", err)
	}
	if len(c.deleted) != 1 || c.deleted[0] != "msg-1" {
		t.Fatalf("deleted = %v, want [msg-1]", c.deleted)
	}
	if len(c.updated) != updatesBefore {
		t.Fatalf("silent finish should delete instead of updating card: %v", c.updated)
	}
}

// Reset drops appended entries but keeps the fixed running row.
func TestProcessCardStreamer_ResetClearsEntriesKeepsFirstRow(t *testing.T) {
	c := &captureSeams{}
	st := mustStartStreamer(t, c, "turn-1")
	ctx := context.Background()
	if err := st.Append(ctx, "draft"); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if err := st.Reset(ctx); err != nil {
		t.Fatalf("Reset: %v", err)
	}
	last := c.updated[len(c.updated)-1]
	if strings.Contains(last, "draft") {
		t.Fatalf("reset card still contains draft entry: %s", last)
	}
	if !strings.Contains(last, `"content":":Typing:"`) || !strings.Contains(last, "Process messages (1)") {
		t.Fatalf("reset card lost fixed first row/count: %s", last)
	}
}

// markStopped immediately disables the stop button and shows the stopped look
// instead of waiting for Finish.
func TestProcessCardStreamer_MarkStoppedDisablesButtonImmediately(t *testing.T) {
	c := &captureSeams{}
	st := mustStartStreamer(t, c, "turn-1")
	st.markStopped()
	if len(c.updated) != 1 {
		t.Fatalf("markStopped update calls = %d, want 1", len(c.updated))
	}
	card := c.updated[0]
	if !strings.Contains(card, `"disabled":true`) || !strings.Contains(card, `"template":"orange"`) {
		t.Fatalf("markStopped did not grey out button: %s", card)
	}
	if err := st.Append(context.Background(), "after stop"); err != nil {
		t.Fatalf("Append after stop: %v", err)
	}
	if len(c.updated) != 1 {
		t.Fatalf("Append after stop must be ignored, update calls = %d", len(c.updated))
	}
}

// FinishSilent falls back to a grey silent card when message deletion fails.
func TestProcessCardStreamer_SilentFinishFallsBackWhenDeleteFails(t *testing.T) {
	c := &captureSeams{}
	s := c.seams()
	s.delete = func(_ context.Context, _ string) error { return fmt.Errorf("delete boom") }
	st := newProcessCardStreamerWithSeams(s)
	if err := st.Start(context.Background(), replyContext{chatID: "oc_chat", sessionKey: "k"}, "turn-1", "Codebuddy", "panel", testCardLabels()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := st.Finish(context.Background(), core.FinishSilent); err != nil {
		t.Fatalf("FinishSilent: %v", err)
	}
	if len(c.updated) != 1 || !strings.Contains(c.updated[0], `"template":"grey"`) || !strings.Contains(c.updated[0], "Ended (no reply)") {
		t.Fatalf("delete-failure fallback card wrong: %v", c.updated)
	}
}

// Owner review on #2726: a single segment larger than the card budget (and
// one that grows under JSON escaping) must be split against the final
// serialized card so every update fits and no text disappears, on both the
// first-entry and overflow-to-new-card paths.
func TestProcessCardStreamer_OversizedSegmentNeverExceedsBudgetOrLosesText(t *testing.T) {
	cases := []struct {
		name    string
		segment string
	}{
		{"plain oversized", strings.Repeat("a", 40000)},
		{"escaping growth", strings.Repeat(`"\\<>&`, 3000)},
		{"multibyte oversized", strings.Repeat("过程消息", 6000)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			c := &captureSeams{}
			st := mustStartStreamer(t, c, "turn-oversized")
			if err := st.Append(context.Background(), tc.segment); err != nil {
				t.Fatalf("Append: %v", err)
			}
			if err := st.Finish(context.Background(), core.FinishCompleted); err != nil {
				t.Fatalf("Finish: %v", err)
			}
			for i, j := range c.created {
				if len(j) > maxRichCardJSONBytes {
					t.Fatalf("created card %d = %d bytes, exceeds budget %d", i, len(j), maxRichCardJSONBytes)
				}
			}
			for i, u := range c.updated {
				if len(u) > maxRichCardJSONBytes {
					t.Fatalf("updated card %d = %d bytes, exceeds budget %d", i, len(u), maxRichCardJSONBytes)
				}
			}
			if len(st.cards) < 2 {
				t.Fatalf("expected overflow to a new card, got %d cards", len(st.cards))
			}
			var joined strings.Builder
			for _, card := range st.cards {
				for _, e := range card.entries {
					joined.WriteString(e)
				}
			}
			if joined.String() != tc.segment {
				t.Fatalf("text lost: got %d runes, want %d", len([]rune(joined.String())), len([]rune(tc.segment)))
			}
		})
	}
}
