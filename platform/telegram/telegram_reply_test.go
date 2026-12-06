package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
	"github.com/go-telegram/bot/models"
)

func TestRichReplyBlocks(t *testing.T) {
	raw := []byte(`{"blocks":[
		{"type":"heading","text":"Heading","size":1},
		{"type":"paragraph","text":["Plain ",{"type":"bold","text":["bold ",{"type":"italic","text":"emphasis"}]}," ",{"type":"custom_emoji","alternative_text":"⭐"}]},
		{"type":"list","items":[{"label":"1.","blocks":[{"type":"paragraph","text":"First"}]},{"label":"2.","blocks":[{"type":"paragraph","text":"Second"}]}]},
		{"type":"table","cells":[[{"text":"Name"},{"text":"Value"}],[{"text":"Alpha"},{"text":{"type":"code","text":"7"}}]]},
		{"type":"pre","language":"sh","text":"  echo test\n\n  done\n"},
		{"type":"details","summary":"Summary","blocks":[{"type":"expandable_blockquote","blocks":[{"type":"paragraph","text":"Expanded"}]}]},
		{"type":"blockquote","blocks":[{"type":"paragraph","text":"Quoted"}],"credit":"Source"},
		{"type":"expandable_blockquote","text":{"type":"italic","text":"Legacy quotation"}},
		{"type":"photo","photo":[{"file_id":"invisible-photo-id"}],"caption":{"text":"A caption"}},
		{"type":"document","document":{"file_name":"guide.txt"}},
		{"type":"unknown_future_block","blocks":[{"type":"paragraph","text":["Future ",{"type":"unknown_inline","text":"readable","url":"invisible-url"}]}]},
		{"summary":"Missing discriminator fallback","file_id":"private-id"},
		{"type":"divider"},
		{"type":"thinking","text":"Working"}
	]}`)
	got, limited := telegramRichReplyText(raw, true)
	want := "Heading\nPlain bold emphasis ⭐\n1. First\n2. Second\nName | Value\nAlpha | 7\n" +
		"```sh\n  echo test\n\n  done\n```\nSummary\nExpanded\nQuoted\nSource\nLegacy quotation\n" +
		"[Image]\nA caption\n[File: guide.txt]\nFuture readable\nMissing discriminator fallback\nWorking"
	if limited || got != want {
		t.Fatalf("limited = %v\ngot  %q\nwant %q", limited, got, want)
	}
}

func TestRichReplyTraversalLimits(t *testing.T) {
	deep := strings.Repeat("[", 200) + `"too deep"` + strings.Repeat("]", 200)
	wide := strings.Repeat(`"",`, maxRichReplyNodes) + `"too wide"`
	for _, fragment := range []string{deep, wide} {
		got, limited := telegramRichReplyText([]byte(`["visible",`+fragment+`] `), false)
		if !limited || got != "visible" {
			t.Fatalf("got (%q, %v), want (visible, true)", got, limited)
		}
	}
}

func TestTelegramPartialQuote(t *testing.T) {
	for _, tc := range []struct {
		name     string
		fragment string
		want     string
	}{
		{"manual plain takes priority", `"quote":{"is_manual":true,"text":"Selected","rich_texts":["Other"]},`, "[Quote]: Selected\n"},
		{"rich because plain is empty", `"quote":{"text":"","rich_texts":[["selected ",{"type":"bold","text":"range"}],"next line"]},`, "[Quote]: selected range\nnext line\n"},
		{"automatic with content", `"quote":{"text":"Selected automatically"},`, "[Quote]: Selected automatically\n"},
		{"empty manual", `"quote":{"is_manual":true,"text":""},`, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var message models.Message
			raw := `{` + tc.fragment + `"reply_to_message":{"from":{"first_name":"Example"},"text":"Original text"}}`
			if err := json.Unmarshal([]byte(raw), &message); err != nil {
				t.Fatal(err)
			}
			want := tc.want + "[Reply to Example]: Original text"
			if got := enrichReplyContent(&message); got != want {
				t.Fatalf("got %q, want %q", got, want)
			}
		})
	}
	if got := enrichReplyContent(&models.Message{Quote: &models.TextQuote{Text: "Quote without original"}}); got != "[Quote]: Quote without original" {
		t.Fatalf("quote without original = %q", got)
	}
}

func TestTelegramReplyRuneTruncation(t *testing.T) {
	// The body keeps telegramReplyRuneLimit minus the marker; the emoji ends it.
	limit := strings.Repeat("界", telegramReplyRuneLimit-utf8.RuneCountInString(telegramReplyTruncated)-1) + "🙂"
	message := &models.Message{ReplyToMessage: &models.Message{
		RichMessage: &models.RichMessage{Blocks: []models.RichBlock{{
			Type: models.RichBlockTypeParagraph,
			RichBlockParagraph: &models.RichBlockParagraph{
				Text: models.RichText{PlainText: limit + strings.Repeat("尾", 20)},
			},
		}}},
	}}
	got := enrichReplyContent(message)
	want := "[Reply to Unknown]: " + limit + " [truncated]"
	if !utf8.ValidString(got) || got != want {
		t.Fatalf("reply = %d runes, valid UTF-8 = %v, suffix = %v", utf8.RuneCountInString(got), utf8.ValidString(got), strings.HasSuffix(got, "🙂 [truncated]"))
	}
}

func TestTelegramReplyKeepsLongPlainText(t *testing.T) {
	long := strings.Repeat("a", 3000)
	for name, original := range map[string]*models.Message{"text": {Text: long}, "caption": {Caption: long}} {
		t.Run(name, func(t *testing.T) {
			got := enrichReplyContent(&models.Message{ReplyToMessage: original})
			if want := "[Reply to Unknown]: " + long; got != want {
				t.Fatalf("plain reply changed: got %d bytes, truncated = %v", len(got), strings.HasSuffix(got, "[truncated]"))
			}
		})
	}
}

func TestTelegramRichReplyMarksTruncationOnce(t *testing.T) {
	text := strings.Repeat("界", 1995)
	deep := strings.Repeat("[", 200) + `"deep"` + strings.Repeat("]", 200)
	raw := fmt.Sprintf(`{"update_id":1,"message":{"message_id":5,"chat":{"id":-42,"type":"group"},"date":1,"text":"New","quote":{"text":"","is_manual":true,"rich_texts":["%[1]s",%[2]s]},"reply_to_message":{"message_id":4,"rich_message":{"blocks":[{"type":"paragraph","text":"%[1]s"},{"type":"paragraph","text":%[2]s}]}}}}`, text, deep)
	normalized := normalizeTelegramReply(json.RawMessage(raw))
	if normalized == nil {
		t.Fatal("update was not normalized")
	}
	var update models.Update
	if err := json.Unmarshal(normalized, &update); err != nil {
		t.Fatal(err)
	}
	body := strings.Repeat("界", telegramReplyRuneLimit-utf8.RuneCountInString(telegramReplyTruncated))
	want := "[Quote]: " + body + telegramReplyTruncated + "\n[Reply to Unknown]: " + body + telegramReplyTruncated
	if got := enrichReplyContent(update.Message); got != want {
		t.Fatalf("got %d runes, want %d, truncated twice = %v", utf8.RuneCountInString(got), utf8.RuneCountInString(want), strings.Contains(got, "[tru [truncated]"))
	}
}

func TestRichReplyCountsEmptyNodes(t *testing.T) {
	for name, tc := range map[string]struct {
		raw    string
		blocks bool
	}{
		"inline null items": {`["visible",` + strings.Repeat("null,", maxRichReplyNodes) + `"past budget"]`, false},
		"empty table cells": {`{"blocks":[{"type":"table","cells":[[` + strings.Repeat("{},", maxRichReplyNodes) + `{"text":"past budget"}]]}]}`, true},
	} {
		t.Run(name, func(t *testing.T) {
			got, limited := telegramRichReplyText([]byte(tc.raw), tc.blocks)
			if !limited || strings.Contains(got, "past budget") {
				t.Fatalf("empty nodes bypassed the budget: limited = %v, reached tail = %v", limited, strings.Contains(got, "past budget"))
			}
		})
	}
}

func TestTelegramReplyKeepsLiteralTruncatedText(t *testing.T) {
	literal := " [truncated]"
	if got, want := enrichReplyContent(&models.Message{Quote: &models.TextQuote{Text: literal}}), "[Quote]: "+literal; got != want {
		t.Fatalf("literal selection changed: got %q, want %q", got, want)
	}
	once := truncateTelegramReply(strings.Repeat(" ", telegramReplyRuneLimit)+"visible", false)
	if twice := truncateTelegramReply(once, false); once != literal || twice != once {
		t.Fatalf("marker handling changed text: once = %q, twice = %q", once, twice)
	}
	// A selection that only ends with the literal marker is still cut to the limit.
	for _, n := range []int{telegramReplyRuneLimit + 1, telegramReplyRuneLimit + 11} {
		got := truncateTelegramReply(strings.Repeat("a", n-utf8.RuneCountInString(literal))+literal, false)
		if utf8.RuneCountInString(got) != telegramReplyRuneLimit || !strings.HasSuffix(got, literal) {
			t.Fatalf("%d-rune literal-suffix text: got %d runes, want %d", n, utf8.RuneCountInString(got), telegramReplyRuneLimit)
		}
	}
	// A renderer-reported limit always yields a real marker, even after a literal one.
	if got, want := truncateTelegramReply("visible"+literal, true), "visible"+literal+literal; got != want {
		t.Fatalf("limited text lost its marker: got %q, want %q", got, want)
	}
}

func TestRichReplyDeepSequenceKeepsSiblings(t *testing.T) {
	nested := strings.Repeat("[", maxRichReplyDepth) + strings.Repeat("null,", 2*maxRichReplyNodes) + "null" + strings.Repeat("]", maxRichReplyDepth)
	got, limited := telegramRichReplyText([]byte(`["head",`+nested+`,"tail"]`), false)
	if !limited || got != "head\ntail" {
		t.Fatalf("got (%q, %v), want (head\\ntail, true)", got, limited)
	}
}

func TestTelegramReplyQuoteLimit(t *testing.T) {
	exact := strings.Repeat("a", telegramReplyRuneLimit)
	if got, want := enrichReplyContent(&models.Message{Quote: &models.TextQuote{Text: exact}}), "[Quote]: "+exact; got != want {
		t.Fatalf("quote at the limit changed: got %d bytes, want %d", len(got), len(want))
	}
	long := strings.Repeat("a", telegramReplyRuneLimit+500)
	body := strings.Repeat("a", telegramReplyRuneLimit-utf8.RuneCountInString(telegramReplyTruncated))
	want := "[Quote]: " + body + telegramReplyTruncated
	if got := enrichReplyContent(&models.Message{Quote: &models.TextQuote{Text: long}}); got != want {
		t.Fatalf("long quote: got %d bytes, want %d", len(got), len(want))
	}
}

func TestTelegramReplyCaptionKeepsAttachmentMarkers(t *testing.T) {
	long := strings.Repeat("c", 3000)
	for name, tc := range map[string]struct {
		original *models.Message
		want     string
	}{
		"document":     {&models.Message{Caption: "Report", Document: &models.Document{FileName: "a.txt"}}, "Report [File: a.txt]"},
		"photo":        {&models.Message{Caption: "Look", Photo: []models.PhotoSize{{}}}, "Look [Image]"},
		"long caption": {&models.Message{Caption: long, Document: &models.Document{FileName: "a.txt"}}, long + " [File: a.txt]"},
	} {
		t.Run(name, func(t *testing.T) {
			got := enrichReplyContent(&models.Message{ReplyToMessage: tc.original})
			if want := "[Reply to Unknown]: " + tc.want; got != want {
				t.Fatalf("got %d bytes, want %d", len(got), len(want))
			}
		})
	}
}

func TestTelegramRichReplyPollDispatch(t *testing.T) {
	// Keep one unknown variant in the quote and another in the received
	// original. The original also uses the old expandable-block shape.
	pollBody := fmt.Sprintf(`{"ok":true,"result":[{"update_id":1,"message":{
		"message_id":5,"chat":{"id":-42,"type":"group"},"date":%d,
		"from":{"id":1,"first_name":"Example"},"text":"New message",
		"rich_message":{"blocks":[{"text":"Incoming rich"}]},
		"quote":{"text":"","is_manual":true,"rich_texts":[{"type":"future_text","text":"Selection"}]},
		"reply_to_message":{"message_id":4,"from":{"id":2,"first_name":"Bot","is_bot":true},
			"rich_message":{"blocks":[{"type":"expandable_blockquote","text":"Legacy"},
				{"type":"future_block","text":{"type":"bold","text":"Visible"}},{"text":"Untyped"}]}}
	}}]}`, time.Now().Unix())
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	var polls atomic.Int32
	client := &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var body string
		switch {
		case strings.HasSuffix(req.URL.Path, "/getMe"):
			body = `{"ok":true,"result":{"id":2,"is_bot":true,"first_name":"Bot","username":"sample_bot"}}`
		case req.Method == http.MethodGet && strings.HasSuffix(req.URL.Path, "/getUpdates"):
			body = `{"ok":true,"result":[]}` // Initial drain.
		case strings.HasSuffix(req.URL.Path, "/getUpdates"):
			if polls.Add(1) != 1 {
				<-req.Context().Done()
				return nil, req.Context().Err()
			}
			body = pollBody
		default:
			return nil, fmt.Errorf("unexpected Telegram method")
		}
		return &http.Response{StatusCode: http.StatusOK, Header: make(http.Header), Body: io.NopCloser(strings.NewReader(body))}, nil
	})}
	messages := make(chan *core.Message, 1)
	p := &Platform{allowFrom: "*", handler: func(_ core.Platform, msg *core.Message) { messages <- msg }}
	_, identity, start, err := defaultNewBot("123:fake-test-token", p.processUpdate, client)
	if err != nil {
		t.Fatal(err)
	}
	if identity.ID != 2 || identity.Username != "sample_bot" {
		t.Fatalf("unexpected bot identity: %+v", identity)
	}
	p.selfUser = identity // Exercise group routing by the quoted bot's ID.
	done := make(chan struct{})
	go func() {
		defer close(done)
		start(ctx)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	select {
	case msg := <-messages:
		want := "[Quote]: Selection\n[Reply to Bot]: Legacy\nVisible\nUntyped"
		if msg.Content != "New message" || msg.ExtraContent != want {
			t.Fatalf("message = %q, extras = %q, want extras %q", msg.Content, msg.ExtraContent, want)
		}
	case <-ctx.Done():
		t.Fatal("poll update did not reach message handler")
	}
}

func TestTelegramReplyPollLeavesRateLimitResponse(t *testing.T) {
	const raw = `{"ok":false,"error_code":429,"description":"Too Many Requests","parameters":{"retry_after":4}}`
	client := telegramReplyPollClient{client: &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		return &http.Response{StatusCode: http.StatusTooManyRequests, Body: io.NopCloser(strings.NewReader(raw))}, nil
	})}}
	req, err := http.NewRequest(http.MethodPost, "https://example.invalid/getUpdates", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := client.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil || resp.StatusCode != http.StatusTooManyRequests || string(body) != raw {
		t.Fatalf("rate limit response changed: HTTP %d body=%s error=%v", resp.StatusCode, body, err)
	}
}
