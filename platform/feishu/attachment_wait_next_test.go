package feishu

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestAttachmentWaitNextMergesSameSenderWithoutMention(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitNext, time.Minute)
	h.engage("ou_a")
	h.send("ou_a", "om_image", "image", awImageContent, false, true)
	h.send("ou_a", "om_file", "file", awFileContent, false, true)
	h.expectNone(100 * time.Millisecond)
	h.send("ou_b", "om_other", "text", `{"text":"other user's text"}`, false, true)
	h.expectNone(100 * time.Millisecond)
	h.send("ou_a", "om_ask", "text", `{"text":"compare these"}`, false, true)
	msg := h.expect()
	if msg.MessageID != "om_ask" || msg.Content != "compare these" || msg.UserID != "ou_a" {
		t.Fatalf("wrong release: id=%s content=%q user=%s", msg.MessageID, msg.Content, msg.UserID)
	}
	if msg.UserMessageTimeMs != 0 {
		t.Fatalf("merged download retained stale ordering timestamp: %d", msg.UserMessageTimeMs)
	}
	if len(msg.Images) != 1 || string(msg.Images[0].Data) != string(awImageBytes) ||
		len(msg.Files) != 1 || string(msg.Files[0].Data) != string(awFileBytes) {
		t.Fatalf("staged media was not attached: images=%v files=%v", msg.Images, msg.Files)
	}
	h.expectNone(100 * time.Millisecond)
}

func TestAttachmentWaitNextOldTimeFreshIDKeepsOrderingHint(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitNext, time.Minute)
	h.engage("ou_a")
	h.send("ou_a", "om_newer", "text", `{"text":"@_user_1 newer"}`, true, true)
	newer := h.expect()
	h.now -= 4 // Simulate a fresh-ID replay whose creation time predates om_newer.
	h.send("ou_a", "om_old_file", "file", awFileContent, false, true)
	oldFile := h.expect()
	if oldFile.MessageID != "om_old_file" || len(oldFile.Files) != 1 ||
		oldFile.UserMessageTimeMs == 0 || oldFile.UserMessageTimeMs >= newer.UserMessageTimeMs {
		t.Fatalf("old attachment was staged or lost its ordering hint: %+v", oldFile)
	}
	h.send("ou_a", "om_old_instruction", "text", `{"text":"@_user_1 summarize"}`, true, true)
	replayed := h.expect()
	if replayed.MessageID != "om_old_instruction" || len(replayed.Files) != 0 {
		t.Fatalf("old instruction borrowed the old attachment: id=%s files=%d", replayed.MessageID, len(replayed.Files))
	}
	if replayed.UserMessageTimeMs == 0 || replayed.UserMessageTimeMs >= newer.UserMessageTimeMs {
		t.Fatalf("old instruction bypassed ordering: replay=%d newer=%d", replayed.UserMessageTimeMs, newer.UserMessageTimeMs)
	}
}

func TestAttachmentWaitNextOldTextDoesNotConsumeAdmittedAttachment(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitNext, time.Minute)
	h.engage("ou_a")
	h.send("ou_a", "om_file", "file", awFileContent, false, true)
	latest := h.now
	h.now -= 4
	h.send("ou_a", "om_old_text", "text", `{"text":"old instruction"}`, false, true)
	old := h.expect()
	if old.MessageID != "om_old_text" || len(old.Files) != 0 || old.UserMessageTimeMs == 0 {
		t.Fatalf("old text consumed an admitted attachment: %+v", old)
	}
	h.now = latest
	h.send("ou_a", "om_new_text", "text", `{"text":"summarize this"}`, false, true)
	current := h.expect()
	if current.MessageID != "om_new_text" || len(current.Files) != 1 || current.UserMessageTimeMs != 0 {
		t.Fatalf("admitted attachment was not preserved for the new text: %+v", current)
	}
}

func TestAttachmentWaitNextOldEventsCannotBypassEngineWatermark(t *testing.T) {
	for _, oldType := range []string{"file", "text"} {
		t.Run(oldType, func(t *testing.T) {
			h := newAttachmentWaitHarness(t, attachmentWaitNext, time.Minute)
			agent := &watermarkRecordingAgent{sent: make(chan string, 8)}
			engine := core.NewEngine("attachment-next-watermark", agent, nil, "", core.LangEnglish)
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
			if oldType == "file" {
				h.send("ou_a", "om_newer", "text", `{"text":"@_user_1 newer"}`, true, true)
				h.expect()
				if id := awaitWatermarkAgentSend(t, agent.sent); id != "om_newer" {
					t.Fatalf("newer turn sent %q", id)
				}
				latest := h.now
				h.now -= 4
				h.send("ou_a", "om_old_file", "file", awFileContent, false, true)
				old := h.expect()
				if old.MessageID != "om_old_file" || old.UserMessageTimeMs == 0 {
					t.Fatalf("old file lost its ordering hint: %+v", old)
				}
				h.now = latest
				h.send("ou_a", "om_current", "text", `{"text":"@_user_1 summarize"}`, true, true)
				current := h.expect()
				if len(current.Files) != 0 {
					t.Fatalf("old file rode current text: %+v", current)
				}
			} else {
				h.send("ou_a", "om_file", "file", awFileContent, false, true)
				latest := h.now
				h.now -= 4
				h.send("ou_a", "om_old_text", "text", `{"text":"old instruction"}`, false, true)
				old := h.expect()
				if old.MessageID != "om_old_text" || len(old.Files) != 0 || old.UserMessageTimeMs == 0 {
					t.Fatalf("old text consumed admitted file: %+v", old)
				}
				h.now = latest
				h.send("ou_a", "om_current", "text", `{"text":"summarize this"}`, false, true)
				current := h.expect()
				if len(current.Files) != 1 {
					t.Fatalf("current text lost admitted file: %+v", current)
				}
			}
			if id := awaitWatermarkAgentSend(t, agent.sent); id != "om_current" {
				t.Fatalf("old event reached agent or current text was lost: %q", id)
			}
			select {
			case id := <-agent.sent:
				t.Fatalf("old event reached agent after current text: %q", id)
			case <-time.After(100 * time.Millisecond):
			}
		})
	}
}

func TestAttachmentWaitNextFirstThreadAttachmentKeepsBootstrap(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitNext, time.Minute)
	h.send("ou_a", "om_image", "image", awImageContent, true, true)
	h.expectNone(100 * time.Millisecond)
	h.send("ou_a", "om_ask", "text", `{"text":"what is this?"}`, false, true)
	msg := h.expect()
	if msg.MessageID != "om_ask" || msg.Content != "what is this?" || len(msg.Images) != 1 {
		t.Fatalf("first thread attachment did not merge: %+v", msg)
	}
}

func TestAttachmentWaitNextNewClearsStage(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitNext, time.Minute)
	h.engage("ou_a")
	h.send("ou_a", "om_file", "file", awFileContent, false, true)
	h.send("ou_a", "om_new", "text", `{"text":"@_user_1 /new"}`, true, true)
	if msg := h.expect(); msg.MessageID != "om_new" || len(msg.Files) != 0 {
		t.Fatalf("/new consumed staged file: %+v", msg)
	}
	h.send("ou_a", "om_ask", "text", `{"text":"@_user_1 summarize"}`, true, true)
	if msg := h.expect(); msg.MessageID != "om_ask" || len(msg.Files) != 0 {
		t.Fatalf("file survived /new: %+v", msg)
	}
}

func TestAttachmentWaitNextDoesNotConsumeOnCommand(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitNext, time.Minute)
	h.engage("ou_a")
	h.send("ou_a", "om_file", "file", awFileContent, false, true)
	h.send("ou_a", "om_command", "text", `{"text":"@_user_1 /help"}`, true, true)
	if msg := h.expect(); msg.MessageID != "om_command" || len(msg.Files) != 0 {
		t.Fatalf("command consumed staged file: %+v", msg)
	}
	h.send("ou_a", "om_ask", "text", `{"text":"@_user_1 summarize"}`, true, true)
	if msg := h.expect(); msg.MessageID != "om_ask" || len(msg.Files) != 1 {
		t.Fatalf("next instruction did not receive file: %+v", msg)
	}
}

func TestAttachmentWaitNextTimeoutAndStopFlush(t *testing.T) {
	for _, mode := range []string{"timeout", "stop"} {
		t.Run(mode, func(t *testing.T) {
			ttl := time.Minute
			if mode == "timeout" {
				ttl = 30 * time.Millisecond
			}
			h := newAttachmentWaitHarness(t, attachmentWaitNext, ttl)
			h.engage("ou_a")
			h.send("ou_a", "om_file", "file", awFileContent, false, true)
			if mode == "stop" {
				if err := h.p.Stop(); err != nil {
					t.Fatal(err)
				}
			}
			msg := h.expect()
			if msg.MessageID != "om_file" || msg.Content != "" || len(msg.Files) != 1 || string(msg.Files[0].Data) != string(awFileBytes) {
				t.Fatalf("standalone flush lost file: %+v", msg)
			}
			h.expectNone(100 * time.Millisecond)
		})
	}
}

func TestAttachmentWaitNextRecalledMediaIsSkipped(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitNext, time.Minute)
	h.engage("ou_a")
	h.send("ou_a", "om_file", "file", awFileContent, false, true)
	h.p.markMessageRecalled("om_file")
	h.send("ou_a", "om_ask", "text", `{"text":"@_user_1 summarize"}`, true, true)
	if msg := h.expect(); msg.MessageID != "om_ask" || len(msg.Files) != 0 {
		t.Fatalf("recalled file was released: %+v", msg)
	}
}

func TestAttachmentWaitNextStopFlushesThroughInboundCoalescer(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitNext, time.Minute)
	h.engage("ou_a")
	h.p.inboundCoalesceWindow = time.Minute
	h.send("ou_a", "om_image", "image", awImageContent, false, true)
	if err := h.p.Stop(); err != nil {
		t.Fatal(err)
	}
	if msg := h.expect(); msg.MessageID != "om_image" || len(msg.Images) != 1 {
		t.Fatalf("Stop lost staged image in inbound coalescer: %+v", msg)
	}
}

func TestAttachmentWaitNextStopWaitsForExpiringBatch(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitNext, 20*time.Millisecond)
	h.engage("ou_a")
	started := make(chan struct{})
	release := make(chan struct{})
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, "/resources/"+awFileKey) {
			close(started)
			<-release
			_, _ = w.Write(awFileBytes)
		}
	}))
	t.Cleanup(srv.Close)
	h.p.domain = srv.URL
	h.p.resourceDownloadHTTP = srv.Client()
	h.send("ou_a", "om_file", "file", awFileContent, false, true)
	select {
	case <-started:
	case <-time.After(3 * time.Second):
		t.Fatal("timeout release did not begin")
	}
	stopDone := make(chan error, 1)
	go func() { stopDone <- h.p.Stop() }()
	select {
	case err := <-stopDone:
		t.Fatalf("Stop returned before the timer's release completed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(release)
	select {
	case err := <-stopDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("Stop did not wait for release")
	}
	if msg := h.expect(); msg.MessageID != "om_file" || len(msg.Files) != 1 {
		t.Fatalf("timer/Stop lost or duplicated batch: %+v", msg)
	}
	h.expectNone(50 * time.Millisecond)
}

func TestAttachmentWaitNextLimitReleasesOldestInsteadOfLosingIt(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitNext, time.Minute)
	h.engage("ou_a")
	for i := 0; i <= maxStagedAttachments; i++ {
		h.send("ou_a", "om_file_"+strconv.Itoa(i), "file", awFileContent, false, true)
	}
	if msg := h.expect(); msg.MessageID != "om_file_0" || len(msg.Files) != 1 {
		t.Fatalf("oldest attachment was lost at stage limit: %+v", msg)
	}
	h.send("ou_a", "om_ask", "text", `{"text":"@_user_1 summarize"}`, true, true)
	if msg := h.expect(); msg.MessageID != "om_ask" || len(msg.Files) != maxStagedAttachments {
		t.Fatalf("remaining staged attachments were lost: id=%s files=%d", msg.MessageID, len(msg.Files))
	}
}

func TestAttachmentWaitNextWorksInP2P(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitNext, time.Minute)
	send := func(id, kind, content string) {
		t.Helper()
		h.now++
		ct := strconv.FormatInt(h.now, 10)
		chatType, senderType := "p2p", "user"
		event := &larkim.P2MessageReceiveV1{Event: &larkim.P2MessageReceiveV1Data{
			Sender: &larkim.EventSender{SenderId: &larkim.UserId{OpenId: stringPtr("ou_a")}, SenderType: &senderType},
			Message: &larkim.EventMessage{
				MessageId: stringPtr(id), ChatId: stringPtr(awChatID), ChatType: &chatType,
				MessageType: stringPtr(kind), Content: stringPtr(content), CreateTime: &ct,
			},
		}}
		if err := h.p.onMessage(context.Background(), event); err != nil {
			t.Fatal(err)
		}
	}
	send("om_file", "file", awFileContent)
	h.expectNone(100 * time.Millisecond)
	send("om_ask", "text", `{"text":"summarize this"}`)
	if msg := h.expect(); msg.MessageID != "om_ask" || msg.Content != "summarize this" || len(msg.Files) != 1 {
		t.Fatalf("p2p attachment and text not merged: %+v", msg)
	}
}
