package feishu

import (
	"context"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestProcessCardStreamer_Lifecycle(t *testing.T) {
	s := &processCardSeams{}
	var created, updated int
	s.create = func(_ context.Context, _ string) (*feishuPreviewHandle, error) {
		created++
		return &feishuPreviewHandle{cardID: "card-1"}, nil
	}
	s.update = func(_ context.Context, _ *feishuPreviewHandle, _ string) error {
		updated++
		return nil
	}
	st := newProcessCardStreamerWithSeams(s)
	ctx := context.Background()
	if err := st.Start(ctx, replyContext{chatID: "oc_chat"}, "turn-1", "Codebuddy · 已完成", "过程消息"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if created != 1 {
		t.Fatalf("create calls = %d, want 1", created)
	}
	if err := st.Append(ctx, "step one"); err != nil {
		t.Fatalf("Append 1: %v", err)
	}
	if err := st.Append(ctx, "step two"); err != nil {
		t.Fatalf("Append 2: %v", err)
	}
	if updated < 2 {
		t.Fatalf("update calls = %d, want >=2", updated)
	}
	if err := st.Finish(ctx, core.FinishCompleted); err != nil {
		t.Fatalf("Finish: %v", err)
	}
}

func TestProcessCardStreamer_StopButtonCarriesTurnID(t *testing.T) {
	var lastCard string
	s := &processCardSeams{}
	s.create = func(_ context.Context, cardJSON string) (*feishuPreviewHandle, error) {
		lastCard = cardJSON
		return &feishuPreviewHandle{cardID: "card-1"}, nil
	}
	s.update = func(_ context.Context, _ *feishuPreviewHandle, _ string) error { return nil }
	st := newProcessCardStreamerWithSeams(s)
	if err := st.Start(context.Background(), replyContext{chatID: "oc_chat"}, "turn-42", "title", "panel"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	// The stop button's value must carry the turn id so a click can locate the
	// correct streamer.
	if !strings.Contains(lastCard, "turn-42") {
		t.Fatalf("start card missing turn id:\n%s", lastCard)
	}
	if !strings.Contains(lastCard, "cmd:/stop") {
		t.Fatalf("start card missing stop action:\n%s", lastCard)
	}
}
