package core

import (
	"encoding/json"
	"os"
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

func readDeliverable(line, prefix string) (string, bool) {
	path := strings.TrimSpace(strings.TrimPrefix(line, prefix))
	path = strings.Trim(path, "\"'\x60")
	if path == "" {
		return "", false
	}
	b, err := os.ReadFile(path)
	if err != nil {
		return "", false
	}
	return string(b), true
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
				dir = d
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
