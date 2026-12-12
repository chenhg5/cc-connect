package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"

	"github.com/chenhg5/cc-connect/core"
)

// appMentionEvent wraps an AppMentionEvent in the socketmode/EventsAPI envelope
// that handleEvent unwraps. Request is nil so handleEvent skips the socket Ack.
func appMentionEvent(ev *slackevents.AppMentionEvent) socketmode.Event {
	return socketmode.Event{
		Type: socketmode.EventTypeEventsAPI,
		Data: slackevents.EventsAPIEvent{
			Type: slackevents.CallbackEvent,
			InnerEvent: slackevents.EventsAPIInnerEvent{
				Type: "app_mention",
				Data: ev,
			},
		},
	}
}

func TestHandleEvent_EditedAppMentionIgnored(t *testing.T) {
	var calls int
	p := &Platform{
		channelNameCache: map[string]string{"C1": "general"},
		handler:          func(core.Platform, *core.Message) { calls++ },
	}
	p.userNameCache.Store("U1", "Alice") // seed caches so a missed guard fails cleanly, not via nil client
	// A current ts keeps the old-message guard from dropping the event first,
	// so a regressed Edited guard would let this reach the handler (calls == 1).
	now := time.Now().Unix()
	p.handleEvent(appMentionEvent(&slackevents.AppMentionEvent{
		User:      "U1",
		Text:      "<@B> redo it",
		Channel:   "C1",
		TimeStamp: fmt.Sprintf("%d.000100", now),
		Edited:    &slackevents.Edited{User: "U1", TimeStamp: fmt.Sprintf("%d.000000", now+1)},
	}))
	if calls != 0 {
		t.Fatalf("edited app_mention dispatched %d messages, want 0", calls)
	}
}

func TestHandleEvent_NormalAppMentionDispatches(t *testing.T) {
	var calls int
	p := &Platform{
		channelNameCache: map[string]string{"C1": "general"},
		handler:          func(core.Platform, *core.Message) { calls++ },
	}
	p.userNameCache.Store("U1", "Alice") // avoid nil client in resolveUserName
	// A realistic (current) ts, like a real mention: passes the old-message
	// guard and, with no Edited marker, must reach the handler.
	p.handleEvent(appMentionEvent(&slackevents.AppMentionEvent{
		User:      "U1",
		Text:      "<@B> run tests",
		Channel:   "C1",
		TimeStamp: fmt.Sprintf("%d.000200", time.Now().Unix()),
	}))
	if calls != 1 {
		t.Fatalf("normal app_mention dispatched %d messages, want 1", calls)
	}
}

func TestStripAppMentionText(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "strips bot mention prefix",
			in:   "<@U0BOT123> run tests",
			want: "run tests",
		},
		{
			name: "empty mention becomes empty text",
			in:   "<@U0BOT123> ",
			want: "",
		},
		{
			name: "plain text remains unchanged",
			in:   "run tests",
			want: "run tests",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := stripAppMentionText(tt.in); got != tt.want {
				t.Fatalf("stripAppMentionText(%q) = %q, want %q", tt.in, got, tt.want)
			}
		})
	}
}

func TestReplyContextReactionTS(t *testing.T) {
	tests := []struct {
		name string
		rc   replyContext
		want string
	}{
		{
			name: "mention inside a thread targets the mention, not the root",
			rc:   replyContext{channel: "C1", timestamp: "1700000000.000100", msgTS: "1700000500.000200"},
			want: "1700000500.000200",
		},
		{
			name: "top-level mention where root and message coincide",
			rc:   replyContext{channel: "C1", timestamp: "1700000000.000100", msgTS: "1700000000.000100"},
			want: "1700000000.000100",
		},
		{
			name: "reconstructed context (cron, send-to-session) falls back to the thread root",
			rc:   replyContext{channel: "C1", timestamp: "1700000000.000100"},
			want: "1700000000.000100",
		},
		{
			name: "slash-command context has no reaction target",
			rc:   replyContext{channel: "C1"},
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := tt.rc.reactionTS(); got != tt.want {
				t.Fatalf("reactionTS() = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestDownloadSlackFile_HTMLDetection(t *testing.T) {
	// Test that we detect HTML responses (Slack login page) and return an error
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Simulate Slack returning HTML login page when auth is missing
		w.Header().Set("Content-Type", "text/html")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("<!DOCTYPE html><html><body>Please login</body></html>"))
	}))
	defer ts.Close()

	p := &Platform{botToken: "xoxb-test-token"}
	_, err := p.downloadSlackFile(ts.URL)
	if err == nil {
		t.Fatal("expected error for HTML response, got nil")
	}
	// Should detect HTML prefix
	if err != nil && err.Error() == "" {
		t.Fatal("expected non-empty error message")
	}
}

func TestDownloadSlackFile_MissingAuth(t *testing.T) {
	// Test that we return an error for non-200 status codes
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		w.Write([]byte("unauthorized"))
	}))
	defer ts.Close()

	p := &Platform{botToken: "xoxb-test-token"}
	_, err := p.downloadSlackFile(ts.URL)
	if err == nil {
		t.Fatal("expected error for 401 response, got nil")
	}
}

func TestDownloadSlackFile_Success(t *testing.T) {
	// Test successful binary download
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify Authorization header is set
		auth := r.Header.Get("Authorization")
		if auth != "Bearer xoxb-test-token" {
			t.Errorf("expected Authorization header 'Bearer xoxb-test-token', got %q", auth)
		}
		w.Header().Set("Content-Type", "image/png")
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("\x89PNG\r\n\x1a\n")) // PNG magic bytes
	}))
	defer ts.Close()

	p := &Platform{botToken: "xoxb-test-token"}
	data, err := p.downloadSlackFile(ts.URL)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(data) != 8 {
		t.Errorf("expected 8 bytes, got %d", len(data))
	}
}

func TestDownloadSlackFile_EmptyURL(t *testing.T) {
	p := &Platform{botToken: "xoxb-test-token"}
	_, err := p.downloadSlackFile("")
	if err == nil {
		t.Fatal("expected error for empty URL, got nil")
	}
}

func TestParseSlackInnerEventFiles(t *testing.T) {
	raw := json.RawMessage(`{"type":"app_mention","user":"U1","text":"<@B> hi","files":[{"id":"F1","name":"a.pdf","mimetype":"application/pdf","url_private_download":"http://example/f"}]}`)
	files := parseSlackInnerEventFiles(&raw)
	if len(files) != 1 {
		t.Fatalf("len(files) = %d, want 1", len(files))
	}
	if files[0].Name != "a.pdf" || files[0].Mimetype != "application/pdf" {
		t.Fatalf("unexpected file: %+v", files[0])
	}
}

func TestProcessSlackFileShares_GenericFile(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("%PDF-1.4 minimal"))
	}))
	defer ts.Close()

	p := &Platform{botToken: "xoxb-test"}
	images, audio, docs := p.processSlackFileShares([]slackevents.File{
		{
			ID:                 "Fpdf",
			Name:               "doc.pdf",
			Mimetype:           "application/pdf",
			URLPrivateDownload: ts.URL,
		},
	})
	if len(images) != 0 || audio != nil {
		t.Fatalf("expected only doc file, got images=%d audio=%v", len(images), audio)
	}
	if len(docs) != 1 {
		t.Fatalf("len(docs) = %d, want 1", len(docs))
	}
	if docs[0].FileName != "doc.pdf" || docs[0].MimeType != "application/pdf" {
		t.Fatalf("unexpected doc: %+v", docs[0])
	}
	if string(docs[0].Data) != "%PDF-1.4 minimal" {
		t.Fatalf("unexpected data %q", docs[0].Data)
	}
}

func TestProcessSlackFileShares_ImageVsDoc(t *testing.T) {
	imgSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("fakepng"))
	}))
	defer imgSrv.Close()
	txtSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte("hello"))
	}))
	defer txtSrv.Close()

	p := &Platform{botToken: "xoxb-test"}
	images, audio, docs := p.processSlackFileShares([]slackevents.File{
		{ID: "1", Name: "x.png", Mimetype: "image/png", URLPrivateDownload: imgSrv.URL},
		{ID: "2", Name: "n.txt", Mimetype: "text/plain", URLPrivateDownload: txtSrv.URL},
	})
	if audio != nil {
		t.Fatal("unexpected audio")
	}
	if len(images) != 1 || len(docs) != 1 {
		t.Fatalf("want 1 image 1 doc, got images=%d docs=%d", len(images), len(docs))
	}
	if images[0].MimeType != "image/png" {
		t.Errorf("image mime: %q", images[0].MimeType)
	}
	if docs[0].MimeType != "text/plain" || string(docs[0].Data) != "hello" {
		t.Errorf("unexpected text file: %+v", docs[0])
	}
}

func TestProcessSlackFileShares_EmptyMimeBecomesOctetStream(t *testing.T) {
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		w.Write([]byte{0, 1, 2})
	}))
	defer ts.Close()

	p := &Platform{botToken: "xoxb-test"}
	_, _, docs := p.processSlackFileShares([]slackevents.File{
		{ID: "z", Name: "blob.bin", Mimetype: "", URLPrivateDownload: ts.URL},
	})
	if len(docs) != 1 || docs[0].MimeType != "application/octet-stream" {
		t.Fatalf("got %+v", docs)
	}
}

// newDedupTestPlatform returns a Platform wired for handleEvent tests: the name
// caches are pre-seeded so resolveUserName / resolveChannelNameForMsg never
// reach for the (nil) API client.
func newDedupTestPlatform(t *testing.T) (*Platform, *[]*core.Message) {
	t.Helper()
	var got []*core.Message
	p := &Platform{
		allowFrom:        "*",
		sessionScope:     "channel",
		channelNameCache: map[string]string{"C1": "product"},
	}
	p.userNameCache.Store("U1", "Jim")
	p.handler = func(_ core.Platform, msg *core.Message) { got = append(got, msg) }
	return p, &got
}

// freshTS returns a Slack ts that is newer than core.StartTime, so the adapter's
// post-restart old-message filter does not drop the event before the dedup guard.
func freshTS(seq int) string {
	return fmt.Sprintf("%d.%06d", time.Now().Add(time.Minute).Unix(), seq)
}

// mentionEvent builds the socketmode event Slack delivers for the app_mention
// subscription; messageEvent builds the one it delivers for message.channels.
// A message that @-mentions the bot produces both.
func mentionEvent(channel, user, ts, text string) socketmode.Event {
	return socketmode.Event{
		Type: socketmode.EventTypeEventsAPI,
		Data: slackevents.EventsAPIEvent{
			Type: slackevents.CallbackEvent,
			InnerEvent: slackevents.EventsAPIInnerEvent{
				Data: &slackevents.AppMentionEvent{
					User: user, Channel: channel, TimeStamp: ts, Text: text,
				},
			},
		},
	}
}

func messageEvent(channel, user, ts, text string) socketmode.Event {
	return socketmode.Event{
		Type: socketmode.EventTypeEventsAPI,
		Data: slackevents.EventsAPIEvent{
			Type: slackevents.CallbackEvent,
			InnerEvent: slackevents.EventsAPIInnerEvent{
				Data: &slackevents.MessageEvent{
					User: user, Channel: channel, TimeStamp: ts, Text: text,
				},
			},
		},
	}
}

// A message that mentions the bot arrives twice — once as app_mention, once as
// message. Before the dedup guard both were dispatched: the first started a
// turn and the second hit the still-busy session, so every mention drew a
// "message queued" reply and burned a second turn.
func TestHandleEvent_MentionDeliveredTwiceDispatchesOnce(t *testing.T) {
	p, got := newDedupTestPlatform(t)
	ts := freshTS(1)
	text := "a quick intro to <@UBOT> for the team"

	p.handleEvent(mentionEvent("C1", "U1", ts, text))
	p.handleEvent(messageEvent("C1", "U1", ts, text))

	if len(*got) != 1 {
		t.Fatalf("dispatched %d times, want 1", len(*got))
	}
	if (*got)[0].MessageID != ts {
		t.Errorf("MessageID = %q, want %q", (*got)[0].MessageID, ts)
	}
}

// Order must not matter: Slack does not guarantee which subscription lands first.
func TestHandleEvent_MentionDedupIsOrderIndependent(t *testing.T) {
	p, got := newDedupTestPlatform(t)
	ts := freshTS(1)

	p.handleEvent(messageEvent("C1", "U1", ts, "hello <@UBOT>"))
	p.handleEvent(mentionEvent("C1", "U1", ts, "hello <@UBOT>"))

	if len(*got) != 1 {
		t.Fatalf("dispatched %d times, want 1", len(*got))
	}
}

// The guard must key on the message, not the channel: distinct messages still
// get through, including the same ts seen in two different channels.
func TestHandleEvent_DistinctMessagesStillDispatch(t *testing.T) {
	p, got := newDedupTestPlatform(t)
	p.channelNameCache["C2"] = "other"

	p.handleEvent(messageEvent("C1", "U1", freshTS(1), "first"))
	p.handleEvent(messageEvent("C1", "U1", freshTS(2), "second"))
	p.handleEvent(messageEvent("C2", "U1", freshTS(1), "same ts, other channel"))

	if len(*got) != 3 {
		t.Fatalf("dispatched %d times, want 3", len(*got))
	}
}

func TestDedupKey(t *testing.T) {
	if got := dedupKey("C1", "123.456"); got != "C1:123.456" {
		t.Errorf("dedupKey = %q, want %q", got, "C1:123.456")
	}
	// An empty ts must produce an empty key — core.MessageDedup never treats
	// the empty string as a duplicate, so such events are never swallowed.
	if got := dedupKey("C1", ""); got != "" {
		t.Errorf("dedupKey with empty ts = %q, want empty", got)
	}
}

func TestParseReconnectMaxBackoff(t *testing.T) {
	if got, err := parseReconnectMaxBackoff(nil); err != nil || got != defaultSlackReconnectMaxBackoff {
		t.Fatalf("nil -> (%v, %v), want (%v, nil)", got, err, defaultSlackReconnectMaxBackoff)
	}
	if got, err := parseReconnectMaxBackoff("5m"); err != nil || got != 5*time.Minute {
		t.Fatalf("\"5m\" -> (%v, %v), want (5m, nil)", got, err)
	}
	if got, err := parseReconnectMaxBackoff("90s"); err != nil || got != 90*time.Second {
		t.Fatalf("\"90s\" -> (%v, %v), want (90s, nil)", got, err)
	}
	if got, err := parseReconnectMaxBackoff(120); err != nil || got != 2*time.Minute {
		t.Fatalf("120 -> (%v, %v), want (2m, nil)", got, err)
	}
	for _, bad := range []any{"0s", "-5m", "nope", 0, -10, true} {
		if _, err := parseReconnectMaxBackoff(bad); err == nil {
			t.Fatalf("expected error for invalid reconnect_max_backoff %#v", bad)
		}
	}
}

func TestRunSocketMode_CapsOversizedBackoffAndRestarts(t *testing.T) {
	p := &Platform{reconnectMaxBackoff: 60 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel

	var runs atomic.Int32
	restarted := make(chan struct{})
	p.socketRunWG.Add(1)
	go func() {
		defer p.socketRunWG.Done()
		p.runSocketMode(ctx, func(runCtx context.Context) error {
			if runs.Add(1) == 1 {
				p.handleEvent(socketmode.Event{
					Type: socketmode.EventTypeConnectionError,
					Data: &slack.ConnectionErrorEvent{
						Attempt:  16,
						Backoff:  2 * time.Hour,
						ErrorObj: errors.New("dial tcp: network unreachable"),
					},
				})
				<-runCtx.Done()
				return runCtx.Err()
			}
			close(restarted)
			<-runCtx.Done()
			return runCtx.Err()
		})
	}()

	select {
	case <-restarted:
	case <-time.After(2 * time.Second):
		_ = p.Stop()
		t.Fatalf("runSocketMode did not restart within cap (runs=%d)", runs.Load())
	}

	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}

func TestRunSocketMode_ConnectedClearsPendingCapTimer(t *testing.T) {
	p := &Platform{reconnectMaxBackoff: 80 * time.Millisecond}
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel

	var runs atomic.Int32
	firstEntered := make(chan struct{})
	p.socketRunWG.Add(1)
	go func() {
		defer p.socketRunWG.Done()
		p.runSocketMode(ctx, func(runCtx context.Context) error {
			if runs.Add(1) == 1 {
				close(firstEntered)
			}
			<-runCtx.Done()
			return runCtx.Err()
		})
	}()

	<-firstEntered
	p.handleEvent(socketmode.Event{
		Type: socketmode.EventTypeConnectionError,
		Data: &slack.ConnectionErrorEvent{Attempt: 15, Backoff: time.Hour, ErrorObj: errors.New("blip")},
	})
	p.handleEvent(socketmode.Event{Type: socketmode.EventTypeConnected})

	time.Sleep(160 * time.Millisecond)
	if got := runs.Load(); got != 1 {
		_ = p.Stop()
		t.Fatalf("runs = %d, want 1 (EventTypeConnected must cancel pending cap timer)", got)
	}
	if err := p.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
}
