package feishu

import (
	"context"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestProcessCardStreamer_Lifecycle(t *testing.T) {
	s := &processCardSeams{}
	s.send = func(_ context.Context, _ replyContext, _ string) error { return nil }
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
	s.send = func(_ context.Context, _ replyContext, _ string) error { return nil }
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

// P0-1 regression: Start must send a card_id REFERENCE, not the inline card
// JSON — otherwise later updateCardEntity calls do not affect the visible msg.
func TestProcessCardStreamer_SendsCardIDReference(t *testing.T) {
	var sent string
	s := &processCardSeams{}
	s.create = func(_ context.Context, _ string) (*feishuPreviewHandle, error) {
		return &feishuPreviewHandle{cardID: "card-xyz"}, nil
	}
	s.update = func(_ context.Context, _ *feishuPreviewHandle, _ string) error { return nil }
	s.send = func(_ context.Context, _ replyContext, content string) error {
		sent = content
		return nil
	}
	st := newProcessCardStreamerWithSeams(s)
	if err := st.Start(context.Background(), replyContext{chatID: "oc_chat", sessionKey: "feishu:oc_chat:ou_1"}, "turn-1", "title", "panel"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !strings.Contains(sent, `"card_id":"card-xyz"`) {
		t.Fatalf("Start did not send card_id reference: %s", sent)
	}
}

// P0-2 regression: the stop button value must carry the real session key (not
// the chat id) so cmd:/stop routes to the correct interactive state.
func TestProcessCardStreamer_ButtonUsesSessionKey(t *testing.T) {
	var lastCard string
	s := &processCardSeams{}
	s.create = func(_ context.Context, cardJSON string) (*feishuPreviewHandle, error) {
		lastCard = cardJSON
		return &feishuPreviewHandle{cardID: "card-1"}, nil
	}
	s.update = func(_ context.Context, _ *feishuPreviewHandle, _ string) error { return nil }
	s.send = func(_ context.Context, _ replyContext, _ string) error { return nil }
	st := newProcessCardStreamerWithSeams(s)
	want := "feishu:oc_chat:ou_1"
	if err := st.Start(context.Background(), replyContext{chatID: "oc_chat", sessionKey: want}, "turn-1", "title", "panel"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !strings.Contains(lastCard, want) {
		t.Fatalf("button card missing session_key %q: %s", want, lastCard)
	}
}

// P0-3 regression: the stop button must live inside a column_set (Feishu Card
// 2.0 forbids a bare column in body.elements).
func TestProcessCardStreamer_ButtonWrappedInColumnSet(t *testing.T) {
	var lastCard string
	s := &processCardSeams{}
	s.create = func(_ context.Context, cardJSON string) (*feishuPreviewHandle, error) {
		lastCard = cardJSON
		return &feishuPreviewHandle{cardID: "card-1"}, nil
	}
	s.update = func(_ context.Context, _ *feishuPreviewHandle, _ string) error { return nil }
	s.send = func(_ context.Context, _ replyContext, _ string) error { return nil }
	st := newProcessCardStreamerWithSeams(s)
	if err := st.Start(context.Background(), replyContext{chatID: "oc_chat", sessionKey: "feishu:oc_chat:ou_1"}, "turn-1", "title", "panel"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !strings.Contains(lastCard, `"tag":"column_set"`) {
		t.Fatalf("button not wrapped in column_set: %s", lastCard)
	}
}

// P1-5 regression: each finalized card keeps its OWN sequence number, and a
// single card renders "1" across working/append/finish (no 1→2→1 jump).
func TestProcessCardStreamer_NumberingStable(t *testing.T) {
	var lastCard string
	s := &processCardSeams{}
	s.create = func(_ context.Context, cardJSON string) (*feishuPreviewHandle, error) {
		lastCard = cardJSON
		return &feishuPreviewHandle{cardID: "card-1"}, nil
	}
	s.update = func(_ context.Context, _ *feishuPreviewHandle, cardJSON string) error {
		lastCard = cardJSON
		return nil
	}
	s.send = func(_ context.Context, _ replyContext, _ string) error { return nil }
	st := newProcessCardStreamerWithSeams(s)
	ctx := context.Background()
	if err := st.Start(ctx, replyContext{chatID: "oc_chat", sessionKey: "k"}, "turn-1", "Codebuddy", "过程消息"); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if !strings.Contains(lastCard, "进行中 1") {
		t.Fatalf("working card title wrong: %s", lastCard)
	}
	if err := st.Append(ctx, "step"); err != nil {
		t.Fatalf("Append: %v", err)
	}
	if !strings.Contains(lastCard, "进行中 1") {
		t.Fatalf("append card title jumped: %s", lastCard)
	}
	if err := st.Finish(ctx, core.FinishCompleted); err != nil {
		t.Fatalf("Finish: %v", err)
	}
	if !strings.Contains(lastCard, "已完成 1") {
		t.Fatalf("final card title wrong: %s", lastCard)
	}
	if strings.Contains(lastCard, "已完成 · 进行中") || strings.Contains(lastCard, "Completed · 进行中") {
		t.Fatalf("status suffix duplicated: %s", lastCard)
	}
}
