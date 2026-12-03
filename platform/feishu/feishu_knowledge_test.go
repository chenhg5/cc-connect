package feishu

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/larksuite/oapi-sdk-go/v3/event/dispatcher/callback"
)

// kcardRefreshStub captures the card that RefreshCard is asked to paint, so the
// slow-path test can assert the asynchronous refresh.
type kcardRefreshStub struct {
	core.Platform
	got chan *core.Card
}

func (s *kcardRefreshStub) RefreshCard(_ context.Context, _ string, card *core.Card) error {
	s.got <- card
	return nil
}

// kcardText unwraps Feishu's {"tag":"plain_text","content":"..."} wrapper.
func kcardText(v any) string {
	switch t := v.(type) {
	case string:
		return t
	case map[string]any:
		s, _ := t["content"].(string)
		return s
	}
	return ""
}

// kcardInfo round-trips a rendered card through JSON and extracts what the
// user sees: title, title color, markdown body and "label => action" buttons.
func kcardInfo(v any) (title, color, md string, btns []string) {
	b, _ := json.Marshal(v)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if h, ok := m["header"].(map[string]any); ok {
		title, color = kcardText(h["title"]), kcardText(h["template"])
	}
	items, _ := m["elements"].([]any)
	for _, raw := range items {
		e, _ := raw.(map[string]any)
		switch e["tag"] {
		case "markdown":
			md = kcardText(e["content"])
		case "action":
			actions, _ := e["actions"].([]any)
			for _, ar := range actions {
				a, _ := ar.(map[string]any)
				val, _ := a["value"].(map[string]any)
				btns = append(btns, kcardText(a["text"])+" => "+kcardText(val["action"]))
			}
		}
	}
	return
}

func kcardInfoCard(c *core.Card) (string, string, string, []string) {
	return kcardInfo(renderCardMap(c, ""))
}

func kcardInfoResp(resp *callback.CardActionTriggerResponse) (string, string, string, []string) {
	return kcardInfo(resp.Card.Data)
}

// kcardPlatform builds a Platform whose revert script is a stub driven by
// KB_STUB: "done", "nothing", "conflict", "expired" or "slow".
func kcardPlatform(t *testing.T, stub string) (*Platform, *kcardRefreshStub) {
	t.Helper()
	p := &Platform{platformName: "feishu"}
	s := &kcardRefreshStub{got: make(chan *core.Card, 2)}
	p.self = s
	script := filepath.Join(t.TempDir(), "stub.js")
	body := `const mode = process.env.KB_STUB || "done";
const file = "KB_FILE=/k/knowledge/jinkela-query-knowledge.md";
const title = "KB_TITLE=#### getXxx_Count 告警";
if (mode === "slow") { setTimeout(() => { console.log("KB_REVERT=done\nKB_REVERT_MODE=segment\n" + file + "\n" + title); process.exit(0); }, 3500); }
else if (mode === "nothing" || mode === "expired") { console.log("KB_REVERT=" + mode); }
else { console.log("KB_REVERT=" + mode + "\n" + file + "\n" + title); }`
	if err := os.WriteFile(script, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CC_KNOWLEDGE_WRITE_SCRIPT", script)
	t.Setenv("KB_STUB", stub)
	return p, s
}

func kcardEvent(action string) *callback.CardActionTriggerEvent {
	return &callback.CardActionTriggerEvent{Event: &callback.CardActionTriggerRequest{
		Operator: &callback.Operator{OpenID: "ou_clicker"},
		Action:   &callback.CallBackAction{Value: map[string]any{"action": action}},
		Context:  &callback.Context{OpenChatID: "oc_chat", OpenMessageID: "om_card"},
	}}
}

// kcardDir makes a /tmp/knowledge-write-* directory holding rec as its c.json
// (rec == "" leaves it without one).
func kcardDir(t *testing.T, rec []byte) string {
	t.Helper()
	dir, err := os.MkdirTemp("/tmp", "knowledge-write-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	if len(rec) > 0 {
		if err := os.WriteFile(filepath.Join(dir, "c.json"), rec, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return dir
}

func kcardRecord(t *testing.T, status, reason string) []byte {
	t.Helper()
	b, err := json.Marshal(map[string]any{
		"knowledgeFile": "jinkela-query-knowledge.md",
		"title":         "#### getXxx_Count 告警",
		"kbWrite": map[string]any{
			"status": status, "reason": reason,
			"targetPath": "/k/knowledge/jinkela-query-knowledge.md", "title": "#### getXxx_Count 告警",
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestKnowledgeCardShapes(t *testing.T) {
	cases := []struct {
		name                string
		rec                 []byte
		wantTitle, wantClor string
		wantBtns            int
		wantFirst, wantMD   string
	}{
		{"written", kcardRecord(t, "written", ""), "📚 知识库已写入", "green", 1, "撤销写入 => kb-revert:", "已自动写入 `jinkela-query-knowledge.md` › getXxx_Count 告警"},
		{"title exists", kcardRecord(t, "skipped", "title-exists"), "📚 知识库未自动写入", "blue", 2, "换标题追加 => cmd:标题已存在", "已有同名章节「getXxx_Count 告警」，未重复写入"},
		{"failed", kcardRecord(t, "failed", "拒绝写入：目标标题已存在\n第二行"), "📚 知识库未自动写入", "red", 2, "重试写入 => cmd:记录到知识库", "自动写入失败：拒绝写入：目标标题已存在 第二行"},
		{"target missing", kcardRecord(t, "skipped", "target-not-found"), "📚 知识库未自动写入", "red", 2, "重试写入 => cmd:记录到知识库", "自动写入失败：target-not-found"},
		{"legacy record", nil, "📚 知识库写入确认", "blue", 2, "写入知识库 => cmd:记录到知识库", "结论已暂存"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			title, color, md, btns := kcardInfoCard(buildKnowledgeCard(kcardDir(t, c.rec)))
			if title != c.wantTitle || color != c.wantClor || len(btns) != c.wantBtns ||
				!strings.HasPrefix(btns[0], c.wantFirst) || !strings.Contains(md, c.wantMD) {
				t.Fatalf("card mismatch\n title=%q color=%q\n btns=%q\n md=%q", title, color, btns, md)
			}
			// A multi-line reason must be flattened onto one line in the card.
			if strings.Contains(md, "\n第二行") {
				t.Errorf("reason not flattened: %q", md)
			}
		})
	}
}

// A duplicate title must never bring back the "写入知识库" button: retrying
// with the same title is guaranteed to fail.
func TestKnowledgeCardTitleExistsHasNoDeadButton(t *testing.T) {
	_, _, _, btns := kcardInfoCard(buildKnowledgeCard(kcardDir(t, kcardRecord(t, "skipped", "title-exists"))))
	if len(btns) != 2 || !strings.HasPrefix(btns[0], "换标题追加 => ") || btns[1] != "忽略 => kb-dismiss" {
		t.Fatalf("buttons = %q", btns)
	}
}

// A long failure reason is cut on a character boundary, never mid-rune.
func TestKnowledgeCardReasonIsRuneSafe(t *testing.T) {
	_, _, md, _ := kcardInfoCard(buildKnowledgeCard(kcardDir(t, kcardRecord(t, "failed", strings.Repeat("错", 200)))))
	if n := strings.Count(md, "错"); n != 120 {
		t.Fatalf("reason runes kept = %d, want 120", n)
	}
}

func TestKnowledgeRevertOutcomes(t *testing.T) {
	cases := []struct {
		stub            string
		wantTitle       string
		wantColor       string
		wantIn, wantOut []string
	}{
		{"done", "✅ 已撤销知识库写入", "green", []string{"已从 `jinkela-query-knowledge.md` 移除本次自动写入的内容：getXxx_Count 告警"}, []string{"已还原"}},
		{"conflict", "⚠️ 撤销未完成", "red", []string{"`jinkela-query-knowledge.md` 中的小节在写入后被改动过", "「getXxx_Count 告警」"}, nil},
		{"expired", "⚠️ 撤销窗口已过", "red", []string{"已超过 24 小时", "请手动删除"}, nil},
		{"nothing", "ℹ️ 无需撤销", "grey", []string{"此前已撤销过", "知识库未被改动"}, nil},
	}
	for _, c := range cases {
		t.Run(c.stub, func(t *testing.T) {
			p, _ := kcardPlatform(t, c.stub)
			start := time.Now()
			resp, err := p.onCardAction(kcardEvent("kb-revert:/tmp/knowledge-write-abc"))
			if err != nil || resp == nil || resp.Card == nil {
				t.Fatalf("resp=%#v err=%v", resp, err)
			}
			title, color, md, _ := kcardInfoResp(resp)
			if title != c.wantTitle || color != c.wantColor {
				t.Errorf("title=%q color=%q, want %q/%q", title, color, c.wantTitle, c.wantColor)
			}
			for _, want := range c.wantIn {
				if !strings.Contains(md, want) {
					t.Errorf("md missing %q: %q", want, md)
				}
			}
			for _, ban := range c.wantOut {
				if strings.Contains(md, ban) {
					t.Errorf("md must not say %q: %q", ban, md)
				}
			}
			if elapsed := time.Since(start); elapsed > 3*time.Second {
				t.Errorf("fast path took %v", elapsed)
			}
		})
	}
}

// A revert that outlasts cardNavTimeout must not block the callback: the user
// gets a toast at ~2.5s and the card is refreshed once the script finishes.
func TestKnowledgeRevertSlowUsesToastThenRefresh(t *testing.T) {
	p, s := kcardPlatform(t, "slow")
	start := time.Now()
	resp, err := p.onCardAction(kcardEvent("kb-revert:/tmp/knowledge-write-slow"))
	if err != nil || resp == nil || resp.Toast == nil || resp.Card != nil {
		t.Fatalf("expected toast-only response, got %#v err=%v", resp, err)
	}
	if elapsed := time.Since(start); elapsed > cardNavTimeout+800*time.Millisecond {
		t.Fatalf("callback blocked %v, want ~%v", elapsed, cardNavTimeout)
	}
	select {
	case c := <-s.got:
		if title, _, _, _ := kcardInfoCard(c); title != "✅ 已撤销知识库写入" {
			t.Errorf("refreshed title=%q", title)
		}
	case <-time.After(6 * time.Second):
		t.Fatal("RefreshCard not called after slow revert finished")
	}
}

func TestKnowledgeDismissGreysOutCard(t *testing.T) {
	p, _ := kcardPlatform(t, "done")
	resp, err := p.onCardAction(kcardEvent("kb-dismiss"))
	if err != nil || resp == nil || resp.Card == nil {
		t.Fatalf("resp=%#v err=%v", resp, err)
	}
	if title, color, _, btns := kcardInfoResp(resp); title != "📚 知识库未自动写入" || color != "grey" || len(btns) != 0 {
		t.Fatalf("dismiss card: %q %q %q", title, color, btns)
	}
}

// The cache dir must be an absolute knowledge-write-* path under a temp root;
// traversal and non-temp locations are rejected before any script runs.
func TestKnowledgeRevertRejectsUnsafeCacheDir(t *testing.T) {
	for _, action := range []string{
		"kb-revert:/etc/knowledge-write-evil",
		"kb-revert:/etc/knowledge-write-evil/../../etc",
		"kb-revert:relative/knowledge-write-x",
		"kb-revert:/tmp/other-prefix",
	} {
		t.Run(action, func(t *testing.T) {
			p, _ := kcardPlatform(t, "done")
			resp, err := p.onCardAction(kcardEvent(action))
			if err != nil || resp == nil || resp.Card == nil {
				t.Fatalf("resp=%#v err=%v", resp, err)
			}
			if title, _, _, _ := kcardInfoResp(resp); title != "⚠️ 撤销失败" {
				t.Errorf("unsafe dir accepted: title=%q", title)
			}
		})
	}
}

func TestUnderTmpRoots(t *testing.T) {
	tmp := tmpAllowedRoots()[0]
	cases := map[string]bool{
		"/tmp":                           true,
		"/tmp/knowledge-write-abc":       true,
		tmp:                              true,
		tmp + "/knowledge-write-abc":     true,
		"/tmp-other/knowledge-write-abc": false,
		"/etc":                           false,
		"/":                              false,
	}
	for path, want := range cases {
		if got := underTmpRoots(path); got != want {
			t.Errorf("underTmpRoots(%q) = %v, want %v", path, got, want)
		}
	}
}
