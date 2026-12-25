package dingtalk

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type quoteMockRoundTripper func(*http.Request) (*http.Response, error)

func (f quoteMockRoundTripper) RoundTrip(r *http.Request) (*http.Response, error) {
	return f(r)
}

func newMockDownloadPlatform(t *testing.T, payloads map[string]struct {
	mime string
	body []byte
}) (*Platform, **core.Message) {
	t.Helper()
	var got *core.Message
	p := &Platform{
		clientID:     "test-client",
		clientSecret: "test-secret",
		robotCode:    "test-robot",
		accessToken:  "mock-token",
		tokenExpiry:  time.Now().Add(time.Hour),
		httpClient: &http.Client{
			Transport: quoteMockRoundTripper(func(req *http.Request) (*http.Response, error) {
				if req.URL.Path == "/v1.0/robot/messageFiles/download" {
					var body struct {
						DownloadCode string `json:"downloadCode"`
					}
					_ = json.NewDecoder(req.Body).Decode(&body)
					if _, ok := payloads[body.DownloadCode]; !ok {
						return &http.Response{
							StatusCode: http.StatusNotFound,
							Body:       io.NopCloser(strings.NewReader(`{"message":"not found"}`)),
							Header:     make(http.Header),
						}, nil
					}
					respJSON, _ := json.Marshal(downloadResponse{
						DownloadUrl: "https://mock.dingtalk.invalid/dl/" + body.DownloadCode,
					})
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(bytes.NewReader(respJSON)),
						Header:     http.Header{"Content-Type": []string{"application/json"}},
					}, nil
				}
				if strings.HasPrefix(req.URL.Path, "/dl/") {
					code := strings.TrimPrefix(req.URL.Path, "/dl/")
					item := payloads[code]
					return &http.Response{
						StatusCode: http.StatusOK,
						Body:       io.NopCloser(bytes.NewReader(item.body)),
						Header:     http.Header{"Content-Type": []string{item.mime}},
					}, nil
				}
				t.Fatalf("unexpected HTTP request: %s %s", req.Method, req.URL.String())
				return nil, nil
			}),
		},
		handler: func(_ core.Platform, msg *core.Message) {
			got = msg
		},
	}
	return p, &got
}

func TestOnRawMessage_QuotedMarkdown(t *testing.T) {
	var got *core.Message
	p := &Platform{
		handler: func(_ core.Platform, msg *core.Message) { got = msg },
	}

	p.onRawMessage(`{
		"msgtype": "text",
		"msgId": "msg-md-1",
		"conversationType": "2",
		"conversationId": "conv-1",
		"senderStaffId": "user-1",
		"senderNick": "Alice",
		"sessionWebhook": "https://example.invalid/webhook",
		"text": {
			"content": "展开讲讲第二点",
			"isReplyMsg": true,
			"repliedMsg": {
				"msgType": "markdown",
				"msgId": "bot-md-1",
				"content": {
					"title": "总结",
					"text": "1. 第一点\n2. 第二点核心内容"
				}
			}
		}
	}`)

	if got == nil {
		t.Fatal("handler was not called")
	}
	if !strings.Contains(got.Content, "第二点核心内容") || !strings.Contains(got.Content, "展开讲讲第二点") {
		t.Fatalf("unexpected content: %q", got.Content)
	}
}

func TestOnRawMessage_TopLevelQuotedText(t *testing.T) {
	var got *core.Message
	p := &Platform{
		handler: func(_ core.Platform, msg *core.Message) { got = msg },
	}

	p.onRawMessage(`{
		"msgtype": "text",
		"msgId": "msg-top-1",
		"conversationType": "2",
		"conversationId": "conv-1",
		"senderStaffId": "user-1",
		"senderNick": "Alice",
		"sessionWebhook": "https://example.invalid/webhook",
		"isReplyMsg": true,
		"originalMsgId": "orig-1",
		"repliedMsg": {
			"msgType": "text",
			"msgId": "orig-1",
			"content": { "text": "顶层引用原文" }
		},
		"text": {
			"content": "翻译一下"
		}
	}`)

	if got == nil {
		t.Fatal("handler was not called")
	}
	want := "引用: \"顶层引用原文\"\n\n翻译一下"
	if got.Content != want {
		t.Fatalf("content = %q, want %q", got.Content, want)
	}
}

func TestOnRawMessage_QuotedPictureDownloadsImage(t *testing.T) {
	imgBytes := []byte{0x89, 'P', 'N', 'G', 0x0d, 0x0a}
	p, gotPtr := newMockDownloadPlatform(t, map[string]struct {
		mime string
		body []byte
	}{
		"pic-code-1": {mime: "image/png", body: imgBytes},
	})

	p.onRawMessage(`{
		"msgtype": "text",
		"msgId": "msg-pic-reply",
		"conversationType": "2",
		"conversationId": "conv-1",
		"senderStaffId": "user-1",
		"senderNick": "Alice",
		"sessionWebhook": "https://example.invalid/webhook",
		"text": {
			"content": "这张图里是什么植物",
			"isReplyMsg": true,
			"repliedMsg": {
				"msgType": "picture",
				"msgId": "orig-pic-1",
				"content": {
					"downloadCode": "pic-code-1"
				}
			}
		}
	}`)

	got := *gotPtr
	if got == nil {
		t.Fatal("handler was not called")
	}
	if len(got.Images) != 1 {
		t.Fatalf("len(Images) = %d, want 1", len(got.Images))
	}
	if !bytes.Equal(got.Images[0].Data, imgBytes) {
		t.Fatalf("downloaded image mismatch")
	}
	if !strings.Contains(got.Content, "这张图里是什么植物") || !strings.Contains(got.Content, "引用图片") {
		t.Fatalf("unexpected content: %q", got.Content)
	}
}

func TestOnRawMessage_QuotedFileDownloadsAttachment(t *testing.T) {
	pdfBytes := []byte("%PDF-1.7 mock pdf content")
	p, gotPtr := newMockDownloadPlatform(t, map[string]struct {
		mime string
		body []byte
	}{
		"file-code-1": {mime: "application/pdf", body: pdfBytes},
	})

	p.onRawMessage(`{
		"msgtype": "text",
		"msgId": "msg-file-reply",
		"conversationType": "2",
		"conversationId": "conv-1",
		"senderStaffId": "user-1",
		"senderNick": "Alice",
		"sessionWebhook": "https://example.invalid/webhook",
		"text": {
			"content": "总结这份财报的核心风险",
			"isReplyMsg": true,
			"repliedMsg": {
				"msgType": "file",
				"msgId": "orig-file-1",
				"content": {
					"downloadCode": "file-code-1",
					"fileName": "Q3财报.pdf"
				}
			}
		}
	}`)

	got := *gotPtr
	if got == nil {
		t.Fatal("handler was not called")
	}
	if len(got.Files) != 1 {
		t.Fatalf("len(Files) = %d, want 1", len(got.Files))
	}
	if got.Files[0].FileName != "Q3财报.pdf" {
		t.Fatalf("FileName = %q, want %q", got.Files[0].FileName, "Q3财报.pdf")
	}
	if !bytes.Equal(got.Files[0].Data, pdfBytes) {
		t.Fatalf("downloaded file mismatch")
	}
	if !strings.Contains(got.Content, "Q3财报.pdf") || !strings.Contains(got.Content, "总结这份财报的核心风险") {
		t.Fatalf("unexpected content: %q", got.Content)
	}
}

func TestOnRawMessage_QuotedRichTextDownloadsEmbeddedImageAndText(t *testing.T) {
	imgBytes := []byte{0xff, 0xd8, 0xff}
	p, gotPtr := newMockDownloadPlatform(t, map[string]struct {
		mime string
		body []byte
	}{
		"rt-pic-1": {mime: "image/jpeg", body: imgBytes},
	})

	p.onRawMessage(`{
		"msgtype": "text",
		"msgId": "msg-rt-reply",
		"conversationType": "2",
		"conversationId": "conv-1",
		"senderStaffId": "user-1",
		"senderNick": "Alice",
		"sessionWebhook": "https://example.invalid/webhook",
		"text": {
			"content": "核对图中数字",
			"isReplyMsg": true,
			"repliedMsg": {
				"msgType": "richText",
				"msgId": "orig-rt-1",
				"content": {
					"richText": [
						{"text": "这是最新报价单"},
						{"downloadCode": "rt-pic-1", "type": "picture"}
					]
				}
			}
		}
	}`)

	got := *gotPtr
	if got == nil {
		t.Fatal("handler was not called")
	}
	if len(got.Images) != 1 || !bytes.Equal(got.Images[0].Data, imgBytes) {
		t.Fatalf("expected 1 downloaded richText image, got %d", len(got.Images))
	}
	if !strings.Contains(got.Content, "这是最新报价单") || !strings.Contains(got.Content, "核对图中数字") {
		t.Fatalf("unexpected content: %q", got.Content)
	}
}

func TestOnRawMessage_QuotedUnknownMsgTypeRecoversFromQuoteJournal(t *testing.T) {
	var got *core.Message
	p := &Platform{
		handler: func(_ core.Platform, msg *core.Message) { got = msg },
	}
	p.quotes().Put("pqk-bot-42", quoteJournalEntry{
		Kind: "markdown",
		Text: "机器人之前发出的详细方案内容",
	})

	p.onRawMessage(`{
		"msgtype": "text",
		"msgId": "msg-unk-hit",
		"conversationType": "2",
		"conversationId": "conv-1",
		"senderStaffId": "user-1",
		"senderNick": "Alice",
		"sessionWebhook": "https://example.invalid/webhook",
		"originalProcessQueryKey": "pqk-bot-42",
		"text": {
			"content": "把上面的方案改成表格",
			"isReplyMsg": true,
			"repliedMsg": {
				"msgType": "unknownMsgType",
				"msgId": "msg-unk-orig",
				"content": {}
			}
		}
	}`)

	if got == nil {
		t.Fatal("handler was not called")
	}
	if !strings.Contains(got.Content, "机器人之前发出的详细方案内容") || !strings.Contains(got.Content, "把上面的方案改成表格") {
		t.Fatalf("expected quote journal recovery, got %q", got.Content)
	}
}

func TestOnRawMessage_QuotedUnknownMsgTypeEmitsMetadataFallback(t *testing.T) {
	var got *core.Message
	p := &Platform{
		handler: func(_ core.Platform, msg *core.Message) { got = msg },
	}

	p.onRawMessage(`{
		"msgtype": "text",
		"msgId": "msg-unk-miss",
		"conversationType": "2",
		"conversationId": "cidXYZ123==",
		"senderStaffId": "user-1",
		"senderNick": "Alice",
		"sessionWebhook": "https://example.invalid/webhook",
		"text": {
			"content": "处理这个文件",
			"isReplyMsg": true,
			"repliedMsg": {
				"msgType": "unknownMsgType",
				"msgId": "msgTarget999==",
				"createdAt": 1766640000000,
				"content": {}
			}
		}
	}`)

	if got == nil {
		t.Fatal("handler was not called")
	}
	for _, want := range []string{"msgType=unknownMsgType", "msgId=msgTarget999==", "conversationId=cidXYZ123==", "处理这个文件"} {
		if !strings.Contains(got.Content, want) {
			t.Errorf("expected content to contain %q, got %q", want, got.Content)
		}
	}
}

func TestOnRawMessage_QuotedBotWebhookReplyRecoveredByTimestamp(t *testing.T) {
	var got *core.Message
	p := &Platform{
		handler: func(_ core.Platform, msg *core.Message) { got = msg },
	}
	sentAt := int64(1766640000000)
	p.quotes().PutBotReply("conv-bot-1", "机器人刚回复的完整 Markdown 分析", sentAt)

	p.onRawMessage(`{
		"msgtype": "text",
		"msgId": "msg-bot-quote-1",
		"chatbotUserId": "$:LWCP_v1:bot_uid",
		"conversationType": "2",
		"conversationId": "conv-bot-1",
		"senderStaffId": "user-1",
		"senderNick": "Alice",
		"sessionWebhook": "https://example.invalid/webhook",
		"text": {
			"content": "把第三段重写一遍",
			"isReplyMsg": true,
			"repliedMsg": {
				"msgType": "unknownMsgType",
				"msgId": "msg-bot-orig-1",
				"senderId": "$:LWCP_v1:bot_uid",
				"createdAt": 1766640001200,
				"content": {}
			}
		}
	}`)

	if got == nil {
		t.Fatal("handler was not called")
	}
	if !strings.Contains(got.Content, "机器人刚回复的完整 Markdown 分析") || !strings.Contains(got.Content, "把第三段重写一遍") {
		t.Fatalf("expected bot webhook reply recovery, got %q", got.Content)
	}
}
