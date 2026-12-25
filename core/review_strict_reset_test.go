package core

import (
	"errors"
	"testing"
)

func TestReviewStrictNewVariantsInvalidateGeneration(t *testing.T) {
	for _, cmd := range []string{"/new", "/NEW", "/new named"} {
		t.Run(cmd, func(t *testing.T) {
			e, p := newCommittedInboundEngine(t)
			old, err := e.AdmitInbound(committedRequest(p, "old", 1000))
			if err != nil {
				t.Fatal(err)
			}
			reset, err := e.AdmitInbound(committedRequest(p, "reset", 2000))
			if err != nil {
				t.Fatal(err)
			}
			m := committedMessage("reset", 2000)
			m.Content = cmd
			if err = e.ReceiveAdmittedMessage(p, m, []*InboundAdmission{reset}); err != nil {
				t.Fatal(err)
			}
			if len(p.getSent()) == 0 {
				t.Fatal("reset command had no visible result")
			}
			if err = e.ReceiveAdmittedMessage(p, committedMessage("old", 1000), []*InboundAdmission{old}); !errors.Is(err, ErrInboundLease) {
				t.Fatalf("reset %q left old generation usable: %v", cmd, err)
			}
		})
	}
}

func TestStrictRejectedNewDoesNotInvalidateEarlierAdmission(t *testing.T) {
	e, p := newCommittedInboundEngine(t)
	e.SetDisabledCommands([]string{"new"})
	old, err := e.AdmitInbound(committedRequest(p, "old", 1000))
	if err != nil {
		t.Fatal(err)
	}
	reset, err := e.AdmitInbound(committedRequest(p, "reset", 2000))
	if err != nil {
		t.Fatal(err)
	}
	msg := committedMessage("reset", 2000)
	msg.Content = "/NEW"
	if err := e.ReceiveAdmittedMessage(p, msg, []*InboundAdmission{reset}); err != nil {
		t.Fatal(err)
	}
	if err := e.ReceiveAdmittedMessage(p, committedMessage("old", 1000), []*InboundAdmission{old}); err != nil {
		t.Fatalf("rejected reset invalidated an earlier token: %v", err)
	}
}
