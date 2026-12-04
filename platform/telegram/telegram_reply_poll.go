package telegram

import (
	"bytes"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"

	"github.com/chenhg5/cc-connect/core"
)

// Preserve future rich variants in reply context before the library drops
// their fields. Polling, offset management and retries stay with the library.
type telegramReplyPollClient struct {
	client *http.Client
}

func (c telegramReplyPollClient) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.client.Do(req)
	if err != nil || req.Method != http.MethodPost || !strings.HasSuffix(req.URL.Path, "/getUpdates") || resp.StatusCode != http.StatusOK {
		return resp, err
	}
	body, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		return nil, err
	}

	normalized := normalizeTelegramReplyBatch(body)
	resp.Body = io.NopCloser(bytes.NewReader(normalized))
	if len(normalized) != len(body) {
		resp.ContentLength = int64(len(normalized))
		resp.Header.Set("Content-Length", strconv.Itoa(len(normalized)))
	}
	return resp, nil
}

func normalizeTelegramReplyBatch(raw []byte) []byte {
	if !bytes.Contains(raw, []byte(`"rich_message"`)) && !bytes.Contains(raw, []byte(`"rich_texts"`)) {
		return raw
	}
	var envelope map[string]json.RawMessage
	var updates []json.RawMessage
	if json.Unmarshal(raw, &envelope) != nil || string(envelope["ok"]) != "true" ||
		json.Unmarshal(envelope["result"], &updates) != nil {
		return raw
	}
	changed := false
	for i, update := range updates {
		if normalized := normalizeTelegramReply(update); normalized != nil {
			updates[i] = normalized
			changed = true
		}
	}
	if !changed {
		return raw
	}
	envelope["result"], _ = json.Marshal(updates)
	normalized, _ := json.Marshal(envelope)
	return normalized
}

func normalizeTelegramReply(raw json.RawMessage) json.RawMessage {
	var update, message, original, quote map[string]json.RawMessage
	if json.Unmarshal(raw, &update) != nil || json.Unmarshal(update["message"], &message) != nil {
		return nil
	}
	changed := false
	if json.Unmarshal(message["reply_to_message"], &original) == nil && len(original["rich_message"]) > 0 {
		text, limited := telegramRichReplyText(original["rich_message"], true)
		text = truncateTelegramReply(text, limited)
		if text == "" {
			delete(original, "rich_message")
		} else {
			// Keep the rendered text in a model-supported paragraph. In particular
			// this leaves the original message's Text and Caption untouched.
			original["rich_message"], _ = json.Marshal(map[string]any{
				"blocks": []map[string]string{{"type": "paragraph", "text": text}},
			})
		}
		message["reply_to_message"], _ = json.Marshal(original)
		changed = true
	}
	if json.Unmarshal(message["quote"], &quote) == nil && len(quote["rich_texts"]) > 0 {
		var plain string
		_ = json.Unmarshal(quote["text"], &plain)
		if strings.TrimSpace(plain) == "" {
			text, limited := telegramRichReplyText(quote["rich_texts"], false)
			quote["rich_texts"], _ = json.Marshal([]string{truncateTelegramReply(text, limited)})
		} else {
			delete(quote, "rich_texts") // The Bot API already supplied the selected text.
		}
		message["quote"], _ = json.Marshal(quote)
		changed = true
	}
	if !changed {
		return nil
	}
	update["message"], _ = json.Marshal(message)
	normalized, _ := json.Marshal(update)
	return normalized
}

func logTelegramBotError(err error, token string) {
	message := err.Error()
	if strings.HasPrefix(message, "error decode update") ||
		strings.Contains(message, "error decode response body for method getUpdates") {
		// The upstream decoder includes the incoming payload in these errors.
		slog.Warn("telegram: failed to decode polling response")
		return
	}
	slog.Warn("telegram: bot error", "error", core.RedactToken(message, token))
}
