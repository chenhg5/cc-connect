package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

type promptCaptureServer struct {
	mu     sync.Mutex
	params []map[string]any
}

func (s *promptCaptureServer) lastParams() map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.params) == 0 {
		return nil
	}
	return s.params[len(s.params)-1]
}

// startPromptCaptureACP wires an in-memory ACP server that records every
// session/prompt params object and answers with a terminal end_turn result.
func startPromptCaptureACP(t *testing.T) (*transport, *promptCaptureServer, context.CancelFunc) {
	t.Helper()
	clientIn, serverOut := io.Pipe()
	serverIn, clientOut := io.Pipe()
	srv := &promptCaptureServer{}
	tr := newTransport(clientIn, clientOut, nil, nil)
	ctx, cancel := context.WithCancel(context.Background())
	go tr.readLoop(ctx)
	go func() {
		defer func() { _ = serverOut.Close() }()
		br := bufio.NewReader(serverIn)
		enc := json.NewEncoder(serverOut)
		for {
			line, err := br.ReadBytes('\n')
			if err != nil {
				return
			}
			var req struct {
				ID     json.RawMessage `json:"id"`
				Method string          `json:"method"`
				Params map[string]any  `json:"params"`
			}
			if json.Unmarshal(line, &req) != nil || req.Method == "" {
				continue
			}
			if req.Method == "session/prompt" {
				srv.mu.Lock()
				srv.params = append(srv.params, req.Params)
				srv.mu.Unlock()
			}
			_ = enc.Encode(map[string]any{
				"jsonrpc": "2.0",
				"id":      req.ID,
				"result":  map[string]any{"stopReason": "end_turn"},
			})
		}
	}()
	return tr, srv, cancel
}

func newTestACPSession(tr *transport, workDir string) *acpSession {
	s := &acpSession{
		workDir:       workDir,
		events:        make(chan core.Event, 8),
		ctx:           context.Background(),
		permByID:      make(map[string]permState),
		toolInputByID: make(map[string]string),
		tr:            tr,
	}
	s.alive.Store(true)
	s.acpSessID = "acp-sess-1"
	return s
}

func TestSendWithMetaEmitsStructuredSenderAndAttachments(t *testing.T) {
	tr, srv, cancel := startPromptCaptureACP(t)
	defer cancel()
	workDir := t.TempDir()
	s := newTestACPSession(tr, workDir)

	meta := core.PromptMeta{
		Sender: core.SenderMeta{
			Platform:   "feishu",
			SenderID:   "ou_user",
			UnionID:    "on_union",
			SenderName: "Alice",
			ChatID:     "oc_chat",
			ThreadID:   "omt_topic",
			RootID:     "om_root",
			MessageID:  "om_9",
			Mentions: []core.MentionInfo{
				{ID: "ou_m", UnionID: "on_m", Name: "Bob"},
			},
		},
	}
	files := []core.FileAttachment{{
		MimeType: "application/pdf",
		Data:     []byte("%PDF-data"),
		FileName: "report.pdf",
	}}
	images := []core.ImageAttachment{{
		MimeType: "image/png",
		Data:     []byte("\x89PNG-data"),
	}}

	if err := s.SendWithMeta("please analyze", "om_9", images, files, meta); err != nil {
		t.Fatalf("SendWithMeta: %v", err)
	}

	params := srv.lastParams()
	if params == nil {
		t.Fatal("no session/prompt captured")
	}
	if params["sessionId"] != "acp-sess-1" {
		t.Fatalf("sessionId = %v", params["sessionId"])
	}
	metaBlock, ok := params["_meta"].(map[string]any)
	if !ok {
		t.Fatalf("_meta missing from session/prompt params: %#v", params)
	}
	ccBlock, ok := metaBlock["cc_connect"].(map[string]any)
	if !ok {
		t.Fatalf("_meta.cc_connect missing: %#v", metaBlock)
	}
	sender, ok := ccBlock["sender"].(map[string]any)
	if !ok {
		t.Fatalf("sender missing: %#v", ccBlock)
	}
	wantSender := map[string]any{
		"platform":    "feishu",
		"sender_id":   "ou_user",
		"union_id":    "on_union",
		"sender_name": "Alice",
		"chat_id":     "oc_chat",
		"thread_id":   "omt_topic",
		"root_id":     "om_root",
		"message_id":  "om_9",
	}
	for k, want := range wantSender {
		if got := sender[k]; got != want {
			t.Errorf("sender[%s] = %#v, want %#v", k, got, want)
		}
	}
	mentions, ok := sender["mentions"].([]any)
	if !ok || len(mentions) != 1 {
		t.Fatalf("mentions = %#v", sender["mentions"])
	}
	m0, _ := mentions[0].(map[string]any)
	if m0["id"] != "ou_m" || m0["union_id"] != "on_m" || m0["name"] != "Bob" {
		t.Fatalf("mention = %#v", m0)
	}

	atts, ok := ccBlock["attachments"].([]any)
	if !ok || len(atts) != 2 {
		t.Fatalf("attachments = %#v, want 2 (file + image)", ccBlock["attachments"])
	}
	byKind := map[string]map[string]any{}
	for _, raw := range atts {
		a, _ := raw.(map[string]any)
		kind, _ := a["kind"].(string)
		byKind[kind] = a
	}
	for _, kind := range []string{"file", "image"} {
		a, ok := byKind[kind]
		if !ok {
			t.Fatalf("missing %s attachment in %#v", kind, atts)
		}
		path, _ := a["path"].(string)
		if path == "" {
			t.Fatalf("%s attachment has no path: %#v", kind, a)
		}
		if !filepath.IsAbs(path) {
			t.Fatalf("%s attachment path not absolute: %q", kind, path)
		}
		if _, err := os.Stat(path); err != nil {
			t.Fatalf("%s attachment path not on disk: %v", kind, err)
		}
		// Owner/message scoping keeps one sender's files out of another's dir.
		rel, err := filepath.Rel(workDir, path)
		if err != nil {
			t.Fatalf("rel path: %v", err)
		}
		wantPrefix := filepath.Join(".cc-connect", "attachments", "on_union", "om_9")
		if !strings.HasPrefix(rel, wantPrefix+string(filepath.Separator)) {
			t.Fatalf("%s path %q not under %q", kind, rel, wantPrefix)
		}
		if a["message_id"] != "om_9" {
			t.Errorf("%s message_id = %#v, want om_9", kind, a["message_id"])
		}
		if _, ok := a["id"].(string); !ok {
			t.Errorf("%s attachment missing id: %#v", kind, a)
		}
	}
	fileAtt := byKind["file"]
	if fileAtt["filename"] != "report.pdf" || fileAtt["mime_type"] != "application/pdf" || fileAtt["size"] != float64(len("%PDF-data")) {
		t.Fatalf("file attachment metadata = %#v", fileAtt)
	}
	imgAtt := byKind["image"]
	if imgAtt["mime_type"] != "image/png" || imgAtt["size"] != float64(len("\x89PNG-data")) {
		t.Fatalf("image attachment metadata = %#v", imgAtt)
	}

	// The text tail stays for ACP agents that do not read _meta.
	blocks, _ := params["prompt"].([]any)
	if len(blocks) == 0 {
		t.Fatal("prompt blocks empty")
	}
	first, _ := blocks[0].(map[string]any)
	text, _ := first["text"].(string)
	if !strings.Contains(text, "Files saved locally") || !strings.Contains(text, "report.pdf") {
		t.Fatalf("prompt text missing file reference: %q", text)
	}
}

func TestSendWithoutMetaKeepsLegacyLayoutAndNoMetaBlock(t *testing.T) {
	tr, srv, cancel := startPromptCaptureACP(t)
	defer cancel()
	workDir := t.TempDir()
	s := newTestACPSession(tr, workDir)

	files := []core.FileAttachment{{MimeType: "text/plain", Data: []byte("hi"), FileName: "a.txt"}}
	if err := s.Send("plain prompt", "om_10", nil, files); err != nil {
		t.Fatalf("Send: %v", err)
	}
	params := srv.lastParams()
	if params == nil {
		t.Fatal("no session/prompt captured")
	}
	// Without sender metadata the block still carries the trustworthy
	// attachment signal, but no sender object.
	metaBlock, _ := params["_meta"].(map[string]any)
	ccBlock, _ := metaBlock["cc_connect"].(map[string]any)
	if ccBlock == nil {
		t.Fatalf("expected attachment _meta block: %#v", params["_meta"])
	}
	if _, hasSender := ccBlock["sender"]; hasSender {
		t.Fatalf("Send without sender metadata must not emit sender: %#v", ccBlock["sender"])
	}
	want := filepath.Join(workDir, ".cc-connect", "attachments", "om_10", "a.txt")
	if _, err := os.Stat(want); err != nil {
		t.Fatalf("legacy attachment path %s missing: %v", want, err)
	}

	// No files and no sender -> no _meta at all.
	if err := s.Send("bare prompt", "om_11", nil, nil); err != nil {
		t.Fatalf("Send bare: %v", err)
	}
	if _, ok := srv.lastParams()["_meta"]; ok {
		t.Fatalf("bare Send must not emit _meta: %#v", srv.lastParams()["_meta"])
	}
}

func TestBuildCCConnectMetaOmitsEmptySender(t *testing.T) {
	if got := buildCCConnectMeta(core.SenderMeta{}, nil); got != nil {
		t.Fatalf("expected nil meta for empty sender/attachments, got %#v", got)
	}
	got := buildCCConnectMeta(core.SenderMeta{Platform: "wecom", SenderID: "u1"}, []core.AttachmentMeta{{Path: "/x/f.sav", Size: 3}})
	if got == nil {
		t.Fatal("expected meta")
	}
	sender, _ := got["sender"].(map[string]any)
	if sender["platform"] != "wecom" || sender["sender_id"] != "u1" {
		t.Fatalf("sender = %#v", sender)
	}
	if _, hasUnion := sender["union_id"]; hasUnion {
		t.Fatalf("empty union_id should be omitted: %#v", sender)
	}
}
