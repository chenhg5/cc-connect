package weixin

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

var (
	awTestPNG = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n', 0x01, 0x02}
)

type awTestHarness struct {
	t        *testing.T
	p        *Platform
	received chan *core.Message
	nowMs    int64
	nextID   int64
}

func newAWTestHarness(t *testing.T, mode string, waitSecs int, handler http.HandlerFunc) *awTestHarness {
	t.Helper()
	if handler == nil {
		handler = func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/download":
				enc := r.URL.Query().Get("encrypted_query_param")
				if strings.HasPrefix(enc, "file-") {
					_, _ = w.Write([]byte("content-" + enc))
				} else {
					_, _ = w.Write(awTestPNG)
				}
			case "/ilink/bot/getconfig":
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"ret":0,"typing_ticket":"tt"}`))
			default:
				http.NotFound(w, r)
			}
		}
	}
	srv := httptest.NewServer(handler)
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})

	opts := map[string]any{
		"token":                "test-token",
		"base_url":             srv.URL,
		"cdn_base_url":         srv.URL,
		"attachment_wait":      mode,
		"dedup_window_seconds": 60,
	}
	if waitSecs > 0 {
		opts["attachment_wait_secs"] = waitSecs
	}
	plat, err := New(opts)
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	p := plat.(*Platform)
	p.cdnHttpClient = srv.Client()
	t.Cleanup(func() { _ = p.Stop() })

	return &awTestHarness{
		t:        t,
		p:        p,
		received: make(chan *core.Message, 32),
		nowMs:    time.Now().UnixMilli(),
		nextID:   100,
	}
}

func (h *awTestHarness) send(user, tok string, items ...messageItem) int64 {
	h.t.Helper()
	h.nowMs += 10
	h.nextID++
	msg := &weixinMessage{
		MessageType:  messageTypeUser,
		FromUserID:   user,
		MessageID:    h.nextID,
		Seq:          h.nextID,
		CreateTimeMs: h.nowMs,
		ContextToken: tok,
		ItemList:     items,
	}
	h.p.dispatchInbound(context.Background(), msg, func(_ core.Platform, m *core.Message) {
		h.received <- m
	})
	return h.nextID
}

func (h *awTestHarness) expect(timeout time.Duration) *core.Message {
	h.t.Helper()
	select {
	case m := <-h.received:
		return m
	case <-time.After(timeout):
		h.t.Fatal("timed out waiting for dispatched message")
		return nil
	}
}

func (h *awTestHarness) expectNone(d time.Duration) {
	h.t.Helper()
	select {
	case m := <-h.received:
		h.t.Fatalf("unexpected message dispatched: id=%s content=%q images=%d files=%d",
			m.MessageID, m.Content, len(m.Images), len(m.Files))
	case <-time.After(d):
	}
}

func awTextItem(s string) messageItem {
	return messageItem{Type: messageItemText, TextItem: &textItem{Text: s}}
}

func awImageItem(enc string) messageItem {
	return messageItem{Type: messageItemImage, ImageItem: &imageItem{Media: &cdnMedia{EncryptQueryParam: enc}}}
}

func TestParseAttachmentWaitOptions(t *testing.T) {
	mode, ttl, err := parseAttachmentWaitOptions(map[string]any{})
	if err != nil || mode != attachmentWaitOff || ttl != 20*time.Second {
		t.Fatalf("defaults = (%q, %v, %v), want (off, 20s, nil)", mode, ttl, err)
	}
	mode, ttl, err = parseAttachmentWaitOptions(map[string]any{
		"attachment_wait":      " NEXT ",
		"attachment_wait_secs": 45,
	})
	if err != nil || mode != attachmentWaitNext || ttl != 45*time.Second {
		t.Fatalf("next = (%q, %v, %v), want (next, 45s, nil)", mode, ttl, err)
	}
	mode, ttl, err = parseAttachmentWaitOptions(map[string]any{
		"attachment_wait":      "next",
		"attachment_wait_secs": 9999,
	})
	if err != nil || ttl != maxAttachmentWaitSecs*time.Second {
		t.Fatalf("capped = (%q, %v, %v), want ttl=%ds", mode, ttl, err, maxAttachmentWaitSecs)
	}
	for _, bad := range []map[string]any{
		{"attachment_wait": 123},
		{"attachment_wait": "mention"},
		{"attachment_wait": "invalid"},
		{"attachment_wait_secs": 0},
		{"attachment_wait_secs": -5},
		{"attachment_wait_secs": 1.5},
		{"attachment_wait_secs": "20"},
		{"attachment_wait_secs": true},
	} {
		if _, _, err := parseAttachmentWaitOptions(bad); err == nil {
			t.Fatalf("expected error for %#v", bad)
		}
	}
}

func TestAttachmentWaitOff_ImmediateDispatch(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitOff, 0, nil)
	h.send("u1@im.wechat", "tok-1", awImageItem("img-1"))
	m1 := h.expect(2 * time.Second)
	if len(m1.Images) != 1 {
		t.Fatalf("expected immediate image dispatch, got %+v", m1)
	}
	h.send("u1@im.wechat", "tok-2", awTextItem("hello"))
	m2 := h.expect(2 * time.Second)
	if m2.Content != "hello" || len(m2.Images) != 0 {
		t.Fatalf("expected immediate text dispatch, got %+v", m2)
	}
}

func TestAttachmentWaitNext_MergesAttachmentsAndTextInOrder(t *testing.T) {
	key := []byte("0123456789abcdef")
	keyB64 := "MDEyMzQ1Njc4OWFiY2RlZg=="
	h := newAWTestHarness(t, attachmentWaitNext, 60, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download" {
			http.NotFound(w, r)
			return
		}
		enc := r.URL.Query().Get("encrypted_query_param")
		if strings.HasPrefix(enc, "file-") {
			ct, err := encryptAESECB([]byte("body-"+enc), key)
			if err != nil {
				t.Fatal(err)
			}
			_, _ = w.Write(ct)
			return
		}
		_, _ = w.Write(awTestPNG)
	})

	fileA := messageItem{
		Type:     messageItemFile,
		FileItem: &fileItem{FileName: "a.txt", Media: &cdnMedia{EncryptQueryParam: "file-a", AESKey: keyB64}},
	}
	h.send("u1@im.wechat", "tok-1", fileA)
	h.send("u1@im.wechat", "tok-2", awImageItem("img-b"))
	h.expectNone(80 * time.Millisecond)

	// Text + own image merges staged [fileA, imgB] before own image.
	askID := h.send("u1@im.wechat", "tok-3", awTextItem("请总结这些材料"), awImageItem("img-c"))
	msg := h.expect(2 * time.Second)
	if msg.MessageID != strconv.FormatInt(askID, 10) {
		t.Fatalf("MessageID = %s, want %d", msg.MessageID, askID)
	}
	if msg.Content != "请总结这些材料" {
		t.Fatalf("Content = %q", msg.Content)
	}
	if len(msg.Files) != 1 || msg.Files[0].FileName != "a.txt" || string(msg.Files[0].Data) != "body-file-a" {
		t.Fatalf("unexpected files: %+v", msg.Files)
	}
	if len(msg.Images) != 2 {
		t.Fatalf("expected 2 images (staged + own), got %d", len(msg.Images))
	}
	rc, ok := msg.ReplyCtx.(*replyContext)
	if !ok || rc.contextToken != "tok-3" || !rc.inbound {
		t.Fatalf("unexpected replyContext: %+v", msg.ReplyCtx)
	}
	h.expectNone(80 * time.Millisecond)

	// Plain text with empty stage dispatches immediately.
	h.send("u1@im.wechat", "tok-4", awTextItem("普通转发文字"))
	m2 := h.expect(2 * time.Second)
	if m2.Content != "普通转发文字" || len(m2.Images) != 0 || len(m2.Files) != 0 {
		t.Fatalf("unexpected immediate text: %+v", m2)
	}
}

func TestAttachmentWaitNext_PollLoopBatchPreservesIngressOrder(t *testing.T) {
	var updatesCalls atomic.Int32
	now := time.Now().UnixMilli()
	pollCtx, cancelPoll := context.WithCancel(context.Background())
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ilink/bot/getupdates":
			if r.Body != nil {
				_, _ = io.Copy(io.Discard, r.Body)
			}
			w.Header().Set("Content-Type", "application/json")
			if updatesCalls.Add(1) == 1 {
				resp := getUpdatesResp{
					GetUpdatesBuf: "buf-1",
					Msgs: []weixinMessage{
						{
							MessageType:  messageTypeUser,
							FromUserID:   "u1@im.wechat",
							MessageID:    1,
							Seq:          1,
							CreateTimeMs: now + 1,
							ContextToken: "t1",
							ItemList:     []messageItem{awImageItem("img-1")},
						},
						{
							MessageType:  messageTypeUser,
							FromUserID:   "u1@im.wechat",
							MessageID:    2,
							Seq:          2,
							CreateTimeMs: now + 2,
							ContextToken: "t2",
							ItemList:     []messageItem{awImageItem("img-2")},
						},
						{
							MessageType:  messageTypeUser,
							FromUserID:   "u1@im.wechat",
							MessageID:    3,
							Seq:          3,
							CreateTimeMs: now + 3,
							ContextToken: "t3",
							ItemList:     []messageItem{awTextItem("summarize batch")},
						},
					},
				}
				_ = json.NewEncoder(w).Encode(resp)
				return
			}
			select {
			case <-r.Context().Done():
			case <-pollCtx.Done():
			}
		case "/download":
			_, _ = w.Write(awTestPNG)
		default:
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ret":0}`))
		}
	}))
	t.Cleanup(func() {
		cancelPoll()
		srv.CloseClientConnections()
		srv.Close()
	})

	plat, err := New(map[string]any{
		"token":           "t",
		"base_url":        srv.URL,
		"cdn_base_url":    srv.URL,
		"attachment_wait": "next",
	})
	if err != nil {
		t.Fatal(err)
	}
	p := plat.(*Platform)
	p.cdnHttpClient = srv.Client()

	got := make(chan *core.Message, 4)
	if err := p.Start(func(_ core.Platform, m *core.Message) {
		got <- m
	}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = p.Stop() })

	select {
	case m := <-got:
		if m.MessageID != "3" || m.Content != "summarize batch" || len(m.Images) != 2 {
			t.Fatalf("unexpected merged pollLoop batch: %+v", m)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for pollLoop merged batch")
	}
}

func TestAttachmentWaitNext_SlowDownloadCompletesAfterInstruction(t *testing.T) {
	startedA := make(chan struct{})
	releaseA := make(chan struct{})
	key := []byte("0123456789abcdef")
	keyB64 := "MDEyMzQ1Njc4OWFiY2RlZg=="

	h := newAWTestHarness(t, attachmentWaitNext, 60, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download" {
			http.NotFound(w, r)
			return
		}
		enc := r.URL.Query().Get("encrypted_query_param")
		if enc == "file-slow" {
			close(startedA)
			<-releaseA
			ct, _ := encryptAESECB([]byte("slow-file-bytes"), key)
			_, _ = w.Write(ct)
			return
		}
		_, _ = w.Write(awTestPNG)
	})

	slowFile := messageItem{
		Type:     messageItemFile,
		FileItem: &fileItem{FileName: "slow.pdf", Media: &cdnMedia{EncryptQueryParam: "file-slow", AESKey: keyB64}},
	}
	h.send("u1@im.wechat", "tok-1", slowFile)
	select {
	case <-startedA:
	case <-time.After(2 * time.Second):
		t.Fatal("slow download did not start")
	}

	// Instruction + fast image arrive while slowFile is still downloading.
	doneDispatch := make(chan struct{})
	h.nowMs += 10
	h.nextID++
	go func(id, ts int64) {
		defer close(doneDispatch)
		h.p.dispatchInbound(context.Background(), &weixinMessage{
			MessageType:  messageTypeUser,
			FromUserID:   "u1@im.wechat",
			MessageID:    id,
			Seq:          id,
			CreateTimeMs: ts,
			ContextToken: "tok-2",
			ItemList:     []messageItem{awTextItem("总结"), awImageItem("img-fast")},
		}, func(_ core.Platform, m *core.Message) {
			h.received <- m
		})
	}(h.nextID, h.nowMs)

	h.expectNone(80 * time.Millisecond)
	close(releaseA)
	<-doneDispatch

	msg := h.expect(2 * time.Second)
	if msg.Content != "总结" || len(msg.Files) != 1 || string(msg.Files[0].Data) != "slow-file-bytes" || len(msg.Images) != 1 {
		t.Fatalf("slow download did not join instruction: %+v", msg)
	}
}

func TestAttachmentWaitNext_SenderIsolation(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitNext, 60, nil)
	h.send("userA@im.wechat", "tok-a", awImageItem("img-a"))
	h.expectNone(50 * time.Millisecond)

	// Sender B's /new and ordinary text must not touch Sender A's stage.
	h.send("userB@im.wechat", "tok-b1", awTextItem("/new"))
	mB1 := h.expect(2 * time.Second)
	if mB1.Content != "/new" {
		t.Fatalf("unexpected B1: %+v", mB1)
	}
	h.send("userB@im.wechat", "tok-b2", awTextItem("B's text"))
	mB2 := h.expect(2 * time.Second)
	if mB2.Content != "B's text" || len(mB2.Images) != 0 {
		t.Fatalf("sender B consumed sender A's attachment: %+v", mB2)
	}

	h.send("userA@im.wechat", "tok-a2", awTextItem("A's text"))
	mA := h.expect(2 * time.Second)
	if mA.Content != "A's text" || len(mA.Images) != 1 {
		t.Fatalf("sender A lost attachment: %+v", mA)
	}
}

type awWatermarkAgent struct {
	sent chan string
}

func (a *awWatermarkAgent) Name() string           { return "aw-mock" }
func (a *awWatermarkAgent) SetWorkDir(string)      {}
func (a *awWatermarkAgent) GetWorkDir() string     { return "" }
func (a *awWatermarkAgent) SetModel(string)        {}
func (a *awWatermarkAgent) GetModel() string       { return "" }
func (a *awWatermarkAgent) Stop() error            { return nil }
func (a *awWatermarkAgent) SetSessionEnv([]string) {}
func (a *awWatermarkAgent) StartSession(_ context.Context, _ string) (core.AgentSession, error) {
	return &awWatermarkSession{sent: a.sent}, nil
}
func (a *awWatermarkAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (a *awWatermarkAgent) DeleteSession(context.Context, string) error { return nil }

type awWatermarkSession struct {
	sent   chan string
	events chan core.Event
}

func (s *awWatermarkSession) Send(prompt, _ string, _ []core.ImageAttachment, _ []core.FileAttachment) error {
	if s.events == nil {
		s.events = make(chan core.Event, 4)
	}
	s.sent <- prompt
	s.events <- core.Event{Type: core.EventResult, Content: "ok:" + prompt, Done: true}
	return nil
}
func (s *awWatermarkSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *awWatermarkSession) Events() <-chan core.Event {
	if s.events == nil {
		s.events = make(chan core.Event, 4)
	}
	return s.events
}
func (s *awWatermarkSession) CurrentSessionID() string { return "sess-1" }
func (s *awWatermarkSession) Alive() bool              { return true }
func (s *awWatermarkSession) Close() error             { return nil }

func TestAttachmentWaitNext_DuplicateAndStaleMessagesCannotTouchStage(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitNext, 60, nil)
	agent := &awWatermarkAgent{sent: make(chan string, 8)}
	engine := core.NewEngine("aw-weixin-watermark", agent, nil, "", core.LangEnglish)
	engine.SetSkipGit(true)
	engine.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	t.Cleanup(func() { _ = engine.Stop() })

	handler := func(p core.Platform, m *core.Message) {
		h.received <- m
		engine.ReceiveMessage(p, m)
	}

	now := time.Now().UnixMilli()
	// 1. Establish initial turn at ts=now+100.
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 1, Seq: 1, CreateTimeMs: now + 100, ContextToken: "t1",
		ItemList: []messageItem{awTextItem("first turn")},
	}, handler)
	h.expect(2 * time.Second)
	select {
	case got := <-agent.sent:
		if got != "first turn" {
			t.Fatalf("got %q", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for first turn")
	}

	// 2. Stage valid image at ts=now+200.
	imgMsg := &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 2, Seq: 2, CreateTimeMs: now + 200, ContextToken: "t2",
		ItemList: []messageItem{awImageItem("img-admitted")},
	}
	h.p.dispatchInbound(context.Background(), imgMsg, handler)
	// Duplicate delivery of imgMsg must be dropped by dedup.
	h.p.dispatchInbound(context.Background(), imgMsg, handler)

	// 3. Stale fresh-ID text (ts=now+50 < 200) must not consume staged image, and Engine drops it.
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 3, Seq: 3, CreateTimeMs: now + 50, ContextToken: "t-stale",
		ItemList: []messageItem{awTextItem("stale text")},
	}, handler)
	staleDispatched := h.expect(2 * time.Second)
	if len(staleDispatched.Images) != 0 || staleDispatched.UserMessageTimeMs != now+50 {
		t.Fatalf("stale text touched stage or lost timestamp: %+v", staleDispatched)
	}

	// 4. Stale fresh-ID /new (ts=now+60 < 200) must not clear staged image.
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 4, Seq: 4, CreateTimeMs: now + 60, ContextToken: "t-stale-new",
		ItemList: []messageItem{awTextItem("/new")},
	}, handler)
	staleNew := h.expect(2 * time.Second)
	if staleNew.UserMessageTimeMs != now+60 {
		t.Fatalf("stale /new lost timestamp: %+v", staleNew)
	}

	// 5. Current instruction (ts=now+300) receives the admitted image and reaches Agent.
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 5, Seq: 5, CreateTimeMs: now + 300, ContextToken: "t3",
		ItemList: []messageItem{awTextItem("final ask")},
	}, handler)
	finalMsg := h.expect(2 * time.Second)
	if len(finalMsg.Images) != 1 || finalMsg.UserMessageTimeMs != 0 {
		t.Fatalf("final ask missing staged image or kept stale ts: %+v", finalMsg)
	}
	select {
	case got := <-agent.sent:
		if got != "final ask" {
			t.Fatalf("agent got %q, want final ask", got)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for final ask at agent")
	}
}

func TestAttachmentWaitNext_SlashCommandsAndVoice(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitNext, 60, nil)
	h.send("u1@im.wechat", "t1", awImageItem("img-1"))
	h.expectNone(50 * time.Millisecond)

	// /help dispatches immediately without consuming staged image.
	h.send("u1@im.wechat", "t2", awTextItem("/help"))
	mHelp := h.expect(2 * time.Second)
	if mHelp.Content != "/help" || len(mHelp.Images) != 0 {
		t.Fatalf("/help consumed stage: %+v", mHelp)
	}

	// ASR voice dispatches immediately without consuming staged image.
	h.send("u1@im.wechat", "t3", messageItem{Type: messageItemVoice, VoiceItem: &voiceItem{Text: "voice asr"}})
	mVoice := h.expect(2 * time.Second)
	if mVoice.Content != "voice asr" || len(mVoice.Images) != 0 {
		t.Fatalf("voice consumed stage: %+v", mVoice)
	}

	// /new clears staged image.
	h.send("u1@im.wechat", "t4", awTextItem("/new topic"))
	mNew := h.expect(2 * time.Second)
	if mNew.Content != "/new topic" || len(mNew.Images) != 0 {
		t.Fatalf("/new leaked stage: %+v", mNew)
	}

	h.send("u1@im.wechat", "t5", awTextItem("after new"))
	mAfter := h.expect(2 * time.Second)
	if mAfter.Content != "after new" || len(mAfter.Images) != 0 {
		t.Fatalf("stage was not cleared by /new: %+v", mAfter)
	}
}

func TestAttachmentWaitNext_LateDownloadAfterNewCannotLeak(t *testing.T) {
	startedA := make(chan struct{})
	cancelledA := make(chan struct{})
	h := newAWTestHarness(t, attachmentWaitNext, 60, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("encrypted_query_param") == "img-slow-a" {
			close(startedA)
			<-r.Context().Done()
			close(cancelledA)
			return
		}
		_, _ = w.Write(awTestPNG)
	})

	h.send("u1@im.wechat", "t1", awImageItem("img-slow-a"))
	select {
	case <-startedA:
	case <-time.After(2 * time.Second):
		t.Fatal("img-slow-a did not start")
	}

	h.send("u1@im.wechat", "t2", awTextItem("/new"))
	_ = h.expect(2 * time.Second)
	select {
	case <-cancelledA:
	case <-time.After(2 * time.Second):
		t.Fatal("/new did not cancel in-flight staged download")
	}

	h.send("u1@im.wechat", "t3", awImageItem("img-b"))
	h.send("u1@im.wechat", "t4", awTextItem("only b"))
	m := h.expect(2 * time.Second)
	if m.Content != "only b" || len(m.Images) != 1 {
		t.Fatalf("unexpected batch after /new: %+v", m)
	}
	h.expectNone(80 * time.Millisecond)
}

func TestAttachmentWaitNext_TimeoutDispatchesOnceWithValidReplyCtx(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitNext, 1, nil)
	h.p.attachmentWaitTTL = 40 * time.Millisecond

	h.send("u1@im.wechat", "tok-valid", awImageItem("img-1"))
	id2 := h.send("u1@im.wechat", "", awImageItem("img-2"))

	msg := h.expect(2 * time.Second)
	if msg.MessageID != strconv.FormatInt(id2, 10) || msg.Content != "" || len(msg.Images) != 2 {
		t.Fatalf("unexpected timeout dispatch: %+v", msg)
	}
	rc, ok := msg.ReplyCtx.(*replyContext)
	if !ok || rc.contextToken != "tok-valid" || !rc.inbound {
		t.Fatalf("timeout lost valid reply context: %+v", msg.ReplyCtx)
	}
	h.expectNone(100 * time.Millisecond)
}

func TestAttachmentWaitNext_ConcurrentTimeoutAndInstructionDispatchOnce(t *testing.T) {
	for iter := 0; iter < 50; iter++ {
		h := newAWTestHarness(t, attachmentWaitNext, 1, nil)
		h.p.attachmentWaitTTL = 10 * time.Millisecond

		h.send("u1@im.wechat", "tok-1", awImageItem("img-1"))

		time.Sleep(8 * time.Millisecond)
		var wg sync.WaitGroup
		wg.Add(1)
		go func() {
			defer wg.Done()
			h.send("u1@im.wechat", "tok-2", awTextItem("go"))
		}()
		wg.Wait()

		var msgs []*core.Message
		deadline := time.After(400 * time.Millisecond)
	collect:
		for {
			select {
			case m := <-h.received:
				msgs = append(msgs, m)
				if m.Content == "go" && len(m.Images) == 1 {
					break collect
				}
				if len(msgs) == 2 {
					break collect
				}
			case <-deadline:
				break collect
			}
		}

		totalImages := 0
		textCount := 0
		for _, m := range msgs {
			totalImages += len(m.Images)
			if m.Content == "go" {
				textCount++
			}
		}
		if totalImages != 1 || textCount != 1 {
			t.Fatalf("iter %d: got %d images and %d texts across %d messages", iter, totalImages, textCount, len(msgs))
		}
		_ = h.p.Stop()
	}
}

func TestAttachmentWaitNext_StaleTimerDoesNotReleaseRenewedOrNewBatch(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitNext, 60, nil)
	key := attachmentStageKey(sessionKeyPrefix+"u1@im.wechat", "u1@im.wechat")

	// Case 1: Renewed same-pointer stage (gen incremented).
	h.send("u1@im.wechat", "t1", awImageItem("img-1"))
	h.p.attachmentStageMu.Lock()
	stage1 := h.p.attachmentStages[key]
	gen1 := stage1.gen
	h.p.attachmentStageMu.Unlock()

	h.send("u1@im.wechat", "t2", awImageItem("img-2"))
	// Simulate stale timer callback for (stage1, gen1) firing late.
	h.p.expireAttachmentStage(key, stage1, gen1)
	h.expectNone(80 * time.Millisecond)

	// Case 2: Replaced new-pointer stage after /new.
	h.send("u1@im.wechat", "t3", awTextItem("/new"))
	_ = h.expect(2 * time.Second)
	h.send("u1@im.wechat", "t4", awImageItem("img-3"))
	h.p.expireAttachmentStage(key, stage1, gen1+1)
	h.expectNone(80 * time.Millisecond)

	h.send("u1@im.wechat", "t5", awTextItem("confirm"))
	m := h.expect(2 * time.Second)
	if len(m.Images) != 1 {
		t.Fatalf("expected img-3 to remain in new stage, got %d images", len(m.Images))
	}
}

func TestAttachmentWaitNext_StageLimitReleasesOldest(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitNext, 60, nil)
	for i := 0; i <= maxStagedAttachments; i++ {
		h.send("u1@im.wechat", "t", awImageItem("img-"+strconv.Itoa(i)))
	}
	overflow := h.expect(2 * time.Second)
	if len(overflow.Images) != 1 || overflow.Content != "" {
		t.Fatalf("expected oldest overflow image dispatched alone, got %+v", overflow)
	}

	h.send("u1@im.wechat", "t-end", awTextItem("rest"))
	rest := h.expect(2 * time.Second)
	if rest.Content != "rest" || len(rest.Images) != maxStagedAttachments {
		t.Fatalf("expected %d staged images with instruction, got %d", maxStagedAttachments, len(rest.Images))
	}
}

func TestAttachmentWaitNext_MediaFailuresPreserveInstructionAndSucceededAttachments(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitNext, 60, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("encrypted_query_param") == "img-fail" {
			http.Error(w, "boom", http.StatusInternalServerError)
			return
		}
		_, _ = w.Write(awTestPNG)
	})

	// Partial failure + instruction: succeeds with img-ok and failure note in ExtraContent.
	h.send("u1@im.wechat", "t1", awImageItem("img-fail"))
	h.send("u1@im.wechat", "t2", awImageItem("img-ok"))
	h.send("u1@im.wechat", "t3", awTextItem("summarize"))
	m1 := h.expect(2 * time.Second)
	if m1.Content != "summarize" || len(m1.Images) != 1 || !strings.Contains(m1.ExtraContent, "失败") {
		t.Fatalf("partial failure unexpected: %+v", m1)
	}

	// Total failure on timeout -> inboundMediaFailureNotice.
	h.p.attachmentWaitTTL = 30 * time.Millisecond
	h.send("u1@im.wechat", "t4", awImageItem("img-fail"))
	m2 := h.expect(2 * time.Second)
	if m2.Content != inboundMediaFailureNotice || len(m2.Images) != 0 {
		t.Fatalf("total failure timeout unexpected: %+v", m2)
	}
}

func TestAttachmentWaitNext_StopCancelsTimersAndInFlightDownloads(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	h := newAWTestHarness(t, attachmentWaitNext, 1, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download" {
			http.NotFound(w, r)
			return
		}
		close(started)
		<-r.Context().Done()
		close(cancelled)
	})
	h.p.attachmentWaitTTL = 20 * time.Millisecond

	h.send("u1@im.wechat", "t1", awImageItem("img-blocked"))
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("download did not start")
	}

	stopDone := make(chan error, 1)
	go func() { stopDone <- h.p.Stop() }()
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() hung waiting for blocked download")
	}

	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() did not cancel blocked download")
	}
	h.expectNone(80 * time.Millisecond)

	// Staging after Stop() must be a no-op.
	if ok := h.p.stageAttachment(sessionKeyPrefix+"u1@im.wechat", "u1@im.wechat", &stagedAttachment{msgID: "after"}, nil); ok {
		t.Fatal("stageAttachment succeeded after Stop()")
	}
}

func TestParseInboundCoalesceWindow(t *testing.T) {
	w, err := parseInboundCoalesceWindow(map[string]any{})
	if err != nil || w != 0 {
		t.Fatalf("default = (%v, %v), want (0, nil)", w, err)
	}
	w, err = parseInboundCoalesceWindow(map[string]any{"inbound_coalesce_window_ms": 5000})
	if err != nil || w != 5*time.Second {
		t.Fatalf("5000 = (%v, %v), want (5s, nil)", w, err)
	}
	w, err = parseInboundCoalesceWindow(map[string]any{"inbound_coalesce_window_ms": 60000})
	if err != nil || w != 60*time.Second {
		t.Fatalf("60000 = (%v, %v), want (60s, nil)", w, err)
	}
	for _, bad := range []map[string]any{
		{"inbound_coalesce_window_ms": -1},
		{"inbound_coalesce_window_ms": 60001},
		{"inbound_coalesce_window_ms": 1.5},
		{"inbound_coalesce_window_ms": "5000"},
		{"inbound_coalesce_window_ms": true},
	} {
		if _, err := parseInboundCoalesceWindow(bad); err == nil {
			t.Fatalf("expected error for %#v", bad)
		}
	}
}

func TestInboundCoalesce_TextThenZipFileMergesIntoOneTurn(t *testing.T) {
	key := []byte("0123456789abcdef")
	keyB64 := "MDEyMzQ1Njc4OWFiY2RlZg=="
	h := newAWTestHarness(t, attachmentWaitNext, 60, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download" {
			http.NotFound(w, r)
			return
		}
		ct, _ := encryptAESECB([]byte("zip-bytes"), key)
		_, _ = w.Write(ct)
	})
	h.p.inboundCoalesceWindow = 60 * time.Millisecond

	h.send("u1@im.wechat", "tok-text", awTextItem("请分析这个转发包"))
	h.expectNone(15 * time.Millisecond)

	zipItem := messageItem{
		Type:     messageItemFile,
		FileItem: &fileItem{FileName: "chat.zip", Media: &cdnMedia{EncryptQueryParam: "zip-1", AESKey: keyB64}},
	}
	zipID := h.send("u1@im.wechat", "tok-zip", zipItem)

	msg := h.expect(2 * time.Second)
	if msg.MessageID != strconv.FormatInt(zipID, 10) || msg.Content != "请分析这个转发包" {
		t.Fatalf("unexpected merged message: %+v", msg)
	}
	if len(msg.Files) != 1 || msg.Files[0].FileName != "chat.zip" || string(msg.Files[0].Data) != "zip-bytes" {
		t.Fatalf("zip file missing: %+v", msg.Files)
	}
	rc, ok := msg.ReplyCtx.(*replyContext)
	if !ok || rc.contextToken != "tok-zip" || !rc.inbound {
		t.Fatalf("unexpected replyContext: %+v", msg.ReplyCtx)
	}
	h.expectNone(80 * time.Millisecond)
}

func TestInboundCoalesce_TextThenSlowZipWaitsForDownload(t *testing.T) {
	started := make(chan struct{})
	release := make(chan struct{})
	key := []byte("0123456789abcdef")
	keyB64 := "MDEyMzQ1Njc4OWFiY2RlZg=="

	h := newAWTestHarness(t, attachmentWaitNext, 60, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download" {
			http.NotFound(w, r)
			return
		}
		close(started)
		<-release
		ct, _ := encryptAESECB([]byte("slow-zip"), key)
		_, _ = w.Write(ct)
	})
	h.p.inboundCoalesceWindow = 30 * time.Millisecond

	h.send("u1@im.wechat", "t1", awTextItem("总结"))
	zipItem := messageItem{
		Type:     messageItemFile,
		FileItem: &fileItem{FileName: "slow.zip", Media: &cdnMedia{EncryptQueryParam: "zip-slow", AESKey: keyB64}},
	}
	h.send("u1@im.wechat", "t2", zipItem)

	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("slow zip download did not start")
	}
	// Coalesce window expires while download is still blocked.
	h.expectNone(80 * time.Millisecond)
	close(release)

	msg := h.expect(2 * time.Second)
	if msg.Content != "总结" || len(msg.Files) != 1 || string(msg.Files[0].Data) != "slow-zip" {
		t.Fatalf("slow zip did not join text: %+v", msg)
	}
}

func TestInboundCoalesce_AttachmentStageThenTextThenAnotherAttachment(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitNext, 60, nil)
	h.p.inboundCoalesceWindow = 60 * time.Millisecond

	h.send("u1@im.wechat", "t1", awImageItem("img-a"))
	h.expectNone(30 * time.Millisecond)
	h.send("u1@im.wechat", "t2", awTextItem("对比这两张"))
	h.send("u1@im.wechat", "t3", awImageItem("img-b"))

	msg := h.expect(2 * time.Second)
	if msg.Content != "对比这两张" || len(msg.Images) != 2 {
		t.Fatalf("expected 2 images + text in one turn, got %+v", msg)
	}
	h.expectNone(80 * time.Millisecond)
}

func TestInboundCoalesce_MultipleTextsJoinedWithNewline(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitNext, 60, nil)
	h.p.inboundCoalesceWindow = 50 * time.Millisecond

	h.send("u1@im.wechat", "t1", awTextItem("第一句"))
	h.send("u1@im.wechat", "t2", awTextItem("第二句"))

	msg := h.expect(2 * time.Second)
	if msg.Content != "第一句\n第二句" {
		t.Fatalf("Content = %q, want joined lines", msg.Content)
	}
}

func TestInboundCoalesce_CommandFlushesPendingTextBeforeCommand(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitNext, 60, nil)
	h.p.inboundCoalesceWindow = 5 * time.Second

	h.send("u1@im.wechat", "t1", awTextItem("pending text"))
	h.expectNone(20 * time.Millisecond)
	h.send("u1@im.wechat", "t2", awTextItem("/help"))

	m1 := h.expect(2 * time.Second)
	m2 := h.expect(2 * time.Second)
	if m1.Content != "pending text" || m2.Content != "/help" {
		t.Fatalf("unexpected order: m1=%q m2=%q", m1.Content, m2.Content)
	}
}

func TestInboundCoalesce_StaleReplayDoesNotEnterOrFlushCoalesce(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitNext, 60, nil)
	h.p.inboundCoalesceWindow = 50 * time.Millisecond

	h.send("u1@im.wechat", "t1", awTextItem("fresh text"))
	// Stale replay with older CreateTimeMs.
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType:  messageTypeUser,
		FromUserID:   "u1@im.wechat",
		MessageID:    9999,
		Seq:          9999,
		CreateTimeMs: h.nowMs - 500,
		ContextToken: "t-stale",
		ItemList:     []messageItem{awTextItem("stale replay")},
	}, func(_ core.Platform, m *core.Message) {
		h.received <- m
	})

	m1 := h.expect(2 * time.Second)
	m2 := h.expect(2 * time.Second)
	if m1.Content != "stale replay" || m1.UserMessageTimeMs == 0 {
		t.Fatalf("expected stale replay immediately with timestamp, got %+v", m1)
	}
	if m2.Content != "fresh text" || m2.UserMessageTimeMs != 0 {
		t.Fatalf("expected fresh coalesced text second, got %+v", m2)
	}
}

func TestInboundCoalesce_StopCancelsPendingBatchAndDownloads(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	h := newAWTestHarness(t, attachmentWaitNext, 60, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download" {
			http.NotFound(w, r)
			return
		}
		close(started)
		<-r.Context().Done()
		close(cancelled)
	})
	h.p.inboundCoalesceWindow = 20 * time.Millisecond

	h.send("u1@im.wechat", "t1", awTextItem("wait for blocked"))
	h.send("u1@im.wechat", "t2", awImageItem("img-blocked"))
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("download did not start")
	}

	if err := h.p.Stop(); err != nil {
		t.Fatal(err)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("Stop() did not cancel blocked coalesce download")
	}
	h.expectNone(80 * time.Millisecond)
}

func TestInboundCoalesce_TextArrivesBeforeEarlierStampedZip(t *testing.T) {
	key := []byte("0123456789abcdef")
	keyB64 := "MDEyMzQ1Njc4OWFiY2RlZg=="
	h := newAWTestHarness(t, attachmentWaitNext, 60, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download" {
			http.NotFound(w, r)
			return
		}
		ct, _ := encryptAESECB([]byte("zip-skew-bytes"), key)
		_, _ = w.Write(ct)
	})
	h.p.inboundCoalesceWindow = 60 * time.Millisecond

	base := time.Now().UnixMilli()
	// Establish an earlier committed floor at base + 1000.
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 1, Seq: 1, CreateTimeMs: base + 1000, ContextToken: "t0",
		ItemList: []messageItem{awTextItem("/help")},
	}, func(_ core.Platform, m *core.Message) { h.received <- m })
	_ = h.expect(2 * time.Second)

	// Text arrives first with timestamp base + 5000.
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 2, Seq: 2, CreateTimeMs: base + 5000, ContextToken: "t-text",
		ItemList: []messageItem{awTextItem("总结这个聊天记录")},
	}, func(_ core.Platform, m *core.Message) { h.received <- m })
	h.expectNone(15 * time.Millisecond)

	// Zip finishes uploading 15ms later, carrying an earlier client pack timestamp (base + 3000).
	zipItem := messageItem{
		Type:     messageItemFile,
		FileItem: &fileItem{FileName: "chat.zip", Media: &cdnMedia{EncryptQueryParam: "zip-skew", AESKey: keyB64}},
	}
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 3, Seq: 3, CreateTimeMs: base + 3000, ContextToken: "t-zip",
		ItemList: []messageItem{zipItem},
	}, func(_ core.Platform, m *core.Message) { h.received <- m })

	msg := h.expect(2 * time.Second)
	if msg.Content != "总结这个聊天记录" || len(msg.Files) != 1 || string(msg.Files[0].Data) != "zip-skew-bytes" {
		t.Fatalf("earlier-stamped zip failed to merge with text: %+v", msg)
	}
	h.expectNone(80 * time.Millisecond)
}

func TestAttachmentWaitNext_FastSmallImageBeforeSlowUploadedEarlierFile(t *testing.T) {
	key := []byte("0123456789abcdef")
	keyB64 := "MDEyMzQ1Njc4OWFiY2RlZg=="
	h := newAWTestHarness(t, attachmentWaitNext, 60, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download" {
			http.NotFound(w, r)
			return
		}
		if r.URL.Query().Get("encrypted_query_param") == "file-early" {
			ct, _ := encryptAESECB([]byte("early-file"), key)
			_, _ = w.Write(ct)
			return
		}
		_, _ = w.Write(awTestPNG)
	})

	base := time.Now().UnixMilli()
	// Fast image arrives first with CreateTimeMs = base + 1500.
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 10, Seq: 10, CreateTimeMs: base + 1500, ContextToken: "t1",
		ItemList: []messageItem{awImageItem("img-fast")},
	}, func(_ core.Platform, m *core.Message) { h.received <- m })

	// Earlier-stamped file finishes uploading second (CreateTimeMs = base).
	fileItemMsg := messageItem{
		Type:     messageItemFile,
		FileItem: &fileItem{FileName: "early.pdf", Media: &cdnMedia{EncryptQueryParam: "file-early", AESKey: keyB64}},
	}
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 11, Seq: 11, CreateTimeMs: base, ContextToken: "t2",
		ItemList: []messageItem{fileItemMsg},
	}, func(_ core.Platform, m *core.Message) { h.received <- m })
	h.expectNone(50 * time.Millisecond)

	// Text arrives and releases both.
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 12, Seq: 12, CreateTimeMs: base + 3000, ContextToken: "t3",
		ItemList: []messageItem{awTextItem("一起看")},
	}, func(_ core.Platform, m *core.Message) { h.received <- m })

	msg := h.expect(2 * time.Second)
	if msg.Content != "一起看" || len(msg.Images) != 1 || len(msg.Files) != 1 {
		t.Fatalf("expected 1 image + 1 file + text, got %+v", msg)
	}

	// Post-turn stale file (CreateTimeMs < committedFloor = base + 3000) must NOT stage.
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 13, Seq: 13, CreateTimeMs: base + 1000, ContextToken: "t-stale",
		ItemList: []messageItem{awImageItem("img-stale")},
	}, func(_ core.Platform, m *core.Message) { h.received <- m })
	stale := h.expect(2 * time.Second)
	if stale.UserMessageTimeMs != base+1000 {
		t.Fatalf("post-turn stale image lost timestamp or staged: %+v", stale)
	}
}

func TestInboundCoalesce_PreNewSlowUploadRejectedAfterNew(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitNext, 60, nil)
	h.p.inboundCoalesceWindow = 60 * time.Millisecond

	base := time.Now().UnixMilli()
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 20, Seq: 20, CreateTimeMs: base + 3000, ContextToken: "t-new",
		ItemList: []messageItem{awTextItem("/new")},
	}, func(_ core.Platform, m *core.Message) { h.received <- m })
	_ = h.expect(2 * time.Second)

	// Open a new coalesce burst after /new.
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 21, Seq: 21, CreateTimeMs: base + 4000, ContextToken: "t-after",
		ItemList: []messageItem{awTextItem("new session ask")},
	}, func(_ core.Platform, m *core.Message) { h.received <- m })

	// Late upload from before /new (base + 1000 < committedFloor = base + 3000) arrives.
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: 22, Seq: 22, CreateTimeMs: base + 1000, ContextToken: "t-prenew",
		ItemList: []messageItem{awImageItem("img-prenew")},
	}, func(_ core.Platform, m *core.Message) { h.received <- m })

	m1 := h.expect(2 * time.Second)
	m2 := h.expect(2 * time.Second)
	if m1.UserMessageTimeMs != base+1000 {
		t.Fatalf("pre-/new upload should bypass coalesce with original ts, got %+v", m1)
	}
	if m2.Content != "new session ask" || len(m2.Images) != 0 {
		t.Fatalf("new session ask contaminated by pre-/new upload: %+v", m2)
	}
}

func TestAttachmentWaitNext_NewCancelsAlreadyTakenAttachment(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	release := make(chan struct{})
	var startOnce, cancelOnce, releaseOnce sync.Once

	h := newAWTestHarness(t, attachmentWaitNext, 60, func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/download":
			if r.URL.Query().Get("encrypted_query_param") == "img-slow-taken" {
				startOnce.Do(func() { close(started) })
				select {
				case <-r.Context().Done():
					cancelOnce.Do(func() { close(cancelled) })
				case <-release:
				}
				return
			}
			_, _ = w.Write(awTestPNG)
		case "/ilink/bot/sendmessage", "/ilink/bot/getconfig":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ret":0,"typing_ticket":"tt"}`))
		default:
			http.NotFound(w, r)
		}
	})
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })

	agent := &awWatermarkAgent{sent: make(chan string, 8)}
	engine := core.NewEngine("aw-new-taken", agent, []core.Platform{h.p}, "", core.LangEnglish)
	engine.SetSkipGit(true)
	engine.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	t.Cleanup(func() { _ = engine.Stop() })

	handler := func(p core.Platform, m *core.Message) {
		h.received <- m
		engine.ReceiveMessage(p, m)
	}

	// 1. Stage slow attachment and wait for its download to start.
	h.nowMs += 10
	h.nextID++
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: h.nextID, Seq: h.nextID, CreateTimeMs: h.nowMs, ContextToken: "t1",
		ItemList: []messageItem{awImageItem("img-slow-taken")},
	}, handler)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("img-slow-taken did not start")
	}

	// 2. Old instruction takes the staged attachment and blocks waiting for download.
	h.nowMs += 10
	h.nextID++
	oldID, oldTS := h.nextID, h.nowMs
	oldDone := make(chan struct{})
	go func() {
		defer close(oldDone)
		h.p.dispatchInbound(context.Background(), &weixinMessage{
			MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
			MessageID: oldID, Seq: oldID, CreateTimeMs: oldTS, ContextToken: "t2",
			ItemList: []messageItem{awTextItem("old instruction")},
		}, handler)
	}()

	key := attachmentStageKey(sessionKeyPrefix+"u1@im.wechat", "u1@im.wechat")
	deadline := time.Now().Add(2 * time.Second)
	for {
		h.p.attachmentStageMu.Lock()
		taken := h.p.attachmentStages[key] == nil
		h.p.attachmentStageMu.Unlock()
		if taken {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("old instruction did not take staged attachment")
		}
		time.Sleep(2 * time.Millisecond)
	}

	// 3. /new arrives while old instruction is waiting on the taken download.
	h.nowMs += 10
	h.nextID++
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: h.nextID, Seq: h.nextID, CreateTimeMs: h.nowMs, ContextToken: "t3",
		ItemList: []messageItem{awTextItem("/new")},
	}, handler)
	mNew := h.expect(2 * time.Second)
	if mNew.Content != "/new" {
		t.Fatalf("expected /new dispatched, got %+v", mNew)
	}

	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("/new did not cancel already-taken attachment download")
	}
	select {
	case <-oldDone:
	case <-time.After(2 * time.Second):
		t.Fatal("old instruction goroutine did not exit after /new cancellation")
	}
	h.expectNone(80 * time.Millisecond)
	select {
	case got := <-agent.sent:
		t.Fatalf("old instruction leaked to agent after /new: %q", got)
	default:
	}

	// 4. Subsequent attachment + instruction after /new works normally.
	h.nowMs += 10
	h.nextID++
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: h.nextID, Seq: h.nextID, CreateTimeMs: h.nowMs, ContextToken: "t4",
		ItemList: []messageItem{awImageItem("img-after")},
	}, handler)
	h.nowMs += 10
	h.nextID++
	h.p.dispatchInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: h.nextID, Seq: h.nextID, CreateTimeMs: h.nowMs, ContextToken: "t5",
		ItemList: []messageItem{awTextItem("new instruction")},
	}, handler)

	mAfter := h.expect(2 * time.Second)
	if mAfter.Content != "new instruction" || len(mAfter.Images) != 1 {
		t.Fatalf("unexpected post-/new dispatch: %+v", mAfter)
	}
	select {
	case got := <-agent.sent:
		if got != "new instruction" {
			t.Fatalf("agent got %q, want new instruction", got)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for new instruction at agent")
	}
}

func TestAttachmentWaitNext_NewDropsAlreadyDownloadedTakenAttachmentBeforeDispatch(t *testing.T) {
	h := newAWTestHarness(t, attachmentWaitNext, 60, nil)
	handler := func(_ core.Platform, m *core.Message) {
		h.received <- m
	}

	h.send("u1@im.wechat", "t1", awImageItem("img-fast"))
	key := attachmentStageKey(sessionKeyPrefix+"u1@im.wechat", "u1@im.wechat")
	h.p.attachmentStageMu.Lock()
	slot := h.p.attachmentStages[key].items[0]
	h.p.attachmentStageMu.Unlock()
	<-slot.done

	// Instruction takes the already-completed staged attachment, but hasn't dispatched yet.
	h.nowMs += 10
	h.nextID++
	runOld := h.p.admitAndPrepareInbound(context.Background(), &weixinMessage{
		MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
		MessageID: h.nextID, Seq: h.nextID, CreateTimeMs: h.nowMs, ContextToken: "t2",
		ItemList: []messageItem{awTextItem("old instruction")},
	}, handler)
	if runOld == nil {
		t.Fatal("expected non-nil dispatch closure")
	}

	// /new resets the session before runOld executes.
	h.send("u1@im.wechat", "t3", awTextItem("/new"))
	mNew := h.expect(2 * time.Second)
	if mNew.Content != "/new" {
		t.Fatalf("expected /new, got %+v", mNew)
	}

	runOld()
	h.expectNone(80 * time.Millisecond)
}

func TestAttachmentWaitNext_TimeoutBatchCancelledByNewWhileDownloading(t *testing.T) {
	started := make(chan struct{})
	cancelled := make(chan struct{})
	var startOnce, cancelOnce sync.Once
	h := newAWTestHarness(t, attachmentWaitNext, 1, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/download" {
			http.NotFound(w, r)
			return
		}
		startOnce.Do(func() { close(started) })
		<-r.Context().Done()
		cancelOnce.Do(func() { close(cancelled) })
	})
	h.p.attachmentWaitTTL = 20 * time.Millisecond

	h.send("u1@im.wechat", "t1", awImageItem("img-timeout-slow"))
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("download did not start")
	}

	// Wait until timeout fires and removes the stage while download is still blocked.
	key := attachmentStageKey(sessionKeyPrefix+"u1@im.wechat", "u1@im.wechat")
	deadline := time.Now().Add(2 * time.Second)
	for {
		h.p.attachmentStageMu.Lock()
		expired := h.p.attachmentStages[key] == nil
		h.p.attachmentStageMu.Unlock()
		if expired {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("stage timeout did not fire")
		}
		time.Sleep(2 * time.Millisecond)
	}

	h.send("u1@im.wechat", "t2", awTextItem("/new"))
	mNew := h.expect(2 * time.Second)
	if mNew.Content != "/new" {
		t.Fatalf("expected /new, got %+v", mNew)
	}
	select {
	case <-cancelled:
	case <-time.After(2 * time.Second):
		t.Fatal("/new did not cancel timed-out batch download")
	}
	h.expectNone(80 * time.Millisecond)
}

func TestInboundCoalesce_NewCancelsPendingAndDispatchingBatch(t *testing.T) {
	t.Run("dispatching_batch", func(t *testing.T) {
		started := make(chan struct{})
		cancelled := make(chan struct{})
		var startOnce, cancelOnce sync.Once
		h := newAWTestHarness(t, attachmentWaitNext, 60, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/download" {
				http.NotFound(w, r)
				return
			}
			if r.URL.Query().Get("encrypted_query_param") == "img-coalesce-slow" {
				startOnce.Do(func() { close(started) })
				<-r.Context().Done()
				cancelOnce.Do(func() { close(cancelled) })
				return
			}
			_, _ = w.Write(awTestPNG)
		})
		h.p.inboundCoalesceWindow = 20 * time.Millisecond

		h.send("u1@im.wechat", "t1", awImageItem("img-coalesce-slow"))
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("download did not start")
		}
		h.send("u1@im.wechat", "t2", awTextItem("old coalesce instruction"))

		// Wait until coalesce window expires and starts dispatching while download is blocked.
		key := attachmentStageKey(sessionKeyPrefix+"u1@im.wechat", "u1@im.wechat")
		deadline := time.Now().Add(2 * time.Second)
		for {
			h.p.attachmentStageMu.Lock()
			dispatched := h.p.coalesceBatches[key] == nil
			h.p.attachmentStageMu.Unlock()
			if dispatched {
				break
			}
			if time.Now().After(deadline) {
				t.Fatal("coalesce batch did not expire")
			}
			time.Sleep(2 * time.Millisecond)
		}

		h.send("u1@im.wechat", "t3", awTextItem("/new"))
		mNew := h.expect(2 * time.Second)
		if mNew.Content != "/new" {
			t.Fatalf("expected /new, got %+v", mNew)
		}
		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("/new did not cancel dispatching coalesce download")
		}
		h.expectNone(80 * time.Millisecond)

		h.send("u1@im.wechat", "t4", awImageItem("img-after"))
		h.send("u1@im.wechat", "t5", awTextItem("after new"))
		mAfter := h.expect(2 * time.Second)
		if mAfter.Content != "after new" || len(mAfter.Images) != 1 {
			t.Fatalf("unexpected post-/new coalesce batch: %+v", mAfter)
		}
	})

	t.Run("pending_batch_cleared_by_new", func(t *testing.T) {
		started := make(chan struct{})
		cancelled := make(chan struct{})
		var startOnce, cancelOnce sync.Once
		h := newAWTestHarness(t, attachmentWaitNext, 60, func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path != "/download" {
				http.NotFound(w, r)
				return
			}
			startOnce.Do(func() { close(started) })
			<-r.Context().Done()
			cancelOnce.Do(func() { close(cancelled) })
		})
		h.p.inboundCoalesceWindow = 5 * time.Second

		h.send("u1@im.wechat", "t1", awImageItem("img-pending"))
		select {
		case <-started:
		case <-time.After(2 * time.Second):
			t.Fatal("download did not start")
		}
		h.send("u1@im.wechat", "t2", awTextItem("pending text"))
		h.send("u1@im.wechat", "t3", awTextItem("/new"))

		mNew := h.expect(2 * time.Second)
		if mNew.Content != "/new" {
			t.Fatalf("expected /new immediately without waiting on coalesce window, got %+v", mNew)
		}
		select {
		case <-cancelled:
		case <-time.After(2 * time.Second):
			t.Fatal("/new did not cancel pending coalesce download")
		}
		h.expectNone(80 * time.Millisecond)
	})
}

func TestAttachmentWaitOff_FailedMediaLeavesExtraContentUnchanged(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/download":
			enc := r.URL.Query().Get("encrypted_query_param")
			if strings.HasSuffix(enc, "-ok") {
				_, _ = w.Write(awTestPNG)
				return
			}
			http.Error(w, "boom", http.StatusInternalServerError)
		case "/ilink/bot/sendmessage", "/ilink/bot/getconfig":
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ret":0,"typing_ticket":"tt"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(func() {
		srv.CloseClientConnections()
		srv.Close()
	})

	// Both attachment_wait and inbound_coalesce_window_ms omitted/unset.
	plat, err := New(map[string]any{
		"token":                "test-token",
		"base_url":             srv.URL,
		"cdn_base_url":         srv.URL,
		"dedup_window_seconds": 60,
	})
	if err != nil {
		t.Fatalf("New() error = %v", err)
	}
	p := plat.(*Platform)
	p.cdnHttpClient = srv.Client()
	t.Cleanup(func() { _ = p.Stop() })

	agent := &awWatermarkAgent{sent: make(chan string, 8)}
	engine := core.NewEngine("aw-off-unchanged", agent, []core.Platform{p}, "", core.LangEnglish)
	engine.SetSkipGit(true)
	engine.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	t.Cleanup(func() { _ = engine.Stop() })

	received := make(chan *core.Message, 8)
	handler := func(pl core.Platform, m *core.Message) {
		received <- m
		engine.ReceiveMessage(pl, m)
	}

	now := time.Now().UnixMilli()
	send := func(id int64, items ...messageItem) *core.Message {
		t.Helper()
		p.dispatchInbound(context.Background(), &weixinMessage{
			MessageType: messageTypeUser, FromUserID: "u1@im.wechat",
			MessageID: id, Seq: id, CreateTimeMs: now + id*10, ContextToken: "tok",
			ItemList: items,
		}, handler)
		select {
		case m := <-received:
			return m
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for message %d", id)
			return nil
		}
	}

	// 1. Text + failed image: ExtraContent must remain empty and agent prompt unchanged.
	m1 := send(1, awTextItem("hello"), awImageItem("img-fail"))
	if m1.Content != "hello" || m1.ExtraContent != "" || len(m1.Images) != 0 {
		t.Fatalf("unexpected text+failed image message: %+v", m1)
	}
	select {
	case got := <-agent.sent:
		if got != "hello" {
			t.Fatalf("agent prompt changed when options unset: got %q, want %q", got, "hello")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for agent prompt")
	}

	// 2. Text + failed file: ExtraContent must remain empty.
	m2 := send(2, awTextItem("check file"), messageItem{
		Type:     messageItemFile,
		FileItem: &fileItem{FileName: "bad.pdf", Media: &cdnMedia{EncryptQueryParam: "file-fail", AESKey: "MDEyMzQ1Njc4OWFiY2RlZg=="}},
	})
	if m2.Content != "check file" || m2.ExtraContent != "" || len(m2.Files) != 0 {
		t.Fatalf("unexpected text+failed file message: %+v", m2)
	}
	<-agent.sent

	// 3. Partial failure in media-only message: ExtraContent must remain empty.
	m3 := send(3, awImageItem("img-fail"), awImageItem("img-ok"))
	if m3.Content != "" || m3.ExtraContent != "" || len(m3.Images) != 1 {
		t.Fatalf("unexpected partial failure message: %+v", m3)
	}
	<-agent.sent

	// 4. All media failed without text: legacy inboundMediaFailureNotice only, ExtraContent empty.
	m4 := send(4, awImageItem("img-fail"))
	if m4.Content != inboundMediaFailureNotice || m4.ExtraContent != "" {
		t.Fatalf("unexpected total failure message: %+v", m4)
	}
	<-agent.sent

	// 5. Text + image when cdn_base_url is empty: ExtraContent must remain empty.
	p.cdnBaseURL = ""
	m5 := send(5, awTextItem("no cdn"), awImageItem("img-ok"))
	if m5.Content != "no cdn" || m5.ExtraContent != "" {
		t.Fatalf("unexpected empty cdn_base_url message: %+v", m5)
	}
	if got := <-agent.sent; got != "no cdn" {
		t.Fatalf("agent prompt changed with empty cdn_base_url: got %q, want %q", got, "no cdn")
	}
}
