package cloudweb

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	"github.com/chenhg5/cc-connect/internal/testutil/logbuf"
)

func testSHA256(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func writeTestHandleFile(t *testing.T, root, rel string, data []byte) string {
	t.Helper()
	abs := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(abs), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(abs, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return abs
}

func TestBuildRegisterPayloadAttachmentHandles(t *testing.T) {
	without := buildRegisterPayloadWithOptions("cloud_web", "agent-a", "long_poll", false)
	if _, exists := without.Metadata[capAttachmentHandles]; exists {
		t.Fatalf("expected attachment_handles_v1 omitted when disabled, got %#v", without.Metadata)
	}
	with := buildRegisterPayloadWithOptions("cloud_web", "agent-a", "long_poll", true)
	if with.Metadata[capAttachmentHandles] != true {
		t.Fatalf("expected attachment_handles_v1=true, got %#v", with.Metadata)
	}
}

func TestAttachmentHandlesRoundTripInboundAndOutbound(t *testing.T) {
	dataDir := t.TempDir()
	attachDir := filepath.Join(dataDir, "attachments")
	payloadSize := 5 * 1024 * 1024 // >4 MiB CWIP JSON limit
	inFileBytes := make([]byte, payloadSize)
	for i := range inFileBytes {
		inFileBytes[i] = byte((i*31 + 7) & 0xff)
	}
	inImgBytes := make([]byte, payloadSize)
	copy(inImgBytes, "\x89PNG\r\n\x1a\n")
	for i := 8; i < len(inImgBytes); i++ {
		inImgBytes[i] = byte((i*17 + 3) & 0xff)
	}

	filePath := writeTestHandleFile(t, attachDir, "web-handles/in/conv1/att-file-1", inFileBytes)
	imgPath := writeTestHandleFile(t, attachDir, "web-handles/in/conv1/att-img-1", inImgBytes)

	var regMeta map[string]any
	var mu sync.Mutex
	var outbound []map[string]any
	sentInbound := false

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case defaultRegister:
			var reg wireRegister
			if err := json.NewDecoder(r.Body).Decode(&reg); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			regMeta = reg.Metadata
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(wireRegisterAck{
				Type:         "register_ack",
				OK:           true,
				Capabilities: []string{capText, capImage, capFile, capAttachmentHandles},
			})
		case defaultEvents:
			mu.Lock()
			already := sentInbound
			sentInbound = true
			mu.Unlock()
			if already {
				_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}})
				return
			}
			ev, _ := json.Marshal(wireInboundMessage{
				Type:       "message",
				MsgID:      "msg-large-1",
				SessionKey: "cloud_web:chat-1:agent-a",
				UserID:     "user-1",
				Content:    "inspect big attachments",
				ReplyCtx:   "turn-1",
				AttachmentHandles: []wireAttachmentHandle{
					{
						AttachmentID: "att-file-1",
						LocalPath:    filePath,
						Name:         "bundle.bin",
						Mime:         "application/octet-stream",
						Size:         int64(len(inFileBytes)),
						SHA256:       testSHA256(inFileBytes),
					},
					{
						AttachmentID: "att-img-1",
						LocalPath:    imgPath,
						Name:         "capture.png",
						Mime:         "image/png",
						Size:         int64(len(inImgBytes)),
						SHA256:       testSHA256(inImgBytes),
					},
				},
			})
			if len(ev) > 4096 {
				t.Fatalf("expected small handle frame, got %d bytes", len(ev))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"events": []json.RawMessage{ev}})
		case defaultSend:
			var m map[string]any
			if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
				t.Fatal(err)
			}
			mu.Lock()
			outbound = append(outbound, m)
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	p := mustNew(t, map[string]any{
		"token":       "secret",
		"transport":   "long_poll",
		"base_url":    srv.URL,
		"cc_data_dir": dataDir,
	})

	got := make(chan *core.Message, 1)
	if err := p.Start(func(_ core.Platform, msg *core.Message) {
		got <- msg
	}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Stop() }()

	var msg *core.Message
	select {
	case msg = <-got:
	case <-time.After(5 * time.Second):
		t.Fatal("timeout waiting for inbound attachment handle message")
	}

	mu.Lock()
	if regMeta[capAttachmentHandles] != true {
		t.Fatalf("expected register metadata to advertise %s, got %#v", capAttachmentHandles, regMeta)
	}
	mu.Unlock()

	if len(msg.Files) != 1 || len(msg.Files[0].Data) != payloadSize || testSHA256(msg.Files[0].Data) != testSHA256(inFileBytes) {
		t.Fatalf("inbound file mismatch: len=%d", len(msg.Files))
	}
	if len(msg.Images) != 1 || len(msg.Images[0].Data) != payloadSize || testSHA256(msg.Images[0].Data) != testSHA256(inImgBytes) {
		t.Fatalf("inbound image mismatch: len=%d", len(msg.Images))
	}

	outFileBytes := make([]byte, payloadSize)
	for i := range outFileBytes {
		outFileBytes[i] = byte((i*13 + 1) & 0xff)
	}
	if err := p.SendFile(context.Background(), msg.ReplyCtx, core.FileAttachment{
		MimeType: "application/octet-stream",
		FileName: "report.bin",
		Data:     outFileBytes,
	}); err != nil {
		t.Fatalf("SendFile: %v", err)
	}
	if err := p.SendImage(context.Background(), msg.ReplyCtx, core.ImageAttachment{
		MimeType: "image/png",
		FileName: "diagram.png",
		Data:     inImgBytes,
	}); err != nil {
		t.Fatalf("SendImage: %v", err)
	}
	// Small attachment still uses inline base64 even when handles are negotiated.
	smallBytes := []byte("small-payload")
	if err := p.SendFile(context.Background(), msg.ReplyCtx, core.FileAttachment{
		MimeType: "text/plain",
		FileName: "small.txt",
		Data:     smallBytes,
	}); err != nil {
		t.Fatalf("SendFile small: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(outbound) != 3 {
		t.Fatalf("expected 3 outbound frames, got %d", len(outbound))
	}
	for idx, wantName := range []string{"report.bin", "diagram.png"} {
		frame := outbound[idx]
		if _, hasData := frame["data"]; hasData {
			t.Fatalf("frame %d unexpectedly carried inline data", idx)
		}
		handleMap, ok := frame["attachment_handle"].(map[string]any)
		if !ok {
			t.Fatalf("frame %d missing attachment_handle: %#v", idx, frame)
		}
		if handleMap["name"] != wantName {
			t.Fatalf("frame %d name=%v want %s", idx, handleMap["name"], wantName)
		}
		localPath, _ := handleMap["local_path"].(string)
		if !strings.HasPrefix(localPath, attachDir) {
			t.Fatalf("outbound local_path %q not inside %q", localPath, attachDir)
		}
		diskBytes, err := os.ReadFile(localPath)
		if err != nil {
			t.Fatalf("read outbound handle file %q: %v", localPath, err)
		}
		want := outFileBytes
		if idx == 1 {
			want = inImgBytes
		}
		if len(diskBytes) != len(want) || testSHA256(diskBytes) != handleMap["sha256"] {
			t.Fatalf("outbound handle %d disk verification failed", idx)
		}
	}
	if outbound[2]["data"] != base64.StdEncoding.EncodeToString(smallBytes) {
		t.Fatalf("small file did not use inline base64: %#v", outbound[2])
	}
}

func TestAttachmentHandlesLegacyFallbackWhenNotNegotiated(t *testing.T) {
	dataDir := t.TempDir()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case defaultRegister:
			w.Header().Set("Content-Type", "application/json")
			// Legacy server does NOT advertise attachment_handles_v1.
			_ = json.NewEncoder(w).Encode(wireRegisterAck{
				Type:         "register_ack",
				OK:           true,
				Capabilities: []string{capText, capImage, capFile},
			})
		case defaultEvents:
			_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}})
		case defaultSend:
			var m map[string]any
			if err := json.NewDecoder(r.Body).Decode(&m); err != nil {
				t.Fatal(err)
			}
			if _, hasHandle := m["attachment_handle"]; hasHandle {
				t.Fatalf("legacy node received attachment_handle unexpectedly: %#v", m)
			}
			if _, hasData := m["data"]; !hasData {
				t.Fatalf("legacy node expected inline data: %#v", m)
			}
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	p := mustNew(t, map[string]any{
		"token":       "secret",
		"transport":   "long_poll",
		"base_url":    srv.URL,
		"cc_data_dir": dataDir,
	})
	if err := p.Start(func(core.Platform, *core.Message) {}); err != nil {
		t.Fatal(err)
	}
	defer func() { _ = p.Stop() }()

	big := make([]byte, 3*1024*1024)
	if err := p.SendFile(context.Background(), replyContext{SessionKey: "s", ReplyCtx: "r"}, core.FileAttachment{
		MimeType: "application/octet-stream",
		FileName: "legacy.bin",
		Data:     big,
	}); err != nil {
		t.Fatalf("legacy SendFile failed: %v", err)
	}
	if err := p.SendImage(context.Background(), replyContext{SessionKey: "s", ReplyCtx: "r"}, core.ImageAttachment{
		MimeType: "image/png",
		FileName: "legacy.png",
		Data:     big,
	}); err != nil {
		t.Fatalf("legacy SendImage failed: %v", err)
	}
}

func TestAttachmentHandlesSecurityRejections(t *testing.T) {
	attachDir := t.TempDir()
	outsideDir := t.TempDir()
	secretData := []byte("top-secret-outside")
	outsideFile := filepath.Join(outsideDir, "att-secret")
	if err := os.WriteFile(outsideFile, secretData, 0o600); err != nil {
		t.Fatal(err)
	}

	validData := []byte("hello-sandbox-payload")
	validSHA := testSHA256(validData)
	validPath := writeTestHandleFile(t, attachDir, "web-handles/in/c1/att-valid", validData)

	// Internal and external symlinks.
	symFile := filepath.Join(attachDir, "web-handles/in/c1/att-sym")
	if err := os.Symlink(outsideFile, symFile); err != nil {
		t.Fatal(err)
	}
	symInternal := filepath.Join(attachDir, "web-handles/in/c1/att-sym-int")
	if err := os.Symlink(validPath, symInternal); err != nil {
		t.Fatal(err)
	}
	symDir := filepath.Join(attachDir, "web-handles/in/symdir")
	if err := os.Symlink(outsideDir, symDir); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(attachDir, "web-handles/in/c1/att-dir"), 0o755); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name   string
		handle wireAttachmentHandle
	}{
		{
			name: "dotdot traversal",
			handle: wireAttachmentHandle{
				AttachmentID: "att-secret",
				LocalPath:    "../../" + filepath.Base(outsideDir) + "/att-secret",
				Name:         "secret.txt",
				Mime:         "text/plain",
				Size:         int64(len(secretData)),
				SHA256:       testSHA256(secretData),
			},
		},
		{
			name: "absolute path outside sandbox",
			handle: wireAttachmentHandle{
				AttachmentID: "att-secret",
				LocalPath:    outsideFile,
				Name:         "secret.txt",
				Mime:         "text/plain",
				Size:         int64(len(secretData)),
				SHA256:       testSHA256(secretData),
			},
		},
		{
			name: "symlink escaping sandbox",
			handle: wireAttachmentHandle{
				AttachmentID: "att-sym",
				LocalPath:    symFile,
				Name:         "sym.txt",
				Mime:         "text/plain",
				Size:         int64(len(secretData)),
				SHA256:       testSHA256(secretData),
			},
		},
		{
			name: "internal symlink inside sandbox",
			handle: wireAttachmentHandle{
				AttachmentID: "att-sym-int",
				LocalPath:    symInternal,
				Name:         "symint.txt",
				Mime:         "text/plain",
				Size:         int64(len(validData)),
				SHA256:       validSHA,
			},
		},
		{
			name: "symlink directory component",
			handle: wireAttachmentHandle{
				AttachmentID: "att-secret",
				LocalPath:    filepath.Join(symDir, "att-secret"),
				Name:         "symdir.txt",
				Mime:         "text/plain",
				Size:         int64(len(secretData)),
				SHA256:       testSHA256(secretData),
			},
		},
		{
			name: "sha256 mismatch",
			handle: wireAttachmentHandle{
				AttachmentID: "att-valid",
				LocalPath:    validPath,
				Name:         "valid.txt",
				Mime:         "text/plain",
				Size:         int64(len(validData)),
				SHA256:       strings.Repeat("0", 64),
			},
		},
		{
			name: "size mismatch",
			handle: wireAttachmentHandle{
				AttachmentID: "att-valid",
				LocalPath:    validPath,
				Name:         "valid.txt",
				Mime:         "text/plain",
				Size:         int64(len(validData) - 1),
				SHA256:       validSHA,
			},
		},
		{
			name: "exceeds max file bytes",
			handle: wireAttachmentHandle{
				AttachmentID: "att-valid",
				LocalPath:    validPath,
				Name:         "valid.txt",
				Mime:         "text/plain",
				Size:         defaultMaxHandleFileBytes + 1,
				SHA256:       validSHA,
			},
		},
		{
			name: "invalid attachment id",
			handle: wireAttachmentHandle{
				AttachmentID: "../att-valid",
				LocalPath:    validPath,
				Name:         "valid.txt",
				Mime:         "text/plain",
				Size:         int64(len(validData)),
				SHA256:       validSHA,
			},
		},
		{
			name: "basename mismatch",
			handle: wireAttachmentHandle{
				AttachmentID: "att-other",
				LocalPath:    validPath,
				Name:         "valid.txt",
				Mime:         "text/plain",
				Size:         int64(len(validData)),
				SHA256:       validSHA,
			},
		},
		{
			name: "directory target rejected",
			handle: wireAttachmentHandle{
				AttachmentID: "att-dir",
				LocalPath:    filepath.Join(attachDir, "web-handles/in/c1/att-dir"),
				Name:         "dir.txt",
				Mime:         "text/plain",
				Size:         0,
				SHA256:       testSHA256(nil),
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := readAttachmentHandle(attachDir, tc.handle, defaultMaxHandleFileBytes); err == nil {
				t.Fatalf("expected rejection for %s, got nil", tc.name)
			}
		})
	}

	// Symlink attachment_dir root itself must be rejected.
	symRoot := filepath.Join(t.TempDir(), "sym-attach-root")
	if err := os.Symlink(outsideDir, symRoot); err != nil {
		t.Fatal(err)
	}
	if _, err := readAttachmentHandle(symRoot, wireAttachmentHandle{
		AttachmentID: "att-secret",
		LocalPath:    filepath.Join(symRoot, "att-secret"),
		Name:         "secret.txt",
		Mime:         "text/plain",
		Size:         int64(len(secretData)),
		SHA256:       testSHA256(secretData),
	}, defaultMaxHandleFileBytes); err == nil {
		t.Fatal("expected symlink attachment_dir root to be rejected")
	}

	// Tampered inbound handle fails closed even when attachment_handles_v1 is negotiated.
	p := mustNew(t, map[string]any{
		"token":          "t",
		"transport":      "long_poll",
		"base_url":       "http://127.0.0.1",
		"attachment_dir": attachDir,
	})
	p.tp.(*pollTransport).setCaps(capabilitySet([]string{capText, capImage, capFile, capAttachmentHandles}))
	called := false
	p.handler = func(core.Platform, *core.Message) { called = true }
	badMsg, _ := json.Marshal(wireInboundMessage{
		Type: "message", MsgID: "bad-1", UserID: "user-1", Content: "hi", ReplyCtx: "r",
		AttachmentHandles: []wireAttachmentHandle{cases[0].handle},
	})
	p.handleMessage(badMsg)
	if called {
		t.Fatal("tampered attachment handle must fail closed without dispatching message")
	}

	// Outbound oversize rejected.
	oversize := make([]byte, 1024)
	if _, err := writeOutboundAttachmentHandle(attachDir, "r1", "file", "big.bin", "application/octet-stream", oversize, 512); err == nil {
		t.Fatal("expected oversize outbound attachment to fail")
	}
}

type stubAttachmentCapTransport struct {
	mu   sync.RWMutex
	caps map[string]bool
}

func (s *stubAttachmentCapTransport) Start(context.Context, inboundHandler) error { return nil }
func (s *stubAttachmentCapTransport) Stop() error                                 { return nil }
func (s *stubAttachmentCapTransport) Send(context.Context, map[string]any) error  { return nil }
func (s *stubAttachmentCapTransport) Capabilities() map[string]bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneCapabilities(s.caps)
}
func (s *stubAttachmentCapTransport) setCaps(caps map[string]bool) {
	s.mu.Lock()
	s.caps = caps
	s.mu.Unlock()
}

func TestAttachmentHandlesInboundRejectedWithoutCapability(t *testing.T) {
	t.Run("stub peer without capability", func(t *testing.T) {
		attachDir := t.TempDir()
		payload := []byte("valid-handle-payload")
		validPath := writeTestHandleFile(t, attachDir, "web-handles/in/conv1/att-valid", payload)

		stub := &stubAttachmentCapTransport{
			caps: capabilitySet([]string{capText, capImage, capFile}),
		}
		p := &Platform{
			name:                  "cloud_web",
			attachmentDir:         attachDir,
			inlineAttachmentLimit: defaultInlineAttachmentLimit,
			maxHandleFileBytes:    defaultMaxHandleFileBytes,
			tp:                    stub,
			replyCtxs:             make(map[string]string),
		}

		var dispatched []*core.Message
		p.handler = func(_ core.Platform, msg *core.Message) {
			dispatched = append(dispatched, msg)
		}

		var logs logbuf.Buffer
		prev := slog.Default()
		slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
		t.Cleanup(func() { slog.SetDefault(prev) })

		validHandle := wireAttachmentHandle{
			AttachmentID: "att-valid",
			LocalPath:    validPath,
			Name:         "report.txt",
			Mime:         "text/plain",
			Size:         int64(len(payload)),
			SHA256:       testSHA256(payload),
		}

		// Even with a valid handle and non-empty Content, the whole message must be rejected.
		rawValid, _ := json.Marshal(wireInboundMessage{
			Type:              "message",
			MsgID:             "msg-valid-no-cap",
			UserID:            "user-1",
			Content:           "hello with unnegotiated handle",
			ReplyCtx:          "turn-1",
			AttachmentHandles: []wireAttachmentHandle{validHandle},
		})
		p.handleMessage(rawValid)
		if len(dispatched) != 0 {
			t.Fatalf("expected no handler dispatch without capability, got %d", len(dispatched))
		}
		if !strings.Contains(logs.String(), "cloud_web: rejected inbound attachment handles without negotiated capability") ||
			!strings.Contains(logs.String(), "msg-valid-no-cap") {
			t.Fatalf("expected missing capability warning for msg-valid-no-cap, got %s", logs.String())
		}
		if strings.Contains(logs.String(), "cloud_web: rejected attachment handles") {
			t.Fatalf("unexpected handle decode attempt before capability check: %s", logs.String())
		}

		// A missing target under web-handles/ must never reach lstat/open in readAttachmentHandle.
		missingPath := filepath.Join(attachDir, "web-handles", "in", "conv1", "att-missing")
		rawMissing, _ := json.Marshal(wireInboundMessage{
			Type:     "message",
			MsgID:    "msg-missing-no-cap",
			UserID:   "user-1",
			Content:  "hello missing handle",
			ReplyCtx: "turn-2",
			AttachmentHandles: []wireAttachmentHandle{{
				AttachmentID: "att-missing",
				LocalPath:    missingPath,
				Name:         "missing.txt",
				Mime:         "text/plain",
				Size:         int64(len(payload)),
				SHA256:       testSHA256(payload),
			}},
		})
		p.handleMessage(rawMissing)
		if len(dispatched) != 0 {
			t.Fatalf("expected no handler dispatch for msg-missing-no-cap, got %d", len(dispatched))
		}
		if !strings.Contains(logs.String(), "msg-missing-no-cap") {
			t.Fatalf("expected missing capability warning for msg-missing-no-cap, got %s", logs.String())
		}
		if strings.Contains(logs.String(), "cloud_web: rejected attachment handles") {
			t.Fatalf("handle reader ran before capability check: %s", logs.String())
		}

		// On non-root Unix, a 0o000 file proves readAttachmentHandle never attempted to open it.
		if runtime.GOOS != "windows" && os.Geteuid() != 0 {
			nopermPath := writeTestHandleFile(t, attachDir, "web-handles/in/conv1/att-noperm", payload)
			if err := os.Chmod(nopermPath, 0o000); err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = os.Chmod(nopermPath, 0o600) })

			rawNoPerm, _ := json.Marshal(wireInboundMessage{
				Type:     "message",
				MsgID:    "msg-noperm-no-cap",
				UserID:   "user-1",
				Content:  "hello unreadable handle",
				ReplyCtx: "turn-3",
				AttachmentHandles: []wireAttachmentHandle{{
					AttachmentID: "att-noperm",
					LocalPath:    nopermPath,
					Name:         "noperm.txt",
					Mime:         "text/plain",
					Size:         int64(len(payload)),
					SHA256:       testSHA256(payload),
				}},
			})
			p.handleMessage(rawNoPerm)
			if len(dispatched) != 0 {
				t.Fatalf("expected no handler dispatch for msg-noperm-no-cap, got %d", len(dispatched))
			}
			if !strings.Contains(logs.String(), "msg-noperm-no-cap") {
				t.Fatalf("expected missing capability warning for msg-noperm-no-cap, got %s", logs.String())
			}
			if strings.Contains(logs.String(), "cloud_web: rejected attachment handles") || strings.Contains(logs.String(), "permission denied") {
				t.Fatalf("unreadable file was opened despite missing capability: %s", logs.String())
			}
		}

		// Control: once the peer negotiates attachment_handles_v1, the same valid handle dispatches.
		stub.setCaps(capabilitySet([]string{capText, capImage, capFile, capAttachmentHandles}))
		rawWithCap, _ := json.Marshal(wireInboundMessage{
			Type:              "message",
			MsgID:             "msg-with-cap",
			UserID:            "user-1",
			Content:           "hello with negotiated handle",
			ReplyCtx:          "turn-4",
			AttachmentHandles: []wireAttachmentHandle{validHandle},
		})
		p.handleMessage(rawWithCap)
		if len(dispatched) != 1 {
			t.Fatalf("expected 1 dispatched message after capability negotiation, got %d", len(dispatched))
		}
		if dispatched[0].MessageID != "msg-with-cap" || len(dispatched[0].Files) != 1 || string(dispatched[0].Files[0].Data) != string(payload) {
			t.Fatalf("unexpected dispatched message after capability negotiation: %#v", dispatched[0])
		}
	})

	for _, tc := range []struct {
		name     string
		peerCaps []string
	}{
		{name: "long_poll peer explicit caps without handle cap", peerCaps: []string{capText, capImage, capFile}},
		{name: "long_poll legacy peer omitting caps", peerCaps: nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dataDir := t.TempDir()
			attachDir := filepath.Join(dataDir, "attachments")
			payload := []byte("e2e-unnegotiated-handle-payload")
			filePath := writeTestHandleFile(t, attachDir, "web-handles/in/conv1/att-e2e", payload)

			var logs logbuf.Buffer
			prev := slog.Default()
			slog.SetDefault(slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
			t.Cleanup(func() { slog.SetDefault(prev) })

			var mu sync.Mutex
			sentBatch := false
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch r.URL.Path {
				case defaultRegister:
					w.Header().Set("Content-Type", "application/json")
					_ = json.NewEncoder(w).Encode(wireRegisterAck{
						Type:         "register_ack",
						OK:           true,
						Capabilities: tc.peerCaps,
					})
				case defaultEvents:
					mu.Lock()
					already := sentBatch
					sentBatch = true
					mu.Unlock()
					if already {
						_ = json.NewEncoder(w).Encode(map[string]any{"events": []any{}})
						return
					}
					evRejected, _ := json.Marshal(wireInboundMessage{
						Type:       "message",
						MsgID:      "e2e-unneg-1",
						SessionKey: "cloud_web:chat-1:agent-a",
						UserID:     "user-1",
						Content:    "hello unnegotiated",
						ReplyCtx:   "turn-1",
						AttachmentHandles: []wireAttachmentHandle{{
							AttachmentID: "att-e2e",
							LocalPath:    filePath,
							Name:         "report.txt",
							Mime:         "text/plain",
							Size:         int64(len(payload)),
							SHA256:       testSHA256(payload),
						}},
					})
					evPlain, _ := json.Marshal(wireInboundMessage{
						Type:       "message",
						MsgID:      "e2e-plain-2",
						SessionKey: "cloud_web:chat-1:agent-a",
						UserID:     "user-1",
						Content:    "plain follow-up",
						ReplyCtx:   "turn-2",
					})
					_ = json.NewEncoder(w).Encode(map[string]any{
						"events": []json.RawMessage{evRejected, evPlain},
					})
				default:
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer srv.Close()

			p := mustNew(t, map[string]any{
				"token":       "secret",
				"transport":   "long_poll",
				"base_url":    srv.URL,
				"cc_data_dir": dataDir,
			})

			var gotMu sync.Mutex
			var got []*core.Message
			plainCh := make(chan *core.Message, 2)
			if err := p.Start(func(_ core.Platform, msg *core.Message) {
				gotMu.Lock()
				got = append(got, msg)
				gotMu.Unlock()
				plainCh <- msg
			}); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = p.Stop() }()

			select {
			case msg := <-plainCh:
				if msg.MessageID != "e2e-plain-2" || msg.Content != "plain follow-up" {
					t.Fatalf("unexpected first dispatched message: %#v", msg)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("timeout waiting for plain follow-up message")
			}

			gotMu.Lock()
			if len(got) != 1 {
				gotMu.Unlock()
				t.Fatalf("expected only plain follow-up dispatched, got %d messages", len(got))
			}
			gotMu.Unlock()

			if !strings.Contains(logs.String(), "cloud_web: rejected inbound attachment handles without negotiated capability") ||
				!strings.Contains(logs.String(), "e2e-unneg-1") {
				t.Fatalf("expected missing capability warning for e2e-unneg-1, got %s", logs.String())
			}
			if strings.Contains(logs.String(), "cloud_web: rejected attachment handles") {
				t.Fatalf("unexpected handle decode attempt before capability check: %s", logs.String())
			}
		})
	}
}
