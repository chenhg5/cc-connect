package core

import (
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestFormatDiagnosticCommandFailClosedNoSecrets(t *testing.T) {
	cases := []struct {
		name string
		comm string
		argv []string
		want string
	}{
		{
			name: "strips sensitive CLI flags and values",
			comm: "claude",
			argv: []string{
				"/usr/local/bin/claude",
				"--client-secret", "sec-123",
				"--access-token=tok-456",
				"--authorization", "Bearer abcdef",
				"API_TOKEN=xyz789",
			},
			want: "claude",
		},
		{
			name: "falls back to comm when argv0 is an env assignment",
			comm: "worker",
			argv: []string{"SECRET_TOKEN=topsecret", "/usr/bin/env"},
			want: "worker",
		},
		{
			name: "falls back to comm when argv0 contains shell snippet with spaces",
			comm: "sh",
			argv: []string{"sh -c 'curl -H Authorization:BearerXYZ'"},
			want: "sh",
		},
		{
			name: "extracts basename from windows path too",
			comm: "node",
			argv: []string{`C:\tools\node.exe`, "--token=secret"},
			want: "node.exe",
		},
		{
			name: "defaults to process when both comm and argv empty",
			comm: "",
			argv: nil,
			want: "process",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := formatDiagnosticCommand(tc.comm, tc.argv)
			if got != tc.want {
				t.Fatalf("formatDiagnosticCommand(%q, %v) = %q, want %q", tc.comm, tc.argv, got, tc.want)
			}
			for _, leak := range []string{"sec-123", "tok-456", "Bearer", "xyz789", "topsecret", "BearerXYZ", "secret", "--client-secret"} {
				if strings.Contains(got, leak) {
					t.Fatalf("formatDiagnosticCommand leaked %q in %q", leak, got)
				}
			}
		})
	}
}

func TestClassifyProcessRoleFromArgv(t *testing.T) {
	if got := classifyProcessRoleFromArgv(100, 100, "bash", []string{"/bin/bash"}); got != "harness" {
		t.Fatalf("harness role: got %q, want harness", got)
	}
	if got := classifyProcessRoleFromArgv(101, 100, "node", []string{"/usr/bin/node", "/opt/servers/mcp-fs/index.js", "--access-token", "secret"}); got != "mcp" {
		t.Fatalf("mcp script arg role: got %q, want mcp", got)
	}
	// Secret value passed after --client-secret must NOT be mistaken for an MCP entrypoint or anything else.
	if got := classifyProcessRoleFromArgv(102, 100, "sleep", []string{"sleep", "--client-secret", "mcp-secret-value"}); got != "child" {
		t.Fatalf("flag value skipped role: got %q, want child", got)
	}
}

func TestReadSessionProcessInfoDoesNotExposeSecretArgv(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("Linux /proc/<pid>/cmdline test")
	}
	secret1 := "super-client-secret-999"
	secret2 := "tok-access-888"
	secret3 := "ghp_MyTokenVal777"
	cmd := exec.Command(
		"sh",
		"-c",
		"exec sleep 15",
		"--client-secret", secret1,
		"--access-token="+secret2,
		"--authorization", "Bearer "+secret3,
		"MY_API_TOKEN="+secret3,
	)
	if err := cmd.Start(); err != nil {
		t.Fatalf("start child: %v", err)
	}
	done := make(chan struct{})
	go func() {
		_ = cmd.Wait()
		close(done)
	}()
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
		<-done
	})

	procs := collectSessionProcessTree(cmd.Process.Pid, nil, "", "", "", "")
	if len(procs) == 0 {
		t.Fatalf("collectSessionProcessTree(%d) returned empty slice", cmd.Process.Pid)
	}
	info := procs[0]
	if strings.ContainsAny(info.Command, " \t") {
		t.Fatalf("expected fail-closed binary name only, got %q", info.Command)
	}
	for _, secret := range []string{secret1, secret2, secret3, "--client-secret", "--access-token", "--authorization", "MY_API_TOKEN"} {
		if strings.Contains(info.Command, secret) {
			t.Fatalf("diagnostic command %q leaked %q", info.Command, secret)
		}
	}
}
