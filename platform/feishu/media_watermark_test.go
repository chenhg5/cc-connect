package feishu

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func TestDownloadedMediaCompletesAfterNewerTextWithoutStaleTimestamp(t *testing.T) {
	tests := []struct {
		name     string
		msgType  string
		content  string
		parentID string
		batch    bool
		check    func(*testing.T, *core.Message)
	}{
		{"image batch", "image", `{"image_key":"image-key"}`, "", true, func(t *testing.T, msg *core.Message) {
			if len(msg.Images) != 1 || string(msg.Images[0].Data) != "media bytes" {
				t.Fatalf("image lost: %+v", msg)
			}
		}},
		{"reply image", "image", `{"image_key":"image-key"}`, "om_parent", false, func(t *testing.T, msg *core.Message) {
			if len(msg.Images) != 1 || string(msg.Images[0].Data) != "media bytes" {
				t.Fatalf("reply image lost: %+v", msg)
			}
		}},
		{"sticker", "sticker", `{"file_key":"sticker-key"}`, "", false, func(t *testing.T, msg *core.Message) {
			if len(msg.Images) != 1 || string(msg.Images[0].Data) != "media bytes" {
				t.Fatalf("sticker lost: %+v", msg)
			}
		}},
		{"audio", "audio", `{"file_key":"audio-key","duration":1000}`, "", false, func(t *testing.T, msg *core.Message) {
			if msg.Audio == nil || string(msg.Audio.Data) != "media bytes" {
				t.Fatalf("audio lost: %+v", msg)
			}
		}},
		{"video", "media", `{"file_key":"video-key","file_name":"clip.mp4"}`, "", false, func(t *testing.T, msg *core.Message) {
			if len(msg.Files) != 1 || string(msg.Files[0].Data) != "media bytes" {
				t.Fatalf("video lost: %+v", msg)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			started := make(chan struct{})
			release := make(chan struct{})
			var once sync.Once
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				once.Do(func() { close(started) })
				<-release
				_, _ = fmt.Fprint(w, "media bytes")
			}))
			defer srv.Close()
			defer func() {
				select {
				case <-release:
				default:
					close(release)
				}
			}()

			delivered := make(chan *core.Message, 2)
			p := &Platform{
				platformName:         "feishu",
				domain:               srv.URL,
				resourceDownloadHTTP: srv.Client(),
				fetchResourceToken:   func(context.Context) (string, error) { return "test-token", nil },
				threadIsolation:      true,
				handler:              func(_ core.Platform, msg *core.Message) { delivered <- msg },
			}
			const sessionKey = "feishu:oc_test:root:om_parent"
			admitted := p.admitInboundCreateTime(sessionKey, 1000)
			if !admitted {
				t.Fatal("original media was not admitted at ingress")
			}
			mediaDone := make(chan struct{})
			go func() {
				defer close(mediaDone)
				p.dispatchMessage(context.Background(), tt.msgType, tt.content, nil,
					"om_media", sessionKey, "", "", replyContext{admittedBeforeAsync: admitted}, tt.parentID, 1000)
			}()
			select {
			case <-started:
			case <-time.After(5 * time.Second):
				t.Fatal("media download did not start")
			}
			p.admitInboundCreateTime(sessionKey, 2000)
			p.dispatchMessage(context.Background(), "text", `{"text":"inspect the attachment"}`, nil,
				"om_text", sessionKey, "", "", replyContext{}, "", 2000)
			select {
			case msg := <-delivered:
				if msg.MessageID != "om_text" || msg.UserMessageTimeMs != 2000 {
					t.Fatalf("newer text was not delivered first: %+v", msg)
				}
			case <-time.After(5 * time.Second):
				t.Fatal("newer text was not delivered")
			}
			close(release)
			<-mediaDone
			if tt.batch {
				p.flushImageBatchForSession(sessionKey)
			}
			select {
			case msg := <-delivered:
				if msg.MessageID != "om_media" || msg.UserMessageTimeMs != 0 {
					t.Fatalf("late media retains stale ordering timestamp: %+v", msg)
				}
				tt.check(t, msg)
			case <-time.After(5 * time.Second):
				t.Fatal("downloaded media was not delivered")
			}
		})
	}
}

func TestReverseImageDownloadsCoalesceWithFollowingText(t *testing.T) {
	started := []chan struct{}{make(chan struct{}), make(chan struct{})}
	release := []chan struct{}{make(chan struct{}), make(chan struct{})}
	var startedOnce [2]sync.Once
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := 0
		if strings.Contains(r.URL.Path, "image-two") {
			idx = 1
		}
		startedOnce[idx].Do(func() { close(started[idx]) })
		<-release[idx]
		_, _ = fmt.Fprintf(w, "image-%d", idx+1)
	}))
	t.Cleanup(srv.Close)
	for _, ch := range release {
		ch := ch
		t.Cleanup(func() {
			select {
			case <-ch:
			default:
				close(ch)
			}
		})
	}
	delivered := make(chan *core.Message, 1)
	p := &Platform{
		platformName: "feishu", domain: srv.URL,
		resourceDownloadHTTP: srv.Client(),
		resourceChunkSize:    1 << 20,
		resourceMaxBytes:     defaultResourceMaxBytes,
		fetchResourceToken:   func(context.Context) (string, error) { return "test-token", nil },
		imageBatchWindow:     time.Minute, inboundCoalesceWindow: time.Minute,
		handler: func(_ core.Platform, msg *core.Message) { delivered <- msg },
	}
	p.userNameCache.Store("ou_test", "Test user")
	p.chatNameCache.Store("oc_test", "Test chat")
	const sessionKey = "feishu:oc_test:root:om_parent"
	finished := []chan struct{}{make(chan struct{}), make(chan struct{})}
	for i, key := range []string{"image-one", "image-two"} {
		if !p.admitInboundCreateTime(sessionKey, int64(1000+i)) {
			t.Fatalf("image %d was not admitted", i+1)
		}
		i, key := i, key
		go func() {
			defer close(finished[i])
			p.dispatchMessage(context.Background(), "image", fmt.Sprintf(`{"image_key":%q}`, key), nil,
				fmt.Sprintf("om_image_%d", i+1), sessionKey, "ou_test", "oc_test",
				replyContext{admittedBeforeAsync: true}, "", int64(1000+i))
		}()
	}
	for i := range started {
		select {
		case <-started[i]:
		case <-time.After(5 * time.Second):
			t.Fatalf("image %d download did not start", i+1)
		}
	}
	close(release[1])
	<-finished[1]
	close(release[0])
	<-finished[0]
	if !p.admitInboundCreateTime(sessionKey, 1002) {
		t.Fatal("following text was not admitted")
	}
	p.dispatchMessage(context.Background(), "text", `{"text":"describe both images"}`, nil,
		"om_text", sessionKey, "ou_test", "oc_test", replyContext{admittedBeforeAsync: true}, "", 1002)
	p.flushInboundSession(sessionKey)
	select {
	case msg := <-delivered:
		if msg.MessageID != "om_text" || msg.Content != "describe both images" || len(msg.Images) != 2 ||
			string(msg.Images[0].Data) != "image-2" || string(msg.Images[1].Data) != "image-1" {
			t.Fatalf("reverse-completion batch and text were not merged in delivery order: %+v", msg)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("merged message was not delivered")
	}
}

func TestOldTimeImageWithFreshIDKeepsOrderingHint(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitOff, 0)
	h.engage("ou_a")
	h.send("ou_a", "om_newer_text", "text", `{"text":"@_user_1 newer"}`, true, true)
	newer := h.expect()
	h.now -= 3 // A redelivery with a fresh ID but an older creation time.
	h.send("ou_a", "om_old_image_new_id", "image", awImageContent, false, true)
	image := h.expect()
	if image.MessageID != "om_old_image_new_id" || len(image.Images) != 1 {
		t.Fatalf("old image was not dispatched: id=%s images=%d", image.MessageID, len(image.Images))
	}
	if image.UserMessageTimeMs == 0 || image.UserMessageTimeMs >= newer.UserMessageTimeMs {
		t.Fatalf("old image bypassed ordering: image=%d newer=%d", image.UserMessageTimeMs, newer.UserMessageTimeMs)
	}
}

func TestImageBatchDoesNotMergeAdmittedImageWithOldReplay(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitOff, 0)
	h.p.imageBatchWindow = time.Minute
	agent := &watermarkRecordingAgent{sent: make(chan string, 8)}
	engine := core.NewEngine("media-watermark", agent, nil, "", core.LangEnglish)
	engine.SetSkipGit(true)
	engine.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	t.Cleanup(func() { _ = engine.Stop() })
	h.p.handler = func(p core.Platform, msg *core.Message) {
		h.received <- msg
		engine.ReceiveMessage(p, msg)
	}
	h.engage("ou_a")
	if id := awaitWatermarkAgentSend(t, agent.sent); id != awRootID {
		t.Fatalf("root turn sent %q", id)
	}
	h.send("ou_a", "om_valid_image", "image", awImageContent, false, true)
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.p.imageBatchMu.Lock()
		entry := h.p.imageBatch[awThreadKey]
		buffered := entry != nil && len(entry.images) == 1
		h.p.imageBatchMu.Unlock()
		if buffered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("valid image was not buffered")
		}
		runtime.Gosched()
	}
	h.now -= 3 // The second image has a fresh ID but predates the valid one.
	h.send("ou_a", "om_old_image", "image", awImageContent, false, true)
	valid := h.expect()
	old := h.expect()
	if valid.MessageID != "om_valid_image" || len(valid.Images) != 1 || valid.UserMessageTimeMs != 0 {
		t.Fatalf("valid image was not dispatched separately: %+v", valid)
	}
	if old.MessageID != "om_old_image" || len(old.Images) != 1 || old.UserMessageTimeMs != h.now {
		t.Fatalf("old replay borrowed admission from valid image: %+v", old)
	}
	if id := awaitWatermarkAgentSend(t, agent.sent); id != "om_valid_image" {
		t.Fatalf("valid image did not reach agent: %q", id)
	}
	select {
	case id := <-agent.sent:
		t.Fatalf("old replay reached agent: %q", id)
	case <-time.After(100 * time.Millisecond):
	}
}

func awaitWatermarkAgentSend(t *testing.T, sent <-chan string) string {
	t.Helper()
	select {
	case id := <-sent:
		return id
	case <-time.After(3 * time.Second):
		t.Fatal("agent did not receive message")
		return ""
	}
}

type watermarkRecordingAgent struct{ sent chan string }

func (a *watermarkRecordingAgent) Name() string { return "watermark-recorder" }
func (a *watermarkRecordingAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return &watermarkRecordingSession{sent: a.sent, events: make(chan core.Event, 8)}, nil
}
func (a *watermarkRecordingAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (a *watermarkRecordingAgent) Stop() error { return nil }

type watermarkRecordingSession struct {
	sent   chan string
	events chan core.Event
	mu     sync.Mutex
	closed bool
}

func (s *watermarkRecordingSession) Send(_ string, messageID string, _ []core.ImageAttachment, _ []core.FileAttachment) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closed {
		return fmt.Errorf("recording session closed")
	}
	s.sent <- messageID
	s.events <- core.Event{Type: core.EventResult, Content: "done", Done: true}
	return nil
}
func (s *watermarkRecordingSession) RespondPermission(string, core.PermissionResult) error {
	return nil
}
func (s *watermarkRecordingSession) Events() <-chan core.Event { return s.events }
func (s *watermarkRecordingSession) CurrentSessionID() string  { return "watermark-test" }
func (s *watermarkRecordingSession) Alive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed
}
func (s *watermarkRecordingSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.events)
	}
	return nil
}
