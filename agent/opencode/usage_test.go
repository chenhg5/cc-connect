package opencode

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func stepFinishPart(reason string, input, output, reasoning, cacheRead, cacheWrite int) map[string]any {
	return map[string]any{
		"reason": reason,
		"tokens": map[string]any{
			"input":    float64(input),
			"output":   float64(output),
			"reasoning": float64(reasoning),
			"cache": map[string]any{
				"read":  float64(cacheRead),
				"write": float64(cacheWrite),
			},
		},
	}
}

func TestRecordStepUsageParsesTokens(t *testing.T) {
	s := &opencodeSession{}
	s.recordStepUsage(stepFinishPart("stop", 150, 20, 8, 300, 40))

	u := s.GetContextUsage()
	if u == nil {
		t.Fatal("GetContextUsage = nil, want usage")
	}
	// input + cache.read + cache.write are the disjoint subsets that make up
	// the prompt the model saw on that call.
	if want := 150 + 300 + 40; u.UsedTokens != want {
		t.Errorf("UsedTokens = %d, want %d", u.UsedTokens, want)
	}
	if u.InputTokens != 150 {
		t.Errorf("InputTokens = %d, want 150", u.InputTokens)
	}
	if u.OutputTokens != 20 {
		t.Errorf("OutputTokens = %d, want 20", u.OutputTokens)
	}
	if u.CachedInputTokens != 300 {
		t.Errorf("CachedInputTokens = %d, want 300", u.CachedInputTokens)
	}
	if u.CacheCreationInputTokens != 40 {
		t.Errorf("CacheCreationInputTokens = %d, want 40", u.CacheCreationInputTokens)
	}
	if u.ReasoningOutputTokens != 8 {
		t.Errorf("ReasoningOutputTokens = %d, want 8", u.ReasoningOutputTokens)
	}
	if want := (150 + 300 + 40) + 20 + 8; u.TotalTokens != want {
		t.Errorf("TotalTokens = %d, want %d", u.TotalTokens, want)
	}
	if u.ContextWindow != defaultContextWindow {
		t.Errorf("ContextWindow = %d, want %d", u.ContextWindow, defaultContextWindow)
	}
}

func TestRecordStepUsageLastStepWins(t *testing.T) {
	s := &opencodeSession{}
	s.recordStepUsage(stepFinishPart("tool-calls", 100, 10, 5, 200, 30))
	s.recordStepUsage(stepFinishPart("stop", 500, 25, 10, 900, 60))

	u := s.GetContextUsage()
	if u == nil {
		t.Fatal("GetContextUsage = nil, want usage")
	}
	// OpenCode reports per-LLM-call usage; only the most recent step
	// describes the current context footprint.
	if want := 500 + 900 + 60; u.UsedTokens != want {
		t.Errorf("UsedTokens = %d, want %d (most recent step)", u.UsedTokens, want)
	}
}

func TestRecordStepUsageIgnoresPartsWithoutTokens(t *testing.T) {
	s := &opencodeSession{}
	// Pre-existing usage from a previous step must survive a later legacy
	// step-finish that carries no tokens block.
	s.recordStepUsage(stepFinishPart("tool-calls", 100, 10, 0, 200, 30))
	s.recordStepUsage(map[string]any{"reason": "stop"})
	s.recordStepUsage(nil)

	u := s.GetContextUsage()
	if u == nil {
		t.Fatal("GetContextUsage = nil, want prior usage retained")
	}
	if want := 100 + 200 + 30; u.UsedTokens != want {
		t.Errorf("UsedTokens = %d, want %d", u.UsedTokens, want)
	}
}

func TestRecordStepUsageSkipsAllZeroTokens(t *testing.T) {
	s := &opencodeSession{}
	s.recordStepUsage(stepFinishPart("stop", 0, 0, 0, 0, 0))
	if u := s.GetContextUsage(); u != nil {
		t.Fatalf("GetContextUsage = %+v, want nil for all-zero tokens", u)
	}
}

func TestGetContextUsageNilBeforeFirstStep(t *testing.T) {
	s := &opencodeSession{}
	if u := s.GetContextUsage(); u != nil {
		t.Fatalf("GetContextUsage = %+v, want nil before any usage", u)
	}
}

func TestGetContextUsageReturnsCopy(t *testing.T) {
	s := &opencodeSession{}
	s.recordStepUsage(stepFinishPart("stop", 150, 20, 0, 300, 40))

	u := s.GetContextUsage()
	if u == nil {
		t.Fatal("GetContextUsage = nil, want usage")
	}
	u.UsedTokens = 1
	if got := s.GetContextUsage().UsedTokens; got != 150+300+40 {
		t.Errorf("mutation leaked into session usage: UsedTokens = %d, want %d", got, 150+300+40)
	}
}

// TestOpencodeStepFinishUsageWiring proves the NDJSON → handleEvent →
// handleStepFinish → recordStepUsage pipeline actually feeds GetContextUsage
// from real process output, not just the recordStepUsage unit path.
//
// The test binary doubles as a fake opencode: when GO_WANT_OPENCODE_USAGE_HELPER=1
// is set it emits a step-finish carrying a tokens block, then exits.
func TestOpencodeStepFinishUsageWiring(t *testing.T) {
	if os.Getenv("GO_WANT_OPENCODE_USAGE_HELPER") == "1" {
		_, _ = os.Stdout.WriteString(`{"type":"text","part":{"text":"hello"}}` + "\n")
		_, _ = os.Stdout.WriteString(`{"type":"step_finish","part":{"reason":"stop","tokens":{"input":150,"output":20,"reasoning":8,"cache":{"read":300,"write":40}}}}` + "\n")
		os.Exit(0)
	}

	workDir := t.TempDir()
	s, err := newOpencodeSession(
		context.Background(),
		os.Args[0],
		[]string{"-test.run=TestOpencodeStepFinishUsageWiring", "--"},
		workDir,
		"",
		"",
		"default",
		"",
		"",
		[]string{"GO_WANT_OPENCODE_USAGE_HELPER=1"},
	)
	if err != nil {
		t.Fatalf("newOpencodeSession: %v", err)
	}
	defer func() { _ = s.Close() }()

	if err := s.Send("hello", "", nil, nil); err != nil {
		t.Fatalf("Send: %v", err)
	}

	timeout := time.After(30 * time.Second)
wait:
	for {
		select {
		case evt := <-s.Events():
			if evt.Type == core.EventResult {
				break wait
			}
		case <-timeout:
			t.Fatal("timeout waiting for the fake opencode process to finish")
		}
	}

	u := s.GetContextUsage()
	if u == nil {
		t.Fatal("GetContextUsage = nil after turn with step_finish tokens")
	}
	if want := 150 + 300 + 40; u.UsedTokens != want {
		t.Errorf("UsedTokens = %d, want %d", u.UsedTokens, want)
	}
}
