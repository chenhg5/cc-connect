package main

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// Exercise main and the real command handler in a child process, including a
// release version, root flags and inherited daemon logging. Only HTTP transport
// is faked: accidental update requests must never leave the test process.
func TestOfflineDoctorHelperProcess(t *testing.T) {
	if os.Getenv("CC_CONNECT_OFFLINE_DOCTOR_TEST") != "1" {
		return
	}
	separator := 0
	for n, arg := range os.Args {
		if arg == "--" {
			separator = n
			break
		}
	}
	if separator == 0 {
		t.Fatal("missing argument separator")
	}
	os.Args = append([]string{"cc-connect"}, os.Args[separator+1:]...)
	version = "v0.0.0-test"
	requests := make(chan struct{}, 1)
	http.DefaultTransport = versionProbeTransport(func(*http.Request) (*http.Response, error) {
		select {
		case requests <- struct{}{}:
		default:
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"tag_name":"v0.0.0-test"}`))}, nil
	})
	// Real doctor handlers call os.Exit. Briefly yield at dispatch so an
	// accidentally launched background update cannot hide behind a fast exit.
	// The positive control below proves that this tripwire detects normal startup.
	key := os.Getenv("CC_CONNECT_OFFLINE_DOCTOR_COMMAND")
	handler := topLevelCommandHandlers[key]
	if handler == nil {
		t.Fatal("missing command handler")
	}
	topLevelCommandHandlers[key] = func(args []string) {
		select {
		case <-requests:
			_, _ = fmt.Fprintln(os.Stderr, "unexpected background update request")
			os.Exit(90)
		case <-time.After(100 * time.Millisecond):
		}
		handler(args)
	}
	main()
	os.Exit(0)
}

func runOfflineDoctorProcess(t *testing.T, dir, home, logFile, command string, args ...string) (string, string, int) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, os.Args[0], append([]string{"-test.run=^TestOfflineDoctorHelperProcess$", "--"}, args...)...)
	cmd.Dir = dir
	cmd.Env = core.MergeEnv(os.Environ(), []string{
		"CC_CONNECT_OFFLINE_DOCTOR_TEST=1", "CC_CONNECT_OFFLINE_DOCTOR_COMMAND=" + command,
		"HOME=" + home, "USERPROFILE=" + home, "CC_LOG_FILE=" + logFile,
		"CC_LOG_MAX_SIZE=1", "CC_LOG_MAX_BACKUPS=1", "GORACE=atexit_sleep_ms=0",
	})
	var stdout, stderr bytes.Buffer
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	err := cmd.Run()
	if err == nil {
		return stdout.String(), stderr.String(), 0
	}
	var exitErr *exec.ExitError
	if !errors.As(err, &exitErr) {
		t.Fatalf("run CLI process: %v", err)
	}
	return stdout.String(), stderr.String(), exitErr.ExitCode()
}

func TestOfflineDoctorStartupTripwireDetectsUpdate(t *testing.T) {
	dir := t.TempDir()
	_, stderr, code := runOfflineDoctorProcess(t, dir, dir, "", "config-example", "config-example")
	if code != 90 || !strings.Contains(stderr, "unexpected background update request") {
		t.Fatalf("startup network tripwire did not fire: code=%d stderr=%s", code, stderr)
	}
}

func TestOfflineDoctorCommandScope(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want bool
	}{
		{[]string{"doctor"}, true},
		{[]string{"doctor", "--help"}, true},
		{[]string{"daemon", "doctor", "--config", "config.toml"}, true},
		{nil, false},
		{[]string{"doctor", "user-isolation"}, false},
		{[]string{"daemon", "install"}, false},
		{[]string{"daemon", "status"}, false},
		{[]string{"daemon"}, false},
		{[]string{"check-update"}, false},
	} {
		if got := isOfflineDoctorCommand(tc.args); got != tc.want {
			t.Fatalf("args=%v got=%v want=%v", tc.args, got, tc.want)
		}
	}
}
