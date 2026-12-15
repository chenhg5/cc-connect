package telegram

import (
	"bytes"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/internal/testutil/logbuf"
	"github.com/go-telegram/bot/models"
)

// A rich message the bot receives directly has no text or caption. Without
// normalization the tagged-union decoder rejects the update, and the SDK skips
// it (v1.31.1) instead of retrying, so the message is lost before the handler.
func TestNormalizeTelegramReplyBatchKeepsIncomingRichMessageDecodable(t *testing.T) {
	raw := []byte(`{"ok":true,"result":[{"update_id":42,"message":{"message_id":7,"date":1,"chat":{"id":-42,"type":"group"},"from":{"id":2,"is_bot":false,"first_name":"User"},"rich_message":{"blocks":[{"text":"incoming rich text"}]}}}]}`)

	normalized := normalizeTelegramReplyBatch(raw)

	var envelope struct {
		OK     bool              `json:"ok"`
		Result []json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(normalized, &envelope); err != nil {
		t.Fatalf("normalize batch: %v", err)
	}
	if len(envelope.Result) != 1 {
		t.Fatalf("result length = %d, want 1", len(envelope.Result))
	}
	var update models.Update
	if err := json.Unmarshal(envelope.Result[0], &update); err != nil {
		t.Fatalf("incoming rich message is still undecodable: %v", err)
	}
	if update.Message == nil || update.Message.RichMessage == nil {
		t.Fatal("incoming rich message was lost")
	}
	blocks := update.Message.RichMessage.Blocks
	if len(blocks) != 1 || blocks[0].Type != models.RichBlockTypeParagraph || blocks[0].RichBlockParagraph == nil {
		t.Fatalf("blocks = %+v, want one paragraph", blocks)
	}
	if got := blocks[0].RichBlockParagraph.Text.PlainText; got != "incoming rich text" {
		t.Fatalf("text = %q, want %q", got, "incoming rich text")
	}
}

func TestLogTelegramBotErrorReportsSkippedUpdateIDWithoutPayload(t *testing.T) {
	var logs logbuf.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	logTelegramBotError(errors.New(`error decode update 4242, skipped, {"message":{"text":"SECRET PAYLOAD"}}, missing discriminator`), "123:token")

	output := logs.String()
	if !strings.Contains(output, "update_id=4242") {
		t.Fatalf("log does not identify the dropped update: %q", output)
	}
	if strings.Contains(output, "SECRET PAYLOAD") {
		t.Fatalf("log leaked the payload: %q", output)
	}
}

func TestNormalizeTelegramReplyBatchKeepsKnownIncomingRichMessage(t *testing.T) {
	raw := []byte(`{"ok":true,"result":[{"update_id":43,"message":{"message_id":8,"date":1,"chat":{"id":-42,"type":"group"},"from":{"id":2,"is_bot":false,"first_name":"User"},"rich_message":{"blocks":[{"type":"paragraph","text":"well formed"}]}}}]}`)

	update := decodeNormalizedUpdate(t, raw)
	if update.Message == nil || update.Message.RichMessage == nil {
		t.Fatal("rich message was lost")
	}
	blocks := update.Message.RichMessage.Blocks
	if len(blocks) != 1 || blocks[0].RichBlockParagraph == nil {
		t.Fatalf("blocks = %+v, want one paragraph", blocks)
	}
	if got := blocks[0].RichBlockParagraph.Text.PlainText; got != "well formed" {
		t.Fatalf("text = %q, want %q", got, "well formed")
	}
}

func TestNormalizeTelegramReplyBatchLeavesDecodableRichMessagesAlone(t *testing.T) {
	cases := map[string]string{
		"multi paragraph": `{"blocks":[{"type":"paragraph","text":"first"},{"type":"paragraph","text":"second"}]}`,
		"unknown block":   `{"blocks":[{"type":"future_block","text":"kept"}]}`,
		"empty":           `{"blocks":[]}`,
		"null":            `null`,
	}
	for name, rich := range cases {
		t.Run(name, func(t *testing.T) {
			raw := []byte(`{"ok":true,"result":[{"update_id":44,"message":{"message_id":9,"date":1,"chat":{"id":-42,"type":"group"},"from":{"id":2,"is_bot":false,"first_name":"User"},"rich_message":` + rich + `}}]}`)

			normalized := normalizeTelegramReplyBatch(raw)
			if !bytes.Equal(normalized, raw) {
				t.Fatalf("decodable rich message was rewritten:\n got %s\nwant %s", normalized, raw)
			}
			if update := decodeNormalizedUpdate(t, raw); update.Message == nil {
				t.Fatal("message was lost")
			}
		})
	}
}

func TestNormalizeTelegramReplyBatchKeepsLongDecodableRichMessageIntact(t *testing.T) {
	long := strings.Repeat("界", 3000)
	raw := []byte(`{"ok":true,"result":[{"update_id":44,"message":{"message_id":9,"date":1,"chat":{"id":-42,"type":"group"},"from":{"id":2,"is_bot":false,"first_name":"User"},"rich_message":{"blocks":[{"type":"paragraph","text":"` + long + `"}]}}}]}`)

	if normalized := normalizeTelegramReplyBatch(raw); !bytes.Equal(normalized, raw) {
		t.Fatal("long decodable rich message was rewritten or truncated")
	}
	update := decodeNormalizedUpdate(t, raw)
	if got := utf8.RuneCountInString(update.Message.RichMessage.Blocks[0].RichBlockParagraph.Text.PlainText); got != 3000 {
		t.Fatalf("rune count = %d, want 3000", got)
	}
}

func TestNormalizeTelegramReplyBatchTruncatesLongIncomingRichMessage(t *testing.T) {
	long := strings.Repeat("界", 3000)
	raw := []byte(`{"ok":true,"result":[{"update_id":45,"message":{"message_id":10,"date":1,"chat":{"id":-42,"type":"group"},"from":{"id":2,"is_bot":false,"first_name":"User"},"rich_message":{"blocks":[{"text":"` + long + `"}]}}}]}`)

	update := decodeNormalizedUpdate(t, raw)
	if update.Message == nil || update.Message.RichMessage == nil || len(update.Message.RichMessage.Blocks) != 1 {
		t.Fatal("rich message was lost")
	}
	text := update.Message.RichMessage.Blocks[0].RichBlockParagraph.Text.PlainText
	if !utf8.ValidString(text) {
		t.Fatal("truncated text is not valid UTF-8")
	}
	if got, want := utf8.RuneCountInString(text), telegramReplyRuneLimit; got != want {
		t.Fatalf("rune count = %d, want %d", got, want)
	}
	if !strings.HasSuffix(text, telegramReplyTruncated) {
		t.Fatalf("truncated text does not end with %q", telegramReplyTruncated)
	}
}

func TestNormalizeTelegramReplyBatchHandlesReplyQuoteAndIncomingRichTogether(t *testing.T) {
	raw := []byte(`{"ok":true,"result":[{"update_id":46,"message":{"message_id":11,"date":1,"chat":{"id":-42,"type":"group"},"from":{"id":2,"is_bot":false,"first_name":"User"},"text":"new","quote":{"text":"","rich_texts":[{"text":"selected"}]},"reply_to_message":{"message_id":10,"from":{"id":2,"is_bot":false,"first_name":"User"},"rich_message":{"blocks":[{"text":"original"}]}},"rich_message":{"blocks":[{"text":"incoming"}]}}}]}`)

	normalized := normalizeTelegramReplyBatch(raw)
	update := decodeNormalizedUpdate(t, normalized)
	if got, want := enrichReplyContent(update.Message), "[Quote]: selected\n[Reply to User]: original"; got != want {
		t.Fatalf("reply context = %q, want %q", got, want)
	}
	blocks := update.Message.RichMessage.Blocks
	if len(blocks) != 1 || blocks[0].RichBlockParagraph == nil || blocks[0].RichBlockParagraph.Text.PlainText != "incoming" {
		t.Fatalf("incoming rich message = %+v", update.Message.RichMessage)
	}

	if twice := normalizeTelegramReplyBatch(normalized); !bytes.Equal(twice, normalized) {
		t.Fatal("normalization is not idempotent")
	}
}

func TestLogTelegramBotErrorOmitsPayloadWithoutUpdateID(t *testing.T) {
	var logs logbuf.Buffer
	previous := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&logs, nil)))
	t.Cleanup(func() { slog.SetDefault(previous) })

	logTelegramBotError(errors.New(`error decode update, {"message":{"text":"SECRET PAYLOAD"}}, missing discriminator`), "123:token")

	output := logs.String()
	if strings.Contains(output, "SECRET PAYLOAD") {
		t.Fatalf("log leaked the payload: %q", output)
	}
	if strings.Contains(output, "update_id") {
		t.Fatalf("log invented an update id: %q", output)
	}
}

func decodeNormalizedUpdate(t *testing.T, raw []byte) models.Update {
	t.Helper()
	raw = normalizeTelegramReplyBatch(raw)
	var envelope struct {
		OK     bool              `json:"ok"`
		Result []json.RawMessage `json:"result"`
	}
	if err := json.Unmarshal(raw, &envelope); err != nil {
		t.Fatalf("normalize batch: %v", err)
	}
	if len(envelope.Result) != 1 {
		t.Fatalf("result length = %d, want 1", len(envelope.Result))
	}
	var update models.Update
	if err := json.Unmarshal(envelope.Result[0], &update); err != nil {
		t.Fatalf("update is not decodable: %v", err)
	}
	return update
}
