package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

const (
	transcriptTestChat   = "test-group"
	transcriptTestSender = "test-speaker"
	transcriptTestAudio  = `{"file_key":"test-audio","duration":1000}`
)

type transcriptTestReply struct {
	path string
	body struct {
		MsgType string `json:"msg_type"`
		Content string `json:"content"`
		UUID    string `json:"uuid"`
	}
	text string
}

func newTranscriptTestPlatform(t *testing.T, options map[string]any) (*Platform, <-chan transcriptTestReply, <-chan *core.Message) {
	t.Helper()
	replies := make(chan transcriptTestReply, 8)
	inbound := make(chan *core.Message, 8)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.HasSuffix(r.URL.Path, "/tenant_access_token/internal"):
			writeJSON(t, w, map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "synthetic"})
		case strings.HasSuffix(r.URL.Path, "/resources/test-audio"):
			w.Header().Set("Content-Type", "application/octet-stream")
			_, _ = w.Write([]byte("synthetic audio"))
		case strings.HasSuffix(r.URL.Path, "/resources/test-missing"):
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/reply"):
			reply := transcriptTestReply{path: r.URL.Path}
			var content struct{ Text string }
			if err := json.NewDecoder(r.Body).Decode(&reply.body); err != nil {
				t.Errorf("decode reply: %v", err)
			}
			if err := json.Unmarshal([]byte(reply.body.Content), &content); err != nil {
				t.Errorf("decode reply content: %v", err)
			}
			reply.text = content.Text
			replies <- reply
			writeJSON(t, w, map[string]any{"code": 0, "data": map[string]any{"message_id": "test-reply"}})
		default:
			t.Errorf("unexpected API call: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(server.Close)

	opts := map[string]any{
		"app_id": "synthetic-app", "app_secret": "synthetic",
		"reply_to_trigger": false, "domain": server.URL,
		"enable_feishu_card": false,
	}
	for k, v := range options {
		opts[k] = v
	}
	platform, err := newPlatform("feishu", server.URL, opts)
	if err != nil {
		t.Fatal(err)
	}
	p := platform.(*Platform)
	p.botOpenID = "test-bot"
	p.userNameCache.Store(transcriptTestSender, "Example Speaker")
	p.chatNameCache.Store(transcriptTestChat, "Example Group")
	p.fetchResourceToken = func(context.Context) (string, error) { return "synthetic", nil }
	p.handler = func(_ core.Platform, msg *core.Message) { inbound <- msg }
	t.Cleanup(func() {
		if err := p.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, replies, inbound
}

func transcriptTestEvent(id, chat, chatType, sender, senderType, msgType, content string, at int64) *larkim.P2MessageReceiveV1 {
	return &larkim.P2MessageReceiveV1{Event: &larkim.P2MessageReceiveV1Data{
		Sender: &larkim.EventSender{
			SenderType: stringPtr(senderType),
			SenderId:   &larkim.UserId{OpenId: stringPtr(sender)},
		},
		Message: &larkim.EventMessage{
			MessageId: stringPtr(id), ChatId: stringPtr(chat), ChatType: stringPtr(chatType),
			MessageType: stringPtr(msgType), Content: stringPtr(content), CreateTime: stringPtr(strconv.FormatInt(at, 10)),
		},
	}}
}

func TestGroupVoiceTranscriptOnly(t *testing.T) {
	p, replies, inbound := newTranscriptTestPlatform(t, map[string]any{
		"group_voice_transcript_chats": []any{transcriptTestChat},
		"allow_chat":                   transcriptTestChat, "allow_from": transcriptTestSender,
	})
	// Keep this test runnable on main, which lacks the transcription-only capability.
	if platform, ok := any(p).(interface {
		SetVoiceTranscriber(func(context.Context, *core.AudioAttachment) (string, error))
	}); ok {
		platform.SetVoiceTranscriber(func(_ context.Context, audio *core.AudioAttachment) (string, error) {
			if string(audio.Data) != "synthetic audio" {
				t.Errorf("unexpected audio: %q", audio.Data)
			}
			return "/help", nil
		})
	}
	event := transcriptTestEvent("test-source", transcriptTestChat, "group", transcriptTestSender, "user", "audio", transcriptTestAudio, time.Now().UnixMilli())
	for range 2 {
		if err := p.onMessage(context.Background(), event); err != nil {
			t.Fatal(err)
		}
	}
	select {
	case reply := <-replies:
		if !strings.HasSuffix(reply.path, "/messages/test-source/reply") || reply.body.MsgType != "text" ||
			reply.body.UUID == "" || !strings.Contains(reply.text, "Example Speaker") || !strings.Contains(reply.text, "/help") {
			t.Fatalf("expected an attributed text reply anchored to the source audio, got %+v", reply)
		}
	case msg := <-inbound:
		t.Fatalf("voice note entered the agent message path: %+v", msg)
	case <-time.After(2 * time.Second):
		t.Fatal("an unmentioned voice note in an opted-in group produced no anchored transcript")
	}
	select {
	case extra := <-replies:
		t.Fatalf("duplicate voice delivery produced another reply: %+v", extra)
	case msg := <-inbound:
		t.Fatalf("transcript reached the agent message path: %+v", msg)
	case <-time.After(50 * time.Millisecond):
	}
}

func waitTranscriptTestReply(t *testing.T, replies <-chan transcriptTestReply) transcriptTestReply {
	t.Helper()
	select {
	case reply := <-replies:
		return reply
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for transcript reply")
		return transcriptTestReply{}
	}
}

func sendTranscriptTestEvent(t *testing.T, p *Platform, event *larkim.P2MessageReceiveV1) {
	t.Helper()
	if err := p.onMessage(context.Background(), event); err != nil {
		t.Fatal(err)
	}
}

func waitTranscriptTestQueueIdle(t *testing.T, p *Platform) {
	t.Helper()
	queue := p.groupVoiceTranscripts[transcriptTestChat]
	deadline := time.Now().Add(2 * time.Second)
	for {
		queue.mu.Lock()
		running := queue.running
		queue.mu.Unlock()
		if !running {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("the transcript worker did not finish")
		}
		time.Sleep(time.Millisecond)
	}
}

func TestGroupVoiceTranscriptOrderAndAccess(t *testing.T) {
	p, replies, inbound := newTranscriptTestPlatform(t, map[string]any{
		"group_voice_transcript_chats": transcriptTestChat,
		"allow_chat":                   transcriptTestChat, "allow_from": "another-speaker",
		"group_allow_from": map[string]any{transcriptTestChat: []any{transcriptTestSender}},
	})
	started := make(chan struct{})
	release := make(chan struct{})
	released := false
	defer func() {
		if !released {
			close(release)
		}
	}()
	calls := 0
	p.SetVoiceTranscriber(func(_ context.Context, _ *core.AudioAttachment) (string, error) {
		calls++
		if calls == 1 {
			close(started)
			<-release
		}
		return "example transcript", nil
	})
	now := time.Now().UnixMilli()
	send := func(id, chat, actor, senderType string, at int64) {
		sendTranscriptTestEvent(t, p, transcriptTestEvent(id, chat, "group", actor, senderType, "audio", transcriptTestAudio, at))
	}
	send("denied-user", transcriptTestChat, "another-speaker", "user", now)
	send("denied-chat", "other-group", transcriptTestSender, "user", now)
	send("bot-audio", transcriptTestChat, transcriptTestSender, "app", now)
	send("first", transcriptTestChat, transcriptTestSender, "user", now)
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first transcription did not start")
	}
	send("second", transcriptTestChat, transcriptTestSender, "user", now+1)
	send("late-old", transcriptTestChat, transcriptTestSender, "user", now)
	send("equal-timestamp", transcriptTestChat, transcriptTestSender, "user", now+1)
	send("second", transcriptTestChat, transcriptTestSender, "user", now+1)
	select {
	case early := <-replies:
		t.Fatalf("a later reply overtook the blocked first transcription: %+v", early)
	case <-time.After(30 * time.Millisecond):
	}
	close(release)
	released = true
	for _, id := range []string{"first", "second", "late-old", "equal-timestamp"} {
		reply := waitTranscriptTestReply(t, replies)
		if !strings.HasSuffix(reply.path, "/messages/"+id+"/reply") || !strings.Contains(reply.text, "example transcript") {
			t.Fatalf("expected a transcript for %s in admission order, got %+v", id, reply)
		}
		if strings.Contains(reply.text, "arrived out of order") != (id == "late-old") {
			t.Fatalf("expected a late marker only for the older timestamp, got %+v", reply)
		}
	}
	select {
	case extra := <-replies:
		t.Fatalf("unexpected transcript reply: %+v", extra)
	case msg := <-inbound:
		t.Fatalf("transcript-only audio entered normal routing: %+v", msg)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestGroupVoiceTranscriptRechecksPermissions(t *testing.T) {
	for _, deny := range []string{"chat", "sender"} {
		t.Run(deny, func(t *testing.T) {
			p, replies, inbound := newTranscriptTestPlatform(t, map[string]any{
				"group_voice_transcript_chats": transcriptTestChat,
				"allow_chat":                   transcriptTestChat, "allow_from": transcriptTestSender,
			})
			started := make(chan struct{})
			resume := make(chan struct{})
			p.SetVoiceTranscriber(func(ctx context.Context, _ *core.AudioAttachment) (string, error) {
				close(started)
				select {
				case <-resume:
					return "suppressed transcript", nil
				case <-ctx.Done():
					return "", ctx.Err()
				}
			})
			sendTranscriptTestEvent(t, p, transcriptTestEvent("revoked", transcriptTestChat, "group", transcriptTestSender, "user", "audio", transcriptTestAudio, time.Now().UnixMilli()))
			select {
			case <-started:
			case <-time.After(2 * time.Second):
				t.Fatal("transcription never started")
			}
			if deny == "chat" {
				p.allowChat = "other-group"
			} else {
				p.allowFrom = "other-speaker"
			}
			close(resume)
			waitTranscriptTestQueueIdle(t, p)
			select {
			case reply := <-replies:
				t.Fatalf("revoked permission still produced a reply: %+v", reply)
			case msg := <-inbound:
				t.Fatalf("revoked voice entered normal routing: %+v", msg)
			default:
			}
		})
	}
}

func TestGroupVoiceTranscriptFailureAndEcho(t *testing.T) {
	p, replies, inbound := newTranscriptTestPlatform(t, map[string]any{
		"group_voice_transcript_chats": transcriptTestChat, "group_reply_all": true,
	})
	p.SetLocalizer(core.NewI18n(core.LangSpanish).T)
	p.SetVoiceTranscriber(func(_ context.Context, _ *core.AudioAttachment) (string, error) {
		return "", errors.New("synthetic STT diagnostic")
	})
	now := time.Now().UnixMilli()
	for i, content := range []string{transcriptTestAudio, `{"file_key":"test-missing"}`} {
		id := "failed-" + strconv.Itoa(i)
		sendTranscriptTestEvent(t, p, transcriptTestEvent(id, transcriptTestChat, "group", transcriptTestSender, "user", "audio", content, now+int64(i)))
		reply := waitTranscriptTestReply(t, replies)
		want := core.NewI18n(core.LangSpanish).T(core.MsgGroupVoiceTranscriptFailed)
		if !strings.HasSuffix(reply.path, "/messages/"+id+"/reply") || !strings.Contains(reply.text, want) ||
			strings.Contains(reply.text, "synthetic") || strings.Contains(reply.text, "test-missing") {
			t.Fatalf("expected one anchored failure notice without audio or diagnostics, got %+v", reply)
		}
		p.SetLocalizer(core.NewI18n(core.LangEnglish).T)
		echo := transcriptTestEvent("echo-"+id, transcriptTestChat, "group", p.appID, "app", "text", reply.body.Content, now+int64(i))
		echo.Event.Message.ParentId = stringPtr(id)
		sendTranscriptTestEvent(t, p, echo)
		p.SetLocalizer(core.NewI18n(core.LangSpanish).T)
	}
	sendTranscriptTestEvent(t, p, transcriptTestEvent("normal", transcriptTestChat, "group", transcriptTestSender, "user", "text", `{"text":"hello"}`, now+2))
	select {
	case msg := <-inbound:
		if msg.MessageID != "normal" || msg.Content != "hello" {
			t.Fatalf("the transcript loop reached normal routing: %+v", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("ordinary group text did not reach normal routing")
	}
	select {
	case msg := <-inbound:
		t.Fatalf("unexpected additional message in normal routing: %+v", msg)
	case reply := <-replies:
		t.Fatalf("unexpected additional reply: %+v", reply)
	case <-time.After(50 * time.Millisecond):
	}
}

func TestGroupVoiceTranscriptDefaultAndPrivateRouting(t *testing.T) {
	for _, tc := range []struct {
		name, chatType string
		chats          any
	}{
		{name: "default", chatType: "group"},
		{name: "empty", chatType: "group", chats: []string{}},
		{name: "private", chatType: "p2p", chats: []string{transcriptTestChat}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := map[string]any{"group_reply_all": true}
			if tc.chats != nil {
				opts["group_voice_transcript_chats"] = tc.chats
			}
			p, replies, inbound := newTranscriptTestPlatform(t, opts)
			sendTranscriptTestEvent(t, p, transcriptTestEvent("legacy", transcriptTestChat, tc.chatType, transcriptTestSender, "user", "audio", transcriptTestAudio, time.Now().UnixMilli()))
			select {
			case msg := <-inbound:
				if msg.Audio == nil || msg.MessageID != "legacy" {
					t.Fatalf("expected the original audio on the legacy path, got %+v", msg)
				}
			case reply := <-replies:
				t.Fatalf("transcript-only unexpectedly replied: %+v", reply)
			case <-time.After(2 * time.Second):
				t.Fatal("original voice did not reach normal routing")
			}
		})
	}
}

func TestGroupVoiceTranscriptRejectsInvalidConfig(t *testing.T) {
	for _, tc := range []struct {
		chats  any
		strict bool
	}{
		{chats: []any{123}},
		{chats: transcriptTestChat, strict: true},
	} {
		_, err := New(map[string]any{
			"app_id": "synthetic", "app_secret": "synthetic",
			"group_voice_transcript_chats": tc.chats, "strict_inbound_admission": tc.strict,
		})
		if err == nil || !strings.Contains(err.Error(), "group_voice_transcript_chats") {
			t.Fatalf("expected invalid transcript-only config error, got %v", err)
		}
	}
}
