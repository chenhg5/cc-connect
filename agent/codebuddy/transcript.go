package codebuddy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

// listSessions scans ~/.codebuddy/projects/<key>/*.jsonl for the workDir and
// returns one AgentSessionInfo per transcript, newest first.
func listSessions(configHome, workDir string) ([]core.AgentSessionInfo, error) {
	if configHome == "" {
		return nil, fmt.Errorf("codebuddy: cannot determine config home")
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return nil, fmt.Errorf("codebuddy: resolve work_dir: %w", err)
	}
	projectDir := findProjectDir(configHome, absWorkDir)
	if projectDir == "" {
		return nil, nil
	}

	entries, err := os.ReadDir(projectDir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, fmt.Errorf("codebuddy: read project dir: %w", err)
	}

	var sessions []core.AgentSessionInfo
	for _, entry := range entries {
		name := entry.Name()
		if entry.IsDir() || !strings.HasSuffix(name, ".jsonl") {
			continue
		}
		sessionID := strings.TrimSuffix(name, ".jsonl")
		info, err := entry.Info()
		if err != nil {
			continue
		}
		summary, msgCount := scanSessionMeta(filepath.Join(projectDir, name))
		sessions = append(sessions, core.AgentSessionInfo{
			ID:           sessionID,
			Summary:      summary,
			MessageCount: msgCount,
			ModifiedAt:   info.ModTime(),
		})
	}
	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].ModifiedAt.After(sessions[j].ModifiedAt)
	})
	return sessions, nil
}

// scanSessionMeta extracts a display title and message count without loading
// message bodies: title resolution order is custom-title > ai-title > first
// user message (same order as the Claude Code adapter).
func scanSessionMeta(path string) (string, int) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0
	}
	defer func() { _ = f.Close() }()

	sc := newLineScanner(f)
	var firstUserMessage, aiTitle, customTitle string
	var count int

	for sc.Scan() {
		var entry struct {
			Type        string          `json:"type"`
			Role        string          `json:"role"`
			AITitle     string          `json:"aiTitle"`
			CustomTitle string          `json:"customTitle"`
			Content     json.RawMessage `json:"content"`
			Message     struct {
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &entry) != nil {
			continue
		}
		switch entry.Type {
		case "ai-title":
			if entry.AITitle != "" {
				aiTitle = entry.AITitle
			}
		case "custom-title":
			if entry.CustomTitle != "" {
				customTitle = entry.CustomTitle
			}
		case "message":
			// CodeBuddy CLI writes messages as {"type":"message",
			// "role":"user","content":[...]} with role/content at the
			// top level, not {"type":"user","message":{...}}.
			if entry.Role == "user" || entry.Role == "assistant" {
				count++
				if entry.Role == "user" && firstUserMessage == "" {
					if s := extractTextContent(entry.Content); s != "" {
						firstUserMessage = s
					}
				}
			}
		case "user", "assistant":
			// Legacy Claude Code-style entries.
			count++
			if entry.Type == "user" && firstUserMessage == "" {
				if s := extractStringContent(entry.Message.Content); s != "" {
					firstUserMessage = s
				}
			}
		}
	}

	summary := customTitle
	if summary == "" {
		summary = aiTitle
	}
	if summary == "" {
		summary = firstUserMessage
	}
	summary = stripXMLTags(summary)
	summary = strings.TrimSpace(summary)
	if utf8.RuneCountInString(summary) > 40 {
		summary = string([]rune(summary)[:40]) + "..."
	}
	return summary, count
}

var xmlTagRe = regexp.MustCompile(`<[^>]+>`)

func stripXMLTags(s string) string {
	return xmlTagRe.ReplaceAllString(s, "")
}

// extractStringContent returns the plain string when raw is a JSON string.
func extractStringContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return ""
}

// extractTextContent extracts readable text from a transcript message content
// (plain string or content-block array).
func extractTextContent(raw json.RawMessage) string {
	if len(raw) == 0 {
		return ""
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	var blocks []map[string]any
	if json.Unmarshal(raw, &blocks) != nil {
		return ""
	}
	var parts []string
	for _, b := range blocks {
		if t, ok := b["type"].(string); ok && t == "text" {
			if txt, ok := b["text"].(string); ok && txt != "" {
				parts = append(parts, txt)
			}
		}
	}
	return strings.Join(parts, "\n")
}

func parseHistoryTimestamp(s string) (time.Time, error) {
	ts, err := time.Parse(time.RFC3339Nano, s)
	if err != nil {
		return time.Time{}, err
	}
	return ts.Local(), nil
}

// getSessionHistory replays user/assistant text messages from a transcript,
// skipping tool results, keepalive/status lines and internal notifications.
func getSessionHistory(configHome, workDir, sessionID string, limit int) ([]core.HistoryEntry, error) {
	if sessionID == "" {
		return nil, fmt.Errorf("codebuddy: empty session id")
	}
	if strings.ContainsAny(sessionID, "/\\") || strings.Contains(sessionID, "..") {
		return nil, fmt.Errorf("codebuddy: invalid session id %q", sessionID)
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return nil, fmt.Errorf("codebuddy: resolve work_dir: %w", err)
	}
	projectDir := findProjectDir(configHome, absWorkDir)
	if projectDir == "" {
		return nil, fmt.Errorf("codebuddy: project dir not found")
	}
	path := filepath.Join(projectDir, sessionID+".jsonl")
	f, err := os.Open(path)
	if err != nil {
		return nil, fmt.Errorf("codebuddy: open session file: %w", err)
	}
	defer func() { _ = f.Close() }()

	var entries []core.HistoryEntry
	sc := newLineScanner(f)
	for sc.Scan() {
		var raw struct {
			Type      string          `json:"type"`
			Role      string          `json:"role"`
			Timestamp string          `json:"timestamp"`
			Content   json.RawMessage `json:"content"`
			Message   struct {
				Role    string          `json:"role"`
				Content json.RawMessage `json:"content"`
			} `json:"message"`
		}
		if json.Unmarshal(sc.Bytes(), &raw) != nil {
			continue
		}
		role, content := raw.Type, raw.Message.Content
		if raw.Type == "message" {
			// CodeBuddy CLI format: role/content at the top level.
			role, content = raw.Role, raw.Content
		}
		if role != "user" && role != "assistant" {
			continue
		}
		ts, _ := parseHistoryTimestamp(raw.Timestamp)
		text := extractTextContent(content)
		if text == "" {
			continue
		}
		entries = append(entries, core.HistoryEntry{
			Role:      role,
			Content:   text,
			Timestamp: ts,
		})
	}
	if limit > 0 && len(entries) > limit {
		entries = entries[len(entries)-limit:]
	}
	return entries, nil
}

// deleteSession removes a transcript file after path-safety validation.
func deleteSession(configHome, workDir, sessionID string) error {
	if sessionID == "" {
		return fmt.Errorf("codebuddy: empty session id")
	}
	if strings.ContainsAny(sessionID, "/\\") || strings.Contains(sessionID, "..") {
		return fmt.Errorf("codebuddy: invalid session id %q", sessionID)
	}
	absWorkDir, err := filepath.Abs(workDir)
	if err != nil {
		return fmt.Errorf("codebuddy: resolve work_dir: %w", err)
	}
	projectDir := findProjectDir(configHome, absWorkDir)
	if projectDir == "" {
		return fmt.Errorf("session not found")
	}
	path := filepath.Join(projectDir, sessionID+".jsonl")
	// Defense in depth: the resolved file must live under projectDir.
	if filepath.Dir(path) != projectDir {
		return fmt.Errorf("codebuddy: refusing to delete outside project dir")
	}
	if _, err := os.Stat(path); os.IsNotExist(err) {
		return fmt.Errorf("session file not found: %s", sessionID)
	}
	return os.Remove(path)
}

// recoverUsageFromTranscript scans the transcript tail for the last per-call
// usage snapshot (same policy as the Claude Code adapter: never use the
// result event's aggregate for the context indicator).
func recoverUsageFromTranscript(path string, override int) *core.ContextUsage {
	if path == "" {
		return nil
	}
	return tailUsageFromTranscript(path, transcriptRecoveryWindow, override)
}

// tailUsageFromTranscript reads the trailing windowBytes of the transcript
// and returns the most recent assistant per-call usage snapshot.
func tailUsageFromTranscript(path string, windowBytes int64, override int) *core.ContextUsage {
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return nil
	}
	size := st.Size()
	if size > windowBytes {
		if _, err := f.Seek(size-windowBytes, io.SeekStart); err != nil {
			return nil
		}
		// Skip the (likely partial) first line after seeking.
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		sc.Scan() // discard the partial first line
		var last *core.ContextUsage
		for sc.Scan() {
			if u := usageFromTranscriptLine(sc.Bytes(), override); u != nil {
				last = u
			}
		}
		return last
	}

	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var last *core.ContextUsage
	for sc.Scan() {
		if u := usageFromTranscriptLine(sc.Bytes(), override); u != nil {
			last = u
		}
	}
	return last
}

// usageFromTranscriptLine parses one transcript line and returns the exact
// prompt size it records (input + cache_creation + cache_read), or nil.
func usageFromTranscriptLine(line []byte, override int) *core.ContextUsage {
	if len(line) == 0 || !bytes.Contains(line, []byte(`"usage"`)) {
		return nil
	}
	var raw struct {
		Type    string `json:"type"`
		Message struct {
			Usage map[string]any `json:"usage"`
		} `json:"message"`
	}
	if json.Unmarshal(line, &raw) != nil {
		return nil
	}
	if raw.Type != "assistant" || raw.Message.Usage == nil {
		return nil
	}
	input, _, cc, cr := parseUsage(raw.Message.Usage)
	// CB input_tokens is the full prompt size (cache prefix included), unlike
	// Anthropic's disjoint counters. Adding cc/cr would double-count and
	// inflate the context percentage. Raw counters remain for display only.
	used := input
	if used <= 0 {
		return nil
	}
	return &core.ContextUsage{
		UsedTokens:               used,
		TotalTokens:              used,
		InputTokens:              input,
		CachedInputTokens:        cr,
		CacheCreationInputTokens: cc,
		ContextWindow:            defaultContextWindow(""),
	}
}

// compactSummaryFromTranscript recovers the latest compaction summary and its
// post-compaction context size from a CodeBuddy transcript. Newer CLI versions
// emit the summary as a synthetic user message (<cb_summary>) with no model
// turn, so no assistant usage event is available when the result arrives.
func compactSummaryFromTranscript(path string) (string, int) {
	if path == "" {
		return "", 0
	}
	f, err := os.Open(path)
	if err != nil {
		return "", 0
	}
	defer func() { _ = f.Close() }()

	st, err := f.Stat()
	if err != nil {
		return "", 0
	}
	if st.Size() > transcriptRecoveryWindow {
		if _, err := f.Seek(st.Size()-transcriptRecoveryWindow, io.SeekStart); err != nil {
			return "", 0
		}
	}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var summary string
	var tokens int
	for sc.Scan() {
		line := sc.Bytes()
		if !bytes.Contains(line, []byte("cb_summary")) && !bytes.Contains(line, []byte("conversation_history_summary")) {
			continue
		}
		var raw struct {
			Content []struct {
				Text string `json:"text"`
			} `json:"content"`
			ProviderData struct {
				ContextTokens float64 `json:"contextTokens"`
			} `json:"providerData"`
		}
		if json.Unmarshal(line, &raw) != nil {
			continue
		}
		for _, item := range raw.Content {
			if text := compactSummaryFromContent(item.Text); text != "" {
				summary = text
				tokens = int(raw.ProviderData.ContextTokens)
			}
		}
	}
	return summary, tokens
}
