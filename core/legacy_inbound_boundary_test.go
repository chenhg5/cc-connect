package core

import (
	"errors"
	"path/filepath"
	"testing"
)

type strictLegacyTestPlatform struct{ *stubPlatformEngine }

func (*strictLegacyTestPlatform) RequiresStrictInboundAdmission() bool { return true }

func legacyInboundMessage(id string) *Message {
	return &Message{
		Platform: "test", ChatID: "room", SessionKey: "test:room:alice",
		UserID: "alice", MessageID: id, Content: "/help", ReplyCtx: "ctx",
	}
}

func TestStrictPlatformRejectsLegacyEntryBeforeClaim(t *testing.T) {
	for _, strictEngine := range []bool{false, true} {
		t.Run(map[bool]string{false: "misconfigured_engine", true: "strict_engine"}[strictEngine], func(t *testing.T) {
			p := &strictLegacyTestPlatform{&stubPlatformEngine{n: "test"}}
			agent := &cujAgent{}
			e := NewEngine("legacy-boundary", agent, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
			t.Cleanup(func() { _ = e.Stop() })
			if strictEngine {
				if err := e.EnableStrictInboundAdmission(); err != nil {
					t.Fatal(err)
				}
			}
			for _, id := range []string{"fresh-id", ""} {
				e.ReceiveMessage(p, legacyInboundMessage(id))
			}
			work := legacyInboundMessage("work-id")
			work.Content = "do work"
			e.ReceiveMessage(p, work)
			for _, invalid := range []*Message{
				{Platform: "test", ChatID: "room", SessionKey: "test:room:alice", UserID: "alice", MessageID: "claimed-time", Content: "/help", ProviderTimestampAbsent: true, UserMessageTimeMs: 1000},
				{Platform: "test", ChatID: "room", SessionKey: "test:room:alice", UserID: "alice", MessageID: "aggregate", ReplayIDs: []string{"other"}, Content: "/help", ProviderTimestampAbsent: true},
				{Platform: "test", ChatID: "room", SessionKey: "test:room:alice", UserID: "alice", Content: "/help", ProviderTimestampAbsent: true},
			} {
				e.ReceiveMessage(p, invalid)
			}
			if got := p.getSent(); len(got) != 0 {
				t.Fatalf("strict platform legacy dispatch sent %d replies", len(got))
			}
			agent.mu.Lock()
			started := len(agent.sessions)
			agent.mu.Unlock()
			if started != 0 {
				t.Fatalf("strict platform legacy dispatch started %d Agent sessions", started)
			}
			if got := len(newReplayStore(e.replayClaims.path).claims); got != 0 {
				t.Fatalf("strict platform legacy dispatch published %d claims", got)
			}
		})
	}
}

func TestStrictPlatformTimestampFreeOriginalUsesLegacyClaim(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	p := &strictLegacyTestPlatform{&stubPlatformEngine{n: "test"}}
	e := NewEngine("legacy-boundary", &stubAgent{}, []Platform{p}, path, LangEnglish)
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	msg := legacyInboundMessage("timestamp-free-original")
	msg.ProviderTimestampAbsent = true
	e.ReceiveMessage(p, msg)
	if got := len(p.getSent()); got != 1 {
		t.Fatalf("timestamp-free original produced %d replies, want one", got)
	}
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	claim, ok := newReplayStore(replayStorePath(path)).claims[replayHash("test", "room", msg.MessageID)]
	if !ok || claim.ReceiptID != "" {
		t.Fatalf("timestamp-free original legacy claim = %+v, found=%v", claim, ok)
	}
	restartedPlatform := &strictLegacyTestPlatform{&stubPlatformEngine{n: "test"}}
	restarted := NewEngine("legacy-boundary", &stubAgent{}, []Platform{restartedPlatform}, path, LangEnglish)
	t.Cleanup(func() { _ = restarted.Stop() })
	if err := restarted.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	restarted.ReceiveMessage(restartedPlatform, msg)
	if got := len(restartedPlatform.getSent()); got != 0 {
		t.Fatalf("timestamp-free original replay produced %d replies", got)
	}
}

func TestLegacyEntryUsesStrictLedgerAcrossRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sessions.json")
	newEngine := func() (*Engine, *stubPlatformEngine) {
		p := &stubPlatformEngine{n: "test"}
		e := NewEngine("legacy-boundary", &stubAgent{}, []Platform{p}, path, LangEnglish)
		if err := e.EnableStrictInboundAdmission(); err != nil {
			t.Fatal(err)
		}
		return e, p
	}
	e, p := newEngine()
	msg := legacyInboundMessage("text")
	msg.ReplayIDs = []string{"image"}
	e.ReceiveMessage(p, msg)
	if got := len(p.getSent()); got != 1 {
		t.Fatalf("legacy adapter produced %d replies, want one", got)
	}
	for _, id := range []string{"image", "text"} {
		claim, ok := newReplayStore(e.replayClaims.path).claims[replayHash("test", "room", id)]
		if !ok || claim.ReceiptID != "" || claim.Delivery != "" {
			t.Fatalf("member %s has no valid legacy claim: %+v, found=%v", id, claim, ok)
		}
	}
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, p2 := newEngine()
	t.Cleanup(func() { _ = restarted.Stop() })
	replayed := legacyInboundMessage("image")
	replayed.SessionKey = "test:room:bob"
	replayed.UserID = "bob"
	restarted.ReceiveMessage(p2, replayed)
	if got := p2.getSent(); len(got) != 0 {
		t.Fatalf("restarted Engine accepted member replay: %d replies", len(got))
	}
}

func TestLegacyEntryStrictLedgerFaultsFailClosed(t *testing.T) {
	for _, stage := range []string{"before_rename", "after_rename"} {
		t.Run(stage, func(t *testing.T) {
			p := &stubPlatformEngine{n: "test"}
			path := filepath.Join(t.TempDir(), "sessions.json")
			e := NewEngine("legacy-boundary", &stubAgent{}, []Platform{p}, path, LangEnglish)
			if err := e.EnableStrictInboundAdmission(); err != nil {
				t.Fatal(err)
			}
			e.replayClaims.strictWriteHook = func(at string) error {
				if at == stage {
					return errors.New("injected ledger write failure")
				}
				return nil
			}
			msg := legacyInboundMessage("text")
			msg.ReplayIDs = []string{"image"}
			e.ReceiveMessage(p, msg)
			if got := p.getSent(); len(got) != 1 || got[0] != e.i18n.T(MsgMessageAdmissionUnavailable) {
				t.Fatalf("fault produced %q, want only admission error", got)
			}
			claims := newReplayStore(e.replayClaims.path).claims
			want := 0
			if stage == "after_rename" {
				want = 2
			}
			if len(claims) != want {
				t.Fatalf("fault at %s left %d claims, want %d", stage, len(claims), want)
			}
			if err := e.Stop(); err != nil {
				t.Fatal(err)
			}
			restartedPlatform := &stubPlatformEngine{n: "test"}
			restarted := NewEngine("legacy-boundary", &stubAgent{}, []Platform{restartedPlatform}, path, LangEnglish)
			t.Cleanup(func() { _ = restarted.Stop() })
			if err := restarted.EnableStrictInboundAdmission(); err != nil {
				t.Fatal(err)
			}
			restarted.ReceiveMessage(restartedPlatform, msg)
			got := len(restartedPlatform.getSent())
			if stage == "after_rename" && got != 0 {
				t.Fatalf("published claim replay produced %d replies", got)
			}
			if stage == "before_rename" && got != 1 {
				t.Fatalf("unpublished claim retry produced %d replies, want one", got)
			}
		})
	}
}
