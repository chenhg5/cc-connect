//go:build unix

package codex

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func TestCompletedExecCleanupDiagnostics(t *testing.T) {
	for _, tc := range []struct {
		name      string
		linger    string
		want      string
		unwanted  string
		waitLimit time.Duration
	}{
		{"live child", "exec sleep 30", "process_wait_timeout", "wait_delay", 150 * time.Millisecond},
		{"inherited stderr", "sleep 2 >/dev/null &", "wait_delay", "process_wait_timeout", time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			previous := slog.Default()
			slog.SetDefault(slog.New(slog.NewJSONHandler(&logs, nil)))
			t.Cleanup(func() { slog.SetDefault(previous) })
			t.Setenv("CC_CONNECT_CODEX_EXEC_PROCESS_STATE", "1")

			oldGrace, oldWait := codexTurnEOFGrace, codexTurnProcessWaitTimeout
			codexTurnEOFGrace, codexTurnProcessWaitTimeout = 75*time.Millisecond, tc.waitLimit
			t.Cleanup(func() { codexTurnEOFGrace, codexTurnProcessWaitTimeout = oldGrace, oldWait })

			dir := t.TempDir()
			cli := filepath.Join(dir, "codex")
			script := "#!/bin/sh\ncat >/dev/null\nprintf '%s\\n' '{\"type\":\"turn.completed\"}'\n" + tc.linger + "\n"
			if err := os.WriteFile(cli, []byte(script), 0o700); err != nil {
				t.Fatal(err)
			}
			cs, err := newCodexSession(context.Background(), cli, nil, dir, "", "", "", "", "", nil, "", "", "")
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = cs.Close() }()
			if err := cs.Send("synthetic prompt", "", nil, nil); err != nil {
				t.Fatal(err)
			}
			waitForDoneResult(t, cs.Events())
			cs.wg.Wait()

			t.Logf("cleanup logs:\n%s", logs.String())
			if strings.Contains(logs.String(), "synthetic prompt") {
				t.Fatal("cleanup logs include the prompt")
			}
			var entry map[string]any
			for line := range strings.SplitSeq(strings.TrimSpace(logs.String()), "\n") {
				var record map[string]any
				if err := json.Unmarshal([]byte(line), &record); err != nil {
					t.Fatal(err)
				}
				switch record["cleanup_reason"] {
				case tc.unwanted:
					t.Fatalf("unexpected cleanup reason %q", tc.unwanted)
				case tc.want:
					entry = record
				}
			}
			if entry == nil {
				t.Fatalf("missing cleanup reason %q", tc.want)
			}
			terminal, terminalOK := entry["since_terminal"].(float64)
			stdout, stdoutOK := entry["since_stdout_read_end"].(float64)
			if !terminalOK || !stdoutOK || terminal <= 0 || stdout < 0 || stdout > terminal {
				t.Fatalf("invalid cleanup timing: %#v", entry)
			}
			if runtime.GOOS == "darwin" && tc.want == "process_wait_timeout" {
				if state, _ := entry["process_state"].(string); state == "" || state == "unavailable" {
					t.Fatalf("missing live child state: %#v", entry)
				}
			}
		})
	}
}
