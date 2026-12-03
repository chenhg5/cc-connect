package feishu

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// TestKnowledgeRevertCardClickIntegration drives the real kb-revert card
// action end to end: the real scripts stage a write in an isolated /tmp
// sandbox, then onCardAction("kb-revert:<dir>") must revert the knowledge file
// and repaint the card. A second click must report "nothing".
func TestKnowledgeRevertCardClickIntegration(t *testing.T) {
	src := filepath.Join(os.Getenv("HOME"), "Documents/ObsidianNotes/AgentSync/scripts")
	for _, f := range []string{"knowledge-write-intent.js", "agent-knowledge-update.js", "save-alert-conclusion.js"} {
		if _, err := os.Stat(filepath.Join(src, f)); err != nil {
			t.Skipf("real scripts not available: %v", err)
		}
	}
	work := t.TempDir()
	for _, d := range []string{"scripts", "knowledge", "tmp"} {
		if err := os.MkdirAll(filepath.Join(work, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for _, f := range []string{"knowledge-write-intent.js", "agent-knowledge-update.js", "save-alert-conclusion.js"} {
		b, err := os.ReadFile(filepath.Join(src, f))
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(work, "scripts", f), b, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// Point the sandboxed scripts at the sandbox tmp, never /tmp.
	sed := "sed -i '' \"s#^const TMP = '/tmp';#const TMP = '" + filepath.Join(work, "tmp") + "';#\" " +
		filepath.Join(work, "scripts", "knowledge-write-intent.js") + " " + filepath.Join(work, "scripts", "save-alert-conclusion.js")
	if out, err := exec.Command("bash", "-c", sed).CombinedOutput(); err != nil {
		t.Fatalf("sed failed: %v %s", err, out)
	}
	// knowledge-write-intent.js reads the rules file at startup.
	if err := os.WriteFile(filepath.Join(work, "knowledge", "RULES.md"), []byte("# RULES\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	orig := "# K\n\n### A\n\nold\n"
	if err := os.WriteFile(filepath.Join(work, "knowledge", "k.md"), []byte(orig), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(work, "sec.md"), []byte("#### case\n\n- kwX\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	saveOut, err := exec.Command("node", filepath.Join(work, "scripts", "save-alert-conclusion.js"),
		"--file=k.md", "--title=#### case", "--section-md-file="+filepath.Join(work, "sec.md"),
		"--section-anchor=### A").CombinedOutput()
	if err != nil {
		t.Fatalf("save failed: %v %s", err, saveOut)
	}
	dir := ""
	for _, line := range strings.Split(string(saveOut), "\n") {
		if strings.HasPrefix(line, "KNOWLEDGE_CACHE_DIR=") {
			dir = strings.TrimSpace(strings.TrimPrefix(line, "KNOWLEDGE_CACHE_DIR="))
		}
	}
	if dir == "" {
		t.Fatalf("no cache dir in output: %s", saveOut)
	}
	if out, err := exec.Command("node", filepath.Join(work, "scripts", "knowledge-write-intent.js"),
		"--auto", "--cache-dir="+dir).CombinedOutput(); err != nil {
		t.Fatalf("auto write failed: %v %s", err, out)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "knowledge", "k.md")); !strings.Contains(string(b), "kwX") {
		t.Fatalf("staging did not write the knowledge file: %s", b)
	}

	p := &Platform{platformName: "feishu"}
	t.Setenv("CC_KNOWLEDGE_WRITE_SCRIPT", filepath.Join(work, "scripts", "knowledge-write-intent.js"))
	// First click: revert succeeds, card turns green.
	resp, err := p.onCardAction(kcardEvent("kb-revert:" + dir))
	if err != nil || resp == nil || resp.Card == nil {
		t.Fatalf("click resp=%#v err=%v", resp, err)
	}
	if title, _, md, _ := kcardInfoResp(resp); title != "✅ 已撤销知识库写入" {
		t.Fatalf("title=%q md=%q", title, md)
	}
	if b, _ := os.ReadFile(filepath.Join(work, "knowledge", "k.md")); string(b) != orig {
		t.Fatalf("knowledge file not restored: %q", b)
	}
	// Second click: nothing left to revert.
	resp2, err := p.onCardAction(kcardEvent("kb-revert:" + dir))
	if err != nil || resp2 == nil || resp2.Card == nil {
		t.Fatalf("second click resp=%#v err=%v", resp2, err)
	}
	if title, _, _, _ := kcardInfoResp(resp2); title != "ℹ️ 无需撤销" {
		t.Fatalf("second click title=%q", title)
	}
}
