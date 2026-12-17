package codex

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// Sessions share the project work directory; each attachment must remain intact
// after other sessions have staged their images there.
func TestStageImages_ConcurrentSessionsPreserveAttachments(t *testing.T) {
	const sessions = 128
	workDir := t.TempDir()
	start := make(chan struct{})
	type staged struct {
		paths []string
		data  [][]byte
		err   error
	}
	results := make(chan staged, sessions)
	var group sync.WaitGroup
	for i := 0; i < sessions; i++ {
		group.Add(1)
		go func(index int) {
			defer group.Done()
			cs := &codexSession{workDir: workDir}
			data := [][]byte{[]byte(fmt.Sprintf("session-%d-png", index)), []byte(fmt.Sprintf("session-%d-jpeg", index))}
			<-start
			_, paths, err := cs.stageImages("read images", []core.ImageAttachment{
				{MimeType: "image/png", Data: data[0]},
				{MimeType: "image/jpeg", Data: data[1]},
			})
			results <- staged{paths: paths, data: data, err: err}
		}(i)
	}
	close(start)
	group.Wait()
	close(results)
	seen := make(map[string]bool)
	for result := range results {
		if result.err != nil {
			t.Fatal(result.err)
		}
		if len(result.paths) != 2 {
			t.Fatalf("staged %d images, want 2", len(result.paths))
		}
		for i, path := range result.paths {
			if seen[path] {
				t.Fatalf("concurrent sessions reused image path %q", path)
			}
			seen[path] = true
			if filepath.Ext(path) != []string{".png", ".jpg"}[i] {
				t.Fatalf("image has wrong extension: %q", path)
			}
			data, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if string(data) != string(result.data[i]) {
				t.Fatalf("another session overwrote image %q: got %q, want %q", path, data, result.data[i])
			}
		}
	}
}

func TestAttachmentDir_AppServerAndCodexStageOutsideWorkDir(t *testing.T) {
	workDir := t.TempDir()
	attachDir := filepath.Join(t.TempDir(), "cc-attachments")

	as := &appServerSession{workDir: workDir, attachmentDir: attachDir}
	_, asPaths, err := as.stageImages("inspect", []core.ImageAttachment{
		{MimeType: "image/png", Data: []byte("appserver-img")},
	})
	if err != nil {
		t.Fatalf("appServerSession.stageImages: %v", err)
	}
	if len(asPaths) != 1 || !strings.HasPrefix(asPaths[0], filepath.Join(attachDir, "images")+string(filepath.Separator)) {
		t.Fatalf("appServerSession staged paths = %v, want under %q", asPaths, filepath.Join(attachDir, "images"))
	}

	cs := &codexSession{workDir: workDir, attachmentDir: attachDir}
	_, csPaths, err := cs.stageImages("inspect", []core.ImageAttachment{
		{MimeType: "image/jpeg", Data: []byte("codex-img")},
	})
	if err != nil {
		t.Fatalf("codexSession.stageImages: %v", err)
	}
	if len(csPaths) != 1 || !strings.HasPrefix(csPaths[0], filepath.Join(attachDir, "images")+string(filepath.Separator)) {
		t.Fatalf("codexSession staged paths = %v, want under %q", csPaths, filepath.Join(attachDir, "images"))
	}
	if _, err := os.Stat(filepath.Join(workDir, ".cc-connect")); !os.IsNotExist(err) {
		t.Fatalf("workDir/.cc-connect must not be created when attachment_dir is configured, err=%v", err)
	}

	ag, err := New(map[string]any{
		"cmd":            "echo",
		"work_dir":       workDir,
		"attachment_dir": attachDir,
	})
	if err != nil {
		t.Fatalf("codex.New: %v", err)
	}
	if got := ag.(*Agent).WorkspaceAgentOptions()["attachment_dir"]; got != attachDir {
		t.Fatalf("WorkspaceAgentOptions()[attachment_dir] = %v, want %q", got, attachDir)
	}
}
