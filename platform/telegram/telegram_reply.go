package telegram

import (
	"fmt"
	"strings"
	"unicode/utf8"

	"github.com/go-telegram/bot/models"
)

// enrichReplyContent extracts the quoted/original message from a Telegram reply
// and formats it so the AI agent can see the context of what the user is replying to.
// Returns the enriched content string, or empty string if this is not a reply.
func enrichReplyContent(msg *models.Message) string {
	if msg == nil {
		return ""
	}
	var selected string
	if quote := msg.Quote; quote != nil {
		selected = quote.Text
		if strings.TrimSpace(selected) == "" && len(quote.RichTexts) > 0 {
			selected = decodedRichReplyText(quote.RichTexts, false)
		}
		if strings.TrimSpace(selected) != "" {
			selected = "[Quote]: " + truncateTelegramReply(selected, false)
		} else {
			selected = ""
		}
	}
	return joinRichReply(selected, telegramOriginalReply(msg.ReplyToMessage))
}

func telegramOriginalReply(original *models.Message) string {
	if original == nil {
		return ""
	}
	var parts []string

	// Extract text content from the original message
	if original.Text != "" {
		parts = append(parts, original.Text)
	} else if original.Caption != "" {
		parts = append(parts, original.Caption)
	} else if original.RichMessage != nil {
		if text := decodedRichReplyText(original.RichMessage, true); text != "" {
			parts = append(parts, text)
		}
	}

	if original.Location != nil {
		parts = append(parts, fmt.Sprintf("[Location] Latitude: %.6f, Longitude: %.6f",
			original.Location.Latitude, original.Location.Longitude))
	}

	if len(original.Photo) > 0 {
		parts = append(parts, "[Image]")
	}

	if original.Document != nil {
		parts = append(parts, fmt.Sprintf("[File: %s]", original.Document.FileName))
	}

	if original.Voice != nil {
		parts = append(parts, "[Voice Message]")
	}

	if original.Audio != nil {
		parts = append(parts, fmt.Sprintf("[Audio: %s]", original.Audio.FileName))
	}

	if len(parts) == 0 {
		return ""
	}

	// Identify who wrote the original message
	fromName := "Unknown"
	if original.From != nil {
		fromName = original.From.FirstName
		if original.From.LastName != "" {
			fromName += " " + original.From.LastName
		}
		if original.From.Username != "" {
			fromName = "@" + original.From.Username
		}
	}

	// Rich text is already bounded in decodedRichReplyText; plain text and captions keep their existing, untruncated behaviour.
	return fmt.Sprintf("[Reply to %s]: %s", fromName, strings.Join(parts, " "))
}

const (
	telegramReplyRuneLimit = 2000
	telegramReplyTruncated = " [truncated]"
)

// The limit covers the whole reply: at most telegramReplyRuneLimit runes
// including the marker. Text that already fits and is not flagged as limited is
// returned unchanged, so a second pass over output that carries the marker
// changes nothing and no suffix has to be guessed.
func truncateTelegramReply(text string, limited bool) string {
	runeCount := utf8.RuneCountInString(text)
	if text == "" || (runeCount <= telegramReplyRuneLimit && !limited) {
		return text
	}
	keep := telegramReplyRuneLimit - utf8.RuneCountInString(telegramReplyTruncated)
	if runeCount > keep {
		count := 0
		for index := range text {
			if count == keep {
				text = text[:index]
				break
			}
			count++
		}
		text = strings.TrimRight(text, " \t\n\r")
	}
	return text + telegramReplyTruncated
}
