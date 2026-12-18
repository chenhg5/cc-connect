package antigravity

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func setTestHome(t *testing.T, home string) {
	t.Helper()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
}

func workspaceURIJSON(t *testing.T, dirs ...string) string {
	t.Helper()
	uris := make([]string, 0, len(dirs))
	for _, dir := range dirs {
		p := filepath.ToSlash(dir)
		if !strings.HasPrefix(p, "/") {
			p = "/" + p
		}
		uris = append(uris, (&url.URL{Scheme: "file", Path: p}).String())
	}
	data, err := json.Marshal(uris)
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

func writeAgyIndex(t *testing.T, cliDir string, rows [][]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Join(cliDir, "conversations"), 0o755); err != nil {
		t.Fatal(err)
	}
	db, err := sql.Open("sqlite", filepath.Join(cliDir, "conversation_summaries.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("CREATE TABLE `conversation_summaries` (`conversation_id` text,`title` text NOT NULL DEFAULT \"\",`preview` text NOT NULL DEFAULT \"\",`step_count` integer NOT NULL DEFAULT 0,`last_modified_time` datetime NOT NULL,`workspace_uris` text NOT NULL,`parent_conversation_id` text NOT NULL DEFAULT \"\",PRIMARY KEY (`conversation_id`))"); err != nil {
		t.Fatal(err)
	}
	for _, r := range rows {
		if _, err := db.Exec("INSERT INTO conversation_summaries (conversation_id,title,preview,step_count,last_modified_time,workspace_uris,parent_conversation_id) VALUES (?,?,?,?,?,?,?)", r...); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(cliDir, "conversations", r[0].(string)+".db"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
}

func TestListAgyConversations(t *testing.T) {
	cliDir := t.TempDir()
	writeAgyIndex(t, cliDir, [][]any{
		{"older", "First chat", "", 2, "2026-10-29 00:54:09.759877104+00:00", `["file:///work/proj"]`, ""},
		{"newer", "", "preview text", 14, "2026-10-29 03:15:22.851718509+00:00", `["file:///work/proj"]`, ""},
		{"other-dir", "Elsewhere", "", 2, "2026-10-29 03:43:24+00:00", `["file:///tmp"]`, ""},
		{"child", "Subagent", "", 1, "2026-10-29 03:50:00+00:00", `["file:///work/proj"]`, "newer"},
		{"deleted", "Gone", "", 1, "2026-10-29 03:55:00+00:00", `["file:///work/proj"]`, ""},
	})
	_ = os.Remove(filepath.Join(cliDir, "conversations", "deleted.db"))

	sessions, found, err := listAgyConversations(cliDir, "/work/proj/")
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if len(sessions) != 2 {
		t.Fatalf("got %d sessions, want 2: %+v", len(sessions), sessions)
	}
	if sessions[0].ID != "newer" || sessions[0].Summary != "preview text" || sessions[0].MessageCount != 14 {
		t.Fatalf("unexpected first session: %+v", sessions[0])
	}
	if sessions[1].ID != "older" || sessions[1].Summary != "First chat" {
		t.Fatalf("unexpected second session: %+v", sessions[1])
	}
	want := time.Date(2026, 10, 29, 3, 15, 22, 851718509, time.UTC)
	if !sessions[0].ModifiedAt.Equal(want) {
		t.Fatalf("ModifiedAt = %v, want %v", sessions[0].ModifiedAt, want)
	}
}

func TestListAgyConversations_NoIndex(t *testing.T) {
	_, found, err := listAgyConversations(t.TempDir(), "/work/proj")
	if found || err != nil {
		t.Fatalf("found=%v err=%v, want not found", found, err)
	}
}

func TestAgentListAndDeleteUseConversationStore(t *testing.T) {
	home := t.TempDir()
	setTestHome(t, home)
	workDir := t.TempDir()
	cliDir := filepath.Join(home, ".gemini", "antigravity-cli")
	writeAgyIndex(t, cliDir, [][]any{
		{"conv-1", "hello", "", 2, "2026-10-29 03:15:22+00:00", workspaceURIJSON(t, workDir), ""},
	})

	a := &Agent{workDir: workDir, activeIdx: -1}
	sessions, err := a.ListSessions(context.Background())
	if err != nil || len(sessions) != 1 || sessions[0].ID != "conv-1" {
		t.Fatalf("ListSessions = %+v, %v", sessions, err)
	}
	if err := a.DeleteSession(context.Background(), "conv-1"); err != nil {
		t.Fatalf("DeleteSession: %v", err)
	}
	if _, err := os.Stat(filepath.Join(cliDir, "conversations", "conv-1.db")); !os.IsNotExist(err) {
		t.Fatalf("conversation file still exists: %v", err)
	}
	if err := a.DeleteSession(context.Background(), "../escape"); err == nil {
		t.Fatal("expected error for path-like session ID")
	}
}

func TestDetectNewAgyConversation(t *testing.T) {
	newDir := func(t *testing.T) string {
		t.Helper()
		home := t.TempDir()
		setTestHome(t, home)
		dir := filepath.Join(home, ".gemini", "antigravity-cli", "conversations")
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "old.db"), nil, 0o600); err != nil {
			t.Fatal(err)
		}
		return dir
	}
	touch := func(t *testing.T, dir, name string, mod time.Time) {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, mod, mod); err != nil {
			t.Fatal(err)
		}
	}
	start := time.Now().Add(-10 * time.Second)
	end := start.Add(5 * time.Second)
	inside := start.Add(2 * time.Second)

	t.Run("single new file inside the turn window", func(t *testing.T) {
		dir := newDir(t)
		pre := snapshotAgyConversations()
		touch(t, dir, "fresh.db", inside)
		// SQLite side files must not count as extra conversations.
		touch(t, dir, "fresh.db-wal", inside)
		touch(t, dir, "fresh.db-shm", inside)
		if got, reason := detectNewAgyConversation(pre, start, end); got != "fresh" {
			t.Fatalf("detectNewAgyConversation = %q (%s), want fresh", got, reason)
		}
	})

	t.Run("two new files are ambiguous", func(t *testing.T) {
		dir := newDir(t)
		pre := snapshotAgyConversations()
		touch(t, dir, "mine.db", inside)
		touch(t, dir, "someone-else.db", inside.Add(time.Second))
		got, reason := detectNewAgyConversation(pre, start, end)
		if got != "" || reason == "" {
			t.Fatalf("detectNewAgyConversation = %q (%q), want none with a reason", got, reason)
		}
	})

	t.Run("new file modified before the turn", func(t *testing.T) {
		dir := newDir(t)
		pre := snapshotAgyConversations()
		touch(t, dir, "stale.db", start.Add(-time.Minute))
		got, reason := detectNewAgyConversation(pre, start, end)
		if got != "" || reason == "" {
			t.Fatalf("detectNewAgyConversation = %q (%q), want none with a reason", got, reason)
		}
	})

	t.Run("new file modified after the turn", func(t *testing.T) {
		dir := newDir(t)
		pre := snapshotAgyConversations()
		touch(t, dir, "late.db", end.Add(time.Minute))
		got, reason := detectNewAgyConversation(pre, start, end)
		if got != "" || reason == "" {
			t.Fatalf("detectNewAgyConversation = %q (%q), want none with a reason", got, reason)
		}
	})

	t.Run("no new file", func(t *testing.T) {
		newDir(t)
		pre := snapshotAgyConversations()
		if got, reason := detectNewAgyConversation(pre, start, end); got != "" || reason != "" {
			t.Fatalf("detectNewAgyConversation = %q (%q), want none", got, reason)
		}
	})
}

func TestWorkspaceMatches_WindowsFileURIs(t *testing.T) {
	tests := []struct {
		name    string
		raw     string
		wantDir string
		want    bool
	}{
		{
			name:    "windows drive uppercase percent-encoded",
			raw:     `["file:///D:/%E6%88%91%E7%9A%84%E5%9D%9A%E6%9E%9C%E4%BA%91/AgentWorkspace"]`,
			wantDir: `D:\我的坚果云\AgentWorkspace`,
			want:    true,
		},
		{
			name:    "windows drive lowercase encoded colon and trailing slash",
			raw:     `["file:///d%3A/%E6%88%91%E7%9A%84%E5%9D%9A%E6%9E%9C%E4%BA%91/AgentWorkspace/"]`,
			wantDir: `D:\我的坚果云\AgentWorkspace`,
			want:    true,
		},
		{
			name:    "windows drive root",
			raw:     `["file:///D:/"]`,
			wantDir: `D:\`,
			want:    true,
		},
		{
			name:    "windows drive root without trailing slash",
			raw:     `["file:///D:"]`,
			wantDir: `D:\`,
			want:    true,
		},
		{
			name:    "windows localhost authority",
			raw:     `["file://localhost/D:/proj"]`,
			wantDir: `D:\proj`,
			want:    true,
		},
		{
			name:    "windows UNC path",
			raw:     `["file://fileserver/share/proj/"]`,
			wantDir: `\\fileserver\share\proj`,
			want:    true,
		},
		{
			name:    "different subdirectory does not match",
			raw:     `["file:///D:/%E6%88%91%E7%9A%84%E5%9D%9A%E6%9E%9C%E4%BA%91/AgentWorkspace/Investment"]`,
			wantDir: `D:\我的坚果云\AgentWorkspace`,
			want:    false,
		},
		{
			name:    "different drive letter does not match",
			raw:     `["file:///C:/%E6%88%91%E7%9A%84%E5%9D%9A%E6%9E%9C%E4%BA%91/AgentWorkspace"]`,
			wantDir: `D:\我的坚果云\AgentWorkspace`,
			want:    false,
		},
		{
			name:    "posix path matches",
			raw:     `["file:///work/proj"]`,
			wantDir: `/work/proj`,
			want:    true,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := workspaceMatches(tc.raw, tc.wantDir); got != tc.want {
				t.Fatalf("workspaceMatches(%s, %q) = %v, want %v", tc.raw, tc.wantDir, got, tc.want)
			}
		})
	}

	if runtime.GOOS != "windows" {
		if workspaceMatches(`["file:///Work/Proj"]`, `/work/proj`) {
			t.Fatal("expected POSIX workspace matching to remain case-sensitive")
		}
	}
}

func TestListAgyConversations_WindowsDriveURIs(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("Windows drive-letter absPath test")
	}
	cliDir := t.TempDir()
	writeAgyIndex(t, cliDir, [][]any{
		{"upper-drive", "Upper", "", 4, "2026-12-16 13:58:59+00:00", `["file:///D:/%E6%88%91%E7%9A%84%E5%9D%9A%E6%9E%9C%E4%BA%91/AgentWorkspace"]`, ""},
		{"lower-drive", "Lower", "", 6, "2026-12-16 14:00:00+00:00", `["file:///d%3A/%E6%88%91%E7%9A%84%E5%9D%9A%E6%9E%9C%E4%BA%91/AgentWorkspace/"]`, ""},
		{"sub-dir", "Subdir", "", 2, "2026-12-16 14:01:00+00:00", `["file:///D:/%E6%88%91%E7%9A%84%E5%9D%9A%E6%9E%9C%E4%BA%91/AgentWorkspace/Investment"]`, ""},
		{"child", "Child", "", 1, "2026-12-16 14:02:00+00:00", `["file:///D:/%E6%88%91%E7%9A%84%E5%9D%9A%E6%9E%9C%E4%BA%91/AgentWorkspace"]`, "lower-drive"},
	})

	sessions, found, err := listAgyConversations(cliDir, `D:\我的坚果云\AgentWorkspace`)
	if err != nil || !found {
		t.Fatalf("found=%v err=%v", found, err)
	}
	if len(sessions) != 2 || sessions[0].ID != "lower-drive" || sessions[1].ID != "upper-drive" {
		t.Fatalf("sessions = %+v, want [lower-drive upper-drive]", sessions)
	}
}

func TestDeleteSession_RejectsDotPath(t *testing.T) {
	homeDir := t.TempDir()
	t.Setenv("HOME", homeDir)
	convDir := filepath.Join(homeDir, ".gemini", "antigravity-cli", "conversations")
	if err := os.MkdirAll(convDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(convDir, "keep.db"), []byte("db"), 0o600); err != nil {
		t.Fatal(err)
	}

	if found, err := deleteAgyConversation("."); found || err != nil {
		t.Fatalf("deleteAgyConversation(\".\") = (%v, %v), want (false, nil)", found, err)
	}
	a := &Agent{workDir: t.TempDir()}
	if err := a.DeleteSession(context.Background(), "."); err == nil {
		t.Fatal("DeleteSession(\".\") error = nil, want invalid session id")
	}
	if _, err := os.Stat(filepath.Join(convDir, "keep.db")); err != nil {
		t.Fatalf("keep.db was unexpectedly affected: %v", err)
	}
}
