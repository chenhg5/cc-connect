package telegram

import (
	"encoding/json"
	"os"
	"strings"
	"testing"

	"github.com/go-telegram/bot/models"
)

func TestRichBotReplyCapture(t *testing.T) {
	raw, err := os.ReadFile("testdata/reply_quote.json")
	if err != nil {
		t.Fatal(err)
	}
	var updates []models.Update
	if err := json.Unmarshal(raw, &updates); err != nil {
		t.Fatal(err)
	}
	if len(updates) != 2 {
		t.Fatalf("got %d updates, want 2", len(updates))
	}
	rich := enrichReplyContent(updates[0].Message)
	t.Logf("A (rich original, no text): %q", rich)
	for _, expected := range []string{"[Reply to @sample_bot]: Sample fragment 1.", "\n• Sample fragment 5.", "Sample fragment 11."} {
		if !strings.Contains(rich, expected) {
			t.Errorf("A missing %q", expected)
		}
	}
	plain := enrichReplyContent(updates[1].Message)
	t.Logf("B (plain original): %q", plain)
	if want := "[Reply to @example_user]: An ordinary text message."; plain != want {
		t.Errorf("B = %q, want %q", plain, want)
	}
}
