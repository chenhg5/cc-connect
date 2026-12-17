package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

type recordedFeishuRequest struct {
	Method  string
	Path    string
	MsgType string
	Content string
}

type streamMentionTestAgent struct {
	chunks []string
	nextID atomic.Uint64
}

func (a *streamMentionTestAgent) Name() string { return "stream-mention-test" }
func (a *streamMentionTestAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return &streamMentionTestSession{
		id:     fmt.Sprintf("sm-%d", a.nextID.Add(1)),
		chunks: append([]string(nil), a.chunks...),
		events: make(chan core.Event, 16),
	}, nil
}
func (a *streamMentionTestAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (a *streamMentionTestAgent) Stop() error { return nil }

type streamMentionTestSession struct {
	id     string
	chunks []string
	events chan core.Event
	mu     sync.Mutex
	closed bool
}

func (s *streamMentionTestSession) Send(_, _ string, _ []core.ImageAttachment, _ []core.FileAttachment) error {
	go func() {
		var full strings.Builder
		for i, chunk := range s.chunks {
			if i > 0 {
				time.Sleep(30 * time.Millisecond)
			}
			full.WriteString(chunk)
			s.mu.Lock()
			closed := s.closed
			if !closed {
				s.events <- core.Event{Type: core.EventText, Content: chunk, SessionID: s.id}
			}
			s.mu.Unlock()
			if closed {
				return
			}
		}
		time.Sleep(30 * time.Millisecond)
		s.mu.Lock()
		defer s.mu.Unlock()
		if !s.closed {
			s.events <- core.Event{Type: core.EventResult, Content: full.String(), SessionID: s.id, Done: true}
		}
	}()
	return nil
}

func (s *streamMentionTestSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *streamMentionTestSession) Events() <-chan core.Event                             { return s.events }
func (s *streamMentionTestSession) CurrentSessionID() string                              { return s.id }
func (s *streamMentionTestSession) Alive() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return !s.closed
}
func (s *streamMentionTestSession) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if !s.closed {
		s.closed = true
		close(s.events)
	}
	return nil
}

// TestFeishuStreamPreview_PreservesOutboundNativeMentions is the regression
// test for issue #2565: when stream preview is enabled together with
// resolve_mentions + mention_map, finalizing a streamed reply containing a
// resolvable @mention must delete the interactive preview card and deliver a
// MsgTypeText message with Feishu's native <at user_id="..."> tag so Feishu
// fires the mention notification. Non-mention replies must still finalize the
// interactive preview card in place.
func TestFeishuStreamPreview_PreservesOutboundNativeMentions(t *testing.T) {
	const (
		appID     = "cli_stream_mention"
		appSecret = "secret"
		chatID    = "oc_stream_mention_group"
		botOpenID = "ou_synthetic_bot_b"
	)

	runTurn := func(t *testing.T, chunks []string) []recordedFeishuRequest {
		t.Helper()

		var (
			mu     sync.Mutex
			reqs   []recordedFeishuRequest
			msgSeq int
		)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			switch {
			case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
				writeJSON(t, w, map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "t"})
			case r.URL.Path == "/open-apis/im/v1/messages" && r.Method == http.MethodPost:
				body, _ := io.ReadAll(r.Body)
				var payload struct {
					MsgType string `json:"msg_type"`
					Content string `json:"content"`
				}
				if err := json.Unmarshal(body, &payload); err != nil {
					t.Errorf("unmarshal create message body: %v", err)
				}
				mu.Lock()
				msgSeq++
				id := fmt.Sprintf("om_msg_%d", msgSeq)
				reqs = append(reqs, recordedFeishuRequest{
					Method:  r.Method,
					Path:    r.URL.Path,
					MsgType: payload.MsgType,
					Content: payload.Content,
				})
				mu.Unlock()
				writeJSON(t, w, map[string]any{"code": 0, "data": map[string]any{"message_id": id}})
			case strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/") && r.Method == http.MethodPatch:
				body, _ := io.ReadAll(r.Body)
				var payload struct {
					Content string `json:"content"`
				}
				if err := json.Unmarshal(body, &payload); err != nil {
					t.Errorf("unmarshal patch message body: %v", err)
				}
				mu.Lock()
				reqs = append(reqs, recordedFeishuRequest{
					Method:  r.Method,
					Path:    r.URL.Path,
					Content: payload.Content,
				})
				mu.Unlock()
				writeJSON(t, w, map[string]any{"code": 0})
			case strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/") && r.Method == http.MethodDelete:
				mu.Lock()
				reqs = append(reqs, recordedFeishuRequest{
					Method: r.Method,
					Path:   r.URL.Path,
				})
				mu.Unlock()
				writeJSON(t, w, map[string]any{"code": 0})
			default:
				t.Errorf("unexpected HTTP request %s %s", r.Method, r.URL.Path)
				writeJSON(t, w, map[string]any{"code": 0})
			}
		}))
		defer srv.Close()

		p := &Platform{
			platformName:       "feishu",
			domain:             srv.URL,
			appID:              appID,
			appSecret:          appSecret,
			useInteractiveCard: true,
			resolveMentions:    true,
			mentionMap:         map[string]string{"Bot-B": botOpenID},
			client:             lark.NewClient(appID, appSecret, lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client())),
			replayClient:       lark.NewClient(appID, appSecret, lark.WithEnableTokenCache(false), lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client())),
		}
		p.chatMemberCache.Store(chatID, &chatMemberEntry{
			members:   map[string]string{},
			fetchedAt: time.Now(),
		})

		engine := core.NewEngine("feishu-stream-mention", &streamMentionTestAgent{chunks: chunks}, []core.Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), core.LangEnglish)
		engine.SetSkipGit(true)
		engine.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
		engine.SetReplyFooterEnabled(false)
		engine.SetStreamPreviewCfg(core.StreamPreviewCfg{
			Enabled:       true,
			IntervalMs:    10,
			MinDeltaChars: 1,
			MaxChars:      2000,
		})
		t.Cleanup(func() {
			if err := engine.Stop(); err != nil {
				t.Errorf("engine.Stop: %v", err)
			}
		})

		engine.ReceiveMessage(p, &core.Message{
			SessionKey: "feishu:" + chatID + ":ou_user",
			Platform:   "feishu",
			UserID:     "ou_user",
			Content:    "ping Bot-B",
			ReplyCtx:   replyContext{chatID: chatID},
		})

		deadline := time.Now().Add(5 * time.Second)
		for time.Now().Before(deadline) {
			sessions := engine.GetSessions().AllSessions()
			if len(sessions) > 0 && !sessions[0].Busy() {
				break
			}
			time.Sleep(10 * time.Millisecond)
		}
		sessions := engine.GetSessions().AllSessions()
		if len(sessions) == 0 || sessions[0].Busy() {
			t.Fatal("agent turn did not finish")
		}

		mu.Lock()
		defer mu.Unlock()
		return append([]recordedFeishuRequest(nil), reqs...)
	}

	t.Run("resolvable mention replaces preview card with native text mention", func(t *testing.T) {
		reqs := runTurn(t, []string{"@Bot-B ", "hello"})

		var sawPreviewCreate, sawPreviewDelete, sawFinalTextMention bool
		for _, r := range reqs {
			if r.Method == http.MethodPost && r.Path == "/open-apis/im/v1/messages" && r.MsgType == larkim.MsgTypeInteractive {
				sawPreviewCreate = true
			}
			if r.Method == http.MethodDelete && r.Path == "/open-apis/im/v1/messages/om_msg_1" {
				sawPreviewDelete = true
			}
			if r.Method == http.MethodPost && r.Path == "/open-apis/im/v1/messages" && r.MsgType == larkim.MsgTypeText {
				var body struct {
					Text string `json:"text"`
				}
				if err := json.Unmarshal([]byte(r.Content), &body); err != nil {
					t.Fatalf("unmarshal text content: %v", err)
				}
				if strings.Contains(body.Text, `<at user_id="ou_synthetic_bot_b">Bot-B</at>`) && strings.Contains(body.Text, "hello") {
					sawFinalTextMention = true
				}
			}
		}

		if !sawPreviewCreate {
			t.Fatalf("expected initial interactive preview card, got requests: %+v", reqs)
		}
		if !sawPreviewDelete {
			t.Fatalf("expected preview card om_msg_1 to be deleted before sending native mention, got requests: %+v", reqs)
		}
		if !sawFinalTextMention {
			t.Fatalf("expected final text message with native <at user_id=%q>Bot-B</at>, got requests: %+v", botOpenID, reqs)
		}
	})

	t.Run("non-mention email keeps preview card in place", func(t *testing.T) {
		reqs := runTurn(t, []string{"Report sent to ", "a@b.com"})

		for _, r := range reqs {
			if r.Method == http.MethodDelete {
				t.Fatalf("unexpected preview delete for non-mention reply: %+v", reqs)
			}
			if r.Method == http.MethodPost && r.MsgType == larkim.MsgTypeText {
				t.Fatalf("unexpected text fallback for non-mention reply: %+v", reqs)
			}
		}
	})
}

func TestShouldKeepPreviewOnFinish_Mentions(t *testing.T) {
	const chatID = "oc_test_group"
	rc := replyContext{chatID: chatID}

	newPlatform := func(useCard, resolveMentions bool) *Platform {
		p := &Platform{
			platformName:       "feishu",
			useInteractiveCard: useCard,
			resolveMentions:    resolveMentions,
			mentionMap:         map[string]string{"Bot-B": "ou_bot_b"},
		}
		p.chatMemberCache.Store(chatID, &chatMemberEntry{
			members:   map[string]string{"Alice": "ou_alice"},
			fetchedAt: time.Now(),
		})
		return p
	}

	cases := []struct {
		name            string
		useCard         bool
		resolveMentions bool
		rctx            any
		finalText       string
		want            bool
	}{
		{"interactive card disabled", false, true, rc, "hello", false},
		{"resolve_mentions disabled keeps preview", true, false, rc, "@Bot-B hello", true},
		{"plain text without at sign", true, true, rc, "hello world", true},
		{"email is not a mention", true, true, rc, "contact a@b.com", true},
		{"mentionMap match forces text fallback", true, true, rc, "@Bot-B hello", false},
		{"group member match forces text fallback", true, true, rc, "hi @Alice check this", false},
		{"pre-resolved at tag forces text fallback", true, false, rc, `<at user_id="ou_bot_b">Bot-B</at> hi`, false},
		{"card json stays in place", true, true, rc, `{"schema":"2.0","body":{"elements":[{"tag":"markdown","content":"@Bot-B"}]}}`, true},
		{"empty text preserves default", true, true, rc, "", true},
		{"missing chatID stays in place", true, true, replyContext{}, "@Bot-B hello", true},
	}

	ctx := context.Background()
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			p := newPlatform(tc.useCard, tc.resolveMentions)
			if got := p.ShouldKeepPreviewOnFinish(ctx, tc.rctx, tc.finalText); got != tc.want {
				t.Errorf("ShouldKeepPreviewOnFinish(%q) = %v, want %v", tc.finalText, got, tc.want)
			}
		})
	}
}
