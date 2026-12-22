package opencode

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Set CC_TEST_OPENCODE to the absolute path of the OpenCode 2.6.6 binary.
// A private server and local Responses API keep the test independent of user sessions.
func TestOpenCodeRunReasoningRoundTrip(t *testing.T) {
	bin := os.Getenv("CC_TEST_OPENCODE")
	if bin == "" {
		t.Skip("set CC_TEST_OPENCODE to run the CLI contract test")
	}
	dir := t.TempDir()
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(key, "OPENCODE_") || strings.HasPrefix(key, "OPENAI_") {
			t.Setenv(key, "") // Restore the original value at cleanup.
			if err := os.Unsetenv(key); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, key := range []string{"XDG_CONFIG_HOME", "XDG_CACHE_HOME", "XDG_DATA_HOME", "XDG_STATE_HOME"} {
		t.Setenv(key, filepath.Join(dir, key))
	}
	var turns atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Decline WebSocket upgrades so the CLI uses the HTTP stream.
		if r.Method != http.MethodPost {
			http.Error(w, "POST only", http.StatusMethodNotAllowed)
			return
		}
		var req struct {
			Reasoning struct{ Effort string }
			Tools     []json.RawMessage
		}
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			t.Error(err)
		}
		// The title generator has no tools and selects its own effort.
		if len(req.Tools) > 0 {
			turns.Add(1)
			if req.Reasoning.Effort != "high" {
				t.Errorf("reasoning effort = %q", req.Reasoning.Effort)
			}
		}
		w.Header().Set("Content-Type", "text/event-stream")
		for _, data := range []string{
			`{"type":"response.output_item.added","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[]}}`,
			`{"type":"response.output_text.delta","item_id":"msg_1","output_index":0,"content_index":0,"delta":"hello back"}`,
			`{"type":"response.output_item.done","output_index":0,"item":{"id":"msg_1","type":"message","role":"assistant","content":[{"type":"output_text","text":"hello back","annotations":[]}]}}`,
			`{"type":"response.completed","response":{"id":"resp_1","status":"completed","usage":{"input_tokens":10,"output_tokens":2,"total_tokens":12}}}`,
		} {
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		}
	}))
	defer server.Close()
	cfg := fmt.Sprintf(`{"enabled_providers":["openai"],"provider":{"openai":{"options":{"baseURL":"%s/v1","apiKey":"test"}}}}`, server.URL)
	if err := os.WriteFile(filepath.Join(dir, "opencode.json"), []byte(cfg), 0600); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	s, err := newOpencodeSession(ctx, bin, []string{"--standalone"}, dir, "openai/gpt-5.2", "yolo", "", "", []string{"HOME=" + dir, "OPENAI_API_KEY=test", "OPENCODE_DISABLE_MODELS_FETCH=1"})
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	s.variant = "high"
	var id string
	for _, prompt := range []string{"hello", "again"} {
		if err := s.Send(prompt, "", nil, nil); err != nil {
			t.Fatal(err)
		}
		var reply strings.Builder
	turn:
		for {
			select {
			case <-ctx.Done():
				t.Fatal(ctx.Err())
			case e, ok := <-s.Events():
				if !ok {
					t.Fatal("event stream closed before result")
				}
				switch e.Type {
				case core.EventError:
					t.Fatal(e.Error)
				case core.EventText:
					reply.WriteString(e.Content)
				case core.EventResult:
					break turn
				}
			}
		}
		if reply.String() != "hello back" || s.CurrentSessionID() == "" || (id != "" && s.CurrentSessionID() != id) {
			t.Fatalf("reply=%q session=%q previous=%q", reply.String(), s.CurrentSessionID(), id)
		}
		id = s.CurrentSessionID()
	}
	if turns.Load() != 2 {
		t.Fatalf("got %d model requests, want two", turns.Load())
	}
}
