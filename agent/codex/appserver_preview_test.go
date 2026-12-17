package codex

import (
	"slices"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestAppServerCardPreviewOnlyForActiveAnswer(t *testing.T) {
	s := &appServerSession{events: make(chan core.Event, 20), currentTurn: "t", cardPreviews: true}
	s.threadID.Store("parent")
	start := func(phase string) {
		s.handleNotification("item/started", []byte(`{"threadId":"parent","turnId":"t","item":{"type":"agentMessage","phase":"`+phase+`","id":"i"}}`))
	}
	delta := func(thread, turn, id, text string) {
		s.handleNotification("item/agentMessage/delta", []byte(`{"threadId":"`+thread+`","turnId":"`+turn+`","itemId":"`+id+`","delta":"`+text+`"}`))
	}
	start("commentary")
	delta("parent", "t", "i", "hidden")
	for _, attrs := range []string{`"delivery":"async"`, `"moderation":{}`} {
		s.handleNotification("item/started", []byte(`{"threadId":"parent","turnId":"t","item":{"type":"agentMessage","id":"i",`+attrs+`}}`))
		delta("parent", "t", "i", "hidden")
	}
	start("final_answer")
	delta("child", "t", "i", "child")
	delta("parent", "other", "i", "wrong")
	delta("parent", "t", "other", "wrong")
	if len(s.events) != 0 {
		t.Fatal("preview escaped its item")
	}
	delta("parent", "t", "i", "第一")
	s.previewLast = time.Time{}
	delta("parent", "t", "i", "段")
	s.handleNotification("item/completed", []byte(`{"threadId":"parent","turnId":"t","item":{"type":"agentMessage","text":"第一段。","id":"i"}}`))
	delta("parent", "t", "i", "late")
	s.completeTurn()
	if len(s.events) != 4 {
		t.Fatalf("got %d events", len(s.events))
	}
	for _, want := range []core.Event{
		{Type: core.EventCardPreview, Content: "第一"},
		{Type: core.EventCardPreview, Content: "第一段"},
		{Type: core.EventText, Content: "第一段。"},
		{Type: core.EventResult},
	} {
		got := <-s.events
		if got.Type != want.Type || got.Content != want.Content {
			t.Fatalf("unexpected %v %q", got.Type, got.Content)
		}
	}
	s.cardPreviews = false
	s.currentTurn = "t"
	start("final_answer")
	delta("parent", "t", "i", "ignore")
	if len(s.events) != 0 {
		t.Fatal("preview emitted without opt-in")
	}
}

func TestAppServerCardPreviewSubscription(t *testing.T) {
	for _, enabled := range []bool{false, true} {
		s := &appServerSession{cardPreviews: enabled}
		skip := s.optOutNotificationMethods()
		if slices.Contains(skip, "item/agentMessage/delta") == enabled || !slices.Contains(skip, "item/reasoning/textDelta") {
			t.Fatalf("cardPreviews=%t, unexpected opt-outs %v", enabled, skip)
		}
	}
}
