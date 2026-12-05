package core

import (
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
	"unicode/utf8"
)

const (
	// maxProcessEntryRunes caps one thinking block or tool result in the
	// attachment. The card only shows a one-line digest, so this bound exists
	// to keep one runaway command from dominating the file.
	maxProcessEntryRunes = 20000
	// maxProcessTotalRunes bounds the whole attachment (roughly 600KB of CJK
	// text; long investigations stay comfortably below it).
	maxProcessTotalRunes = 200000
)

type processEntryKind string

const (
	processKindText     processEntryKind = "text"
	processKindThinking processEntryKind = "thinking"
	processKindTool     processEntryKind = "tool"
	processKindResult   processEntryKind = "result"
)

type processEntry struct {
	at      time.Duration
	kind    processEntryKind
	name    string
	detail  string // assistant text, thinking text, or tool input
	output  string // tool result
	ok      bool
	omitted bool
}

// processRecorder captures the full turn (thinking, tool calls, tool output,
// assistant text) for the markdown attachment. It never renders to the card:
// the card keeps only concise digests, so this buffer can be generous without
// risking the Feishu payload limit.
type processRecorder struct {
	started   time.Time
	entries   []processEntry
	textBuf   strings.Builder
	total     int // runes across entry bodies
	truncated bool
}

func newProcessRecorder(started time.Time) *processRecorder {
	return &processRecorder{started: started}
}

func (r *processRecorder) AddText(delta string) {
	if r == nil || delta == "" {
		return
	}
	r.textBuf.WriteString(delta)
}

func (r *processRecorder) AddThinking(text string) {
	if r == nil {
		return
	}
	r.FlushText()
	r.add(processEntry{kind: processKindThinking, detail: text})
}

func (r *processRecorder) AddToolUse(name, input string) {
	if r == nil {
		return
	}
	r.FlushText()
	r.add(processEntry{kind: processKindTool, name: name, detail: input})
}

func (r *processRecorder) AddToolResult(name, output string, ok bool) {
	if r == nil {
		return
	}
	r.add(processEntry{kind: processKindResult, name: name, output: output, ok: ok})
}

// FlushText folds the accumulated assistant text (including stream deltas)
// into one entry. Called before every non-text event and at turn end.
func (r *processRecorder) FlushText() {
	if r == nil || r.textBuf.Len() == 0 {
		return
	}
	text := r.textBuf.String()
	r.textBuf.Reset()
	if strings.TrimSpace(text) == "" {
		return
	}
	r.add(processEntry{kind: processKindText, detail: text})
}

func (r *processRecorder) add(e processEntry) {
	if r == nil {
		return
	}
	e.at = time.Since(r.started)
	e.detail = RedactSecrets(StripANSI(e.detail))
	e.output = RedactSecrets(StripANSI(e.output))
	bodyRunes := utf8.RuneCountInString(e.detail) + utf8.RuneCountInString(e.output)
	if r.total+bodyRunes > maxProcessTotalRunes {
		e.omitted = true
		e.detail, e.output = "", ""
		r.truncated = true
	} else {
		r.total += bodyRunes
	}
	e.detail = truncateIf(e.detail, maxProcessEntryRunes)
	e.output = truncateIf(e.output, maxProcessEntryRunes)
	r.entries = append(r.entries, e)
}

// HasToolActivity reports whether the turn contains thinking or tool work.
// Plain Q&A turns (text only) do not need a process attachment.
func (r *processRecorder) HasToolActivity() bool {
	if r == nil {
		return false
	}
	for _, e := range r.entries {
		switch e.kind {
		case processKindThinking, processKindTool, processKindResult:
			return true
		}
	}
	return false
}

// Markdown renders the transcript. The caller normally calls FlushText first.
func (r *processRecorder) Markdown(sessionKey string) []byte {
	if r == nil {
		return nil
	}
	var b strings.Builder
	b.WriteString("# cc-connect 排查过程\n\n")
	fmt.Fprintf(&b, "- 会话：%s\n", sessionKey)
	fmt.Fprintf(&b, "- 开始：%s\n", r.started.Format("2006-01-02 15:04:05"))
	fmt.Fprintf(&b, "- 用时：%s\n", time.Since(r.started).Round(time.Second))
	b.WriteString("- 说明：卡片仅展示摘要，本文件为完整思考、工具调用与输出。\n")
	if r.truncated {
		b.WriteString("- 注意：内容达到大小上限，后续部分已省略。\n")
	}
	b.WriteString("\n## 时间线\n\n")
	for _, e := range r.entries {
		stamp := formatCardElapsed(e.at)
		switch e.kind {
		case processKindText:
			fmt.Fprintf(&b, "### [%s] 💬 输出\n\n", stamp)
			if e.omitted {
				b.WriteString("（内容过大，已省略）\n\n")
			} else {
				b.WriteString(e.detail)
				b.WriteString("\n\n")
			}
		case processKindThinking:
			fmt.Fprintf(&b, "### [%s] 🧠 思考\n\n", stamp)
			if e.omitted {
				b.WriteString("（内容过大，已省略）\n\n")
			} else {
				b.WriteString(e.detail)
				b.WriteString("\n\n")
			}
		case processKindTool:
			fmt.Fprintf(&b, "### [%s] 🔧 %s\n\n", stamp, e.name)
			if e.omitted {
				b.WriteString("（内容过大，已省略）\n\n")
			} else {
				fence := mdFence(e.detail)
				fmt.Fprintf(&b, "**输入**\n%s\n%s\n%s\n\n", fence, e.detail, fence)
			}
		case processKindResult:
			icon := "✅"
			if !e.ok {
				icon = "❌"
			}
			if e.name != "" {
				fmt.Fprintf(&b, "**%s 输出 %s**\n\n", e.name, icon)
			} else {
				fmt.Fprintf(&b, "**输出 %s**\n\n", icon)
			}
			if e.omitted {
				b.WriteString("（内容过大，已省略）\n\n")
			} else if strings.TrimSpace(e.output) == "" {
				b.WriteString("（无输出）\n\n")
			} else {
				fence := mdFence(e.output)
				fmt.Fprintf(&b, "%s\n%s\n%s\n\n", fence, e.output, fence)
			}
		}
	}
	return []byte(b.String())
}

// WriteFile writes the transcript under the OS temp dir. The engine sends it
// as a file attachment; no card payload carries its contents.
func (r *processRecorder) WriteFile(sessionKey string) (string, []byte, error) {
	if r == nil {
		return "", nil, fmt.Errorf("nil process recorder")
	}
	r.FlushText()
	data := r.Markdown(sessionKey)
	if len(data) == 0 {
		return "", nil, fmt.Errorf("empty process transcript")
	}
	// A short session hash keeps concurrent turns from overwriting each
	// other's file when they finish in the same second.
	sum := sha256.Sum256([]byte(sessionKey))
	name := fmt.Sprintf("cc-connect-process-%x-%s.md", sum[:4], time.Now().Format("20060102_150405"))
	path := filepath.Join(os.TempDir(), name)
	if err := os.WriteFile(path, data, 0o600); err != nil {
		return "", nil, fmt.Errorf("write process transcript %s: %w", path, err)
	}
	return path, data, nil
}

// mdFence returns a backtick fence longer than any run inside s, so tool
// output containing ``` cannot terminate the fence early.
func mdFence(s string) string {
	longest, run := 2, 0
	for _, r := range s {
		if r == '`' {
			run++
			if run > longest {
				longest = run
			}
		} else {
			run = 0
		}
	}
	return strings.Repeat("`", longest+1)
}
