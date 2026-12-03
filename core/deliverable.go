package core

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
)

// ExtractSummary pulls the CC_DELIVER_FILE_ALERT_SUMMARY payload out of a
// reply so the merged card can render it as its body. The token line is
// removed so the platform does not deliver a second copy.
//
// CC_DELIVER_FILE_ROOT_CAUSE is deliberately left alone: the root-cause card
// stays a separate message (it carries long log tables and call-chain trees
// that do not belong in the card body).
func ExtractSummary(content string) (stripped, summary string) {
	lines := strings.Split(content, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "CC_DELIVER_FILE_ALERT_SUMMARY=") {
			if md, ok := readDeliverable(t, "CC_DELIVER_FILE_ALERT_SUMMARY="); ok {
				summary = md
				continue
			}
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n")), summary
}

// underTempRoots reports whether p is an absolute path inside a temp root.
// Deliverable paths come from the agent reply, so they must never be able to
// read arbitrary files (e.g. ~/.ssh/id_rsa) into a group-visible card.
func underTempRoots(p string) bool {
	if !filepath.IsAbs(p) {
		return false
	}
	p = filepath.Clean(p)
	for _, root := range []string{os.TempDir(), "/tmp", "/private/tmp"} {
		root = filepath.Clean(root)
		if p == root || strings.HasPrefix(p, root+string(filepath.Separator)) {
			return true
		}
	}
	return false
}

func readDeliverable(line, prefix string) (string, bool) {
	path := strings.TrimSpace(strings.TrimPrefix(line, prefix))
	path = strings.Trim(path, "\"'\x60")
	if path == "" {
		return "", false
	}
	path = filepath.Clean(path)
	if !underTempRoots(path) {
		return "", false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(b), true
}

// HasRootCauseDeliverable reports whether the reply carries a root-cause
// deliverable line pointing at a temp-root path (the platform sends the card).
func HasRootCauseDeliverable(content string) bool {
	const prefix = "CC_DELIVER_FILE_ROOT_CAUSE="
	for _, line := range strings.Split(content, "\n") {
		t := strings.TrimSpace(line)
		if !strings.HasPrefix(t, prefix) {
			continue
		}
		p := strings.Trim(strings.TrimSpace(strings.TrimPrefix(t, prefix)), "\"'\x60")
		if p != "" && underTempRoots(filepath.Clean(p)) {
			return true
		}
	}
	return false
}

// ExtractKnowledgeDir removes the KNOWLEDGE_CACHE_DIR token line from the
// reply and returns the directory. The merged card turns it into a button on
// the task card itself, so the platform must not see the token and post a
// separate card.
func ExtractKnowledgeDir(content string) (stripped, dir string) {
	lines := strings.Split(content, "\n")
	kept := make([]string, 0, len(lines))
	for _, line := range lines {
		t := strings.TrimSpace(line)
		if strings.HasPrefix(t, "KNOWLEDGE_CACHE_DIR=") {
			d := strings.TrimSpace(strings.TrimPrefix(t, "KNOWLEDGE_CACHE_DIR="))
			d = strings.Trim(d, "\"'\x60")
			if d != "" {
				// The path comes from the reply: only accept the staging
				// directories the scripts create under a temp root.
				d = filepath.Clean(d)
				if underTempRoots(d) && strings.HasPrefix(filepath.Base(d), "knowledge-write-") {
					dir = d
				}
				continue
			}
		}
		kept = append(kept, line)
	}
	return strings.TrimSpace(strings.Join(kept, "\n")), dir
}

// KnowledgeWriteStatus reports <dir>/c.json kbWrite.status ("written",
// "skipped", ...). Empty means the record is missing or unreadable.
func KnowledgeWriteStatus(dir string) string {
	if !underTempRoots(dir) || !strings.HasPrefix(filepath.Base(dir), "knowledge-write-") {
		return ""
	}
	b, err := os.ReadFile(dir + "/c.json")
	if err != nil {
		return ""
	}
	var rec struct {
		KbWrite *struct {
			Status string `json:"status"`
		} `json:"kbWrite"`
	}
	if err := json.Unmarshal(b, &rec); err != nil || rec.KbWrite == nil {
		return ""
	}
	return rec.KbWrite.Status
}
