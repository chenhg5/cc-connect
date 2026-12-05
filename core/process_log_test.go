package core

import (
	"os"
	"strings"
	"testing"
	"time"
)

func TestProcessRecorderMarkdown(t *testing.T) {
	r := newProcessRecorder(time.Now().Add(-3 * time.Second))
	r.AddThinking("先确认工具结果链路。\n第二行不展示在卡片")
	r.AddText("我准备执行命令。")
	r.AddToolUse("Bash", "node scripts/check.js --token=secret-value")
	r.AddToolResult("Bash", "line1\nline2\n```\npassword=abc", true)
	r.FlushText()

	if !r.HasToolActivity() {
		t.Fatal("want tool activity")
	}
	md := string(r.Markdown("feishu:test"))
	for _, want := range []string{
		"# cc-connect 排查过程",
		"✦ 思考",
		"先确认工具结果链路。",
		"🔧 Bash",
		"node scripts/check.js --token=***",
		"✅",
		"line1",
		"password=***",
	} {
		if !strings.Contains(md, want) {
			t.Errorf("markdown missing %q:\n%s", want, md)
		}
	}
	// The tool output contains a triple backtick; the fence must be longer so
	// markdown rendering does not terminate early.
	if !strings.Contains(md, "````") {
		t.Errorf("want a fence longer than the backticks inside the output:\n%s", md)
	}
}

func TestProcessRecorderNoToolActivityForTextOnly(t *testing.T) {
	r := newProcessRecorder(time.Now())
	r.AddText("just an answer")
	r.FlushText()
	if r.HasToolActivity() {
		t.Fatal("text-only turn must not produce an attachment")
	}
}

func TestProcessRecorderCapsAndRedactsThinking(t *testing.T) {
	r := newProcessRecorder(time.Now())
	r.AddThinking("password=abc\n" + strings.Repeat("长", maxProcessEntryRunes+10))
	r.FlushText()
	md := string(r.Markdown("s"))
	if strings.Contains(md, "password=abc") {
		t.Fatal("thinking must be redacted")
	}
	if !strings.Contains(md, "password=***") {
		t.Fatal("redacted marker missing")
	}
	if len([]rune(md)) > maxProcessEntryRunes+2000 {
		t.Fatalf("entry cap not applied: %d runes", len([]rune(md)))
	}
}

func TestProcessRecorderWriteFile(t *testing.T) {
	r := newProcessRecorder(time.Now())
	r.AddToolUse("Bash", "echo hi")
	r.AddToolResult("Bash", "hi", true)
	path, data, err := r.WriteFile("feishu:test")
	if err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	defer os.Remove(path)
	if len(data) == 0 {
		t.Fatal("empty attachment")
	}
	onDisk, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read back: %v", err)
	}
	if string(onDisk) != string(data) {
		t.Fatal("file contents differ from returned data")
	}
}
