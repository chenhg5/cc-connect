package feishu

import (
	"context"
	"errors"
	"net/http"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type strictRecordingAgent struct {
	watermarkRecordingAgent
	files  chan int
	images chan int
	texts  chan string
}

func (a *strictRecordingAgent) StartSession(ctx context.Context, key string) (core.AgentSession, error) {
	s, err := a.watermarkRecordingAgent.StartSession(ctx, key)
	if err != nil {
		return nil, err
	}
	return &strictRecordingSession{AgentSession: s, files: a.files, images: a.images, texts: a.texts}, nil
}

type strictRecordingSession struct {
	core.AgentSession
	files  chan int
	images chan int
	texts  chan string
}

func (s *strictRecordingSession) Send(text, id string, images []core.ImageAttachment, files []core.FileAttachment) error {
	s.texts <- text
	s.files <- len(files)
	s.images <- len(images)
	return s.AgentSession.Send(text, id, images, files)
}

func strictFeishuHarness(t *testing.T, mode string) (*attachmentWaitHarness, *core.Engine, *strictRecordingAgent) {
	t.Helper()
	h := newAttachmentWaitHarness(t, mode, time.Minute)
	h.p.strictInbound = true
	h.p.inboundCoalesceWindow = 10 * time.Millisecond
	agent := &strictRecordingAgent{watermarkRecordingAgent: watermarkRecordingAgent{sent: make(chan string, 16)}, files: make(chan int, 16), images: make(chan int, 16), texts: make(chan string, 16)}
	e := core.NewEngine("strict-feishu", agent, []core.Platform{h.p}, filepath.Join(t.TempDir(), "sessions.json"), core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	h.p.BindStrictInboundEngine(e)
	h.p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		deadline := time.Now().Add(3 * time.Second)
		for {
			busy := false
			for _, session := range e.GetSessions().AllSessions() {
				busy = busy || session.Busy()
			}
			if !busy {
				break
			}
			if time.Now().After(deadline) {
				t.Error("strict Feishu turn did not finish before TempDir cleanup")
				break
			}
			runtime.Gosched()
		}
		_ = e.Stop()
	})
	return h, e, agent
}

func TestStrictFeishuRejectsOldMemberBeforeCoalescing(t *testing.T) {
	h, _, agent := strictFeishuHarness(t, attachmentWaitOff)
	h.send("ou_a", "root", "text", `{"text":"@_user_1 first"}`, true, true)
	if id := awaitWatermarkAgentSend(t, agent.sent); id != "root" {
		t.Fatalf("first send = %q", id)
	}
	<-agent.files
	<-agent.images
	<-agent.texts
	latest := h.now
	h.now -= 5
	h.send("ou_a", "old", "text", `{"text":"@_user_1 old"}`, true, true)
	h.now = latest
	h.send("ou_a", "current", "text", `{"text":"@_user_1 current"}`, true, true)
	if id := awaitWatermarkAgentSend(t, agent.sent); id != "current" {
		t.Fatalf("stale member reached Agent: %q", id)
	}
	if text := <-agent.texts; strings.Contains(text, "old") {
		t.Fatalf("stale member was coalesced into Agent prompt: %q", text)
	}
	select {
	case id := <-agent.sent:
		t.Fatalf("extra Agent send: %s", id)
	default:
	}
}

func TestStrictFeishuStageOldNewCannotClearAndClaimIncludesMembers(t *testing.T) {
	h, _, agent := strictFeishuHarness(t, attachmentWaitMention)
	h.send("ou_a", "root", "text", `{"text":"@_user_1 first"}`, true, true)
	if id := awaitWatermarkAgentSend(t, agent.sent); id != "root" {
		t.Fatalf("first send = %q", id)
	}
	<-agent.files
	<-agent.images
	h.send("ou_a", "file", "file", awFileContent, false, true)
	latest := h.now
	h.now -= 5
	h.send("ou_a", "old-new", "text", `{"text":"@_user_1 /new"}`, true, true)
	h.now = latest
	h.send("ou_a", "current", "text", `{"text":"@_user_1 summarize"}`, true, true)
	if id := awaitWatermarkAgentSend(t, agent.sent); id != "current" {
		t.Fatalf("stage trigger send = %q", id)
	}
	if n := <-agent.files; n != 1 {
		t.Fatalf("claimed stage files = %d, want 1", n)
	}
	if h.p.hasStagedAttachments(awThreadKey, "ou_a") {
		t.Fatal("claimed stage was not removed")
	}
}

func TestStrictFeishuNextStageOldNewCannotTake(t *testing.T) {
	h, _, agent := strictFeishuHarness(t, attachmentWaitNext)
	h.send("ou_a", "root", "text", `{"text":"@_user_1 first"}`, true, true)
	if id := awaitWatermarkAgentSend(t, agent.sent); id != "root" {
		t.Fatalf("first send = %q", id)
	}
	<-agent.files
	<-agent.images
	h.send("ou_a", "file", "file", awFileContent, false, true)
	latest := h.now
	h.now -= 5
	h.send("ou_a", "old-new", "text", `{"text":"/new"}`, false, true)
	h.now = latest
	if !h.p.hasStagedAttachments(awThreadKey, "ou_a") {
		t.Fatal("old /new consumed valid next-stage attachment")
	}
	h.send("ou_a", "current", "text", `{"text":"summarize"}`, false, true)
	if id := awaitWatermarkAgentSend(t, agent.sent); id != "current" {
		t.Fatalf("stage trigger send = %q", id)
	}
	if n := <-agent.files; n != 1 {
		t.Fatalf("claimed next-stage files = %d, want 1", n)
	}
}

// A staged media member without its own handle must not borrow the trigger's
// valid handle. This also serves as the adapter mutation control: removing
// the nil-member guard makes the media reach Agent with an incomplete claim.
func TestStrictFeishuMissingStageMemberHandleFailsClosed(t *testing.T) {
	h, _, agent := strictFeishuHarness(t, attachmentWaitMention)
	h.send("ou_a", "root", "text", `{"text":"@_user_1 first"}`, true, true)
	if id := awaitWatermarkAgentSend(t, agent.sent); id != "root" {
		t.Fatalf("first send = %q", id)
	}
	<-agent.files
	<-agent.images
	h.send("ou_a", "file", "file", awFileContent, false, true)
	h.p.attachmentStageMu.Lock()
	stage := h.p.attachmentStages[attachmentStageKey(awThreadKey, "ou_a")]
	if stage == nil || len(stage.items) != 1 {
		h.p.attachmentStageMu.Unlock()
		t.Fatal("file was not staged")
	}
	originalStage := stage
	stage.items[0].strictToken = nil // fault injection at the stage boundary
	h.p.attachmentStageMu.Unlock()
	h.send("ou_a", "trigger", "text", `{"text":"@_user_1 summarize"}`, true, true)
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.p.attachmentStageMu.Lock()
		stage = h.p.attachmentStages[attachmentStageKey(awThreadKey, "ou_a")]
		restored := stage != nil && stage != originalStage && len(stage.items) == 1
		h.p.attachmentStageMu.Unlock()
		if restored {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("failed claim did not restore stage")
		}
		runtime.Gosched()
	}
	select {
	case id := <-agent.sent:
		t.Fatalf("unclaimed member reached Agent: %s", id)
	default:
	}
}

func TestStrictFeishuSharedSessionKeepsActorsInSeparateClaims(t *testing.T) {
	h, _, agent := strictFeishuHarness(t, attachmentWaitOff)
	h.p.shareSessionInChannel = true
	h.send("ou_a", "root", "text", `{"text":"@_user_1 first"}`, true, true)
	if id := awaitWatermarkAgentSend(t, agent.sent); id != "root" {
		t.Fatalf("root send = %q", id)
	}
	<-agent.files
	<-agent.images
	h.send("ou_a", "actor-a", "text", `{"text":"@_user_1 alpha"}`, true, true)
	h.send("ou_b", "actor-b", "text", `{"text":"@_user_1 beta"}`, true, true)
	first := awaitWatermarkAgentSend(t, agent.sent)
	second := awaitWatermarkAgentSend(t, agent.sent)
	if first == second || (first != "actor-a" && second != "actor-a") || (first != "actor-b" && second != "actor-b") {
		t.Fatalf("shared session sent %q and %q, want one turn per actor", first, second)
	}
}

func TestStrictFeishuRevokedActorCannotCommitBufferedMessage(t *testing.T) {
	h, _, agent := strictFeishuHarness(t, attachmentWaitOff)
	h.p.inboundCoalesceWindow = time.Hour
	h.send("ou_a", "pending", "text", `{"text":"@_user_1 pending"}`, true, true)
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.p.inboundCoalesceMu.Lock()
		batch := h.p.inboundCoalesce[awThreadKey]
		buffered := batch != nil && len(batch.messages) == 1
		h.p.inboundCoalesceMu.Unlock()
		if buffered {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("admitted message never entered coalescer")
		}
		runtime.Gosched()
	}
	h.p.allowFrom = "ou_other"
	h.p.flushInboundSession(awThreadKey)
	select {
	case id := <-agent.sent:
		t.Fatalf("revoked actor reached Agent: %s", id)
	default:
	}
}

func TestStrictFeishuStageRollbackAfterNewKeepsOnlyNewMembers(t *testing.T) {
	h, _, agent := strictFeishuHarness(t, attachmentWaitMention)
	h.send("ou_a", "root", "text", `{"text":"@_user_1 first"}`, true, true)
	if id := awaitWatermarkAgentSend(t, agent.sent); id != "root" {
		t.Fatalf("first send = %q", id)
	}
	<-agent.files
	<-agent.images
	<-agent.texts

	base := h.p.resourceDownloadHTTP.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	entered, release := make(chan struct{}), make(chan struct{})
	var enteredOnce, releaseOnce sync.Once
	t.Cleanup(func() { releaseOnce.Do(func() { close(release) }) })
	h.p.resourceDownloadHTTP = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		if strings.Contains(req.URL.Path, "/resources/"+awFileKey) {
			enteredOnce.Do(func() { close(entered) })
			<-release
		}
		return base.RoundTrip(req)
	})}
	h.send("ou_a", "old-file", "file", awFileContent, false, true)
	h.send("ou_a", "old-trigger", "text", `{"text":"@_user_1 summarize"}`, true, true)
	select {
	case <-entered:
	case <-time.After(3 * time.Second):
		t.Fatal("old trigger did not reach staged media download")
	}
	h.send("ou_a", "reset", "text", `{"text":"@_user_1 /NEW"}`, true, true)
	key := attachmentStageKey(awThreadKey, "ou_a")
	deadline := time.Now().Add(3 * time.Second)
	for {
		h.p.attachmentStageMu.Lock()
		epoch := h.p.attachmentStageEpochs[key]
		cleared := epoch != nil && epoch.value > 0
		h.p.attachmentStageMu.Unlock()
		if cleared {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("authorized /NEW did not clear reserved stage")
		}
		runtime.Gosched()
	}
	h.send("ou_a", "new-file", "file", awFileContent, false, true)
	releaseOnce.Do(func() { close(release) })
	for {
		h.p.attachmentStageMu.Lock()
		_, pending := h.p.attachmentStageEpochs[key]
		stage := h.p.attachmentStages[key]
		clean := stage != nil && len(stage.items) == 1 && stage.items[0].messageID == "new-file"
		h.p.attachmentStageMu.Unlock()
		if !pending {
			if !clean {
				t.Fatal("old async trigger contaminated stage after reset")
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("old async stage lease did not settle")
		}
		runtime.Gosched()
	}
	select {
	case id := <-agent.sent:
		t.Fatalf("old trigger reached Agent after reset: %s", id)
	default:
	}
}

func TestStrictFeishuCannotStartWithoutDurableLedger(t *testing.T) {
	h := newAttachmentWaitHarness(t, attachmentWaitOff, 0)
	h.p.strictInbound = true
	e := core.NewEngine("missing-ledger", &watermarkRecordingAgent{sent: make(chan string, 1)}, []core.Platform{h.p}, "", core.LangEnglish)
	if err := e.Start(); !errors.Is(err, core.ErrInboundUnavailable) {
		t.Fatalf("Start without durable ledger = %v", err)
	}
}
