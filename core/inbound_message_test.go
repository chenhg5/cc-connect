package core

import (
	"errors"
	"path/filepath"
	"testing"
	"time"
)

func newCommittedInboundEngine(t *testing.T) (*Engine, *strictLegacyTestPlatform) {
	t.Helper()
	p := &strictLegacyTestPlatform{&stubPlatformEngine{n: "test"}}
	e := NewEngine("committed", &stubAgent{}, []Platform{p}, filepath.Join(t.TempDir(), "sessions.json"), LangEnglish)
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = e.Stop() })
	return e, p
}

func committedRequest(p Platform, id string, ms int64) InboundAdmissionRequest {
	return InboundAdmissionRequest{Platform: p, Namespace: "room", SessionKey: "test:room:alice", ActorID: "alice", MessageID: id, CreateTimeMs: ms, TTL: 12 * time.Minute}
}

func committedMessage(id string, ms int64) *Message {
	return &Message{Platform: "test", ChatID: "room", SessionKey: "test:room:alice", UserID: "alice", MessageID: id, UserMessageTimeMs: ms, Content: "/help"}
}

func TestCommittedInboundBatchClaimsAllMembersBeforeCommand(t *testing.T) {
	e, p := newCommittedInboundEngine(t)
	a, err := e.AdmitInbound(committedRequest(p, "image", 1000))
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.AdmitInbound(committedRequest(p, "text", 1001))
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ReceiveAdmittedMessage(p, committedMessage("text", 1001), []*InboundAdmission{a, b}); err != nil {
		t.Fatal(err)
	}
	if len(p.getSent()) != 1 {
		t.Fatalf("command dispatch count = %d", len(p.getSent()))
	}
	for _, id := range []string{"image", "text"} {
		claim, ok := newReplayStore(e.replayClaims.path).claims[replayHash("test", "room", id)]
		if !ok || claim.ReceiptID == "" || claim.Delivery != DeliveryUnknown {
			t.Fatalf("member %s = %+v, found=%v", id, claim, ok)
		}
	}
	if err := e.ReceiveAdmittedMessage(p, committedMessage("text", 1001), []*InboundAdmission{a, b}); !errors.Is(err, ErrInboundLease) {
		t.Fatalf("reused handles: %v", err)
	}
}

func TestCommittedInboundBadMemberAndWriteFailureLeaveBatchUnclaimed(t *testing.T) {
	e, p := newCommittedInboundEngine(t)
	a, err := e.AdmitInbound(committedRequest(p, "image", 1000))
	if err != nil {
		t.Fatal(err)
	}
	b, err := e.AdmitInbound(committedRequest(p, "text", 1001))
	if err != nil {
		t.Fatal(err)
	}
	wrong := committedMessage("text", 1001)
	wrong.UserID = "bob"
	if err := e.ReceiveAdmittedMessage(p, wrong, []*InboundAdmission{a, b}); !errors.Is(err, ErrInboundUnavailable) {
		t.Fatalf("mixed actor: %v", err)
	}
	if len(newReplayStore(e.replayClaims.path).claims) != 0 {
		t.Fatal("bad actor published partial claim")
	}
	e.replayClaims.strictWriteHook = func(at string) error {
		if at == "before_rename" {
			return errors.New("injected write failure")
		}
		return nil
	}
	if err := e.ReceiveAdmittedMessage(p, committedMessage("text", 1001), []*InboundAdmission{a, b}); err == nil {
		t.Fatal("write failure accepted")
	}
	if len(newReplayStore(e.replayClaims.path).claims) != 0 {
		t.Fatal("write failure published partial claim")
	}
	if len(p.getSent()) != 0 {
		t.Fatal("write failure reached command")
	}
}
