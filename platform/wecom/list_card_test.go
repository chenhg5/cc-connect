package wecom

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

func listCard(items int) *core.Card {
	b := core.NewCard().Title("Sessions", "turquoise")
	for i := 1; i <= items; i++ {
		b.ListItem(fmt.Sprintf("session %d", i), fmt.Sprintf("#%d", i), fmt.Sprintf("act:/switch %d", i))
	}
	return b.Build()
}

// waitForFrames returns the frames seen by the fixture server once n arrived.
func waitForFrames(t *testing.T, f *wsQuotaFixture, n int) []wsFrame {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for {
		f.mu.Lock()
		frames := append([]wsFrame(nil), f.frames...)
		f.mu.Unlock()
		if len(frames) >= n {
			return frames
		}
		if time.Now().After(deadline) {
			t.Fatalf("frames=%d, want %d", len(frames), n)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestWSListCardRespectsHorizontalListLimit(t *testing.T) {
	for _, items := range []int{6, 7} {
		t.Run(fmt.Sprint(items), func(t *testing.T) {
			f := newWSQuotaFixture(t, quotaOptions(100, 100))

			if err := f.p.SendCard(context.Background(), wsQuotaContext("group", "u1"), listCard(items)); err != nil {
				t.Fatal(err)
			}
			if err := f.p.ReplyCard(context.Background(), wsQuotaContext("other", "u1"), listCard(items)); err != nil {
				t.Fatal(err)
			}

			for _, frame := range waitForFrames(t, f, 2) {
				body := string(frame.Body)
				if isCard := strings.Contains(body, `"template_card"`); isCard != (items <= 6) {
					t.Fatalf("%d items, template card=%v: %s", items, isCard, body)
				}
				last := fmt.Sprintf("session %d", items)
				if !strings.Contains(body, last) {
					t.Fatalf("%q missing from %s", last, body)
				}
			}
		})
	}
}

func TestHTTPListCardRespectsHorizontalListLimit(t *testing.T) {
	for _, items := range []int{6, 7} {
		t.Run(fmt.Sprint(items), func(t *testing.T) {
			f := newHTTPQuotaFixture(t)
			p := f.platform(t, quotaOptions(100, 100))

			if err := p.SendCard(context.Background(), replyContext{userID: "u1"}, listCard(items)); err != nil {
				t.Fatal(err)
			}

			f.mu.Lock()
			defer f.mu.Unlock()
			for _, r := range f.requests {
				if r.path != "/cgi-bin/message/send" {
					continue
				}
				if isCard := r.kind == "template_card"; isCard != (items <= 6) {
					t.Fatalf("%d items sent as %q", items, r.kind)
				}
				return
			}
			t.Fatal("no message was sent")
		})
	}
}
