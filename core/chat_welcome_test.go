package core

import (
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

type welcomeTestPlatform struct {
	strictTeamPlatform
	welcome ChatWelcomeProvider
}

func (p *welcomeTestPlatform) SetChatWelcomeProvider(provider ChatWelcomeProvider) {
	p.welcome = provider
}

func TestChatWelcome_ActorScopePersistenceAndNoTranscript(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	p := &welcomeTestPlatform{strictTeamPlatform: strictTeamPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}}
	agent := &teamSessionAgent{}
	e := NewEngine("team", agent, []Platform{p}, path, LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.initPlatformCapabilities(p)
	if p.welcome == nil {
		t.Fatal("welcome capability not initialized")
	}
	if got := p.welcome("test:room:alice", "bob"); got != "" {
		t.Fatal("foreign actor received introduction")
	}
	first := p.welcome("test:room:alice", "alice")
	if !strings.Contains(first, "team") || !strings.Contains(first, "/help") || !strings.Contains(first, "filesystem isolation") {
		t.Fatalf("missing introductory rules: %q", first)
	}
	if len(e.sessions.ListSessions("test:room:alice")) != 0 || agent.starts.Load() != 0 {
		t.Fatal("welcome created a transcript or started an agent")
	}
	if p.welcome("test:room:alice", "alice") != "" {
		t.Fatal("duplicate entry repeated the introduction")
	}
	if !NewSessionManager(path).welcomeSeen["test:room:alice\x00alice"] {
		t.Fatal("welcome reservation did not survive restart")
	}
	restored := NewEngine("team", agent, []Platform{p}, path, LangEnglish)
	t.Cleanup(func() { _ = restored.Stop() })
	if restored.prepareChatWelcome(p, "test:room:alice", "alice") != "" {
		t.Fatal("restart repeated the introduction")
	}
	if restored.prepareChatWelcome(p, "test:room:bob", "bob") == "" {
		t.Fatal("one person's entry suppressed another person's welcome")
	}
}

func TestChatWelcome_ConcurrentClaimAndLanguages(t *testing.T) {
	sm := NewSessionManager("")
	var n atomic.Int32
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if sm.claimChatWelcome("test:alice", "alice") {
				n.Add(1)
			}
		}()
	}
	wg.Wait()
	if n.Load() != 1 {
		t.Fatalf("concurrent entries claimed %d introductions", n.Load())
	}
	for _, lang := range []Language{LangEnglish, LangChinese, LangTraditionalChinese, LangJapanese, LangSpanish} {
		if messages[MsgTeamWelcomeRules][lang] == "" {
			t.Fatalf("missing language %s", lang)
		}
	}
}

func TestChatWelcome_StartCommandIsLocal(t *testing.T) {
	p := &stubPlatformEngine{n: "test"}
	agent := &teamSessionAgent{}
	e := NewEngine("team", agent, []Platform{p}, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	e.ReceiveMessage(p, &Message{Platform: "test", SessionKey: "test:alice", UserID: "alice", Content: "/start", ReplyCtx: "ctx"})
	if got := strings.Join(p.getSent(), "\n"); !strings.Contains(got, "team") || !strings.Contains(got, "/help") || agent.starts.Load() != 0 {
		t.Fatalf("/start was not handled locally: %q", got)
	}
}
