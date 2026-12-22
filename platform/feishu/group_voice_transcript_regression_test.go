package feishu

import (
	"context"
	"encoding/json"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestGroupVoiceTranscriptBackpressure(t *testing.T) {
	p, replies, inbound := newTranscriptTestPlatform(t, map[string]any{
		"group_voice_transcript_chats": transcriptTestChat,
	})
	started := make(chan struct{})
	resume := make(chan struct{})
	release := resume
	defer func() {
		if release != nil {
			close(release)
		}
	}()
	calls := 0
	p.SetVoiceTranscriber(func(_ context.Context, _ *core.AudioAttachment) (string, error) {
		calls++
		if calls == 1 {
			close(started)
			<-resume
		}
		return "synthetic transcript", nil
	})

	now := time.Now().UnixMilli()
	voice := func(index int) *larkim.P2MessageReceiveV1 {
		return transcriptTestEvent("voice-"+strconv.Itoa(index), transcriptTestChat, "group",
			transcriptTestSender, "user", "audio", transcriptTestAudio, now+int64(index))
	}
	sendTranscriptTestEvent(t, p, voice(0))
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("first transcription did not start")
	}
	for index := 1; index <= groupVoiceTranscriptQueueLimit; index++ {
		sendTranscriptTestEvent(t, p, voice(index))
	}

	// This delivery is canceled before it can obtain a slot. A retry after
	// the queue has room must not be mistaken for a previously accepted note.
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	const retryID = "canceled-before-admission"
	queue := p.groupVoiceTranscripts[transcriptTestChat]
	p.enqueueGroupVoiceTranscript(queue, groupVoiceNote{
		ctx: canceled, actor: transcriptTestSender, content: transcriptTestAudio,
		reply: replyContext{messageID: retryID, chatID: transcriptTestChat},
	}, now+int64(groupVoiceTranscriptQueueLimit)+2)

	overflow := groupVoiceTranscriptQueueLimit + 1
	returned := make(chan error, 1)
	go func() { returned <- p.onMessage(context.Background(), voice(overflow)) }()
	returnedEarly := false
	select {
	case err := <-returned:
		returnedEarly = true
		if err != nil {
			t.Fatal(err)
		}
		t.Error("delivery returned while all 32 waiting slots were occupied")
	case <-time.After(100 * time.Millisecond):
	}
	close(release)
	release = nil
	if !returnedEarly {
		select {
		case err := <-returned:
			if err != nil {
				t.Fatal(err)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("delivery did not resume when a slot became available")
		}
	}

	t.Run("overflow delivery", func(t *testing.T) {
		for index := 0; index <= overflow; index++ {
			select {
			case reply := <-replies:
				want := "/messages/voice-" + strconv.Itoa(index) + "/reply"
				if !strings.HasSuffix(reply.path, want) || !strings.Contains(reply.text, "synthetic transcript") {
					t.Fatalf("expected transcript reply %s in admission order, got %+v", want, reply)
				}
			case <-time.After(2 * time.Second):
				t.Fatalf("received %d replies, missing anchored reply for voice-%d", index, index)
			}
		}
	})
	sendTranscriptTestEvent(t, p, transcriptTestEvent(retryID, transcriptTestChat, "group",
		transcriptTestSender, "user", "audio", transcriptTestAudio, now+int64(overflow)+1))
	t.Run("retry after canceled admission", func(t *testing.T) {
		select {
		case reply := <-replies:
			if !strings.HasSuffix(reply.path, "/messages/"+retryID+"/reply") {
				t.Fatalf("expected retry to receive its own reply, got %+v", reply)
			}
		case <-time.After(2 * time.Second):
			t.Fatal("retry received no reply after capacity returned")
		}
	})
	waitTranscriptTestQueueIdle(t, p)
	select {
	case msg := <-inbound:
		t.Fatalf("audio reached the agent path: %+v", msg)
	case reply := <-replies:
		t.Fatalf("unexpected reply: %+v", reply)
	default:
	}
}

func TestGroupVoiceTranscriptLateNotice(t *testing.T) {
	p, replies, inbound := newTranscriptTestPlatform(t, map[string]any{
		"group_voice_transcript_chats": transcriptTestChat,
	})
	calls := 0
	p.SetVoiceTranscriber(func(_ context.Context, audio *core.AudioAttachment) (string, error) {
		if string(audio.Data) != "synthetic audio" {
			t.Errorf("unexpected audio: %q", audio.Data)
		}
		calls++
		return "synthetic transcript " + strconv.Itoa(calls), nil
	})
	now := time.Now().UnixMilli()
	later := transcriptTestEvent("later", transcriptTestChat, "group", transcriptTestSender, "user", "audio", transcriptTestAudio, now+1)
	earlier := transcriptTestEvent("earlier", transcriptTestChat, "group", transcriptTestSender, "user", "audio", transcriptTestAudio, now)
	sendTranscriptTestEvent(t, p, later)
	sendTranscriptTestEvent(t, p, earlier)
	sendTranscriptTestEvent(t, p, earlier)
	if reply := waitTranscriptTestReply(t, replies); !strings.HasSuffix(reply.path, "/messages/later/reply") ||
		!strings.Contains(reply.text, "Example Speaker: synthetic transcript 1") || strings.Contains(reply.text, "arrived out of order") {
		t.Fatalf("expected the first transcript without a late marker, got %q at %s", reply.text, reply.path)
	}
	reply := waitTranscriptTestReply(t, replies)
	sentAt := time.UnixMilli(now).UTC().Format(time.RFC3339Nano)
	if !strings.HasSuffix(reply.path, "/messages/earlier/reply") || !strings.Contains(reply.text, "arrived out of order") ||
		!strings.Contains(reply.text, "Example Speaker: synthetic transcript 2") || !strings.Contains(reply.text, sentAt) {
		t.Errorf("expected the earlier delivery's transcript marked late with send time %s, got %q at %s", sentAt, reply.text, reply.path)
	}
	select {
	case extra := <-replies:
		t.Fatalf("retry produced an extra reply: %+v", extra)
	case msg := <-inbound:
		t.Fatalf("late voice reached the agent path: %+v", msg)
	case <-time.After(50 * time.Millisecond):
	}
	waitTranscriptTestQueueIdle(t, p)
	if calls != 2 {
		t.Errorf("expected 2 STT calls for 2 distinct eligible notes, got %d", calls)
	}
}

func TestGroupVoiceTranscriptReplyScope(t *testing.T) {
	for _, tc := range []struct {
		name, sender, configuredChat string
	}{
		{name: "default", sender: "test-bot"},
		{name: "other chat on same bot", sender: "test-bot", configuredChat: "another-chat"},
		{name: "other bot in enabled chat", sender: "other-bot", configuredChat: transcriptTestChat},
	} {
		t.Run(tc.name, func(t *testing.T) {
			opts := map[string]any{"group_reply_all": true}
			if tc.configuredChat != "" {
				opts["group_voice_transcript_chats"] = tc.configuredChat
			}
			p, _, inbound := newTranscriptTestPlatform(t, opts)
			p.userNameCache.Store(tc.sender, "Example Bot")
			content, err := json.Marshal(map[string]string{"text": "🎙 Group voice transcript\nExample Speaker: example"})
			if err != nil {
				t.Fatal(err)
			}
			event := transcriptTestEvent("bot-reply", transcriptTestChat, "group",
				tc.sender, "app", "text", string(content), time.Now().UnixMilli())
			event.Event.Message.RootId = stringPtr("voice-source")
			sendTranscriptTestEvent(t, p, event)
			select {
			case msg := <-inbound:
				if msg.MessageID != "bot-reply" || !strings.Contains(msg.Content, "Example Speaker: example") {
					t.Fatalf("unexpected routed reply: %+v", msg)
				}
			case <-time.After(2 * time.Second):
				t.Fatal("same-title bot reply was swallowed before normal routing")
			}
		})
	}
}
