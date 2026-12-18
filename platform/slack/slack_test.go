package slack

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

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

func TestNew_ConfiguresTenMinuteDedupTTL(t *testing.T) {
	raw, err := New(map[string]any{
		"bot_token": "xoxb-test",
		"app_token": "xapp-test",
	})
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	p := raw.(*Platform)
	if p.dedup == nil {
		t.Fatal("dedup is nil, want initialized MessageDedup")
	}
	if got := p.dedup.TTL(); got != slackDedupTTL {
		t.Fatalf("dedup.TTL() = %v, want %v", got, slackDedupTTL)
	}
}

// Concurrent delivery of app_mention and message events (as happens when Start
// dispatches events asynchronously) must still deduplicate to a single turn.
func TestHandleEvent_ConcurrentDuplicateMentionDispatchesOnce(t *testing.T) {
	p, got := newDedupTestPlatform(t)
	var mu sync.Mutex
	var count int
	p.handler = func(_ core.Platform, m *core.Message) {
		mu.Lock()
		*got = append(*got, m)
		count++
		mu.Unlock()
	}

	ts := freshTS(1)
	start := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		<-start
		p.handleEvent(mentionEvent("C1", "U1", ts, "<@UBOT> /list"))
	}()
	go func() {
		defer wg.Done()
		<-start
		p.handleEvent(messageEvent("C1", "U1", ts, "<@UBOT> /list"))
	}()
	close(start)
	wg.Wait()

	if count != 1 {
		t.Fatalf("concurrent duplicate dispatched %d times, want 1", count)
	}
}

func threadMessageEvent(channel, threadTS, user, ts, text string) socketmode.Event {
	ev := &slackevents.MessageEvent{
		Channel:         channel,
		ChannelType:     "im",
		ThreadTimeStamp: threadTS,
		User:            user,
		TimeStamp:       ts,
		Text:            text,
	}
	return socketmode.Event{
		Type: socketmode.EventTypeEventsAPI,
		Data: slackevents.EventsAPIEvent{
			Type:       slackevents.CallbackEvent,
			InnerEvent: slackevents.EventsAPIInnerEvent{Type: "message", Data: ev},
		},
	}
}

func TestRunEventLoop_OrderedPerConversationAndConcurrentAcross(t *testing.T) {
	p, _ := newDedupTestPlatform(t)

	// Pick two conversation keys that land on different shards so we prove both
	// strict FIFO within a conversation and non-blocking concurrency across conversations.
	evA0 := threadMessageEvent("C1", "100.0", "U1", freshTS(1), "a0")
	shardA := p.eventShard(evA0)
	channelB := "C2"
	for i := 2; i < 100; i++ {
		cand := fmt.Sprintf("C%d", i)
		if p.eventShard(threadMessageEvent(cand, "200.0", "U1", freshTS(2), "b0")) != shardA {
			channelB = cand
			break
		}
	}
	p.channelNameCache[channelB] = "other"

	a0Started := make(chan struct{})
	releaseA0 := make(chan struct{})
	b0Done := make(chan struct{})

	var (
		mu       sync.Mutex
		orderA   []string
		inFlight int
		maxConc  int
	)
	p.handler = func(_ core.Platform, m *core.Message) {
		mu.Lock()
		inFlight++
		if inFlight > maxConc {
			maxConc = inFlight
		}
		mu.Unlock()
		defer func() {
			mu.Lock()
			inFlight--
			mu.Unlock()
		}()

		switch m.Content {
		case "a0":
			close(a0Started)
			<-releaseA0
		case "b0":
			close(b0Done)
			return
		}
		if strings.HasPrefix(m.Content, "a") {
			mu.Lock()
			orderA = append(orderA, m.Content)
			mu.Unlock()
		}
	}

	events := make(chan socketmode.Event, 16)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	done := make(chan struct{})
	go func() {
		p.runEventLoop(ctx, events)
		close(done)
	}()

	events <- evA0
	<-a0Started
	events <- threadMessageEvent("C1", "100.0", "U1", freshTS(3), "a1")
	events <- threadMessageEvent("C1", "100.0", "U1", freshTS(4), "a2")
	events <- threadMessageEvent("C1", "100.0", "U1", freshTS(5), "a3")
	events <- threadMessageEvent(channelB, "200.0", "U1", freshTS(6), "b0")

	// b0 on another conversation must complete while a0 is still blocked.
	select {
	case <-b0Done:
	case <-time.After(2 * time.Second):
		close(releaseA0)
		t.Fatal("conversation B blocked behind conversation A")
	}

	close(releaseA0)
	close(events)

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("runEventLoop did not exit after events channel closed")
	}

	wantOrder := []string{"a0", "a1", "a2", "a3"}
	mu.Lock()
	gotOrder := append([]string(nil), orderA...)
	observedMax := maxConc
	mu.Unlock()
	if strings.Join(gotOrder, ",") != strings.Join(wantOrder, ",") {
		t.Fatalf("conversation A order = %v, want %v", gotOrder, wantOrder)
	}
	if observedMax < 2 || observedMax > slackEventWorkers {
		t.Fatalf("max concurrent handlers = %d, want in [2, %d]", observedMax, slackEventWorkers)
	}
}

func TestRunEventLoop_ShutdownWaitsForInFlightAndDropsUnstarted(t *testing.T) {
	p, _ := newDedupTestPlatform(t)

	inFlightStarted := make(chan struct{})
	releaseInFlight := make(chan struct{})
	var (
		mu      sync.Mutex
		handled []string
		active  int
	)
	p.handler = func(_ core.Platform, m *core.Message) {
		mu.Lock()
		active++
		mu.Unlock()
		defer func() {
			mu.Lock()
			active--
			mu.Unlock()
		}()

		if m.Content == "inflight" {
			close(inFlightStarted)
			<-releaseInFlight
		}
		mu.Lock()
		handled = append(handled, m.Content)
		mu.Unlock()
	}

	events := make(chan socketmode.Event, 8)
	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel
	p.dispatchWG.Add(1)
	go func() {
		defer p.dispatchWG.Done()
		p.runEventLoop(ctx, events)
	}()

	events <- threadMessageEvent("C1", "300.0", "U1", freshTS(10), "inflight")
	<-inFlightStarted
	// Enqueue a second event on the same conversation while the first is in-flight.
	events <- threadMessageEvent("C1", "300.0", "U1", freshTS(11), "queued-after-stop")
	// Give the dispatch loop a moment to place the second event into the shard queue.
	time.Sleep(20 * time.Millisecond)

	stopDone := make(chan error, 1)
	go func() {
		stopDone <- p.Stop()
	}()

	// Stop must wait while the in-flight handler is still running.
	select {
	case err := <-stopDone:
		t.Fatalf("Stop returned early while handler was still in-flight (err=%v)", err)
	case <-time.After(50 * time.Millisecond):
	}

	close(releaseInFlight)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatalf("Stop returned error: %v", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Stop did not return after in-flight handler finished")
	}

	mu.Lock()
	defer mu.Unlock()
	if active != 0 {
		t.Fatalf("active handlers after Stop = %d, want 0", active)
	}
	if len(handled) != 1 || handled[0] != "inflight" {
		t.Fatalf("handled = %v, want [inflight] (unstarted queued events must be dropped on shutdown)", handled)
	}
}
