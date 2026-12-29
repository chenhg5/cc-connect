package slack

import (
	"strings"
	"testing"

	"github.com/slack-go/slack/slackevents"
)

func TestAssistantOrThreadTS_DMThreads(t *testing.T) {
	cases := []struct {
		name      string
		ev        slackevents.MessageEvent
		dmThreads bool
		want      string
	}{
		{"channel top-level", slackevents.MessageEvent{ChannelType: "channel", TimeStamp: "1.1"}, false, "1.1"},
		{"channel in thread", slackevents.MessageEvent{ChannelType: "channel", TimeStamp: "1.2", ThreadTimeStamp: "1.1"}, false, "1.1"},
		{"DM top-level, default", slackevents.MessageEvent{ChannelType: "im", TimeStamp: "2.1"}, false, ""},
		{"DM top-level, dm_threads", slackevents.MessageEvent{ChannelType: "im", TimeStamp: "2.1"}, true, "2.1"},
		{"DM in thread, default", slackevents.MessageEvent{ChannelType: "im", TimeStamp: "2.2", ThreadTimeStamp: "2.1"}, false, "2.1"},
		// The Assistant Chat tab arrives with ThreadTimeStamp set, so dm_threads doesn't change it.
		{"DM assistant thread, dm_threads", slackevents.MessageEvent{ChannelType: "im", TimeStamp: "3.2", ThreadTimeStamp: "3.0"}, true, "3.0"},
	}
	for _, c := range cases {
		ev := c.ev
		if got := assistantOrThreadTS(&ev, c.dmThreads); got != c.want {
			t.Errorf("%s: assistantOrThreadTS = %q, want %q", c.name, got, c.want)
		}
	}
}

func TestNew_DMThreadsOption(t *testing.T) {
	base := func(extra map[string]any) map[string]any {
		m := map[string]any{"bot_token": "xoxb-test", "app_token": "xapp-test"}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}
	for _, c := range []struct {
		opts map[string]any
		want bool
	}{
		{base(nil), false},
		{base(map[string]any{"dm_threads": nil}), false},
		{base(map[string]any{"dm_threads": false}), false},
		{base(map[string]any{"dm_threads": true}), true},
	} {
		p, err := New(c.opts)
		if err != nil {
			t.Fatalf("New(%v): %v", c.opts, err)
		}
		if got := p.(*Platform).dmThreads; got != c.want {
			t.Errorf("New(%v).dmThreads = %v, want %v", c.opts, got, c.want)
		}
	}
	for _, v := range []any{"true", 1, []bool{true}} {
		if _, err := New(base(map[string]any{"dm_threads": v})); err == nil || !strings.Contains(err.Error(), "dm_threads") {
			t.Errorf("New(dm_threads=%#v): err = %v, want a dm_threads type error", v, err)
		}
	}
}

// TestDMThreads_SessionKeys checks the user-visible effect under
// session_scope = "thread": two top-level DMs share one session by default,
// and get one session each with dm_threads on.
func TestDMThreads_SessionKeys(t *testing.T) {
	first := slackevents.MessageEvent{ChannelType: "im", Channel: "D1", User: "U1", TimeStamp: "100.1"}
	second := slackevents.MessageEvent{ChannelType: "im", Channel: "D1", User: "U1", TimeStamp: "200.1"}
	for _, dmThreads := range []bool{false, true} {
		p := &Platform{sessionScope: "thread", dmThreads: dmThreads}
		k1 := p.buildSessionKey(first.Channel, first.User, assistantOrThreadTS(&first, dmThreads))
		k2 := p.buildSessionKey(second.Channel, second.User, assistantOrThreadTS(&second, dmThreads))
		if dmThreads && k1 == k2 {
			t.Errorf("dm_threads on: both top-level DMs got session %q, want one session each", k1)
		}
		if !dmThreads && k1 != k2 {
			t.Errorf("dm_threads off: top-level DMs got %q and %q, want one continuous session", k1, k2)
		}
	}
}

// TestHandleEvent_DMThreadsWiring drives handleEvent end to end, so it pins the
// wiring from the option to the dispatched message: with dm_threads on, each
// top-level DM gets its own session and its reply is threaded under it; with it
// off, both share one session and the reply stays top-level.
func TestHandleEvent_DMThreadsWiring(t *testing.T) {
	for _, dmThreads := range []bool{false, true} {
		p, got := newDedupTestPlatform(t)
		p.sessionScope = "thread"
		p.dmThreads = dmThreads
		p.channelNameCache["D1"] = "dm" // no client in tests; skip the name lookup
		ts := []string{freshTS(101), freshTS(102)}
		for _, s := range ts {
			raw := `{"type":"message","channel_type":"im","user":"U1","channel":"D1","ts":"` + s + `","text":"hi"}`
			p.handleEvent(callbackEvent(&slackevents.MessageEvent{
				Type: "message", ChannelType: "im", User: "U1", Channel: "D1", TimeStamp: s, Text: "hi",
			}, "message", raw))
		}
		if len(*got) != 2 {
			t.Fatalf("dm_threads=%v: dispatched %d messages, want 2", dmThreads, len(*got))
		}
		for i, msg := range *got {
			rc, ok := msg.ReplyCtx.(replyContext)
			if !ok {
				t.Fatalf("dm_threads=%v: ReplyCtx is %T, want replyContext", dmThreads, msg.ReplyCtx)
			}
			want := ""
			if dmThreads {
				want = ts[i]
			}
			if rc.timestamp != want {
				t.Errorf("dm_threads=%v: reply thread ts = %q, want %q", dmThreads, rc.timestamp, want)
			}
		}
		same := (*got)[0].SessionKey == (*got)[1].SessionKey
		if dmThreads && same {
			t.Errorf("dm_threads on: both DMs dispatched with session %q, want one each", (*got)[0].SessionKey)
		}
		if !dmThreads && !same {
			t.Errorf("dm_threads off: DMs dispatched with %q and %q, want one session",
				(*got)[0].SessionKey, (*got)[1].SessionKey)
		}
	}
}
