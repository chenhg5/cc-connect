package feishu

import (
	"testing"
	"time"
)

func TestReviewStrictStageRollbackDoesNotCrossClear(t *testing.T) {
	p := &Platform{strictInbound: true, attachmentWait: attachmentWaitMention, attachmentWaitTTL: time.Hour}
	const key = "feishu:room:alice"
	t.Cleanup(func() { p.clearStagedAttachments(key, "alice") })
	p.stageAttachment(key, "alice", stagedAttachment{messageID: "old"})
	lease := p.reserveStrictStage(key, "alice")
	if lease == nil {
		t.Fatal("no lease")
	}
	// While the trigger is downloading, a newer admitted /new clears the stage.
	p.clearStagedAttachments(key, "alice")
	p.stageAttachment(key, "alice", stagedAttachment{messageID: "new"})
	// The older trigger subsequently fails its generation/claim check.
	lease.finish(false)
	p.attachmentStageMu.Lock()
	defer p.attachmentStageMu.Unlock()
	stage := p.attachmentStages[attachmentStageKey(key, "alice")]
	if stage == nil || len(stage.items) != 1 || stage.items[0].messageID != "new" {
		t.Fatalf("rollback restored an old item across clear: %+v", stage)
	}
}
