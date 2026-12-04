package feishu

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// TestDeliverableFileContents covers the CC_DELIVER_FILE token extraction used
// by AfterReply to auto-deliver script-produced payloads to Feishu. It is a pure
// helper (no network), so a minimal Platform is sufficient.
func TestDeliverableFileContents(t *testing.T) {
	p := &Platform{platformName: "feishu"}

	t.Run("reads temp file and returns content", func(t *testing.T) {
		f, err := os.CreateTemp("", "cc-deliver-*.md")
		if err != nil {
			t.Fatalf("create temp: %v", err)
		}
		want := "# 根因分析\n\n测试内容"
		if _, err := f.WriteString(want); err != nil {
			t.Fatalf("write: %v", err)
		}
		f.Close()
		path := f.Name()
		defer os.Remove(path) // no-op if already removed by delivery

		got := p.deliverableFileContents("正文一行 CC_DELIVER_FILE=" + path + " 结尾")
		if len(got) != 1 {
			t.Fatalf("expected 1 deliverable, got %d", len(got))
		}
		if got[0] != want {
			t.Fatalf("content mismatch: got %q want %q", got[0], want)
		}
		if _, err := os.Stat(path); err == nil {
			t.Fatalf("temp file should have been removed after delivery")
		}
	})

	t.Run("rejects path outside temp dir", func(t *testing.T) {
		got := p.deliverableFileContents("CC_DELIVER_FILE=/etc/passwd")
		if len(got) != 0 {
			t.Fatalf("expected 0 deliverables for /etc/passwd, got %d", len(got))
		}
	})

	t.Run("accepts fixed /tmp root (knowledge-write convention)", func(t *testing.T) {
		dir, err := os.MkdirTemp("/tmp", "cc-deliver-")
		if err != nil {
			t.Fatalf("mkdir /tmp: %v", err)
		}
		defer os.RemoveAll(dir)
		f := dir + "/content.md"
		if err := os.WriteFile(f, []byte("hello"), 0o644); err != nil {
			t.Fatalf("write: %v", err)
		}
		got := p.deliverableFileContents("CC_DELIVER_FILE=" + f)
		if len(got) != 1 || got[0] != "hello" {
			t.Fatalf("expected /tmp path accepted, got %d (%q)", len(got), got)
		}
	})

	t.Run("rejects relative path", func(t *testing.T) {
		got := p.deliverableFileContents("CC_DELIVER_FILE=foo.md")
		if len(got) != 0 {
			t.Fatalf("expected 0 deliverables for relative path, got %d", len(got))
		}
	})

	t.Run("no token returns empty", func(t *testing.T) {
		got := p.deliverableFileContents("普通正文，没有 token")
		if len(got) != 0 {
			t.Fatalf("expected 0 deliverables, got %d", len(got))
		}
	})

	t.Run("multiple tokens", func(t *testing.T) {
		f1, _ := os.CreateTemp("", "cc-deliver-*.md")
		f2, _ := os.CreateTemp("", "cc-deliver-*.md")
		f1.WriteString("A")
		f2.WriteString("B")
		f1.Close()
		f2.Close()
		p1, p2 := f1.Name(), f2.Name()
		defer os.Remove(p1)
		defer os.Remove(p2)

		got := p.deliverableFileContents("x CC_DELIVER_FILE=" + p1 + " y CC_DELIVER_FILE=" + p2)
		if len(got) != 2 {
			t.Fatalf("expected 2 deliverables, got %d", len(got))
		}
	})

	t.Run("root-cause typed token", func(t *testing.T) {
		f, _ := os.CreateTemp("", "cc-deliver-*.md")
		f.WriteString("RC")
		f.Close()
		defer os.Remove(f.Name())
		got := p.deliverableFileContents("CC_DELIVER_FILE_ROOT_CAUSE=" + f.Name())
		if len(got) != 1 || got[0] != "RC" {
			t.Fatalf("expected root-cause token accepted, got %d (%q)", len(got), got)
		}
	})

	t.Run("alert-summary typed token", func(t *testing.T) {
		f, _ := os.CreateTemp("", "cc-deliver-*.md")
		f.WriteString("AS")
		f.Close()
		defer os.Remove(f.Name())
		got := p.deliverableFileContents("CC_DELIVER_FILE_ALERT_SUMMARY=" + f.Name())
		if len(got) != 1 || got[0] != "AS" {
			t.Fatalf("expected alert-summary token accepted, got %d (%q)", len(got), got)
		}
	})

	t.Run("typed tokens keep their prefix for delivery-shape decisions", func(t *testing.T) {
		fA, _ := os.CreateTemp("", "cc-deliver-*.md")
		fR, _ := os.CreateTemp("", "cc-deliver-*.md")
		fG, _ := os.CreateTemp("", "cc-deliver-*.md")
		fA.WriteString("A")
		fR.WriteString("R")
		fG.WriteString("G")
		fA.Close()
		fR.Close()
		fG.Close()
		defer os.Remove(fA.Name())
		defer os.Remove(fR.Name())
		defer os.Remove(fG.Name())
		content := "CC_DELIVER_FILE_ALERT_SUMMARY=" + fA.Name() + "\nCC_DELIVER_FILE_ROOT_CAUSE=" + fR.Name() + "\nCC_DELIVER_FILE=" + fG.Name()
		files := p.deliverableFiles(content)
		if len(files) != 3 {
			t.Fatalf("expected 3 deliverables, got %d", len(files))
		}
		wantPrefixes := []string{deliverPrefixAlertSummary, deliverPrefixRootCause, deliverPrefixGeneric}
		for i, want := range wantPrefixes {
			if files[i].prefix != want {
				t.Fatalf("deliverable %d prefix = %q, want %q", i, files[i].prefix, want)
			}
		}
	})

	t.Run("mixed typed tokens in one line preserve document order", func(t *testing.T) {
		fA, _ := os.CreateTemp("", "cc-deliver-*.md")
		fR, _ := os.CreateTemp("", "cc-deliver-*.md")
		fA.WriteString("A")
		fR.WriteString("R")
		fA.Close()
		fR.Close()
		defer os.Remove(fA.Name())
		defer os.Remove(fR.Name())
		// alert-summary 先出现，root-cause 后出现 → 期望按文档顺序 [A, R]
		got := p.deliverableFileContents("x CC_DELIVER_FILE_ALERT_SUMMARY=" + fA.Name() + " y CC_DELIVER_FILE_ROOT_CAUSE=" + fR.Name())
		if len(got) != 2 || got[0] != "A" || got[1] != "R" {
			t.Fatalf("expected 2 deliverables in document order [A,R], got %d (%q)", len(got), got)
		}
	})
}

// TestStripInternalTags verifies the AI-internal-tag blacklist removes forbidden
// markers while leaving legitimate Feishu content (e.g. <font>/<at>) untouched —
// i.e. it must not误伤 real output.
func TestStripInternalTags(t *testing.T) {
	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "think block removed",
			in:   "结论：已恢复\n<think>我在想根因是 Redis 超时</think>\n详情见下",
			want: "结论：已恢复\n\n详情见下",
		},
		{
			name: "think fragments removed",
			in:   "a</think>b</think_never_used_xxx>c<think class='x'>d",
			want: "abcd",
		},
		{
			name: "conversation-history-summary block removed",
			in:   "x<conversation-history-summary>old ctx</conversation-history-summary>y",
			want: "xy",
		},
		{
			name: "wrapper markers lines removed, inner kept",
			in:   "<--- 以下整块原样贴入正文（自我进化步骤·严禁手写替代）--->\n可复用知识内容\n<--- 原样贴入正文结束 --->",
			want: "可复用知识内容",
		},
		{
			name: "wrapper markers with missing brackets removed",
			in:   "<--- 以下整块原样贴入正文（自我进化步骤·严禁手写替代）---\n可复用知识内容\n--- 原样贴入正文结束 ---",
			want: "可复用知识内容",
		},
		{
			name: "prose glued to wrapper marker kept",
			in:   "前文<--- 原样贴入正文结束 --->后文",
			want: "前文后文",
		},
		{
			name: "script-process hint removed",
			in:   "结论（格式已通过 feishu-markdown-fix.js 修复）已生成",
			want: "结论已生成",
		},
		{
			name: "legit font/at untouched (no误伤)",
			in:   "**结论**: <font color='red'>**当前仍异常**</font> @<at user_id=\"u123\">张三</at>",
			want: "**结论**: <font color='red'>**当前仍异常**</font> @<at user_id=\"u123\">张三</at>",
		},
		{
			name: "mixed: think + legit font kept",
			in:   "<think>secret</think>**结论**: <font color='green'>**已恢复**</font>",
			want: "**结论**: <font color='green'>**已恢复**</font>",
		},
		{
			name: "new-format wrapper kept inner + KNOWLEDGE_CACHE_DIR",
			in: "<--- 以下整块原样贴入正文（自我进化步骤·严禁手写替代）--->\n" +
				"可复用知识：Redis 连接池耗尽导致查询超时\n" +
				"KNOWLEDGE_CACHE_DIR=/tmp/knowledge-write-AbC123\n" +
				"<--- 原样贴入正文结束 --->",
			want: "可复用知识：Redis 连接池耗尽导致查询超时\n" +
				"KNOWLEDGE_CACHE_DIR=/tmp/knowledge-write-AbC123",
		},
		{
			name: "mixed: think + new-format wrapper + legit font kept",
			in: "<think>根因是 Redis</think>**结论**: <font color='red'>**当前仍异常**</font>\n" +
				"<--- 以下整块原样贴入正文（自我进化步骤·严禁手写替代）--->\n" +
				"内部可复用知识\n" +
				"<--- 原样贴入正文结束 --->",
			want: "**结论**: <font color='red'>**当前仍异常**</font>\n" +
				"内部可复用知识",
		},
		{
			name: "markdown table separator survives",
			in:   "| 项目 | 内容 |\n|------|------|\n| **告警指标** | preSell_pay_monitor |",
			want: "| 项目 | 内容 |\n|------|------|\n| **告警指标** | preSell_pay_monitor |",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := stripInternalTags(c.in)
			if got != c.want {
				t.Fatalf("stripInternalTags mismatch:\n got %q\nwant %q", got, c.want)
			}
		})
	}
}

// TestKnowledgeConfirmCardTokenRe locks the fix for the "card never pops" bug:
// when the agent echoes `KNOWLEDGE_CACHE_DIR=/tmp/x`这是说明, the capture group
// must stop at the closing backtick and NOT swallow it (or the trailing Chinese)
// into the path, otherwise os.Stat fails and the §8.2 gate silently skips the card.
func TestKnowledgeConfirmCardTokenRe(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string // expected clean capture; "" means no match
	}{
		{
			name: "backtick-wrapped with trailing Chinese",
			body: "`KNOWLEDGE_CACHE_DIR=/tmp/kb_cache_abc`这是结论说明",
			want: "/tmp/kb_cache_abc",
		},
		{
			name: "single-quote wrapped with trailing Chinese",
			body: "KNOWLEDGE_CACHE_DIR='/tmp/kb_cache_abc'这是结论说明",
			want: "/tmp/kb_cache_abc",
		},
		{
			name: "double-quote wrapped with trailing Chinese",
			body: `KNOWLEDGE_CACHE_DIR="/tmp/kb_cache_abc"这是结论说明`,
			want: "/tmp/kb_cache_abc",
		},
		{
			name: "plain path separated by space from Chinese",
			body: "KNOWLEDGE_CACHE_DIR=/tmp/kb_cache_abc 这是结论说明",
			want: "/tmp/kb_cache_abc",
		},
		{
			name: "no delimiter, path directly followed by Chinese",
			body: "KNOWLEDGE_CACHE_DIR=/tmp/kb_cache_abc这是结论说明",
			want: "/tmp/kb_cache_abc",
		},
		{
			name: "no token",
			body: "普通正文，没有 token",
			want: "",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			m := knowledgeCardTokenRe.FindStringSubmatch(c.body)
			if c.want == "" {
				if m != nil {
					t.Fatalf("expected no match, got %q", m[1])
				}
				return
			}
			if m == nil {
				t.Fatalf("expected match, got none")
			}
			got := strings.Trim(m[1], "\"`'")
			if got != c.want {
				t.Fatalf("path polluted: got %q want %q", got, c.want)
			}
		})
	}
}

func TestKnowledgeCacheDirSkipsCodeAndMidLineMentions(t *testing.T) {
	cases := []struct {
		name string
		body string
		want string
	}{
		{"plain line-start token", "答案\nKNOWLEDGE_CACHE_DIR=/tmp/knowledge-write-abc\n更多", "/tmp/knowledge-write-abc"},
		{"quoted path", "KNOWLEDGE_CACHE_DIR='/tmp/knowledge-write-abc'这是说明", "/tmp/knowledge-write-abc"},
		{"inline code mention", "说明 `KNOWLEDGE_CACHE_DIR=/tmp/knowledge-write-abc` 的用法", ""},
		{"fenced code mention", "```\nKNOWLEDGE_CACHE_DIR=/tmp/knowledge-write-abc\n```", ""},
		{"mid-line mention", "路径 KNOWLEDGE_CACHE_DIR=/tmp/knowledge-write-abc 结束", ""},
		{"root path captured, later rejected by the dir guard", "KNOWLEDGE_CACHE_DIR=/", "/"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			if got := knowledgeCacheDir(c.body); got != c.want {
				t.Fatalf("knowledgeCacheDir(%q) = %q, want %q", c.body, got, c.want)
			}
		})
	}
	if isKnowledgeStagingDir("/") {
		t.Fatal("root dir must not be treated as a knowledge staging dir")
	}
	if !isKnowledgeStagingDir("/tmp/knowledge-write-abc") {
		t.Fatal("knowledge-write-* dir must be accepted")
	}
}

func TestExtractRootCause(t *testing.T) {
	f, err := os.CreateTemp("", "cc-rootcause-*.md")
	if err != nil {
		t.Fatalf("create temp: %v", err)
	}
	path := f.Name()
	if _, err := f.WriteString("## 根因分析\n\n链路：消费侧未排队"); err != nil {
		t.Fatalf("write temp: %v", err)
	}
	_ = f.Close()

	root, remaining := extractRootCause("过程\nCC_DELIVER_FILE_ROOT_CAUSE=" + path + "\nCC_DELIVER_FILE_ALERT_SUMMARY=" + filepath.Join(os.TempDir(), "none.md"))
	if root == "" || !strings.Contains(root, "链路") {
		t.Fatalf("root cause = %q, want payload", root)
	}
	if strings.Contains(remaining, "ROOT_CAUSE=") {
		t.Fatalf("remaining still has the root-cause token: %q", remaining)
	}
	if !strings.Contains(remaining, "ALERT_SUMMARY=") {
		t.Fatalf("remaining lost the other deliverable token: %q", remaining)
	}
	if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
		t.Fatalf("root-cause temp file was not cleaned: %v", statErr)
	}
}

func TestTrimRootCauseTitle(t *testing.T) {
	got := trimRootCauseTitle("## 根因分析\n\n链路：消费侧未排队")
	if strings.Contains(got, "## 根因分析") {
		t.Fatalf("title = %q, want the duplicated heading removed", got)
	}
	if !strings.Contains(got, "链路") {
		t.Fatalf("title = %q, lost the payload", got)
	}
}

func TestBuildRootCauseCardReusesMainCardFooter(t *testing.T) {
	card := buildRootCauseCard("body", "模型 · ctx · 用时 9:00")
	if card.Header == nil || card.Header.Title != "🎯 根因分析报告" {
		t.Fatalf("header = %#v, want 🎯 根因分析报告", card.Header)
	}
	if len(card.Elements) != 2 {
		t.Fatalf("elements = %d, want markdown + footer", len(card.Elements))
	}
	footer, ok := card.Elements[1].(core.CardFooter)
	if !ok || footer.Text != "模型 · ctx · 用时 9:00" {
		t.Fatalf("footer = %#v, want the main card footer text", card.Elements[1])
	}

	empty := buildRootCauseCard("body", "  ")
	if len(empty.Elements) != 1 {
		t.Fatalf("empty footer must not add an element: %#v", empty.Elements)
	}
}

func TestBuildAlertSummaryCard(t *testing.T) {
	card := buildAlertSummaryCard("body", "模型 · ctx · 用时 9:00")
	if card.Header == nil || card.Header.Title != "📋 告警处理总结" {
		t.Fatalf("header = %#v, want 📋 告警处理总结", card.Header)
	}
	if card.Version != "2.0" {
		t.Fatalf("version = %q, want 2.0", card.Version)
	}
	if len(card.Elements) != 2 {
		t.Fatalf("elements = %d, want markdown + footer", len(card.Elements))
	}
	footer, ok := card.Elements[1].(core.CardFooter)
	if !ok || footer.Text != "模型 · ctx · 用时 9:00" {
		t.Fatalf("footer = %#v, want the main card footer text", card.Elements[1])
	}

	empty := buildAlertSummaryCard("body", "  ")
	if len(empty.Elements) != 1 {
		t.Fatalf("empty footer must not add an element: %#v", empty.Elements)
	}
}

func TestIsDirectChat(t *testing.T) {
	p := &Platform{}
	if !p.IsDirectChat(replyContext{chatType: "p2p"}) {
		t.Fatal("p2p context must be direct")
	}
	if p.IsDirectChat(replyContext{chatType: "group"}) {
		t.Fatal("group context must not be direct")
	}
	if p.IsDirectChat("not-a-reply-context") {
		t.Fatal("foreign reply context must not be direct")
	}
}

func TestIsDirectChatTopic(t *testing.T) {
	p := &Platform{}
	if !p.IsDirectChatTopic(replyContext{chatType: "p2p", inThread: true}) {
		t.Fatal("p2p topic context must be steerable")
	}
	if p.IsDirectChatTopic(replyContext{chatType: "p2p"}) {
		t.Fatal("p2p main timeline must not be steerable")
	}
	if p.IsDirectChatTopic(replyContext{chatType: "group", inThread: true}) {
		t.Fatal("group context must not use the direct-chat gate")
	}
}
