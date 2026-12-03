package feishu

import "testing"

// TestKnowledgeRevertKeepUsesToast: the merged card holds the answer, so a
// knowledge revert triggered from it must answer with a toast and leave the
// card untouched (replacing it would wipe the conclusion).
func TestKnowledgeRevertKeepUsesToast(t *testing.T) {
	p, _ := kcardPlatform(t, "done")
	resp, err := p.onCardAction(kcardEvent("kb-revert:keep:/tmp/knowledge-write-abc"))
	if err != nil || resp == nil {
		t.Fatalf("resp=%#v err=%v", resp, err)
	}
	if resp.Card != nil {
		t.Fatal("merged card must not be replaced by the revert result")
	}
	if resp.Toast == nil || resp.Toast.Content == "" {
		t.Fatalf("expected toast, got %#v", resp)
	}
}
