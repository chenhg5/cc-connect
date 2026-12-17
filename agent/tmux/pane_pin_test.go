//go:build unix

package tmux

import (
	"context"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A session whose pane was pinned keeps sending to (and reading from) that
// pane after another pane of its window became the active one.
func TestSendGoesToThePinnedPane(t *testing.T) {
	if _, err := exec.LookPath("tmux"); err != nil {
		t.Skip("tmux not installed")
	}
	sock := filepath.Join(t.TempDir(), "s")
	tm := func(args ...string) string {
		t.Helper()
		out, err := exec.Command("tmux", append([]string{"-S", sock}, args...)...).CombinedOutput()
		if err != nil {
			t.Fatalf("tmux %v: %v: %s", args, err, out)
		}
		return strings.TrimSpace(string(out))
	}
	tm("-f", "/dev/null", "new-session", "-d", "-s", "pin", "-n", "work", "cat")
	t.Cleanup(func() { _ = exec.Command("tmux", "-S", sock, "kill-server").Run() })
	paneID, socket, err := resolvePane(sock, "pin:work")
	if err != nil || socket == "" {
		t.Fatalf("resolvePane = %q, %q, %v", paneID, socket, err)
	}
	other := tm("split-window", "-d", "-P", "-F", "#{pane_id}", "-t", "pin:work", "cat")
	tm("select-pane", "-t", other)

	s, err := newTmuxSession(context.Background(), "pin:work", "sid", "", 50*time.Millisecond, false, nil, "")
	if err != nil {
		t.Fatal(err)
	}
	s.paneID, s.socketPath = paneID, socket
	t.Cleanup(func() { _ = s.Close() })
	if err := s.Send("pinned-pane-marker", "m1", nil, nil); err != nil {
		t.Fatal(err)
	}
	deadline := time.Now().Add(5 * time.Second)
	for !strings.Contains(tm("capture-pane", "-p", "-t", paneID), "pinned-pane-marker") {
		if time.Now().After(deadline) {
			t.Fatalf("prompt not in the pinned pane %s; the active pane %s has %q", paneID, other, tm("capture-pane", "-p", "-t", other))
		}
		time.Sleep(50 * time.Millisecond)
	}
	if strings.Contains(tm("capture-pane", "-p", "-t", other), "pinned-pane-marker") {
		t.Fatal("the prompt also reached the active pane")
	}
	if got, err := capturePane(s.pane()); err != nil || !strings.Contains(got, "pinned-pane-marker") {
		t.Fatalf("reading the session's pane = %q, %v", got, err)
	}
}

// Without a pinned pane the session keeps using its window target.
func TestPaneFallsBackToTarget(t *testing.T) {
	s := &tmuxSession{target: "work:0"}
	if socket, target := s.pane(); socket != "" || target != "work:0" {
		t.Fatalf("pane() = %q, %q", socket, target)
	}
	s.paneID, s.socketPath = "%4", "/tmp/s"
	if socket, target := s.pane(); socket != "/tmp/s" || target != "%4" {
		t.Fatalf("pane() = %q, %q", socket, target)
	}
}
