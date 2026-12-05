package core

import (
	"strings"
	"testing"
)

func TestStripANSI(t *testing.T) {
	in := "\x1b[31merror\x1b[0m: \x1b[1mboom\x1b[0m"
	if got := StripANSI(in); got != "error: boom" {
		t.Fatalf("StripANSI = %q, want plain text", got)
	}
}

func TestRedactSecrets(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{"kv password", "password=hunter2", "password=***"},
		{"kv token quoting", `token: "abc123"`, `token: ***`},
		{"bearer", "Authorization: Bearer abcdefghijklmnop", "Authorization: ***"},
		{"cookie", "Cookie: sessionid=abc123", "Cookie: ***"},
		{"refresh token", `"refresh_token": "rt-abc"`, `"refresh_token": ***`},
		{"sk token", "key sk-abcdefghijklmnopqrstuvwxyz", "key sk-***"},
		{"flag", "node x.js --token=supersecret", "node x.js --token=***"},
		{"private key", "-----BEGIN RSA PRIVATE KEY-----\nMIIE\n-----END RSA PRIVATE KEY-----", "[PRIVATE KEY REDACTED]"},
	}
	for _, c := range cases {
		if got := RedactSecrets(c.in); !strings.Contains(got, c.want) {
			t.Errorf("%s: RedactSecrets(%q) = %q, want substring %q", c.name, c.in, got, c.want)
		}
	}
	// A normal word containing "token" must not be mangled.
	if got := RedactSecrets("tokenizer initialized"); got != "tokenizer initialized" {
		t.Fatalf("false positive: %q", got)
	}
}

func TestSanitizeToolOutput(t *testing.T) {
	in := "\x1b[32mOK\x1b[0m password=abc"
	if got := SanitizeToolOutput(in); got != "OK password=***" {
		t.Fatalf("SanitizeToolOutput = %q", got)
	}
}

func TestFirstOutputLine(t *testing.T) {
	if got := FirstOutputLine("\n\n  first line  \nsecond"); got != "first line" {
		t.Fatalf("FirstOutputLine = %q, want first non-empty trimmed line", got)
	}
	if got := FirstOutputLine("\n \n"); got != "" {
		t.Fatalf("FirstOutputLine = %q, want empty", got)
	}
}
