package core

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// The subprocess exits inside the real writer. It cannot run test cleanup or
// roll back an intermediate file, so a split batch publication is observable.
func TestStrictInboundMultiMemberCrashSnapshot(t *testing.T) {
	if dir := os.Getenv("I102_CRASH_CHILD_DIR"); dir != "" {
		p := &stubPlatformEngine{n: "feishu"}
		e := NewEngine("crash-child", nil, []Platform{p}, filepath.Join(dir, "sessions.json"), LangEnglish)
		if err := e.EnableStrictInboundAdmission(); err != nil {
			t.Fatal(err)
		}
		if _, err := e.replayClaims.claimBatchUnknown("feishu", "chat", "session", "alice", []string{"prior"}); err != nil {
			t.Fatal(err)
		}
		point := os.Getenv("I102_CRASH_POINT")
		e.replayClaims.strictWriteHook = func(stage string) error {
			if stage == point {
				os.Exit(77)
			}
			return nil
		}
		if _, err := e.replayClaims.claimBatchUnknown("feishu", "chat", "session", "alice", []string{"image", "text"}); err != nil {
			t.Fatal(err)
		}
		os.Exit(78) // completed durable return
	}

	for _, tc := range []struct {
		stage     string
		published bool
	}{
		{"after_temp_write", false}, {"after_temp_sync", false},
		{"after_temp_close", false}, {"before_rename", false},
		{"after_rename", true}, {"before_dir_sync", true},
		{"after_dir_sync", true}, {"return_success", true},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			dir := t.TempDir()
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestStrictInboundMultiMemberCrashSnapshot$")
			cmd.Env = append(os.Environ(), "I102_CRASH_CHILD_DIR="+dir, "I102_CRASH_POINT="+tc.stage)
			out, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			wantCode := 77
			if tc.stage == "return_success" {
				wantCode = 78
			}
			if ctx.Err() != nil || !errors.As(err, &exit) || exit.ExitCode() != wantCode {
				t.Fatalf("child at %s: exit=%v context=%v output=%s", tc.stage, err, ctx.Err(), out)
			}
			store := newReplayStore(replayStorePath(filepath.Join(dir, "sessions.json")))
			if err := store.validateStrict(); err != nil {
				t.Fatalf("reopen strict ledger: %v", err)
			}
			prior, ok := store.claims[replayHash("feishu", "chat", "prior")]
			if !ok || prior.Delivery != DeliveryUnknown || prior.ReceiptID == "" {
				t.Fatal("previous valid claim lost")
			}
			image, hasImage := store.claims[replayHash("feishu", "chat", "image")]
			text, hasText := store.claims[replayHash("feishu", "chat", "text")]
			if hasImage != tc.published || hasText != tc.published {
				t.Fatalf("crash at %s published partial batch: image=%v text=%v want both=%v", tc.stage, hasImage, hasText, tc.published)
			}
			if tc.published && (len(store.claims) != 3 || image.ReceiptID == "" || image.ReceiptID != text.ReceiptID ||
				image.Delivery != DeliveryUnknown || text.Delivery != DeliveryUnknown) {
				t.Fatalf("published batch lacks shared UNKNOWN receipt: image=%+v text=%+v", image, text)
			}
			if !tc.published && len(store.claims) != 1 {
				t.Fatalf("unpublished batch left %d claims", len(store.claims))
			}
		})
	}
}

func TestStrictInboundWriteFaultBoundaries(t *testing.T) {
	for _, tc := range []struct {
		stage     string
		published bool
	}{
		{"after_temp_write", false}, {"after_temp_sync", false},
		{"after_temp_close", false}, {"before_rename", false},
		{"after_rename", true}, {"before_dir_sync", true}, {"after_dir_sync", true},
	} {
		t.Run(tc.stage, func(t *testing.T) {
			e, p := newStrictInboundTestEngine(t)
			if _, err := e.replayClaims.claimBatchUnknown(p.Name(), "oc_chat", "session", "alice", []string{"prior"}); err != nil {
				t.Fatal(err)
			}
			e.replayClaims.strictWriteHook = func(stage string) error {
				if stage == tc.stage {
					return errors.New("injected writer failure")
				}
				return nil
			}
			_, err := e.replayClaims.claimBatchUnknown(p.Name(), "oc_chat", "session", "alice", []string{"image", "text"})
			if err == nil || errors.Is(err, ErrReplayIndeterminate) != tc.published {
				t.Fatalf("fault at %s: %v", tc.stage, err)
			}
			if tc.published && e.replayClaims.loadErr == nil {
				t.Fatal("indeterminate store was not quarantined")
			}
			loaded := newReplayStore(e.replayClaims.path)
			if err := loaded.validateStrict(); err != nil {
				t.Fatal(err)
			}
			if _, ok := loaded.claims[replayHash(p.Name(), "oc_chat", "prior")]; !ok {
				t.Fatal("prior claim lost")
			}
			image, hasImage := loaded.claims[replayHash(p.Name(), "oc_chat", "image")]
			text, hasText := loaded.claims[replayHash(p.Name(), "oc_chat", "text")]
			if hasImage != tc.published || hasText != tc.published {
				t.Fatalf("fault at %s partially published batch", tc.stage)
			}
			if tc.published && (image.ReceiptID == "" || image.ReceiptID != text.ReceiptID || image.Delivery != DeliveryUnknown || text.Delivery != DeliveryUnknown) {
				t.Fatal("fault left orphaned claim/receipt")
			}
		})
	}
}
