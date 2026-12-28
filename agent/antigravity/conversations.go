package antigravity

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"

	_ "modernc.org/sqlite"
)

// Newer agy releases (1.4+) no longer write ~/.gemini/tmp/<slug>/chats/*.jsonl.
// Each conversation is stored as ~/.gemini/antigravity-cli/conversations/<id>.db
// and indexed in ~/.gemini/antigravity-cli/conversation_summaries.db.

func agyCLIDir() (string, error) {
	return agyCLIDirFor(resolveAgyStateRoot(nil))
}

func agyCLIDirFor(stateRoot string) (string, error) {
	if strings.TrimSpace(stateRoot) == "" {
		return "", fmt.Errorf("antigravity: cannot determine state root")
	}
	return filepath.Join(stateRoot, "antigravity-cli"), nil
}

func agyConversationsDir() string {
	return agyConversationsDirFor(resolveAgyStateRoot(nil))
}

func agyConversationsDirFor(stateRoot string) string {
	dir, err := agyCLIDirFor(stateRoot)
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "conversations")
}

// listAgyConversations reads the agy conversation index. found=false means the
// index does not exist, so callers can fall back to the legacy chats layout.
func listAgyConversations(cliDir, workDir string) (sessions []core.AgentSessionInfo, found bool, err error) {
	dbPath := filepath.Join(cliDir, "conversation_summaries.db")
	if _, err := os.Stat(dbPath); err != nil {
		return nil, false, nil
	}

	db, err := sql.Open("sqlite", "file:"+dbPath+"?mode=ro")
	if err != nil {
		return nil, true, fmt.Errorf("antigravity: open conversation index: %w", err)
	}
	defer func() { _ = db.Close() }()

	rows, err := db.Query(`SELECT conversation_id, title, preview, step_count, last_modified_time, workspace_uris
		FROM conversation_summaries WHERE parent_conversation_id = ''`)
	if err != nil {
		return nil, true, fmt.Errorf("antigravity: query conversation index: %w", err)
	}
	defer func() { _ = rows.Close() }()

	want := filepath.Clean(absPath(workDir))
	convDir := filepath.Join(cliDir, "conversations")
	for rows.Next() {
		var id, title, preview, modified, workspaces string
		var steps int
		if err := rows.Scan(&id, &title, &preview, &steps, &modified, &workspaces); err != nil {
			continue
		}
		if !workspaceMatches(workspaces, want) {
			continue
		}
		// The index may outlive a deleted conversation file.
		if _, err := os.Stat(filepath.Join(convDir, id+".db")); err != nil {
			continue
		}
		summary := strings.TrimSpace(title)
		if summary == "" {
			summary = strings.TrimSpace(preview)
		}
		if summary == "" {
			summary = id
		}
		if utf8.RuneCountInString(summary) > 60 {
			summary = string([]rune(summary)[:60]) + "..."
		}
		sessions = append(sessions, core.AgentSessionInfo{
			ID:           id,
			Summary:      summary,
			MessageCount: steps,
			ModifiedAt:   parseAgyTime(modified),
		})
	}
	if err := rows.Err(); err != nil {
		return nil, true, fmt.Errorf("antigravity: read conversation index: %w", err)
	}

	sort.Slice(sessions, func(i, j int) bool {
		return sessions[i].ModifiedAt.After(sessions[j].ModifiedAt)
	})
	return sessions, true, nil
}

func absPath(p string) string {
	if abs, err := filepath.Abs(p); err == nil {
		return abs
	}
	return p
}

func isWindowsDrivePath(p string) bool {
	return len(p) >= 2 &&
		((p[0] >= 'a' && p[0] <= 'z') || (p[0] >= 'A' && p[0] <= 'Z')) &&
		p[1] == ':' &&
		(len(p) == 2 || p[2] == '/' || p[2] == '\\')
}

func cleanWindowsPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	p = path.Clean(p)
	if len(p) == 2 && isWindowsDrivePath(p) {
		p += "/"
	}
	return p
}

func cleanUNCPath(p string) string {
	p = strings.ReplaceAll(p, "\\", "/")
	trimmed := strings.TrimPrefix(p, "//")
	return "//" + strings.TrimPrefix(path.Clean("/"+trimmed), "/")
}

func fileURIToPath(rawURI string) (string, bool) {
	parsed, err := url.Parse(rawURI)
	if err != nil || !strings.EqualFold(parsed.Scheme, "file") {
		return "", false
	}
	if parsed.Host != "" && !strings.EqualFold(parsed.Host, "localhost") {
		return cleanUNCPath("//" + parsed.Host + parsed.Path), true
	}
	p := parsed.Path
	if len(p) >= 3 && p[0] == '/' && isWindowsDrivePath(p[1:]) {
		return cleanWindowsPath(p[1:]), true
	}
	return filepath.Clean(filepath.FromSlash(p)), true
}

func isUNCPath(p string) bool {
	return strings.HasPrefix(p, `\\`) || strings.HasPrefix(p, "//")
}

func sameWorkspacePath(uriPath, wantDir string) bool {
	if isWindowsDrivePath(uriPath) && isWindowsDrivePath(wantDir) {
		return strings.EqualFold(cleanWindowsPath(uriPath), cleanWindowsPath(wantDir))
	}
	if isUNCPath(uriPath) && isUNCPath(wantDir) {
		return strings.EqualFold(cleanUNCPath(uriPath), cleanUNCPath(wantDir))
	}
	if isWindowsDrivePath(uriPath) || isUNCPath(uriPath) || isUNCPath(wantDir) {
		return false
	}
	if runtime.GOOS == "windows" {
		return strings.EqualFold(filepath.Clean(absPath(uriPath)), filepath.Clean(absPath(wantDir)))
	}
	return filepath.Clean(uriPath) == filepath.Clean(wantDir)
}

// workspaceMatches reports whether a JSON list of file:// URIs contains dir.
func workspaceMatches(raw, dir string) bool {
	var uris []string
	if json.Unmarshal([]byte(raw), &uris) != nil {
		return false
	}
	for _, u := range uris {
		uriPath, ok := fileURIToPath(u)
		if !ok {
			continue
		}
		if sameWorkspacePath(uriPath, dir) {
			return true
		}
	}
	return false
}

func parseAgyTime(s string) time.Time {
	for _, layout := range []string{
		"2006-01-02 15:04:05.999999999-07:00",
		"2006-01-02 15:04:05.999999999Z07:00",
		time.RFC3339Nano,
	} {
		if t, err := time.Parse(layout, s); err == nil {
			return t
		}
	}
	return time.Time{}
}

// snapshotAgyConversations records existing conversation files so a new one
// can be identified after the first turn.
func snapshotAgyConversations() map[string]bool {
	return snapshotAgyConversationsIn(resolveAgyStateRoot(nil))
}

func snapshotAgyConversationsIn(stateRoot string) map[string]bool {
	seen := make(map[string]bool)
	dir := agyConversationsDirFor(stateRoot)
	if dir == "" {
		return seen
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return seen
	}
	for _, e := range entries {
		if !e.IsDir() && strings.HasSuffix(e.Name(), ".db") {
			seen[e.Name()] = true
		}
	}
	return seen
}

// agyConversationMtimeSlack absorbs filesystem timestamp granularity and the
// delay between a turn exiting and its conversation file being flushed.
const agyConversationMtimeSlack = 2 * time.Second

// detectNewAgyConversation is the fallback for turns whose stream did not
// report a conversation id. The conversations directory is shared with every
// other agy process of the user, so guessing is only safe when it is
// unambiguous: exactly one conversation file appeared since the pre-turn
// snapshot, and it was last written inside the turn window [since, until].
// Otherwise it returns "" and a reason, and the next turn starts a fresh
// conversation rather than resuming somebody else's.
func detectNewAgyConversation(pre map[string]bool, since, until time.Time) (id, reason string) {
	return detectNewAgyConversationIn(resolveAgyStateRoot(nil), pre, since, until)
}

func detectNewAgyConversationIn(stateRoot string, pre map[string]bool, since, until time.Time) (id, reason string) {
	dir := agyConversationsDirFor(stateRoot)
	if dir == "" {
		return "", ""
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return "", ""
	}
	var created []os.DirEntry
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), ".db") || pre[e.Name()] {
			continue
		}
		created = append(created, e)
	}
	switch len(created) {
	case 0:
		return "", ""
	case 1:
	default:
		return "", fmt.Sprintf("%d new conversation files, cannot tell which one belongs to this turn", len(created))
	}

	info, err := created[0].Info()
	if err != nil {
		return "", ""
	}
	mod := info.ModTime()
	if !since.IsZero() && mod.Before(since.Add(-agyConversationMtimeSlack)) {
		return "", fmt.Sprintf("%s was modified before this turn started", created[0].Name())
	}
	if !until.IsZero() && mod.After(until.Add(agyConversationMtimeSlack)) {
		return "", fmt.Sprintf("%s was modified after this turn ended", created[0].Name())
	}
	return strings.TrimSuffix(created[0].Name(), ".db"), ""
}

// deleteAgyConversation removes a conversation file. found=false means no
// such file in the new layout.
func deleteAgyConversation(sessionID string) (found bool, err error) {
	return deleteAgyConversationIn(resolveAgyStateRoot(nil), sessionID)
}

func deleteAgyConversationIn(stateRoot, sessionID string) (found bool, err error) {
	dir := agyConversationsDirFor(stateRoot)
	sessionID = strings.TrimSpace(sessionID)
	if dir == "" || sessionID == "" || sessionID == "." || filepath.Clean(sessionID) == "." ||
		strings.ContainsAny(sessionID, `/\`) || strings.Contains(sessionID, "..") {
		return false, nil
	}
	path := filepath.Join(dir, sessionID+".db")
	if _, err := os.Stat(path); err != nil {
		return false, nil
	}
	if err := os.Remove(path); err != nil {
		return true, err
	}
	_ = os.Remove(path + "-wal")
	_ = os.Remove(path + "-shm")
	return true, nil
}
