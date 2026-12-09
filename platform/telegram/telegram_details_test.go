package telegram

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
)

type issue2468Request struct {
	path     string
	markdown string
}

type issue2468Transport struct {
	requests []issue2468Request
}

func (transport *issue2468Transport) RoundTrip(request *http.Request) (*http.Response, error) {
	defer func() { _ = request.Body.Close() }()

	var payload struct {
		RichMessage struct {
			Markdown string `json:"markdown"`
		} `json:"rich_message"`
	}
	if err := json.NewDecoder(request.Body).Decode(&payload); err != nil {
		return nil, err
	}
	transport.requests = append(transport.requests, issue2468Request{
		path:     request.URL.Path,
		markdown: payload.RichMessage.Markdown,
	})

	return &http.Response{
		StatusCode: http.StatusOK,
		Header:     make(http.Header),
		Body:       io.NopCloser(strings.NewReader(`{"ok":true,"result":{}}`)),
		Request:    request,
	}, nil
}

func TestExpandAutoDetailsInTelegramRichMessages(t *testing.T) {
	longReply := strings.Repeat("a", 200)
	collapsedReply := "<details>\n<summary>Details</summary>\n\n" + longReply + "\n</details>"
	expandedReply := "<details open>\n<summary>Details</summary>\n\n" + longReply + "\n</details>"

	tests := []struct {
		name        string
		enabled     bool
		operation   string
		content     string
		wantContent string
		wantPath    string
	}{
		{
			name:        "keeps automatic details collapsed by default",
			operation:   "send",
			content:     longReply,
			wantContent: collapsedReply,
			wantPath:    "/sendRichMessage",
		},
		{
			name:        "expands automatic details for new messages",
			enabled:     true,
			operation:   "send",
			content:     longReply,
			wantContent: expandedReply,
			wantPath:    "/sendRichMessage",
		},
		{
			name:        "expands automatic details for edited messages",
			enabled:     true,
			operation:   "edit",
			content:     longReply,
			wantContent: expandedReply,
			wantPath:    "/editMessageText",
		},
		{
			name:        "leaves short replies unchanged",
			enabled:     true,
			operation:   "send",
			content:     "A short reply.",
			wantContent: "A short reply.",
			wantPath:    "/sendRichMessage",
		},
		{
			name:        "preserves an explicitly collapsed details block",
			enabled:     true,
			operation:   "send",
			content:     "<details><summary>Manual</summary>Text</details>",
			wantContent: "<details><summary>Manual</summary>Text</details>",
			wantPath:    "/sendRichMessage",
		},
		{
			name:        "preserves an explicitly expanded details block",
			enabled:     true,
			operation:   "edit",
			content:     "<details open><summary>Manual</summary>Text</details>",
			wantContent: "<details open><summary>Manual</summary>Text</details>",
			wantPath:    "/editMessageText",
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			options := map[string]any{"token": "test-token", "allow_from": "*"}
			if test.enabled {
				options["expand_auto_details"] = true
			}
			platformValue, err := New(options)
			if err != nil {
				t.Fatalf("New() error = %v", err)
			}
			platform := platformValue.(*Platform)
			transport := &issue2468Transport{}
			platform.httpClient = &http.Client{Transport: transport}

			ctx := context.Background()
			switch test.operation {
			case "send":
				err = platform.Send(ctx, replyContext{chatID: 123}, test.content)
			case "edit":
				handle := &telegramPreviewHandle{chatID: 123, messageID: 456}
				err = platform.UpdateMessage(ctx, handle, test.content)
			default:
				t.Fatalf("unknown operation %q", test.operation)
			}
			if err != nil {
				t.Fatalf("%s() error = %v", test.operation, err)
			}
			if len(transport.requests) != 1 {
				t.Fatalf("captured %d requests, want 1", len(transport.requests))
			}
			if got := transport.requests[0].path; !strings.HasSuffix(got, test.wantPath) {
				t.Errorf("request path = %q, want suffix %q", got, test.wantPath)
			}
			if got := transport.requests[0].markdown; got != test.wantContent {
				t.Errorf("rich message markdown = %q, want %q", got, test.wantContent)
			}
		})
	}
}
