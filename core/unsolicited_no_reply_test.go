package core

import (
	"slices"
	"testing"
	"time"
)

func TestUnsolicitedReader_NoReplyFormattingAndBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name    string
		content string
		want    string
	}{
		{name: "bare", content: "  no_reply\r\n"},
		{name: "inline_code", content: "`NO_REPLY`"},
		{name: "fence", content: "```text\r\nNO_REPLY\r\n```"},
		{name: "tilde_fence", content: "~~~\nNO_REPLY\n~~~"},
		{name: "single_quotes", content: "'NO_REPLY'"},
		{name: "double_quotes", content: "\"NO_REPLY\""},
		{name: "smart_quotes", content: "“NO_REPLY”"},
		{name: "smart_single_quotes", content: "‘NO_REPLY’"},
		{name: "bold", content: "**NO_REPLY**"},
		{name: "italic", content: "_NO_REPLY_"},
		{name: "nested_emphasis", content: "***NO_REPLY***"},
		{name: "punctuation", content: "**NO_REPLY!**."},
		{name: "own_line", content: "Report.\r\n  NO_REPLY\r\n", want: "Report."},
		{name: "formatted_own_line", content: "Report.\n  **NO_REPLY**\n", want: "Report."},
		{name: "ordinary_inline", content: "The status is NO_REPLY", want: "The status is NO_REPLY"},
		{name: "ordinary_sentence", content: "Done. NO_REPLY", want: "Done. NO_REPLY"},
		{name: "ordinary_asterisks", content: "Done.**NO_REPLY", want: "Done.**NO_REPLY"},
		{name: "ordinary_spacing", content: "    code NO_REPLY  \r\n", want: "    code NO_REPLY  \r\n"},
		{name: "legacy_unclosed_emphasis", content: "**NO_REPLY"},
		{name: "unbalanced_quote", content: "\"NO_REPLY", want: "\"NO_REPLY"},
		{name: "ordinary_code_block", content: "```text\nbody\nNO_REPLY\n```", want: "```text\nbody\nNO_REPLY\n```"},
	} {
		for _, eventType := range []EventType{EventResult, EventText} {
			t.Run(tc.name+"/"+string(eventType), func(t *testing.T) {
				p := &stubPlatformEngine{n: "test"}
				e := NewEngine("test", &stubAgent{}, []Platform{p}, "", LangEnglish)
				t.Cleanup(func() { _ = e.Stop() })
				sess := newControllableSession("unsolicited")
				state := &interactiveState{agentSession: sess, platform: p, replyCtx: "ctx"}
				const key = "test:chat:user"
				e.startUnsolicitedReader(state, e.sessions.GetOrCreateActive(key), e.sessions, key, "")
				done, flushDone := state.unsolicitedDone, state.unsolicitedFlushDone
				sess.events <- Event{Type: eventType, Content: tc.content, Done: eventType == EventResult}
				close(sess.events)
				select {
				case <-done:
				case <-time.After(5 * time.Second):
					t.Fatal("reader did not finish")
				}
				select {
				case <-flushDone:
				case <-time.After(5 * time.Second):
					t.Fatal("partial reply did not finish")
				}

				var want []string
				if tc.want != "" {
					want = []string{tc.want}
				}
				if got := p.getSent(); !slices.Equal(got, want) {
					t.Errorf("platform messages = %q, want %q", got, want)
				}
			})
		}
	}
}
