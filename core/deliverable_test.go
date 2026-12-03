package core

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestExtractKnowledgeDir(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		wantDir  string
		wantBody string
	}{
		{"plain", "过程\nKNOWLEDGE_CACHE_DIR=/tmp/knowledge-write-abc", "/tmp/knowledge-write-abc", "过程"},
		{"backtick", "过程\n路径 `KNOWLEDGE_CACHE_DIR=/tmp/knowledge-write-x`", "", "过程\n路径 `KNOWLEDGE_CACHE_DIR=/tmp/knowledge-write-x`"},
		{"indented", "   KNOWLEDGE_CACHE_DIR=/tmp/knowledge-write-y   ", "/tmp/knowledge-write-y", ""},
		{"none", "没有路径", "", "没有路径"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			body, dir := ExtractKnowledgeDir(c.in)
			if dir != c.wantDir || body != c.wantBody {
				t.Fatalf("got (%q,%q) want (%q,%q)", body, dir, c.wantBody, c.wantDir)
			}
		})
	}
}

func TestKnowledgeWriteStatus(t *testing.T) {
	// Staging dirs are created by save-alert-conclusion.js with this prefix.
	dir, err := os.MkdirTemp("", "knowledge-write-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	if got := KnowledgeWriteStatus(dir); got != "" {
		t.Fatalf("missing c.json should be empty, got %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "c.json"), []byte(`{"kbWrite":{"status":"written"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := KnowledgeWriteStatus(dir); got != "written" {
		t.Fatalf("got %q", got)
	}
	if err := os.WriteFile(filepath.Join(dir, "c.json"), []byte("{bad"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := KnowledgeWriteStatus(dir); got != "" {
		t.Fatalf("broken json should be empty, got %q", got)
	}
}

func TestExtractSummary(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "s.md")
	if err := os.WriteFile(p, []byte("# summary"), 0o644); err != nil {
		t.Fatal(err)
	}
	body, summary := ExtractSummary("过程\nCC_DELIVER_FILE_ALERT_SUMMARY=" + p + "\nCC_DELIVER_FILE_ROOT_CAUSE=" + p)
	if summary != "# summary" {
		t.Fatalf("summary=%q", summary)
	}
	if body != "过程\nCC_DELIVER_FILE_ROOT_CAUSE="+p {
		t.Fatalf("root-cause token must be kept for the platform, body=%q", body)
	}
}

func TestExtractSummaryRejectsOutsideTemp(t *testing.T) {
	stripped, summary := ExtractSummary("CC_DELIVER_FILE_ALERT_SUMMARY=/Users/alice/.ssh/id_rsa")
	if summary != "" {
		t.Fatalf("summary = %q, want an empty summary", summary)
	}
	if !strings.Contains(stripped, "id_rsa") {
		t.Fatalf("stripped = %q, want the rejected token line kept for the display cleaner", stripped)
	}
}

func TestKnowledgeWriteStatusRejectsOutsideTemp(t *testing.T) {
	if got := KnowledgeWriteStatus("/etc"); got != "" {
		t.Fatalf("KnowledgeWriteStatus(/etc) = %q, want empty", got)
	}
	if got := KnowledgeWriteStatus("/tmp/not-a-kb-dir"); got != "" {
		t.Fatalf("KnowledgeWriteStatus(/tmp/not-a-kb-dir) = %q, want empty", got)
	}
	if _, dir := ExtractKnowledgeDir("KNOWLEDGE_CACHE_DIR=/etc"); dir != "" {
		t.Fatalf("ExtractKnowledgeDir(/etc) = %q, want empty", dir)
	}
}
