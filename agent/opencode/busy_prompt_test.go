package opencode

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestSteerMessageAdmitsDurablePromptWithAttachments(t *testing.T) {
	workDir := t.TempDir()
	var requestPath string
	var requestQuery string
	var requestBody map[string]any
	var requestUser string
	var requestPassword string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requestPath = r.URL.Path
		requestQuery = r.URL.RawQuery
		requestUser, requestPassword, _ = r.BasicAuth()
		if err := json.NewDecoder(r.Body).Decode(&requestBody); err != nil {
			t.Errorf("decode request: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"data":{"id":"msg_test"}}`))
	}))
	defer server.Close()

	s := &opencodeSession{workDir: workDir, serverURL: server.URL, serverPassword: "test-password", ctx: context.Background()}
	s.alive.Store(true)
	s.chatID.Store("ses_test")
	steered, err := s.SteerMessage("discord-message-42", "Check this", []core.ImageAttachment{{MimeType: "image/png", FileName: "plot.png", Data: []byte("png-bytes")}}, []core.FileAttachment{{MimeType: "text/plain", FileName: "notes.txt", Data: []byte("note-bytes")}})
	if err != nil {
		t.Fatalf("SteerMessage: %v", err)
	}
	if !steered {
		t.Fatal("SteerMessage did not admit the prompt")
	}
	if requestPath != "/api/session/ses_test/prompt" {
		t.Fatalf("request path = %q", requestPath)
	}
	if requestUser != "opencode" || requestPassword != "test-password" {
		t.Fatalf("unexpected basic auth user/password: %q / %q", requestUser, requestPassword)
	}
	if !strings.Contains(requestQuery, "location%5Bdirectory%5D=") {
		t.Fatalf("location query missing from %q", requestQuery)
	}
	if got := requestBody["delivery"]; got != "steer" {
		t.Fatalf("delivery = %#v, want steer", got)
	}
	if got := requestBody["text"]; got != "Check this" {
		t.Fatalf("text = %#v", got)
	}
	id, ok := requestBody["id"].(string)
	if !ok || !strings.HasPrefix(id, "msg_") {
		t.Fatalf("id = %#v, want stable OpenCode msg_ id", requestBody["id"])
	}
	files, ok := requestBody["files"].([]any)
	if !ok || len(files) != 2 {
		t.Fatalf("files = %#v, want image and document", requestBody["files"])
	}
	wantData := []string{"png-bytes", "note-bytes"}
	wantNames := []string{"plot.png", "notes.txt"}
	for i, raw := range files {
		file, ok := raw.(map[string]any)
		if !ok {
			t.Fatalf("file %d = %#v", i, raw)
		}
		uri, _ := file["uri"].(string)
		parts := strings.SplitN(uri, ",", 2)
		if len(parts) != 2 || !strings.HasSuffix(parts[0], ";base64") {
			t.Fatalf("file %d uri = %q, want data URL", i, uri)
		}
		decoded, err := base64.StdEncoding.DecodeString(parts[1])
		if err != nil || string(decoded) != wantData[i] {
			t.Fatalf("file %d data = %q, err=%v", i, decoded, err)
		}
		if file["name"] != wantNames[i] {
			t.Fatalf("file %d name = %#v", i, file["name"])
		}
	}
	if got := requestQuery; !strings.Contains(got, filepath.Base(workDir)) && workDir != "/" {
		t.Fatalf("request query does not identify work directory %q: %q", workDir, got)
	}
}

func TestOpencodeSessionBuildRunArgsUsesSharedServer(t *testing.T) {
	s := &opencodeSession{serverURL: "http://127.0.0.1:49375", workDir: "/repo"}
	args := s.buildRunArgs("hello", nil, "")
	want := []string{"--server", "http://127.0.0.1:49375", "run", "--format", "json", "--thinking"}
	if len(args) < len(want) {
		t.Fatalf("args = %#v", args)
	}
	for i := range want {
		if args[i] != want[i] {
			t.Fatalf("args = %#v, want prefix %#v", args, want)
		}
	}
}

func TestOpencodeSessionYoloUsesOpenCodeV2AutoFlag(t *testing.T) {
	s := &opencodeSession{mode: "yolo"}
	args := s.buildRunArgs("hello", nil, "")
	for _, arg := range args {
		if arg == "--dangerously-skip-permissions" {
			t.Fatal("OpenCode v2 does not accept the v1 permission flag")
		}
		if arg == "--auto" {
			return
		}
	}
	t.Fatalf("OpenCode v2 yolo run lacks --auto: %#v", args)
}

func TestOpenCodeChildEnvironmentOmitsDiscordCredentials(t *testing.T) {
	got := openCodeChildEnvironment(
		[]string{"PATH=/usr/bin", "DISCORD_BOT_TOKEN=secret-token", "OPENCODE_PASSWORD=server-password"},
		[]string{"DISCORD_OWNER_ID=123456789012345678", "HARNESS_OPENCODE_SERVER_URL=http://127.0.0.1:1234"},
	)
	joined := strings.Join(got, "\n")
	if strings.Contains(joined, "DISCORD_BOT_TOKEN=") || strings.Contains(joined, "DISCORD_OWNER_ID=") {
		t.Fatalf("OpenCode child received Discord credentials: %v", got)
	}
	if !strings.Contains(joined, "OPENCODE_PASSWORD=server-password") || !strings.Contains(joined, "HARNESS_OPENCODE_SERVER_URL=http://127.0.0.1:1234") {
		t.Fatalf("OpenCode child lost its server connection environment: %v", got)
	}
}
