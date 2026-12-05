package core

import (
	"regexp"
	"strings"
)

// ANSI/OSC escape sequences emitted by CLIs and shell tools. Card payloads and
// the process attachment are rendered as markdown/plain text, so terminal
// colour codes would otherwise show up as garbage (or break a code fence).
var ansiEscapeRE = regexp.MustCompile(`\x1b\[[0-9;?]*[ -/]*[@-~]|\x1b\][^\x07]*\x07|\x1b[@-_]`)

// Header-style credentials: mask the whole value (Basic/Bearer or a cookie
// string with semicolons), which the non-space KV rule below would truncate.
var authHeaderRE = regexp.MustCompile(`(?i)(authorization\s*[:=]\s*)([^\n]+)`)
var cookieHeaderRE = regexp.MustCompile(`(?i)((?:set-)?cookie\s*[:=]\s*)([^\n]+)`)

// key=value / key: value credentials, including JSON-style quoted keys.
// Only the value is masked; the key stays readable so the process log still
// shows which secret was involved.
var secretKVRE = regexp.MustCompile(`(?i)("?)(\b(?:password|passwd|pwd|token|refresh[_-]?token|access[_-]?token|auth[_-]?token|id[_-]?token|secret|api[_-]?key|access[_-]?key|app[_-]?secret|client[_-]?secret|session[_-]?id)\b)("?)(\s*[:=]\s*)("[^"]*"|'[^']*'|[^\s,;]+)`)

// Credentials passed as command-line flags (--token xxx, --api-key=xxx, ...).
var secretFlagRE = regexp.MustCompile(`(?i)(--(?:api-key|api_key|apikey|token|secret|password|app-secret|client-secret)(?:\s+|=))("[^"]*"|'[^']*'|[^\s,;]+)`)

var (
	// Common provider token shapes. Keep the prefixes narrow: a false positive
	// hides real troubleshooting data, so only well-known credential formats
	// are masked.
	skTokenRE     = regexp.MustCompile(`\bsk-[A-Za-z0-9_-]{16,}\b`)
	cloudKeyRE    = regexp.MustCompile(`\b(?:AKID|LTAI|AKIA)[A-Za-z0-9]{10,}\b`)
	gitTokenRE    = regexp.MustCompile(`\b(?:gh[pousr]_[A-Za-z0-9]{20,}|xox[abprs]-[A-Za-z0-9-]{10,})\b`)
	bearerTokenRE = regexp.MustCompile(`(?i)\bBearer\s+[A-Za-z0-9._\-]{12,}`)
	privateKeyRE  = regexp.MustCompile(`(?s)-----BEGIN [^\n-]*PRIVATE KEY-----.*?-----END [^\n-]*PRIVATE KEY-----`)
)

// StripANSI removes terminal escape sequences from tool output.
func StripANSI(s string) string {
	if s == "" {
		return s
	}
	return ansiEscapeRE.ReplaceAllString(s, "")
}

// RedactSecrets masks well-known credential shapes in free-form tool output.
// It is deliberately conservative: names such as password/token stay visible
// so the process log remains useful for troubleshooting.
func RedactSecrets(s string) string {
	if s == "" {
		return s
	}
	s = privateKeyRE.ReplaceAllString(s, "[PRIVATE KEY REDACTED]")
	// Headers first: a Bearer/Basic token or a multi-part cookie string would
	// otherwise survive a non-space key/value rule.
	s = bearerTokenRE.ReplaceAllString(s, "Bearer ***")
	s = authHeaderRE.ReplaceAllString(s, `${1}***`)
	s = cookieHeaderRE.ReplaceAllString(s, `${1}***`)
	s = secretKVRE.ReplaceAllString(s, `${1}${2}${3}${4}***`)
	s = secretFlagRE.ReplaceAllString(s, `${1}***`)
	s = skTokenRE.ReplaceAllString(s, "sk-***")
	s = cloudKeyRE.ReplaceAllString(s, "***")
	s = gitTokenRE.ReplaceAllString(s, "***")
	return s
}

// SanitizeToolOutput prepares raw tool output for the card and the process
// attachment: strip terminal escapes, then mask credentials.
func SanitizeToolOutput(s string) string {
	return RedactSecrets(StripANSI(s))
}

// FirstOutputLine returns the first non-empty line of a tool result, with
// surrounding whitespace trimmed. It is the concise card summary.
func FirstOutputLine(s string) string {
	for _, line := range strings.Split(s, "\n") {
		line = strings.TrimSpace(strings.TrimRight(line, "\r"))
		if line != "" {
			return line
		}
	}
	return ""
}
