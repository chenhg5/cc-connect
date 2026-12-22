package feishu

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BurntSushi/toml"
	"github.com/chenhg5/cc-connect/core"
	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

func TestInvalidNumericOptionsOmitRawInput(t *testing.T) {
	const sentinel = "SENTINEL_FEISHU_CONFIG_CONTENT"
	for _, key := range []string{"image_batch_window_ms", "resource_chunk_size_bytes"} {
		_, err := newPlatform("feishu", lark.FeishuBaseUrl, map[string]any{
			"app_id": "cli_test", "app_secret": "secret", key: sentinel,
		})
		if err == nil || strings.Contains(err.Error(), sentinel) {
			t.Fatalf("unsafe %s option error: %v", key, err)
		}
	}
}

func TestOnMessageRecalledDispatchesCoreRecallMessage(t *testing.T) {
	got := make(chan *core.Message, 1)
	p := &Platform{
		platformName: "feishu",
		handler: func(_ core.Platform, msg *core.Message) {
			got <- msg
		},
	}
	messageID := "om_recalled"
	chatID := "oc_chat"
	recallTime := "1710000000000"
	recallType := "user"

	err := p.onMessageRecalled(context.Background(), &larkim.P2MessageRecalledV1{
		Event: &larkim.P2MessageRecalledV1Data{
			MessageId:  &messageID,
			ChatId:     &chatID,
			RecallTime: &recallTime,
			RecallType: &recallType,
		},
	})
	if err != nil {
		t.Fatalf("onMessageRecalled returned error: %v", err)
	}

	select {
	case msg := <-got:
		if msg.Platform != "feishu" {
			t.Fatalf("Platform = %q, want feishu", msg.Platform)
		}
		if msg.MessageID != messageID {
			t.Fatalf("MessageID = %q, want %q", msg.MessageID, messageID)
		}
		if !msg.Recalled {
			t.Fatal("Recalled = false, want true")
		}
		if msg.Content != "" {
			t.Fatalf("Content = %q, want empty recall payload", msg.Content)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for recall message")
	}
}

func TestDispatchMessageDropsRecalledMessageBeforeHandler(t *testing.T) {
	called := false
	p := &Platform{
		platformName: "feishu",
		handler: func(_ core.Platform, _ *core.Message) {
			called = true
		},
	}
	p.markMessageRecalled("om_drop")

	p.dispatchMessage(
		context.Background(),
		"text",
		`{"text":"hello"}`,
		nil,
		"om_drop",
		"feishu:ou_user:ou_user",
		"",
		"",
		replyContext{messageID: "om_drop", sessionKey: "feishu:ou_user:ou_user"},
		"",
		0,
	)

	if called {
		t.Fatal("handler was called for a message already marked recalled")
	}
}

func TestDispatchMessageIncludesQuotedImage(t *testing.T) {
	const appID = "cli_quote_image"
	const appSecret = "secret-quote-image"
	const parentMessageID = "om_parent_image"
	const imageKey = "img_parent"

	imageData := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

	tests := []struct {
		name    string
		msgType string
		content string
	}{
		{
			name:    "text reply",
			msgType: "text",
			content: `{"text":"这是什么图"}`,
		},
		{
			name:    "post reply",
			msgType: "post",
			content: `{"content":[[{"tag":"text","text":"这是什么图"}]]}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := make(chan *core.Message, 1)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
					w.Header().Set("Content-Type", "application/json")
					writeJSON(t, w, map[string]any{
						"code":                0,
						"msg":                 "success",
						"expire":              7200,
						"tenant_access_token": "tenant-token",
					})
				case r.URL.Path == "/open-apis/im/v1/messages/"+parentMessageID:
					w.Header().Set("Content-Type", "application/json")
					writeJSON(t, w, map[string]any{
						"code": 0,
						"msg":  "success",
						"data": map[string]any{
							"items": []map[string]any{
								{
									"msg_type":  "image",
									"parent_id": "",
									"sender": map[string]any{
										"id":          "",
										"sender_type": "user",
									},
									"body": map[string]any{
										"content": `{"image_key":"` + imageKey + `"}`,
									},
								},
							},
						},
					})
				case r.URL.Path == "/open-apis/im/v1/messages/"+parentMessageID+"/resources/"+imageKey:
					if r.URL.Query().Get("type") != "image" {
						t.Fatalf("resource type = %q, want image", r.URL.Query().Get("type"))
					}
					w.Header().Set("Content-Type", "image/png")
					if _, err := w.Write(imageData); err != nil {
						t.Fatalf("write image: %v", err)
					}
				default:
					t.Fatalf("unexpected path %s", r.URL.Path)
				}
			}))
			defer srv.Close()

			p := &Platform{
				platformName: "feishu",
				domain:       srv.URL,
				appID:        appID,
				appSecret:    appSecret,
				client: lark.NewClient(appID, appSecret,
					lark.WithOpenBaseUrl(srv.URL),
					lark.WithHttpClient(srv.Client()),
				),
				handler: func(_ core.Platform, msg *core.Message) {
					got <- msg
				},
			}

			p.dispatchMessage(
				context.Background(),
				tc.msgType,
				tc.content,
				nil,
				"om_child",
				"feishu:oc_chat:ou_user",
				"",
				"",
				replyContext{messageID: "om_child", sessionKey: "feishu:oc_chat:ou_user"},
				parentMessageID,
				0,
			)

			select {
			case msg := <-got:
				if msg.Content != "这是什么图" {
					t.Fatalf("Content = %q, want question text", msg.Content)
				}
				if !strings.Contains(msg.ExtraContent, "[image]") {
					t.Fatalf("ExtraContent = %q, want quoted image marker", msg.ExtraContent)
				}
				if len(msg.Images) != 1 {
					t.Fatalf("len(Images) = %d, want 1", len(msg.Images))
				}
				if string(msg.Images[0].Data) != string(imageData) {
					t.Fatal("quoted image data did not match downloaded resource")
				}
			case <-time.After(2 * time.Second):
				t.Fatal("timed out waiting for dispatched message")
			}
		})
	}
}

func TestDispatchMessageKeepsMentionOnlyQuotedText(t *testing.T) {
	const appID = "cli_quote_text"
	const appSecret = "secret-quote-text"
	const parentMessageID = "om_parent_text"

	got := make(chan *core.Message, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{
				"code":                0,
				"msg":                 "success",
				"expire":              7200,
				"tenant_access_token": "tenant-token",
			})
		case r.URL.Path == "/open-apis/im/v1/messages/"+parentMessageID:
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"items": []map[string]any{
						{
							"msg_type":  "text",
							"parent_id": "",
							"sender": map[string]any{
								"id":          "ou_parent",
								"sender_type": "user",
							},
							"body": map[string]any{
								"content": `{"text":"请总结这条消息"}`,
							},
						},
					},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/open-apis/contact/v3/users/"):
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success"})
		case strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/chats/"):
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success"})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{
		platformName: "feishu",
		domain:       srv.URL,
		appID:        appID,
		appSecret:    appSecret,
		botOpenID:    "ou_bot",
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		handler: func(_ core.Platform, msg *core.Message) {
			got <- msg
		},
	}

	p.dispatchMessage(
		context.Background(),
		"text",
		`{"text":"@bot"}`,
		[]*larkim.MentionEvent{
			{Key: strPtr("@bot"), Id: &larkim.UserId{OpenId: strPtr("ou_bot")}, Name: strPtr("Bot")},
		},
		"om_child",
		"feishu:oc_chat:ou_user",
		"ou_user",
		"oc_chat",
		replyContext{messageID: "om_child", sessionKey: "feishu:oc_chat:ou_user"},
		parentMessageID,
		0,
	)

	select {
	case msg := <-got:
		if msg.Content != "" {
			t.Fatalf("Content = %q, want empty user text after bot mention stripping", msg.Content)
		}
		if !strings.Contains(msg.ExtraContent, "请总结这条消息") {
			t.Fatalf("ExtraContent = %q, want quoted text", msg.ExtraContent)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for mention-only quoted text message")
	}
}

// TestOnMessageThreadIsolationBootstrapsExistingThreadContext covers the case
// where a thread root was posted without mentioning the bot. The root is not
// dispatched, so the first later @bot reply must fetch the parent/root once
// instead of assuming the new thread session already contains that context.
func TestOnMessageThreadIsolationBootstrapsExistingThreadContext(t *testing.T) {
	const (
		appID        = "cli_thread_bootstrap"
		appSecret    = "secret-thread-bootstrap"
		botOpenID    = "ou_bot"
		userOpenID   = "ou_user"
		chatID       = "oc_chat"
		rootMsgID    = "om_root"
		triggerMsgID = "om_trigger"
	)

	got := make(chan *core.Message, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			writeJSON(t, w, map[string]any{
				"code":                0,
				"msg":                 "success",
				"expire":              7200,
				"tenant_access_token": "tenant-token",
			})
		case r.URL.Path == "/open-apis/im/v1/messages/"+rootMsgID:
			writeJSON(t, w, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"items": []map[string]any{
						{
							"msg_type":  "post",
							"parent_id": "",
							"sender": map[string]any{
								"id":          "ou_root_author",
								"sender_type": "user",
							},
							"body": map[string]any{
								"content": `{"title":"环境信息","content":[[{"tag":"text","text":"审核 PBS: yingshi_video_i2v_input-text-cn"}]]}`,
							},
						},
					},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/open-apis/contact/v3/users/"):
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success"})
		case strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/chats/"):
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success"})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{
		platformName:    "feishu",
		domain:          srv.URL,
		appID:           appID,
		appSecret:       appSecret,
		botOpenID:       botOpenID,
		threadIsolation: true,
		dedup:           &core.MessageDedup{},
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		handler: func(_ core.Platform, msg *core.Message) {
			got <- msg
		},
	}

	chatType := "group"
	senderType := "user"
	msgType := "text"
	content := `{"text":"@_user_1 看看这个"}`
	createTime := strconv.FormatInt(time.Now().Add(time.Second).UnixMilli(), 10)
	threadID := "omt_thread"

	err := p.onMessage(context.Background(), &larkim.P2MessageReceiveV1{
		Event: &larkim.P2MessageReceiveV1Data{
			Sender: &larkim.EventSender{
				SenderId:   &larkim.UserId{OpenId: strPtr(userOpenID)},
				SenderType: &senderType,
			},
			Message: &larkim.EventMessage{
				MessageId:   strPtr(triggerMsgID),
				RootId:      strPtr(rootMsgID),
				ThreadId:    &threadID,
				ChatId:      strPtr(chatID),
				ChatType:    &chatType,
				MessageType: &msgType,
				Content:     &content,
				CreateTime:  &createTime,
				Mentions: []*larkim.MentionEvent{
					{
						Key:  strPtr("@_user_1"),
						Id:   &larkim.UserId{OpenId: strPtr(botOpenID)},
						Name: strPtr("Bot"),
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("onMessage() error = %v", err)
	}

	select {
	case msg := <-got:
		if msg.SessionKey != "feishu:"+chatID+":root:"+rootMsgID {
			t.Fatalf("SessionKey = %q, want thread root session", msg.SessionKey)
		}
		if msg.Content != "看看这个" {
			t.Fatalf("Content = %q, want trigger text", msg.Content)
		}
		if !strings.Contains(msg.ExtraContent, "审核 PBS: yingshi_video_i2v_input-text-cn") {
			t.Fatalf("ExtraContent = %q, want existing thread root content", msg.ExtraContent)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for bootstrapped thread message")
	}
}

// TestDispatchMessageExpandsQuotedMergeForward ensures that when a user replies
// to a merge_forward message, the quoted ExtraContent contains the forwarded
// sub-message text — not a bare "[merge_forward]" placeholder.
//
// Regression: Feishu delivers the merge_forward event and the reply text nearly
// together. The reply has a newer create_time, so the engine watermark can drop
// the slower async merge_forward dispatch as stale. If the quote path only
// emits "[merge_forward]", the agent never sees the forwarded content.
func TestDispatchMessageExpandsQuotedMergeForward(t *testing.T) {
	const appID = "cli_quote_merge_forward"
	const appSecret = "secret-quote-merge-forward"
	const parentMessageID = "om_parent_merge_forward"
	const subMessageID = "om_sub_liangchen"

	got := make(chan *core.Message, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{
				"code":                0,
				"msg":                 "success",
				"expire":              7200,
				"tenant_access_token": "tenant-token",
			})
		case r.URL.Path == "/open-apis/im/v1/messages/"+parentMessageID:
			// Get-message for a merge_forward root returns the root plus
			// sub-messages. Put a sub-message first so Items[0] is not the
			// root — fetchSingleMessage must select by message_id.
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"items": []map[string]any{
						{
							"message_id":       subMessageID,
							"msg_type":         "text",
							"upper_message_id": parentMessageID,
							"parent_id":        "",
							"create_time":      "1786522200000",
							"sender": map[string]any{
								"id":          "ou_liangchen",
								"id_type":     "open_id",
								"sender_type": "user",
							},
							"body": map[string]any{
								"content": `{"text":"需要用飞书表格做信息调度，单聊成本太高"}`,
							},
						},
						{
							"message_id":  parentMessageID,
							"msg_type":    "merge_forward",
							"parent_id":   "",
							"create_time": "1786522271011",
							"sender": map[string]any{
								"id":          "ou_xigu",
								"id_type":     "open_id",
								"sender_type": "user",
							},
							"body": map[string]any{
								"content": "Merged and Forwarded Message",
							},
						},
					},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/open-apis/contact/v3/users/"):
			w.Header().Set("Content-Type", "application/json")
			name := "梁辰"
			if strings.Contains(r.URL.Path, "ou_xigu") {
				name = "西顾"
			}
			writeJSON(t, w, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"user": map[string]any{"name": name},
				},
			})
		case strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/chats/"):
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success"})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{
		platformName: "feishu",
		domain:       srv.URL,
		appID:        appID,
		appSecret:    appSecret,
		botOpenID:    "ou_bot",
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		handler: func(_ core.Platform, msg *core.Message) {
			got <- msg
		},
	}

	p.dispatchMessage(
		context.Background(),
		"text",
		`{"text":"总结梁辰提的这些需求"}`,
		nil,
		"om_child_reply",
		"feishu:oc_chat:ou_xigu",
		"ou_xigu",
		"oc_chat",
		replyContext{messageID: "om_child_reply", sessionKey: "feishu:oc_chat:ou_xigu"},
		parentMessageID,
		1786522271347,
	)

	select {
	case msg := <-got:
		if msg.Content != "总结梁辰提的这些需求" {
			t.Fatalf("Content = %q, want reply text", msg.Content)
		}
		if strings.Contains(msg.ExtraContent, "[merge_forward]") &&
			!strings.Contains(msg.ExtraContent, "需要用飞书表格做信息调度") {
			t.Fatalf("ExtraContent still has bare [merge_forward] placeholder: %q", msg.ExtraContent)
		}
		if !strings.Contains(msg.ExtraContent, "需要用飞书表格做信息调度") {
			t.Fatalf("ExtraContent = %q, want expanded merge_forward sub-message text", msg.ExtraContent)
		}
		if !strings.Contains(msg.ExtraContent, "<forwarded_messages>") {
			t.Fatalf("ExtraContent = %q, want <forwarded_messages> wrapper", msg.ExtraContent)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for reply with expanded merge_forward quote")
	}
}

func TestOnMessageRepliesToUnauthorizedMention(t *testing.T) {
	const appID = "cli_unauthorized"
	const appSecret = "secret-unauthorized"
	const botOpenID = "ou_bot"
	const userOpenID = "ou_blocked"

	replyBodies := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			writeJSON(t, w, map[string]any{
				"code":                0,
				"msg":                 "success",
				"expire":              7200,
				"tenant_access_token": "tenant-token",
			})
		case strings.HasSuffix(r.URL.Path, "/reply"):
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read reply body: %v", err)
			}
			replyBodies <- string(body)
			writeJSON(t, w, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"message_id": "om_reply_ok"},
			})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{
		platformName: "feishu",
		domain:       srv.URL,
		appID:        appID,
		appSecret:    appSecret,
		allowFrom:    "ou_allowed",
		botOpenID:    botOpenID,
		dedup:        &core.MessageDedup{},
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		handler: func(core.Platform, *core.Message) {
			t.Fatal("handler should not run for unauthorized sender")
		},
	}

	chatType := "group"
	msgType := "text"
	senderType := "user"
	content := `{"text":"@_user_1 hello"}`
	createTime := strconv.FormatInt(time.Now().UnixMilli(), 10)
	err := p.onMessage(context.Background(), &larkim.P2MessageReceiveV1{
		Event: &larkim.P2MessageReceiveV1Data{
			Sender: &larkim.EventSender{
				SenderId:   &larkim.UserId{OpenId: stringPtr(userOpenID)},
				SenderType: &senderType,
			},
			Message: &larkim.EventMessage{
				MessageId:   stringPtr("om_unauthorized"),
				ChatId:      stringPtr("oc_group"),
				ChatType:    &chatType,
				MessageType: &msgType,
				Content:     &content,
				CreateTime:  &createTime,
				Mentions: []*larkim.MentionEvent{
					{
						Key:  stringPtr("@_user_1"),
						Id:   &larkim.UserId{OpenId: stringPtr(botOpenID)},
						Name: stringPtr("bot"),
					},
				},
			},
		},
	})
	if err != nil {
		t.Fatalf("onMessage() error = %v", err)
	}

	select {
	case got := <-replyBodies:
		if !strings.Contains(got, core.UnauthorizedAccessMessage) {
			t.Fatalf("reply body = %q, want unauthorized message", got)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for unauthorized reply")
	}
}

func TestOnMessageDropsUnauthorizedOverheardGroupMessage(t *testing.T) {
	const appID = "cli_unauthorized_silent"
	const appSecret = "secret-unauthorized-silent"
	const botOpenID = "ou_bot"
	const userOpenID = "ou_blocked"

	replyBodies := make(chan string, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			writeJSON(t, w, map[string]any{
				"code":                0,
				"msg":                 "success",
				"expire":              7200,
				"tenant_access_token": "tenant-token",
			})
		case strings.HasSuffix(r.URL.Path, "/reply"):
			body, err := io.ReadAll(r.Body)
			if err != nil {
				t.Fatalf("read reply body: %v", err)
			}
			replyBodies <- string(body)
			writeJSON(t, w, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{"message_id": "om_reply_ok"},
			})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{
		platformName:  "feishu",
		domain:        srv.URL,
		appID:         appID,
		appSecret:     appSecret,
		allowFrom:     "ou_allowed",
		botOpenID:     botOpenID,
		groupReplyAll: true,
		dedup:         &core.MessageDedup{},
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		handler: func(core.Platform, *core.Message) {
			t.Fatal("handler should not run for unauthorized sender")
		},
	}

	// A group message with no @bot mention: the platform only sees it because
	// group_reply_all is enabled. Unauthorized senders must be dropped
	// silently here — replying would announce the rejection for every single
	// message in the chat.
	chatType := "group"
	msgType := "text"
	senderType := "user"
	content := `{"text":"hello"}`
	createTime := strconv.FormatInt(time.Now().UnixMilli(), 10)
	err := p.onMessage(context.Background(), &larkim.P2MessageReceiveV1{
		Event: &larkim.P2MessageReceiveV1Data{
			Sender: &larkim.EventSender{
				SenderId:   &larkim.UserId{OpenId: stringPtr(userOpenID)},
				SenderType: &senderType,
			},
			Message: &larkim.EventMessage{
				MessageId:   stringPtr("om_unauthorized_silent"),
				ChatId:      stringPtr("oc_group"),
				ChatType:    &chatType,
				MessageType: &msgType,
				Content:     &content,
				CreateTime:  &createTime,
			},
		},
	})
	if err != nil {
		t.Fatalf("onMessage() error = %v", err)
	}

	select {
	case got := <-replyBodies:
		t.Fatalf("unexpected reply to overheard unauthorized message: %q", got)
	case <-time.After(300 * time.Millisecond):
	}
}

// Several platform entries can share one Feishu app, and each receives the
// same message event. An entry must not reply "unauthorized" to a message
// outside its allow_chat / group_only scope, because another entry may own
// that chat and answer it normally.
func TestOnMessageSilentForOutOfScopeUnauthorizedSender(t *testing.T) {
	const appID = "cli_out_of_scope"
	const appSecret = "secret-out-of-scope"
	const botOpenID = "ou_bot"

	cases := []struct {
		name      string
		chatType  string
		chatID    string
		allowChat string
		groupOnly bool
	}{
		{name: "group not in allow_chat", chatType: "group", chatID: "oc_other", allowChat: "oc_mine"},
		{name: "p2p with group_only", chatType: "p2p", chatID: "oc_p2p", groupOnly: true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			apiCalls := make(chan string, 4)
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				if r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal" {
					writeJSON(t, w, map[string]any{
						"code":                0,
						"msg":                 "success",
						"expire":              7200,
						"tenant_access_token": "tenant-token",
					})
					return
				}
				apiCalls <- r.URL.Path
				writeJSON(t, w, map[string]any{"code": 0, "msg": "success"})
			}))
			defer srv.Close()

			p := &Platform{
				platformName: "feishu",
				domain:       srv.URL,
				appID:        appID,
				appSecret:    appSecret,
				allowFrom:    "ou_allowed",
				allowChat:    tc.allowChat,
				groupOnly:    tc.groupOnly,
				botOpenID:    botOpenID,
				dedup:        &core.MessageDedup{},
				client: lark.NewClient(appID, appSecret,
					lark.WithOpenBaseUrl(srv.URL),
					lark.WithHttpClient(srv.Client()),
				),
				handler: func(core.Platform, *core.Message) {
					t.Error("handler should not run for out-of-scope message")
				},
			}

			msgType := "text"
			senderType := "user"
			content := `{"text":"@_user_1 hello"}`
			createTime := strconv.FormatInt(time.Now().UnixMilli(), 10)
			err := p.onMessage(context.Background(), &larkim.P2MessageReceiveV1{
				Event: &larkim.P2MessageReceiveV1Data{
					Sender: &larkim.EventSender{
						SenderId:   &larkim.UserId{OpenId: stringPtr("ou_blocked")},
						SenderType: &senderType,
					},
					Message: &larkim.EventMessage{
						MessageId:   stringPtr("om_out_of_scope"),
						ChatId:      stringPtr(tc.chatID),
						ChatType:    &tc.chatType,
						MessageType: &msgType,
						Content:     &content,
						CreateTime:  &createTime,
						Mentions: []*larkim.MentionEvent{
							{
								Key:  stringPtr("@_user_1"),
								Id:   &larkim.UserId{OpenId: stringPtr(botOpenID)},
								Name: stringPtr("bot"),
							},
						},
					},
				},
			})
			if err != nil {
				t.Fatalf("onMessage() error = %v", err)
			}

			select {
			case path := <-apiCalls:
				t.Fatalf("unexpected API call %s, want silent drop", path)
			case <-time.After(300 * time.Millisecond):
			}
		})
	}
}

func TestIsMessageRecalledDetectsWithdrawnMessageFromGetAPI(t *testing.T) {
	const appID = "cli_recall_probe"
	const appSecret = "secret-recall-probe"

	getCalls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			writeJSON(t, w, map[string]any{
				"code":                0,
				"msg":                 "success",
				"expire":              7200,
				"tenant_access_token": "tenant-token",
			})
		case "/open-apis/im/v1/messages/om_withdrawn":
			getCalls++
			writeJSON(t, w, map[string]any{
				"code": 230011,
				"msg":  "The message was withdrawn.",
			})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{
		platformName: "feishu",
		domain:       srv.URL,
		appID:        appID,
		appSecret:    appSecret,
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		replayClient: lark.NewClient(appID, appSecret,
			lark.WithEnableTokenCache(false),
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
	}

	recalled, err := p.IsMessageRecalled(context.Background(), replyContext{messageID: "om_withdrawn", chatID: "oc_chat"})
	if err != nil {
		t.Fatalf("IsMessageRecalled() error = %v", err)
	}
	if !recalled {
		t.Fatal("IsMessageRecalled() = false, want true")
	}
	if getCalls != 1 {
		t.Fatalf("getCalls = %d, want 1", getCalls)
	}
	if !p.isMessageRecalled("om_withdrawn") {
		t.Fatal("withdrawn message id was not cached after detection")
	}
}

func TestIsMessageRecalledDetectsDeletedMessageItem(t *testing.T) {
	const appID = "cli_recall_probe"
	const appSecret = "secret-recall-probe"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/open-apis/auth/v3/tenant_access_token/internal":
			writeJSON(t, w, map[string]any{
				"code":                0,
				"msg":                 "success",
				"expire":              7200,
				"tenant_access_token": "tenant-token",
			})
		case "/open-apis/im/v1/messages/om_deleted":
			writeJSON(t, w, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"items": []map[string]any{
						{
							"message_id": "om_deleted",
							"deleted":    true,
						},
					},
				},
			})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{
		platformName: "feishu",
		domain:       srv.URL,
		appID:        appID,
		appSecret:    appSecret,
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		replayClient: lark.NewClient(appID, appSecret,
			lark.WithEnableTokenCache(false),
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
	}

	recalled, err := p.IsMessageRecalled(context.Background(), replyContext{messageID: "om_deleted", chatID: "oc_chat"})
	if err != nil {
		t.Fatalf("IsMessageRecalled() error = %v", err)
	}
	if !recalled {
		t.Fatal("IsMessageRecalled() = false, want true for deleted message item")
	}
	if !p.isMessageRecalled("om_deleted") {
		t.Fatal("deleted message id was not cached after detection")
	}
}

func TestExtractPostParts_TextOnly(t *testing.T) {
	p := &Platform{}
	post := &postLang{
		Title: "标题",
		Content: [][]postElement{
			{
				{Tag: "text", Text: "第一行"},
				{Tag: "text", Text: "接着"},
			},
			{
				{Tag: "text", Text: "第二行"},
			},
		},
	}
	texts, images := p.extractPostParts("", post)
	if len(texts) != 4 {
		t.Fatalf("expected 4 text parts, got %d", len(texts))
	}
	if texts[0] != "标题" {
		t.Errorf("expected title '标题', got %q", texts[0])
	}
	if texts[1] != "第一行" {
		t.Errorf("expected '第一行', got %q", texts[1])
	}
	if len(images) != 0 {
		t.Errorf("expected 0 images, got %d", len(images))
	}
}

func TestExtractPostParts_WithLink(t *testing.T) {
	p := &Platform{}
	post := &postLang{
		Content: [][]postElement{
			{
				{Tag: "text", Text: "点击 "},
				{Tag: "a", Text: "这里", Href: "https://example.com"},
			},
		},
	}
	texts, _ := p.extractPostParts("", post)
	if len(texts) != 2 {
		t.Fatalf("expected 2 text parts, got %d", len(texts))
	}
	if texts[0] != "点击 " || texts[1] != "[这里](https://example.com)" {
		t.Errorf("unexpected texts: %v", texts)
	}
}

func TestExtractPostParts_EmptyContent(t *testing.T) {
	p := &Platform{}
	post := &postLang{}
	texts, images := p.extractPostParts("", post)
	if len(texts) != 0 || len(images) != 0 {
		t.Errorf("expected empty results, got texts=%d images=%d", len(texts), len(images))
	}
}

func TestExtractPostParts_NoTitle(t *testing.T) {
	p := &Platform{}
	post := &postLang{
		Content: [][]postElement{
			{
				{Tag: "text", Text: "只有正文"},
			},
		},
	}
	texts, _ := p.extractPostParts("", post)
	if len(texts) != 1 || texts[0] != "只有正文" {
		t.Errorf("unexpected texts: %v", texts)
	}
}

func TestExtractPostParts_AtMention(t *testing.T) {
	p := &Platform{botOpenID: "ou_bot"}
	post := &postLang{
		Content: [][]postElement{
			{
				{Tag: "text", Text: "hi "},
				{Tag: "at", UserId: "ou_alice", UserName: "Alice"},
				{Tag: "text", Text: " and "},
				{Tag: "at", UserId: "all"},
				{Tag: "text", Text: " but not "},
				{Tag: "at", UserId: "ou_bot", UserName: "Bot"},
			},
		},
	}
	texts, _ := p.extractPostParts("", post)
	joined := strings.Join(texts, "")
	want := "hi @Alice and @all but not "
	if joined != want {
		t.Errorf("want %q, got %q", want, joined)
	}
}

func TestExtractPostParts_Markdown(t *testing.T) {
	p := &Platform{}
	post := &postLang{
		Content: [][]postElement{
			{{Tag: "markdown", Text: "**bold**"}},
		},
	}
	texts, _ := p.extractPostParts("", post)
	if len(texts) != 1 || texts[0] != "**bold**" {
		t.Errorf("unexpected texts: %v", texts)
	}
}

func TestParsePostContent_FlatFormat(t *testing.T) {
	p := &Platform{}
	raw := `{"title":"test","content":[[{"tag":"text","text":"hello"}]]}`
	texts, _ := p.extractPostParts("", mustParsePost(t, p, raw))
	if len(texts) != 2 || texts[0] != "test" || texts[1] != "hello" {
		t.Errorf("unexpected result: %v", texts)
	}
}

func TestParsePostContent_LangKeyedFormat(t *testing.T) {
	p := &Platform{}
	raw := `{"zh_cn":{"title":"标题","content":[[{"tag":"text","text":"内容"}]]}}`
	texts, _ := p.extractPostParts("", mustParsePost(t, p, raw))
	if len(texts) != 2 || texts[0] != "标题" || texts[1] != "内容" {
		t.Errorf("unexpected result: %v", texts)
	}
}

func TestParsePostContent_InvalidJSON(t *testing.T) {
	p := &Platform{}
	if post := p.parsePostBody("not json"); post != nil {
		t.Errorf("expected nil post for invalid json, got %#v", post)
	}
}

func TestParseInlineMarkdown_Link(t *testing.T) {
	elements := parseInlineMarkdown("visit [Google](https://google.com) now")
	found := false
	for _, el := range elements {
		if el["tag"] == "a" && el["text"] == "Google" && el["href"] == "https://google.com" {
			found = true
		}
	}
	if !found {
		t.Errorf("expected link element, got %v", elements)
	}
}

func TestParseInlineMarkdown_Italic(t *testing.T) {
	elements := parseInlineMarkdown("hello *world*")
	found := false
	for _, el := range elements {
		if styles, ok := el["style"].([]string); ok {
			for _, s := range styles {
				if s == "italic" && el["text"] == "world" {
					found = true
				}
			}
		}
	}
	if !found {
		t.Errorf("expected italic element, got %v", elements)
	}
}

func TestParseInlineMarkdown_Strikethrough(t *testing.T) {
	elements := parseInlineMarkdown("hello ~~world~~")
	found := false
	for _, el := range elements {
		if styles, ok := el["style"].([]string); ok {
			for _, s := range styles {
				if s == "lineThrough" && el["text"] == "world" {
					found = true
				}
			}
		}
	}
	if !found {
		t.Errorf("expected strikethrough element, got %v", elements)
	}
}

func TestPreprocessFeishuMarkdown_NewlineBeforeCodeFence(t *testing.T) {
	input := "some text```go\ncode\n```"
	out := preprocessFeishuMarkdown(input)
	if !strings.Contains(out, "text\n```go") {
		t.Errorf("expected newline before code fence, got %q", out)
	}
}

func TestPreprocessFeishuMarkdown_AlreadyNewline(t *testing.T) {
	input := "text\n```go\ncode\n```"
	out := preprocessFeishuMarkdown(input)
	if out != input {
		t.Errorf("should not change content that already has newlines, got %q", out)
	}
}

func TestPreprocessFeishuMarkdown_PreservesTablesAndHeadings(t *testing.T) {
	input := "## Title\n| A | B |\n|---|---|\n> quote"
	out := preprocessFeishuMarkdown(input)
	if !strings.Contains(out, "## Title") {
		t.Errorf("heading should be preserved, got %q", out)
	}
	if !strings.Contains(out, "| A | B |") {
		t.Errorf("table should be preserved, got %q", out)
	}
	if !strings.Contains(out, "> quote") {
		t.Errorf("blockquote should be preserved, got %q", out)
	}
}

func TestHasComplexMarkdown(t *testing.T) {
	if !hasComplexMarkdown("text\n```go\ncode\n```") {
		t.Error("should detect code blocks")
	}
	if !hasComplexMarkdown("| A | B |\n|---|---|") {
		t.Error("should detect tables")
	}
	if hasComplexMarkdown("**bold** and *italic*") {
		t.Error("should not detect simple markdown")
	}
}

func TestFindMarkdownTablesOutsideCodeBlocks(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  int
	}{
		{"no tables", "hello world", 0},
		{"one table", "| A | B |\n|---|---|\n| 1 | 2 |", 1},
		{"two tables separated by text", "| A |\n|---|\n\nsome text\n\n| B |\n|---|", 2},
		{"consecutive tables no gap", "| A |\n|---|\n| 1 |\n| B |\n|---|", 1},
		{"six tables", "| A |\n|---|\n\nx\n\n| B |\n|---|\n\nx\n\n| C |\n|---|\n\nx\n\n| D |\n|---|\n\nx\n\n| E |\n|---|\n\nx\n\n| F |\n|---|", 6},
		{"table inside code block is ignored", "```\n| A |\n|---|\n```\n\n| B |\n|---|", 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := len(findMarkdownTablesOutsideCodeBlocks(tt.input))
			if got != tt.want {
				t.Errorf("table matches = %d, want %d", got, tt.want)
			}
		})
	}
}

func TestBuildReplyContent_SixTablesStayRendered(t *testing.T) {
	// Six small tables can be drawn as row components without using any of
	// Feishu's limited native table or Markdown-table slots.
	var sb strings.Builder
	for i := 0; i < 6; i++ {
		if i > 0 {
			sb.WriteString("\n\nsome text\n\n")
		}
		fmt.Fprintf(&sb, "| T%d | Value |\n|---|---|\n| row | %d |", i+1, i+1)
	}
	content := sb.String()

	msgType, body := buildReplyContent(content)
	if msgType != larkim.MsgTypeInteractive {
		t.Fatalf("six tables sent as %s, want interactive card", msgType)
	}
	card := decodeTestReplyCard(t, body)
	if strings.Contains(body, "```") {
		t.Fatalf("small table was downgraded to a code block: %s", body)
	}
	tables := 0
	for _, element := range card.Body.Elements {
		if element.Tag == "column_set" || element.Tag == "table" {
			tables++
		}
	}
	if tables != 6 {
		t.Fatalf("rendered tables = %d, want 6: %s", tables, body)
	}
}

func TestSplitMarkdownByTables_PreservesInterleavedText(t *testing.T) {
	var sb strings.Builder
	for i := 1; i <= 6; i++ {
		fmt.Fprintf(&sb, "Before T%d\n\n| T%d | V |\n|---|---|\n| row | %d |\n\n", i, i, i)
	}
	sb.WriteString("After all tables")
	parts := splitMarkdownByTables(sb.String(), 3)
	if len(parts) != 2 {
		t.Fatalf("parts = %d, want two cards: %q", len(parts), parts)
	}
	if !strings.HasPrefix(parts[1], "Before T4") {
		t.Fatalf("fourth table lost its preceding caption: %q", parts[1])
	}
	joined := strings.Join(parts, "\n\n")
	for i := 1; i <= 6; i++ {
		for _, marker := range []string{fmt.Sprintf("Before T%d", i), fmt.Sprintf("| T%d | V |", i)} {
			if strings.Count(joined, marker) != 1 {
				t.Errorf("marker %q was lost or duplicated: %q", marker, parts)
			}
		}
	}
	if !strings.Contains(joined, "After all tables") {
		t.Errorf("trailing prose lost: %q", parts)
	}
	for i, part := range parts {
		if count := len(findMarkdownTablesOutsideCodeBlocks(part)); count > 3 {
			t.Errorf("part %d has %d tables, want at most 3", i, count)
		}
	}
}

func TestParseInlineMarkdown_BoldAndCode(t *testing.T) {
	elements := parseInlineMarkdown("**bold** and `code`")
	hasBold, hasCode := false, false
	for _, el := range elements {
		if styles, ok := el["style"].([]string); ok {
			for _, s := range styles {
				if s == "bold" && el["text"] == "bold" {
					hasBold = true
				}
				if s == "code" && el["text"] == "code" {
					hasCode = true
				}
			}
		}
	}
	if !hasBold || !hasCode {
		t.Errorf("expected bold and code, got %v", elements)
	}
}

func TestExtractPostPlainText_FlatFormat(t *testing.T) {
	content := `{"title":"公告","content":[[{"tag":"text","text":"第一段"}],[{"tag":"text","text":"第二段"}]]}`
	got := extractPostPlainText(content)
	if got != "公告\n第一段\n第二段" {
		t.Errorf("expected '公告\\n第一段\\n第二段', got %q", got)
	}
}

func TestExtractPostPlainText_LocaleWrapped(t *testing.T) {
	content := `{"zh_cn":{"title":"标题","content":[[{"tag":"text","text":"内容"}]]}}`
	got := extractPostPlainText(content)
	if got != "标题\n内容" {
		t.Errorf("expected '标题\\n内容', got %q", got)
	}
}

func TestExtractPostPlainText_NoTitle(t *testing.T) {
	content := `{"content":[[{"tag":"text","text":"仅内容"}]]}`
	got := extractPostPlainText(content)
	if got != "仅内容" {
		t.Errorf("expected '仅内容', got %q", got)
	}
}

func TestExtractPostPlainText_Empty(t *testing.T) {
	got := extractPostPlainText(`{}`)
	if got != "" {
		t.Errorf("expected empty string, got %q", got)
	}
}

func TestExtractPostPlainText_LinkText(t *testing.T) {
	content := `{"content":[[{"tag":"text","text":"hello "},{"tag":"a","text":"link","href":"http://x.com"}]]}`
	got := extractPostPlainText(content)
	if got != "hello [link](http://x.com)" {
		t.Errorf("expected 'hello [link](http://x.com)', got %q", got)
	}
}

func TestExtractPostPlainText_AtMention(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{"named", `{"content":[[{"tag":"text","text":"hi "},{"tag":"at","user_id":"ou_x","user_name":"Alice"}]]}`, "hi @Alice"},
		{"all", `{"content":[[{"tag":"at","user_id":"all"}]]}`, "@all"},
		{"fallback", `{"content":[[{"tag":"at","user_id":"ou_x"}]]}`, "@user"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractPostPlainText(tc.content); got != tc.want {
				t.Errorf("want %q, got %q", tc.want, got)
			}
		})
	}
}

func TestExtractPostPlainText_Markdown(t *testing.T) {
	content := `{"content":[[{"tag":"markdown","text":"**bold** and *italic*"}]]}`
	got := extractPostPlainText(content)
	if got != "**bold** and *italic*" {
		t.Errorf("expected markdown passthrough, got %q", got)
	}
}

func TestExtractPostPlainText_CodeBlock(t *testing.T) {
	content := `{"content":[[{"tag":"text","text":"see:"},{"tag":"code_block","language":"go","text":"fmt.Println()"}]]}`
	got := extractPostPlainText(content)
	// Same paragraph: inline elements are concatenated (no extra newline before the fence).
	want := "see:```go\nfmt.Println()\n```"
	if got != want {
		t.Errorf("expected %q, got %q", want, got)
	}
}

// TestExtractPostPlainText_HrTag is a regression test for issue #508
// (related #470/#472). Lark posts use the `hr` element to mark a
// horizontal rule boundary between sections of a quoted post; the
// extractor must surface it as a standalone `---` so the agent
// understands the section break instead of silently dropping it.
func TestExtractPostPlainText_HrTag(t *testing.T) {
	cases := []struct {
		name    string
		content string
		want    string
	}{
		{
			name:    "hr_alone",
			content: `{"content":[[{"tag":"hr"}]]}`,
			want:    "---",
		},
		{
			name:    "hr_after_text",
			content: `{"content":[[{"tag":"text","text":"before"},{"tag":"hr"},{"tag":"text","text":"after"}]]}`,
			want:    "before\n---\nafter",
		},
		{
			name:    "hr_between_paragraphs",
			content: `{"content":[[{"tag":"text","text":"first"}],[{"tag":"hr"}],[{"tag":"text","text":"second"}]]}`,
			want:    "first\n---\nsecond",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := extractPostPlainText(tc.content); got != tc.want {
				t.Errorf("extractPostPlainText(%q) = %q, want %q", tc.content, got, tc.want)
			}
		})
	}
}

func strPtr(s string) *string { return &s }

func TestExtractInteractiveCardText_LegacyFormat(t *testing.T) {
	cardJSON := `{"config":{"wide_screen_mode":true},"header":{"title":{"tag":"plain_text","content":"Daily Report"},"template":"blue"},"elements":[{"tag":"div","text":{"tag":"lark_md","content":"**Tasks completed:** 5\n**Pending:** 2"}},{"tag":"action","actions":[{"tag":"button","text":{"tag":"plain_text","content":"View Details"},"type":"primary"}]}]}`
	got := extractInteractiveCardText(cardJSON)
	if got == "" || got == "[interactive card]" {
		t.Fatalf("expected non-empty card text, got %q", got)
	}
	// Legacy format extracts header title; div/lark_md content is not extracted
	// by the legacy path (only tag:"text" elements are handled).
	if !strings.Contains(got, "Daily Report") {
		t.Errorf("expected 'Daily Report' in output, got %q", got)
	}
}

func TestExtractInteractiveCardText_Schema20(t *testing.T) {
	cardJSON := `{"schema":"2.0","config":{"wide_screen_mode":true},"body":{"tag":"body","elements":[{"tag":"markdown","content":"**Hello World**\nThis is a test card."}]}}`
	got := extractInteractiveCardText(cardJSON)
	if got == "" || got == "[interactive card]" {
		t.Fatalf("expected non-empty card text, got %q", got)
	}
	if !strings.Contains(got, "Hello World") {
		t.Errorf("expected 'Hello World' in output, got %q", got)
	}
}

func TestExtractInteractiveCardText_EmptyCard(t *testing.T) {
	cardJSON := `{"config":{"wide_screen_mode":true}}`
	got := extractInteractiveCardText(cardJSON)
	if got != "[interactive card]" {
		t.Errorf("expected '[interactive card]' for empty card, got %q", got)
	}
}

func TestExtractInteractiveCardText_RawCardContent(t *testing.T) {
	// When fetched via raw_card_content API, card is wrapped in json_card
	inner := `{"schema":"2.0","config":{"wide_screen_mode":true},"body":{"tag":"body","elements":[{"tag":"markdown","content":"Server CPU high"}]}}`
	wrapped := `{"json_card":` + jsonEscape(inner) + `}`
	got := extractInteractiveCardText(wrapped)
	if !strings.Contains(got, "CPU") {
		t.Errorf("expected 'CPU' in output, got %q", got)
	}
}

func jsonEscape(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func TestStripMentions(t *testing.T) {
	tests := []struct {
		name      string
		text      string
		mentions  []*larkim.MentionEvent
		botOpenID string
		expected  string
	}{
		{
			name:      "no mentions",
			text:      "hello",
			mentions:  nil,
			botOpenID: "",
			expected:  "hello",
		},
		{
			name: "bot mention removed",
			text: "@_user_1 /help",
			mentions: []*larkim.MentionEvent{
				{Key: strPtr("@_user_1"), Id: &larkim.UserId{OpenId: strPtr("bot123")}, Name: strPtr("Bot")},
			},
			botOpenID: "bot123",
			expected:  "/help",
		},
		{
			name: "non-bot mention replaced with name",
			text: "assign to @_user_2",
			mentions: []*larkim.MentionEvent{
				{Key: strPtr("@_user_2"), Id: &larkim.UserId{OpenId: strPtr("user456")}, Name: strPtr("张三")},
			},
			botOpenID: "bot123",
			expected:  "assign to @张三",
		},
		{
			name: "bot removed and other preserved",
			text: "@_user_1 assign to @_user_2",
			mentions: []*larkim.MentionEvent{
				{Key: strPtr("@_user_1"), Id: &larkim.UserId{OpenId: strPtr("bot123")}, Name: strPtr("Bot")},
				{Key: strPtr("@_user_2"), Id: &larkim.UserId{OpenId: strPtr("user456")}, Name: strPtr("张三")},
			},
			botOpenID: "bot123",
			expected:  "assign to @张三",
		},
		{
			name: "mention with nil key skipped",
			text: "@_user_1 hello",
			mentions: []*larkim.MentionEvent{
				{Key: nil, Id: &larkim.UserId{OpenId: strPtr("bot123")}},
			},
			botOpenID: "bot123",
			expected:  "@_user_1 hello",
		},
		{
			name: "mention with no name fallback removed",
			text: "text @_user_3",
			mentions: []*larkim.MentionEvent{
				{Key: strPtr("@_user_3"), Id: &larkim.UserId{OpenId: strPtr("user789")}, Name: nil},
			},
			botOpenID: "bot123",
			expected:  "text",
		},
		{
			name: "empty botOpenID all non-named removed",
			text: "@_user_1 hello",
			mentions: []*larkim.MentionEvent{
				{Key: strPtr("@_user_1"), Id: &larkim.UserId{OpenId: strPtr("someone")}},
			},
			botOpenID: "",
			expected:  "hello",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := stripMentions(tt.text, tt.mentions, tt.botOpenID)
			if got != tt.expected {
				t.Errorf("stripMentions() = %q, want %q", got, tt.expected)
			}
		})
	}
}

func TestResolveBotSenderName(t *testing.T) {
	p := &Platform{peerBots: map[string]string{
		"cli_known": "Jeeves",
		"cli_other": "Ivy",
	}}
	tests := []struct {
		name  string
		appID string
		want  string
	}{
		{"empty app id falls back to Bot", "", "Bot"},
		{"known app id resolves to alias", "cli_known", "Jeeves"},
		{"another known app id", "cli_other", "Ivy"},
		{"unknown app id surfaces id", "cli_unknown", "Bot[cli_unknown]"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := p.resolveBotSenderName(tt.appID)
			if got != tt.want {
				t.Errorf("resolveBotSenderName(%q) = %q, want %q", tt.appID, got, tt.want)
			}
		})
	}
}

func TestResolveBotSenderName_NilMap(t *testing.T) {
	p := &Platform{}
	if got := p.resolveBotSenderName("cli_any"); got != "Bot[cli_any]" {
		t.Errorf("nil peerBots: got %q, want %q", got, "Bot[cli_any]")
	}
	if got := p.resolveBotSenderName(""); got != "Bot" {
		t.Errorf("nil peerBots + empty id: got %q, want %q", got, "Bot")
	}
}

func TestIsAttachmentMsgType(t *testing.T) {
	tests := []struct {
		msgType string
		want    bool
	}{
		{"image", true},
		{"file", true},
		{"audio", true},
		{"media", true},
		{"text", false},
		{"post", false},
		{"sticker", false},
		{"merge_forward", false},
		{"", false},
	}
	for _, tt := range tests {
		if got := isAttachmentMsgType(tt.msgType); got != tt.want {
			t.Errorf("isAttachmentMsgType(%q) = %v, want %v", tt.msgType, got, tt.want)
		}
	}
}

func TestMarkAndIsActiveThreadSession(t *testing.T) {
	const threadKey = "feishu:oc_chat:root:om_root"
	const directKey = "feishu:oc_chat:ou_user"

	t.Run("thread isolation disabled is no-op", func(t *testing.T) {
		p := &Platform{threadIsolation: false}
		if p.markThreadSessionActive(threadKey) {
			t.Fatal("disabled thread isolation must not report activation")
		}
		if p.isActiveThreadSession(threadKey) {
			t.Fatal("expected no-op when thread_isolation is off")
		}
	})

	t.Run("non-thread sessionKey is ignored", func(t *testing.T) {
		p := &Platform{threadIsolation: true}
		if p.markThreadSessionActive(directKey) {
			t.Fatal("non-thread session must not report activation")
		}
		if p.isActiveThreadSession(directKey) {
			t.Fatal("expected non-thread sessionKey to be ignored")
		}
	})

	t.Run("thread sessionKey is recorded", func(t *testing.T) {
		p := &Platform{threadIsolation: true}
		if p.isActiveThreadSession(threadKey) {
			t.Fatal("thread should not be active before mark")
		}
		if !p.markThreadSessionActive(threadKey) {
			t.Fatal("first mark should report activation")
		}
		if !p.isActiveThreadSession(threadKey) {
			t.Fatal("thread should be active after mark")
		}
		if p.markThreadSessionActive(threadKey) {
			t.Fatal("subsequent mark must not report a second activation")
		}
	})
}

// TestOnMessageThreadIsolationAdmitsAttachmentWithoutMention covers the fix
// for the case where a user @mentions the bot in a thread, then drops follow-up
// images into the same thread without re-mentioning. Pre-fix, those images
// were silently dropped by the group @bot filter; post-fix they should pass
// through and be dispatched.
func TestOnMessageThreadIsolationAdmitsAttachmentWithoutMention(t *testing.T) {
	const appID = "cli_thread_admit"
	const appSecret = "secret-thread-admit"
	const botOpenID = "ou_bot"
	const userOpenID = "ou_user"
	const chatID = "oc_chat"
	const rootMsgID = "om_root"
	const imageKey = "img_in_thread"

	imageBytes := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{
				"code":                0,
				"msg":                 "success",
				"expire":              7200,
				"tenant_access_token": "tenant-token",
			})
		case strings.HasSuffix(r.URL.Path, "/resources/"+imageKey):
			w.Header().Set("Content-Type", "image/png")
			if _, err := w.Write(imageBytes); err != nil {
				t.Fatalf("write image: %v", err)
			}
		default:
			// Unknown calls (e.g. user/chat info lookups) return empty success
			// so dispatch can continue past optional metadata fetches.
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	received := make(chan *core.Message, 8)
	p := &Platform{
		platformName:    "feishu",
		domain:          srv.URL,
		appID:           appID,
		appSecret:       appSecret,
		botOpenID:       botOpenID,
		threadIsolation: true,
		dedup:           &core.MessageDedup{},
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		handler: func(_ core.Platform, msg *core.Message) {
			received <- msg
		},
	}

	chatType := "group"
	senderType := "user"
	now := time.Now().UnixMilli()
	createTime := func() *string {
		s := strconv.FormatInt(now, 10)
		now++
		return &s
	}

	buildEvent := func(msgID, msgType, content string, mentions []*larkim.MentionEvent, rootID string) *larkim.P2MessageReceiveV1 {
		ev := &larkim.P2MessageReceiveV1{
			Event: &larkim.P2MessageReceiveV1Data{
				Sender: &larkim.EventSender{
					SenderId:   &larkim.UserId{OpenId: stringPtr(userOpenID)},
					SenderType: &senderType,
				},
				Message: &larkim.EventMessage{
					MessageId:   stringPtr(msgID),
					ChatId:      stringPtr(chatID),
					ChatType:    &chatType,
					MessageType: stringPtr(msgType),
					Content:     stringPtr(content),
					CreateTime:  createTime(),
					Mentions:    mentions,
				},
			},
		}
		if rootID != "" {
			ev.Event.Message.RootId = stringPtr(rootID)
			ev.Event.Message.ThreadId = stringPtr("omt_" + rootID)
		}
		return ev
	}

	botMention := []*larkim.MentionEvent{
		{
			Key:  stringPtr("@_user_1"),
			Id:   &larkim.UserId{OpenId: stringPtr(botOpenID)},
			Name: stringPtr("claude code"),
		},
	}

	// Step 1: opening message @mentions the bot — establishes the thread.
	if err := p.onMessage(context.Background(), buildEvent(rootMsgID, "text", `{"text":"@_user_1 看看这个"}`, botMention, "")); err != nil {
		t.Fatalf("onMessage(root) error = %v", err)
	}
	threadKey := "feishu:" + chatID + ":root:" + rootMsgID
	if !p.isActiveThreadSession(threadKey) {
		t.Fatalf("thread %q should be marked active after @bot text", threadKey)
	}
	select {
	case <-received:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the opening @bot text to dispatch")
	}

	// Step 2: follow-up image in the same thread, no @mention — should pass through.
	imgContent := `{"image_key":"` + imageKey + `"}`
	if err := p.onMessage(context.Background(), buildEvent("om_thread_img", "image", imgContent, nil, rootMsgID)); err != nil {
		t.Fatalf("onMessage(image in thread) error = %v", err)
	}
	select {
	case msg := <-received:
		if msg.MessageID != "om_thread_img" {
			t.Fatalf("expected dispatched image om_thread_img, got %q", msg.MessageID)
		}
		if len(msg.Images) != 1 {
			t.Fatalf("expected dispatched image to carry 1 attachment, got %d", len(msg.Images))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("expected image in active thread to be dispatched without @mention")
	}

	// Step 3: image in a *different* thread without @mention — should still be dropped.
	if err := p.onMessage(context.Background(), buildEvent("om_other_img", "image", imgContent, nil, "om_other_root")); err != nil {
		t.Fatalf("onMessage(image in unrelated thread) error = %v", err)
	}
	select {
	case msg := <-received:
		t.Fatalf("image in unrelated thread should be dropped, but handler received %q", msg.MessageID)
	case <-time.After(300 * time.Millisecond):
		// expected: nothing dispatched
	}

	// Step 4: text without @mention in the active thread — should be dropped
	// (only attachments are admitted; otherwise unrelated thread chatter would
	// flood the agent).
	if err := p.onMessage(context.Background(), buildEvent("om_thread_text", "text", `{"text":"刚才那张图能看到吗"}`, nil, rootMsgID)); err != nil {
		t.Fatalf("onMessage(text in thread without mention) error = %v", err)
	}
	select {
	case msg := <-received:
		t.Fatalf("text in active thread without @mention should be dropped, got %q", msg.MessageID)
	case <-time.After(300 * time.Millisecond):
		// expected
	}
}

func extractBasePlatform(p core.Platform) *Platform {
	if fp, ok := p.(*Platform); ok {
		return fp
	}
	if ip, ok := p.(*interactivePlatform); ok {
		return ip.Platform
	}
	return nil
}

func TestNewPlatform_RequireMentionFalseAliasesGroupReplyAll(t *testing.T) {
	// Regression test for #1141: users set require_mention = false but feishu
	// reads group_reply_all. The two options must be equivalent so that
	// group messages without @mention are NOT silently dropped.
	p, err := newPlatform("feishu", lark.FeishuBaseUrl, map[string]any{
		"app_id":          "cli_test",
		"app_secret":      "secret",
		"require_mention": false,
	})
	if err != nil {
		t.Fatalf("newPlatform error: %v", err)
	}
	fp := extractBasePlatform(p)
	if fp == nil {
		t.Fatal("expected *Platform or *interactivePlatform")
	}
	if !fp.groupReplyAll {
		t.Error("require_mention=false should set groupReplyAll=true, but it is false")
	}
}

func TestNewPlatform_RequireMentionTrueDoesNotForceGroupReplyAll(t *testing.T) {
	// require_mention = true (the default) must NOT set groupReplyAll.
	p, err := newPlatform("feishu", lark.FeishuBaseUrl, map[string]any{
		"app_id":          "cli_test",
		"app_secret":      "secret",
		"require_mention": true,
	})
	if err != nil {
		t.Fatalf("newPlatform error: %v", err)
	}
	fp := extractBasePlatform(p)
	if fp == nil {
		t.Fatal("expected *Platform or *interactivePlatform")
	}
	if fp.groupReplyAll {
		t.Error("require_mention=true should leave groupReplyAll=false, but it is true")
	}
}

func TestOnMessageSkipWhenMentionOthers(t *testing.T) {
	botMention := &larkim.MentionEvent{
		Key: strPtr("@_user_1"), Id: &larkim.UserId{OpenId: strPtr("ou_bot")}, Name: strPtr("Bot"),
	}
	otherMention := &larkim.MentionEvent{
		Key: strPtr("@_user_2"), Id: &larkim.UserId{OpenId: strPtr("ou_other")}, Name: strPtr("Other"),
	}
	scenarios := []struct {
		name           string
		chatType       string
		text           string
		mentions       []*larkim.MentionEvent
		wantContent    string
		unknownContent string
	}{
		{"other only", "group", "@_user_2 hello", []*larkim.MentionEvent{otherMention}, "@Other hello", "@Other hello"},
		{"self only", "group", "@_user_1 hello", []*larkim.MentionEvent{botMention}, "hello", "@Bot hello"},
		{"both", "group", "@_user_1 @_user_2 hello", []*larkim.MentionEvent{botMention, otherMention}, "@Other hello", "@Bot @Other hello"},
		{"no mention", "group", "hello", nil, "hello", "hello"},
		// Feishu represents @all in content, with an empty Mentions list.
		{"all", "group", "@_all hello", nil, "@_all hello", "@_all hello"},
		{"private other", "p2p", "@_user_2 hello", []*larkim.MentionEvent{otherMention}, "@Other hello", "@Other hello"},
		{"private no mention", "p2p", "hello", nil, "hello", "hello"},
	}
	configs := []struct {
		name         string
		all          bool
		skip         bool
		alias        bool
		unknownBot   bool
		selectedChat bool
		want         [7]bool
	}{
		{"reply all skip on", true, true, false, false, false, [7]bool{false, true, true, true, true, true, true}},
		{"reply all skip off", true, false, false, false, false, [7]bool{true, true, true, true, true, true, true}},
		{"mention required skip on", false, true, false, false, false, [7]bool{false, true, true, false, false, true, true}},
		{"mention required skip off", false, false, false, false, false, [7]bool{false, true, true, false, false, true, true}},
		{"require mention false skip on", false, true, true, false, false, [7]bool{false, true, true, true, true, true, true}},
		{"require mention false skip off", false, false, true, false, false, [7]bool{true, true, true, true, true, true, true}},
		{"unknown identity skip on", true, true, false, true, false, [7]bool{false, false, false, true, true, true, true}},
		{"unknown identity skip off", true, false, false, true, false, [7]bool{true, true, true, true, true, true, true}},
		{"selected chat skip on", false, true, false, false, true, [7]bool{false, true, true, true, true, true, true}},
		{"selected chat skip off", false, false, false, false, true, [7]bool{true, true, true, true, true, true, true}},
		{"selected chat unknown identity", false, true, false, true, true, [7]bool{false, false, false, true, true, true, true}},
	}

	for _, cfg := range configs {
		t.Run(cfg.name, func(t *testing.T) {
			for i, tc := range scenarios {
				t.Run(tc.name, func(t *testing.T) {
					srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
						t.Errorf("unexpected API request: %s %s", r.Method, r.URL.Path)
						http.Error(w, "unexpected API request", http.StatusInternalServerError)
					}))
					defer srv.Close()
					opts := map[string]any{
						"app_id":                   "cli_skip_mentions",
						"app_secret":               "test-secret",
						"group_reply_all":          cfg.all,
						"skip_when_mention_others": cfg.skip,
					}
					if cfg.selectedChat {
						opts["group_reply_all_chats"] = []string{"oc_chat"}
					}
					if cfg.alias {
						opts["require_mention"] = false
					}
					platform, err := newPlatform("feishu", srv.URL, opts)
					if err != nil {
						t.Fatalf("newPlatform() error = %v", err)
					}
					p := extractBasePlatform(platform)
					if p == nil {
						t.Fatal("expected a Feishu platform")
					}
					p.client = lark.NewClient("cli_skip_mentions", "test-secret",
						lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client()))
					if !cfg.unknownBot {
						p.botOpenID = "ou_bot"
					}
					p.userNameCache.Store("ou_user", "User")
					p.chatNameCache.Store("oc_chat", "Chat")
					received := make(chan *core.Message, 1)
					p.handler = func(_ core.Platform, msg *core.Message) { received <- msg }
					content, err := json.Marshal(map[string]string{"text": tc.text})
					if err != nil {
						t.Fatalf("marshal content: %v", err)
					}
					event := &larkim.P2MessageReceiveV1{
						Event: &larkim.P2MessageReceiveV1Data{
							Sender: &larkim.EventSender{
								SenderId: &larkim.UserId{OpenId: strPtr("ou_user")}, SenderType: strPtr("user"),
							},
							Message: &larkim.EventMessage{
								MessageId: strPtr("om_skip_mentions"), ChatId: strPtr("oc_chat"),
								ChatType: strPtr(tc.chatType), MessageType: strPtr("text"),
								Content: strPtr(string(content)), Mentions: tc.mentions,
								CreateTime: strPtr(strconv.FormatInt(time.Now().Add(time.Second).UnixMilli(), 10)),
							},
						},
					}
					if err := p.onMessage(context.Background(), event); err != nil {
						t.Fatalf("onMessage() error = %v", err)
					}
					if !cfg.want[i] {
						select {
						case msg := <-received:
							t.Fatalf("filtered message reached handler: %+v", msg)
						case <-time.After(300 * time.Millisecond):
						}
						return
					}
					select {
					case msg := <-received:
						wantContent := tc.wantContent
						if cfg.unknownBot {
							wantContent = tc.unknownContent
						}
						if msg.Content != wantContent {
							t.Errorf("Content = %q, want %q", msg.Content, wantContent)
						}
						if msg.MessageID != "om_skip_mentions" || msg.SessionKey != "feishu:oc_chat:ou_user" || msg.UserID != "ou_user" {
							t.Errorf("unexpected dispatched message identity: %+v", msg)
						}
					case <-time.After(2 * time.Second):
						t.Fatal("timed out waiting for handler dispatch")
					}
				})
			}
		})
	}
}

func TestShouldSkipMentionedOthers(t *testing.T) {
	tests := []struct {
		name       string
		chatType   string
		all        bool
		skip       bool
		mentions   int
		botMention bool
		want       bool
	}{
		{"group mentions other", "group", true, true, 1, false, true},
		{"group mentions bot", "group", true, true, 1, true, false},
		{"group mentions both", "group", true, true, 2, true, false},
		{"group no mention", "group", true, true, 0, false, false},
		{"all message has no mention", "group", true, true, 0, false, false},
		{"option disabled", "group", true, false, 1, false, false},
		{"group reply all disabled", "group", false, true, 1, false, false},
		{"private chat", "p2p", true, true, 1, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := shouldSkipMentionedOthers(tc.chatType, tc.all, tc.skip, tc.mentions, tc.botMention); got != tc.want {
				t.Fatalf("shouldSkipMentionedOthers() = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestNewPlatform_SkipWhenMentionOthers(t *testing.T) {
	p, err := newPlatform("feishu", lark.FeishuBaseUrl, map[string]any{
		"app_id":                   "cli_test",
		"app_secret":               "secret",
		"group_reply_all":          true,
		"skip_when_mention_others": true,
	})
	if err != nil {
		t.Fatalf("newPlatform error: %v", err)
	}
	fp := extractBasePlatform(p)
	if fp == nil || !fp.skipWhenMentionOthers {
		t.Fatal("skip_when_mention_others should be enabled")
	}
}

func newTestPlatform(mentionMap map[string]string, resolveMentions bool, members map[string]string) *Platform {
	p := &Platform{
		resolveMentions: resolveMentions,
		mentionMap:      mentionMap,
	}
	if members != nil {
		p.chatMemberCache.Store("oc_test_group", &chatMemberEntry{
			members:   members,
			fetchedAt: time.Now(),
		})
	}
	return p
}

func TestResolveMentions_MentionMapPriority(t *testing.T) {
	p := newTestPlatform(
		map[string]string{"BotA": "ou_bot_openid"},
		true,
		map[string]string{"BotA": "ou_human_openid"},
	)
	ctx := context.Background()
	result := p.resolveMentionsInContent(ctx, "oc_test_group", "Hey @BotA check this")
	if !strings.Contains(result, `user_id="ou_bot_openid"`) {
		t.Errorf("expected mentionMap to override group member, got: %s", result)
	}
	if strings.Contains(result, "ou_human_openid") {
		t.Error("should NOT use group member open_id when mentionMap has same key")
	}
}

func TestResolveMentions_LongestMatch(t *testing.T) {
	p := newTestPlatform(
		map[string]string{"Collector-B": "ou_collectorb"},
		true,
		map[string]string{"Collector": "ou_human_collector"},
	)
	ctx := context.Background()
	result := p.resolveMentionsInContent(ctx, "oc_test_group", "@Collector-B and @Collector please help")
	if !strings.Contains(result, `user_id="ou_collectorb"`) {
		t.Error("Collector-B should resolve via mentionMap")
	}
	if !strings.Contains(result, `user_id="ou_human_collector"`) {
		t.Error("Collector should resolve via group members")
	}
}

func TestResolveMentions_MultipleOccurrences(t *testing.T) {
	p := newTestPlatform(
		map[string]string{"BotA": "ou_bot"},
		true,
		map[string]string{},
	)
	ctx := context.Background()
	result := p.resolveMentionsInContent(ctx, "oc_test_group", "@BotA please help, @BotA is needed")
	count := strings.Count(result, `user_id="ou_bot"`)
	if count != 2 {
		t.Errorf("expected 2 substitutions, got %d. result: %s", count, result)
	}
}

// TestBuildReplyContent_NoFalsePositiveOnEmail: a bare "@"
// inside an email (or URL) must not be mistaken for a mention and must not
// force MsgTypeText, so markdown content still renders as an interactive card.
func TestBuildReplyContent_NoFalsePositiveOnEmail(t *testing.T) {
	msgType, _ := buildReplyContent("**bold** report sent to a@b.com")
	if msgType != larkim.MsgTypeInteractive {
		t.Errorf("email '@' should not force MsgTypeText; got %s", msgType)
	}
}

// TestBuildReplyContent_RealMentionForcesText confirms a resolved mention
// (<at user_id="...">) still forces MsgTypeText even when markdown is present.
func TestBuildReplyContent_RealMentionForcesText(t *testing.T) {
	msgType, _ := buildReplyContent("**bold** <at user_id=\"ou_bot\">Collector-B</at> please review")
	if msgType != larkim.MsgTypeText {
		t.Errorf("resolved mention should force MsgTypeText; got %s", msgType)
	}
}

func TestBuildReplyContent_CardFormatMentionForcesText(t *testing.T) {
	cases := []struct {
		name    string
		content string
	}{
		{"text_format", "**bold** <at user_id=\"ou_bot\">Collector-B</at> please review"},
		{"card_format", "# report\n\n<at id=ou_bot></at> please review\n\n```\nok\n```"},
	}
	for _, tc := range cases {
		msgType, _ := buildReplyContent(tc.content)
		if msgType != larkim.MsgTypeText {
			t.Errorf("%s: mention should force MsgTypeText; got %s", tc.name, msgType)
		}
	}
}

func TestResolveMentions_MarkdownForcesTextFormat(t *testing.T) {
	p := &Platform{platformName: "feishu", resolveMentions: true}
	p.chatMemberCache.Store("oc_chat", &chatMemberEntry{
		members:   map[string]string{"Collector-B": "ou_bot_b"},
		fetchedAt: time.Now(),
	})
	input := "# Report\n\n@Collector-B please review\n\n**done**"
	result := p.resolveMentionsInContent(context.Background(), "oc_chat", input)
	if !strings.Contains(result, `<at user_id="ou_bot_b">Collector-B</at>`) {
		t.Fatalf("markdown content must still resolve to text format; got %q", result)
	}
	// Verify the full pipeline forces MsgTypeText
	msgType, _ := buildReplyContent(result)
	if msgType != larkim.MsgTypeText {
		t.Fatalf("markdown + mention must force MsgTypeText so Feishu fires the mention event; got %s", msgType)
	}
}

// TestSendWithStatusFooter_NoFallbackOnNonMentionAt: a bare
// "@" that is NOT a mention (email, URL) must not degrade SendWithStatusFooter
// to plain Send — the interactive card must be preserved.
func TestSendWithStatusFooter_NoFallbackOnNonMentionAt(t *testing.T) {
	const appID = "cli_footer_at"
	const appSecret = "secret"
	const chatID = "oc_test_group"

	var gotMsgType string
	var gotContent string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			writeJSON(t, w, map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "t"})
		case r.URL.Path == "/open-apis/im/v1/messages" && r.Method == http.MethodPost:
			body, _ := io.ReadAll(r.Body)
			var req struct {
				MsgType string `json:"msg_type"`
				Content string `json:"content"`
			}
			if err := json.Unmarshal(body, &req); err != nil {
				t.Fatalf("unmarshal request body: %v", err)
			}
			gotMsgType = req.MsgType
			gotContent = req.Content
			writeJSON(t, w, map[string]any{"code": 0, "data": map[string]any{"message_id": "om_ok"}})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{
		platformName:    "feishu",
		domain:          srv.URL,
		appID:           appID,
		appSecret:       appSecret,
		resolveMentions: true,
		mentionMap:      map[string]string{"BotA": "ou_bot_openid"},
		client:          lark.NewClient(appID, appSecret, lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client())),
		replayClient:    lark.NewClient(appID, appSecret, lark.WithEnableTokenCache(false), lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client())),
	}
	p.chatMemberCache.Store(chatID, &chatMemberEntry{members: map[string]string{"BotA": "ou_bot_openid"}, fetchedAt: time.Now()})

	ctx := context.Background()
	rc := replyContext{chatID: chatID}
	for _, tc := range []struct {
		name        string
		content     string
		wantMsgType string
	}{
		{"email", "**bold** report sent to a@b.com", larkim.MsgTypeInteractive},
		{"url", "see [docs](http://x@y.com/z)", larkim.MsgTypeInteractive},
		{"mention", "hey @BotA review please", larkim.MsgTypeText},
	} {
		if err := p.SendWithStatusFooter(ctx, rc, tc.content, "done"); err != nil {
			t.Fatalf("%s: SendWithStatusFooter error = %v", tc.name, err)
		}
		if gotMsgType != tc.wantMsgType {
			t.Errorf("%s: msg_type = %q, want %q", tc.name, gotMsgType, tc.wantMsgType)
		}
		if tc.name == "mention" {
			if !strings.Contains(gotContent, "ou_bot_openid") || !strings.Contains(gotContent, "done") {
				t.Errorf("mention: content must contain resolved mention + inline footer; got %s", gotContent)
			}
		}
	}
}

// TestReplyMessage_2200MarksMaybeDelivered: Feishu's code=2200 "internal error"
// on a reply is ambiguous — the message may already have been delivered. The
// reply error must wrap core.ErrMaybeDelivered so callers do not re-send the
// same content and post a duplicate.
func TestReplyMessage_2200MarksMaybeDelivered(t *testing.T) {
	const appID = "cli_reply_2200"
	const appSecret = "secret"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			writeJSON(t, w, map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "t"})
		case strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/messages/") && strings.HasSuffix(r.URL.Path, "/reply"):
			writeJSON(t, w, map[string]any{"code": 2200, "msg": "internal error"})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{
		platformName: "feishu",
		domain:       srv.URL,
		appID:        appID,
		appSecret:    appSecret,
		client:       lark.NewClient(appID, appSecret, lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client())),
		replayClient: lark.NewClient(appID, appSecret, lark.WithEnableTokenCache(false), lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client())),
	}

	err := p.replyMessage(context.Background(), replyContext{chatID: "oc_x", messageID: "om_parent"}, larkim.MsgTypeText, `{"text":"hi"}`)
	if err == nil {
		t.Fatal("expected error for code=2200 reply")
	}
	if !errors.Is(err, core.ErrMaybeDelivered) {
		t.Fatalf("code=2200 reply error must wrap core.ErrMaybeDelivered, got %v", err)
	}
}

func TestNewPlatform_ImageBatchWindow(t *testing.T) {
	// Default: 500ms when option omitted.
	p, err := newPlatform("feishu", lark.FeishuBaseUrl, map[string]any{
		"app_id":     "cli_test",
		"app_secret": "secret",
	})
	if err != nil {
		t.Fatalf("newPlatform error: %v", err)
	}
	fp := extractBasePlatform(p)
	if fp == nil {
		t.Fatal("expected *Platform or *interactivePlatform")
	}
	if fp.imageBatchWindow != defaultImageBatchWindow {
		t.Errorf("default imageBatchWindow = %v, want %v", fp.imageBatchWindow, defaultImageBatchWindow)
	}

	// Custom value (int64, mirrors how TOML decodes integers).
	p, err = newPlatform("feishu", lark.FeishuBaseUrl, map[string]any{
		"app_id":                "cli_test",
		"app_secret":            "secret",
		"image_batch_window_ms": int64(1200),
	})
	if err != nil {
		t.Fatalf("newPlatform with custom window error: %v", err)
	}
	fp = extractBasePlatform(p)
	if want := 1200 * time.Millisecond; fp.imageBatchWindow != want {
		t.Errorf("custom imageBatchWindow = %v, want %v", fp.imageBatchWindow, want)
	}

	// Zero is allowed (effectively disables coalescing) but still passes
	// validation; batchWindow() will substitute the default at call time so
	// timers never fire instantly.
	p, err = newPlatform("feishu", lark.FeishuBaseUrl, map[string]any{
		"app_id":                "cli_test",
		"app_secret":            "secret",
		"image_batch_window_ms": 0,
	})
	if err != nil {
		t.Fatalf("newPlatform with zero window error: %v", err)
	}
	fp = extractBasePlatform(p)
	if fp.imageBatchWindow != 0 {
		t.Errorf("imageBatchWindow = %v, want 0", fp.imageBatchWindow)
	}
	if fp.batchWindow() != defaultImageBatchWindow {
		t.Errorf("batchWindow() with zero field = %v, want %v (fallback)", fp.batchWindow(), defaultImageBatchWindow)
	}

	// Negative is rejected.
	if _, err := newPlatform("feishu", lark.FeishuBaseUrl, map[string]any{
		"app_id":                "cli_test",
		"app_secret":            "secret",
		"image_batch_window_ms": -1,
	}); err == nil {
		t.Error("expected error for negative image_batch_window_ms, got nil")
	}

	// Non-numeric is rejected.
	if _, err := newPlatform("feishu", lark.FeishuBaseUrl, map[string]any{
		"app_id":                "cli_test",
		"app_secret":            "secret",
		"image_batch_window_ms": "200",
	}); err == nil {
		t.Error("expected error for string image_batch_window_ms, got nil")
	}
}

// TestDispatchMessageCoalescesImageBatch covers issue #1395: when the Feishu
// mobile client sends N images in quick succession, each image arrives as a
// separate message event with very close create_time values. Dispatching each
// immediately caused core/engine's create_time watermark (PR #1168) to drop
// the oldest image, so the agent only saw N-1 images. After the fix, all N
// images within the image batch window should be coalesced into ONE dispatched
// core.Message with N image attachments.
func TestDispatchMessageCoalescesImageBatch(t *testing.T) {
	const appID = "cli_batch_img"
	const appSecret = "secret-batch-img"
	const chatID = "oc_batch"
	const userID = "ou_user"

	tests := []struct {
		name      string
		imageKeys []string
		wantCount int
		wantMsgs  int
	}{
		{name: "2 images", imageKeys: []string{"img_1", "img_2"}, wantCount: 2, wantMsgs: 1},
		{name: "3 images", imageKeys: []string{"img_a", "img_b", "img_c"}, wantCount: 3, wantMsgs: 1},
		{name: "4 images", imageKeys: []string{"i1", "i2", "i3", "i4"}, wantCount: 4, wantMsgs: 1},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			// Per-image payload bytes so we can verify order preservation.
			imageBytes := map[string][]byte{}
			for i, k := range tc.imageKeys {
				imageBytes[k] = []byte{0x89, 'P', 'N', 'G', byte(i + 1), '\r', '\n', 0x1a, '\n'}
			}

			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
					w.Header().Set("Content-Type", "application/json")
					writeJSON(t, w, map[string]any{
						"code":                0,
						"msg":                 "success",
						"expire":              7200,
						"tenant_access_token": "tenant-token",
					})
				case strings.Contains(r.URL.Path, "/resources/"):
					key := r.URL.Path[strings.LastIndex(r.URL.Path, "/")+1:]
					data, ok := imageBytes[key]
					if !ok {
						t.Fatalf("unexpected image key %q", key)
					}
					w.Header().Set("Content-Type", "image/png")
					if _, err := w.Write(data); err != nil {
						t.Fatalf("write image: %v", err)
					}
				default:
					w.Header().Set("Content-Type", "application/json")
					writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
				}
			}))
			defer srv.Close()

			received := make(chan *core.Message, tc.wantCount+1)
			p := &Platform{
				platformName: "feishu",
				domain:       srv.URL,
				appID:        appID,
				appSecret:    appSecret,
				dedup:        &core.MessageDedup{},
				client: lark.NewClient(appID, appSecret,
					lark.WithOpenBaseUrl(srv.URL),
					lark.WithHttpClient(srv.Client()),
				),
				handler: func(_ core.Platform, msg *core.Message) {
					received <- msg
				},
				imageBatch: make(map[string]*imageBatchEntry),
			}

			sessionKey := "feishu:" + chatID + ":" + userID
			for i, key := range tc.imageKeys {
				msgID := "om_img_" + strconv.Itoa(i)
				content := `{"image_key":"` + key + `"}`
				createTimeMs := int64(1710000000000 + i)
				admitted := p.admitInboundCreateTime(sessionKey, createTimeMs)
				if !admitted {
					t.Fatal("sequential image was not admitted at ingress")
				}
				p.dispatchMessage(
					context.Background(),
					"image",
					content,
					nil,
					msgID,
					sessionKey,
					userID,
					chatID,
					replyContext{messageID: msgID, chatID: chatID, sessionKey: sessionKey, admittedBeforeAsync: admitted},
					"", // no parentID so we exercise the batch path
					createTimeMs,
				)
			}

			// Collect dispatched messages with a generous timeout that comfortably
			// exceeds the configured image-batch window but still finishes quickly.
			var dispatched []*core.Message
			deadline := time.After(2 * time.Second)
			for len(dispatched) < tc.wantMsgs {
				select {
				case msg := <-received:
					dispatched = append(dispatched, msg)
				case <-deadline:
					t.Fatalf("got %d messages, want %d (timeout)", len(dispatched), tc.wantMsgs)
				}
			}

			// Allow late stragglers to surface so we can fail loudly if batching
			// leaked more than one dispatch.
			select {
			case extra := <-received:
				t.Fatalf("unexpected extra dispatched message %q with %d images", extra.MessageID, len(extra.Images))
			case <-time.After(p.batchWindow() + 100*time.Millisecond):
			}

			if len(dispatched) != 1 {
				t.Fatalf("dispatched %d messages, want exactly 1 (batch should coalesce)", len(dispatched))
			}
			msg := dispatched[0]
			if len(msg.Images) != tc.wantCount {
				t.Fatalf("merged message has %d images, want %d", len(msg.Images), tc.wantCount)
			}
			for i, img := range msg.Images {
				want := imageBytes[tc.imageKeys[i]]
				if string(img.Data) != string(want) {
					t.Errorf("image[%d] data = %x, want %x (order must match send order)", i, img.Data, want)
				}
			}
		})
	}
}

// TestDispatchMessageSingleImageRegression ensures the single-image path still
// works after introducing the image-batch buffer (issue #1395). A single image
// must still produce one dispatched core.Message.
func TestDispatchMessageSingleImageRegression(t *testing.T) {
	const appID = "cli_single_img"
	const appSecret = "secret-single-img"
	const imageKey = "img_single"

	imageBytes := []byte{0x89, 'P', 'N', 'G', 'S', '\r', '\n', 0x1a, '\n'}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{
				"code":                0,
				"msg":                 "success",
				"expire":              7200,
				"tenant_access_token": "tenant-token",
			})
		case strings.HasSuffix(r.URL.Path, "/resources/"+imageKey):
			w.Header().Set("Content-Type", "image/png")
			if _, err := w.Write(imageBytes); err != nil {
				t.Fatalf("write image: %v", err)
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	got := make(chan *core.Message, 1)
	p := &Platform{
		platformName: "feishu",
		domain:       srv.URL,
		appID:        appID,
		appSecret:    appSecret,
		dedup:        &core.MessageDedup{},
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		handler: func(_ core.Platform, msg *core.Message) {
			got <- msg
		},
		imageBatch: make(map[string]*imageBatchEntry),
	}

	p.dispatchMessage(
		context.Background(),
		"image",
		`{"image_key":"`+imageKey+`"}`,
		nil,
		"om_single",
		"feishu:oc_single:ou_user",
		"ou_user",
		"oc_single",
		replyContext{messageID: "om_single", chatID: "oc_single", sessionKey: "feishu:oc_single:ou_user"},
		"", 0,
	)

	select {
	case msg := <-got:
		if msg.MessageID != "om_single" {
			t.Errorf("MessageID = %q, want om_single", msg.MessageID)
		}
		if len(msg.Images) != 1 {
			t.Fatalf("len(Images) = %d, want 1", len(msg.Images))
		}
		if string(msg.Images[0].Data) != string(imageBytes) {
			t.Fatal("image data did not match downloaded resource")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for single image to dispatch")
	}
}

// TestDispatchMessageQuotedImageNotBatched ensures that quoted (parentID != "")
// images still follow the legacy synchronous path: one dispatched message per
// image, with quoted context attached. Batching must not affect this code path.
func TestDispatchMessageQuotedImageNotBatched(t *testing.T) {
	const appID = "cli_quoted_img"
	const appSecret = "secret-quoted-img"
	const parentMessageID = "om_parent_quoted"
	const imageKey = "img_quoted"

	imageData := []byte{0x89, 'P', 'N', 'G', 'Q', '\r', '\n', 0x1a, '\n'}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{
				"code":                0,
				"msg":                 "success",
				"expire":              7200,
				"tenant_access_token": "tenant-token",
			})
		case r.URL.Path == "/open-apis/im/v1/messages/"+parentMessageID:
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{
				"code": 0,
				"msg":  "success",
				"data": map[string]any{
					"items": []map[string]any{
						{
							"msg_type":  "text",
							"parent_id": "",
							"sender":    map[string]any{"id": "", "sender_type": "user"},
							"body":      map[string]any{"content": `{"text":"请看图"}`},
						},
					},
				},
			})
		case strings.HasSuffix(r.URL.Path, "/resources/"+imageKey):
			w.Header().Set("Content-Type", "image/png")
			if _, err := w.Write(imageData); err != nil {
				t.Fatalf("write image: %v", err)
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	got := make(chan *core.Message, 1)
	p := &Platform{
		platformName: "feishu",
		domain:       srv.URL,
		appID:        appID,
		appSecret:    appSecret,
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		handler: func(_ core.Platform, msg *core.Message) {
			got <- msg
		},
		imageBatch: make(map[string]*imageBatchEntry),
	}

	p.dispatchMessage(
		context.Background(),
		"image",
		`{"image_key":"`+imageKey+`"}`,
		nil,
		"om_quoted_child",
		"feishu:oc_chat:ou_user",
		"ou_user",
		"oc_chat",
		replyContext{messageID: "om_quoted_child", chatID: "oc_chat", sessionKey: "feishu:oc_chat:ou_user"},
		parentMessageID, 0,
	)

	select {
	case msg := <-got:
		if len(msg.Images) != 1 {
			t.Fatalf("quoted image path: len(Images) = %d, want 1 (no batching)", len(msg.Images))
		}
		if !strings.Contains(msg.ExtraContent, "请看图") {
			t.Fatalf("ExtraContent = %q, want quoted text context", msg.ExtraContent)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for quoted image to dispatch")
	}
}

// TestFlushImageBatchesStopsPendingTimers ensures Stop()-style flush
// synchronously dispatches all buffered images without losing any.
func TestFlushImageBatchesStopsPendingTimers(t *testing.T) {
	const appID = "cli_flush"
	const appSecret = "secret-flush"
	const imageKey = "img_flush"

	imageBytes := []byte{0x89, 'P', 'N', 'G', 'F', '\r', '\n', 0x1a, '\n'}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{
				"code":                0,
				"msg":                 "success",
				"expire":              7200,
				"tenant_access_token": "tenant-token",
			})
		case strings.HasSuffix(r.URL.Path, "/resources/"+imageKey):
			w.Header().Set("Content-Type", "image/png")
			if _, err := w.Write(imageBytes); err != nil {
				t.Fatalf("write image: %v", err)
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	received := make(chan *core.Message, 2)
	p := &Platform{
		platformName: "feishu",
		domain:       srv.URL,
		appID:        appID,
		appSecret:    appSecret,
		dedup:        &core.MessageDedup{},
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		handler: func(_ core.Platform, msg *core.Message) {
			received <- msg
		},
		imageBatch: make(map[string]*imageBatchEntry),
	}

	// Buffer a single image but DON'T wait for the timer — instead flush manually.
	p.bufferImage("feishu:oc_flush:ou_user", &imageBatchEntry{
		sessionKey:   "feishu:oc_flush:ou_user",
		userID:       "ou_user",
		chatName:     "oc_flush",
		rctx:         replyContext{messageID: "om_flush", chatID: "oc_flush", sessionKey: "feishu:oc_flush:ou_user"},
		images:       []core.ImageAttachment{{MimeType: "image/png", Data: imageBytes}},
		messageIDs:   []string{"om_flush"},
		createTimeMs: 1710000000000,
	})

	// Confirm the buffer is populated and the timer is pending.
	p.imageBatchMu.Lock()
	if len(p.imageBatch) != 1 {
		p.imageBatchMu.Unlock()
		t.Fatalf("imageBatch size = %d, want 1 before flush", len(p.imageBatch))
	}
	p.imageBatchMu.Unlock()

	p.flushImageBatches()

	// After flush, the map must be empty AND no timer should be left pending.
	p.imageBatchMu.Lock()
	batchSize := len(p.imageBatch)
	p.imageBatchMu.Unlock()
	if batchSize != 0 {
		t.Fatalf("imageBatch size = %d after flushImageBatches, want 0", batchSize)
	}

	select {
	case msg := <-received:
		if len(msg.Images) != 1 {
			t.Fatalf("flushed message has %d images, want 1", len(msg.Images))
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for flushed batch to dispatch")
	}

	// No additional dispatches after flush.
	select {
	case extra := <-received:
		t.Fatalf("unexpected extra message after flush: %+v", extra)
	case <-time.After(p.batchWindow() + 100*time.Millisecond):
	}
}

// TestFlushImageBatchesEmptySafe ensures flushImageBatches is a safe no-op
// when nothing is buffered (e.g. Stop() called on an idle platform).
func TestFlushImageBatchesEmptySafe(t *testing.T) {
	p := &Platform{
		platformName: "feishu",
		imageBatch:   make(map[string]*imageBatchEntry),
	}
	// Should not panic, should not block.
	p.flushImageBatches()
}

// TestFlushImageBatchForSession verifies the per-session flush helper added
// for #1686 P1-B. When a non-image message (text/audio/file/post/media/...)
// arrives for the same session that has a pending image batch, the batch
// must be dispatched BEFORE the new message so core/engine's create_time
// watermark does not drop the image as stale.
func TestFlushImageBatchForSession(t *testing.T) {
	const appID = "cli_per_session"
	const appSecret = "secret-per-session"
	const imageKey = "img_per_session"

	imageBytes := []byte{0x89, 'P', 'N', 'G', 'F', '\r', '\n', 0x1a, '\n'}

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{
				"code":                0,
				"msg":                 "success",
				"expire":              7200,
				"tenant_access_token": "tenant-token",
			})
		case strings.HasSuffix(r.URL.Path, "/resources/"+imageKey):
			w.Header().Set("Content-Type", "image/png")
			if _, err := w.Write(imageBytes); err != nil {
				t.Fatalf("write image: %v", err)
			}
		default:
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "data": map[string]any{}})
		}
	}))
	defer srv.Close()

	received := make(chan *core.Message, 2)
	p := &Platform{
		platformName: "feishu",
		domain:       srv.URL,
		appID:        appID,
		appSecret:    appSecret,
		dedup:        &core.MessageDedup{},
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		handler: func(_ core.Platform, msg *core.Message) {
			received <- msg
		},
		imageBatch: make(map[string]*imageBatchEntry),
	}

	sessionKey := "feishu:oc_per_session:ou_user"

	// Buffer a single image for the session. Use a long batch window so the
	// timer doesn't fire on its own before we exercise the flush path.
	p.imageBatchWindow = 5 * time.Second
	p.bufferImage(sessionKey, &imageBatchEntry{
		sessionKey:   sessionKey,
		userID:       "ou_user",
		chatName:     "oc_per_session",
		rctx:         replyContext{messageID: "om_per_session", chatID: "oc_per_session", sessionKey: sessionKey},
		images:       []core.ImageAttachment{{MimeType: "image/png", Data: imageBytes}},
		messageIDs:   []string{"om_per_session"},
		createTimeMs: 1710000000000,
	})

	// Confirm the batch is buffered.
	p.imageBatchMu.Lock()
	if len(p.imageBatch) != 1 {
		p.imageBatchMu.Unlock()
		t.Fatalf("imageBatch size = %d before flush, want 1", len(p.imageBatch))
	}
	p.imageBatchMu.Unlock()

	// Flush only this session. The image must be dispatched synchronously.
	p.flushImageBatchForSession(sessionKey)

	p.imageBatchMu.Lock()
	batchSize := len(p.imageBatch)
	p.imageBatchMu.Unlock()
	if batchSize != 0 {
		t.Fatalf("imageBatch size = %d after flushImageBatchForSession, want 0", batchSize)
	}

	select {
	case msg := <-received:
		if len(msg.Images) != 1 {
			t.Fatalf("flushed message has %d images, want 1", len(msg.Images))
		}
		if msg.SessionKey != sessionKey {
			t.Errorf("flushed message session = %q, want %q", msg.SessionKey, sessionKey)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("flushImageBatchForSession did not synchronously dispatch the batch")
	}
}

// TestFlushImageBatchForSession_NoBatchIsSafe verifies the per-session flush
// helper is a safe no-op when nothing is buffered for that session (the
// common case for sessions that only ever send text).
func TestFlushImageBatchForSession_NoBatchIsSafe(t *testing.T) {
	p := &Platform{
		platformName: "feishu",
		imageBatch:   make(map[string]*imageBatchEntry),
	}
	// No panic, no block, no entries changed.
	p.flushImageBatchForSession("feishu:oc_empty:ou_user")
	p.flushImageBatchForSession("") // empty session key is also a safe no-op
	if n := len(p.imageBatch); n != 0 {
		t.Fatalf("imageBatch size = %d, want 0", n)
	}
}

// --- Issue #1884: top-level files[] of a rich-text (post) message ------

func TestParsePostFiles_FlatFormat(t *testing.T) {
	p := &Platform{platformName: "feishu"}
	raw := `{"title":"","content":[[{"tag":"text","text":"按这个表里的字段,重新填充"}]],"files":[{"file_key":"file_v3_0015o_b1621303","file_name":"Huidive -询盘跟进表.xlsx","is_folder":false}]}`
	got := mustParsePost(t, p, raw).Files
	if len(got) != 1 {
		t.Fatalf("len(files) = %d, want 1", len(got))
	}
	if got[0].FileKey != "file_v3_0015o_b1621303" {
		t.Fatalf("FileKey = %q, want file_v3_0015o_b1621303", got[0].FileKey)
	}
	if got[0].FileName != "Huidive -询盘跟进表.xlsx" {
		t.Fatalf("FileName = %q, want Huidive -询盘跟进表.xlsx", got[0].FileName)
	}
	if got[0].IsFolder {
		t.Fatal("IsFolder = true, want false")
	}
}

func TestParsePostFiles_LangKeyedFormat(t *testing.T) {
	p := &Platform{platformName: "feishu"}
	raw := `{"zh_cn":{"title":"","content":[[{"tag":"text","text":"看这个"}]],"files":[{"file_key":"file_lang_k","file_name":"LANG.pdf"}]}}`
	got := mustParsePost(t, p, raw).Files
	if len(got) != 1 {
		t.Fatalf("len(files) = %d, want 1", len(got))
	}
	if got[0].FileKey != "file_lang_k" {
		t.Fatalf("FileKey = %q, want file_lang_k", got[0].FileKey)
	}
	if got[0].FileName != "LANG.pdf" {
		t.Fatalf("FileName = %q, want LANG.pdf", got[0].FileName)
	}
}

func TestParsePostFiles_NoFiles(t *testing.T) {
	p := &Platform{platformName: "feishu"}
	raw := `{"title":"","content":[[{"tag":"text","text":"just text, no files"}]]}`
	if got := mustParsePost(t, p, raw).Files; len(got) != 0 {
		t.Fatalf("len(files) = %d, want 0", len(got))
	}
}

func TestDispatchMessagePostWithFiles(t *testing.T) {
	const appID = "cli_post_files"
	const appSecret = "secret-post-files"
	const messageID = "om_post_files"
	const fileKey = "file_v3_0015o_post"
	fileBytes := []byte("fake-xlsx-bytes-here")

	got := make(chan *core.Message, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{
				"code":                0,
				"msg":                 "success",
				"expire":              7200,
				"tenant_access_token": "tenant-token",
			})
		case r.URL.Path == "/open-apis/im/v1/messages/"+messageID+"/resources/"+fileKey:
			if r.URL.Query().Get("type") != "file" {
				t.Fatalf("resource type = %q, want file", r.URL.Query().Get("type"))
			}
			if _, err := w.Write(fileBytes); err != nil {
				t.Fatalf("write file: %v", err)
			}
		case strings.HasPrefix(r.URL.Path, "/open-apis/contact/v3/users/"):
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success"})
		case strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/chats/"):
			w.Header().Set("Content-Type", "application/json")
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success"})
		default:
			t.Fatalf("unexpected path %s", r.URL.Path)
		}
	}))
	defer srv.Close()

	p := &Platform{
		platformName: "feishu",
		domain:       srv.URL,
		appID:        appID,
		appSecret:    appSecret,
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		handler: func(_ core.Platform, msg *core.Message) {
			got <- msg
		},
	}

	content := `{"title":"","content":[[{"tag":"text","text":"按这个表里的字段,重新填充"}]],"files":[{"file_key":"` + fileKey + `","file_name":"Huidive -询盘跟进表.xlsx","is_folder":false}]}`
	p.dispatchMessage(
		context.Background(),
		"post",
		content,
		nil,
		messageID,
		"feishu:oc_chat:ou_user",
		"ou_user",
		"oc_chat",
		replyContext{messageID: messageID, sessionKey: "feishu:oc_chat:ou_user"},
		"",
		0,
	)

	select {
	case msg := <-got:
		if msg.Content != "按这个表里的字段,重新填充" {
			t.Fatalf("Content = %q, want 按这个表里的字段,重新填充", msg.Content)
		}
		if len(msg.Files) != 1 {
			t.Fatalf("len(Files) = %d, want 1", len(msg.Files))
		}
		if msg.Files[0].FileName != "Huidive -询盘跟进表.xlsx" {
			t.Fatalf("Files[0].FileName = %q, want Huidive -询盘跟进表.xlsx", msg.Files[0].FileName)
		}
		if string(msg.Files[0].Data) != string(fileBytes) {
			t.Fatal("Files[0].Data did not match downloaded resource bytes")
		}
		if msg.Files[0].MimeType == "" {
			t.Fatal("Files[0].MimeType is empty; detectMimeType should populate it")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for dispatched message")
	}
}

func TestStreamingConfigFromTOML(t *testing.T) {
	var config struct {
		Options map[string]any `toml:"options"`
	}
	_, err := toml.Decode(`[options]
app_id = "cli_test"
app_secret = "secret"
print_frequency_ms = 20
print_step = 2
print_strategy = "delay"
`, &config)
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"feishu", "lark"} {
		t.Run(name, func(t *testing.T) {
			platform, err := newPlatform(name, "https://example.invalid", config.Options)
			if err != nil {
				t.Fatal(err)
			}
			var card struct {
				Config struct {
					StreamingConfig struct {
						Frequency map[string]int `json:"print_frequency_ms"`
						Step      map[string]int `json:"print_step"`
						Strategy  string         `json:"print_strategy"`
					} `json:"streaming_config"`
				} `json:"config"`
			}
			data := platform.(core.RichCardSupporter).BuildRichCard(core.CardStatusWorking, "", nil, "body", true, "")
			if err := json.Unmarshal([]byte(data), &card); err != nil {
				t.Fatal(err)
			}
			sc := card.Config.StreamingConfig
			if sc.Frequency["default"] != 20 || sc.Step["default"] != 2 || sc.Strategy != "delay" {
				t.Fatalf("TOML options not preserved: %s", data)
			}
		})
	}
}

func TestStreamingConfigValidation(t *testing.T) {
	for _, tc := range []struct {
		key   string
		value any
		valid bool
	}{
		{"print_frequency_ms", int64(20), true}, {"print_frequency_ms", 1000, true},
		{"print_frequency_ms", 19, false}, {"print_frequency_ms", 1001, false},
		{"print_frequency_ms", 20.5, false}, {"print_frequency_ms", "20", false},
		{"print_step", int64(2), true}, {"print_step", 1000, true},
		{"print_step", 0, false}, {"print_step", 1001, false}, {"print_step", true, false},
		{"print_strategy", " FAST ", true}, {"print_strategy", "delay", true},
		{"print_strategy", "", false}, {"print_strategy", "other", false}, {"print_strategy", 1, false},
	} {
		opts := map[string]any{"app_id": "cli_test", "app_secret": "secret", tc.key: tc.value}
		_, err := New(opts)
		if (err == nil) != tc.valid {
			t.Fatalf("%s=%v: valid=%v, err=%v", tc.key, tc.value, tc.valid, err)
		}
		if err != nil && !strings.Contains(err.Error(), tc.key) {
			t.Fatalf("missing field in error: %v", err)
		}
		if _, isString := tc.value.(string); tc.key == "print_strategy" && isString && !tc.valid {
			if !strings.Contains(err.Error(), "must be 'fast' or 'delay' (case-insensitive)") {
				t.Fatalf("missing accepted values or case-insensitive guidance: %v", err)
			}
		}
	}
}

func TestStreamingConfigRendering(t *testing.T) {
	for _, configured := range []bool{false, true} {
		opts := map[string]any{"app_id": "cli_test", "app_secret": "secret"}
		if configured {
			opts["print_frequency_ms"] = int64(20)
			opts["print_step"] = int64(2)
			opts["print_strategy"] = " FAST "
		}
		platform, err := New(opts)
		if err != nil {
			t.Fatal(err)
		}
		p := extractBasePlatform(platform)
		for _, streaming := range []bool{true, false} {
			for _, compact := range []bool{false, true} {
				var steps []core.ToolStep
				if compact {
					for i := 0; i < 80; i++ {
						steps = append(steps, core.ToolStep{Kind: core.ToolStepKindTool, Name: "Bash", Result: strings.Repeat("long output ", 100)})
					}
				}
				data := p.BuildRichCard(core.CardStatusWorking, "", steps, "body", streaming, "")
				var card map[string]any
				if err := json.Unmarshal([]byte(data), &card); err != nil {
					t.Fatal(err)
				}
				cfg := card["config"].(map[string]any)
				actual, exists := cfg["streaming_config"]
				if exists != (configured && streaming) {
					t.Fatalf("unexpected config: %s", data)
				}
				if exists {
					sc := actual.(map[string]any)
					if sc["print_frequency_ms"].(map[string]any)["default"] != float64(20) || sc["print_step"].(map[string]any)["default"] != float64(2) || sc["print_strategy"] != "fast" {
						t.Fatalf("wrong config: %v", sc)
					}
				}
			}
		}
	}
}

func TestStreamingConfigPartialOverride(t *testing.T) {
	platform, err := New(map[string]any{"app_id": "cli_test", "app_secret": "secret", "print_step": int64(3)})
	if err != nil {
		t.Fatal(err)
	}
	p := extractBasePlatform(platform)
	if len(p.streamingConfig) != 1 {
		t.Fatalf("unspecified defaults overridden: %v", p.streamingConfig)
	}
	if _, ok := p.streamingConfig["print_step"]; !ok {
		t.Fatal("print_step missing")
	}
}

func TestRichCardTypewriterPreservesWorkingPanels(t *testing.T) {
	p := &Platform{streamingConfig: map[string]any{"print_step": map[string]any{"default": 2}}}
	baseline := &Platform{}
	for _, working := range []bool{true, false} {
		status := core.CardStatusWorking
		if !working {
			status = core.CardStatusDone
		}
		data := p.BuildRichCard(status, "", []core.ToolStep{{Kind: core.ToolStepKindTool, Name: "Bash", Result: "TOOL OUTPUT", Done: !working}}, "BODY INCREMENT", working, "FOOTER")
		var card map[string]any
		if err := json.Unmarshal([]byte(data), &card); err != nil {
			t.Fatal(err)
		}
		if got := card["config"].(map[string]any)["streaming_mode"]; got != working {
			t.Fatalf("wrong animation flag: %s", data)
		}
		elements := card["body"].(map[string]any)["elements"].([]any)
		// Typewriter settings must preserve the renderer's panel behavior.
		// The default layout can evolve independently of this configuration.
		baselineData := baseline.BuildRichCard(status, "", []core.ToolStep{{Kind: core.ToolStepKindTool, Name: "Bash", Result: "TOOL OUTPUT", Done: !working}}, "BODY INCREMENT", working, "FOOTER")
		var baselineCard map[string]any
		if err := json.Unmarshal([]byte(baselineData), &baselineCard); err != nil {
			t.Fatal(err)
		}
		baselineElements := baselineCard["body"].(map[string]any)["elements"].([]any)
		if elements[0].(map[string]any)["expanded"] != baselineElements[0].(map[string]any)["expanded"] {
			t.Fatalf("typewriter settings changed tool panel state: %s", data)
		}
		if !strings.Contains(data, "BODY INCREMENT") || !strings.Contains(data, "TOOL OUTPUT") || !strings.Contains(data, "FOOTER") {
			t.Fatal("card lost content")
		}
	}
}

func TestRichCardTypewriterSurvivesCardSizeCompaction(t *testing.T) {
	p := &Platform{}
	var steps []core.ToolStep
	for i := 0; i < 80; i++ {
		steps = append(steps, core.ToolStep{Kind: core.ToolStepKindTool, Name: "Bash", Result: strings.Repeat("LONG OUTPUT ", 100)})
	}
	data := p.BuildRichCard(core.CardStatusWorking, "", steps, "BODY", true, "")
	var card map[string]any
	if err := json.Unmarshal([]byte(data), &card); err != nil {
		t.Fatal(err)
	}
	if card["config"].(map[string]any)["streaming_mode"] != true {
		t.Fatal("compaction disabled typewriter")
	}
	if !strings.Contains(data, "BODY") {
		t.Fatal("compaction lost body")
	}
}

// A plain reply in the main channel carries the root of the chain it quotes
// but no thread_id. The bot answers it in a new thread on the reply itself,
// so the reply, not the quoted root, keys the session: otherwise the first
// turn and every later message of that thread land in two sessions.
func TestMakeSessionKeyKeysPlainReplyOnItself(t *testing.T) {
	p := &Platform{platformName: "feishu", threadIsolation: true}
	group := "group"
	cases := []struct {
		name                        string
		messageID, rootID, threadID string
		want                        string
	}{
		{"top-level message", "om_top", "", "", "om_top"},
		{"plain reply quoting a main-channel message", "om_reply", "om_quoted", "", "om_reply"},
		{"message in the thread opened on that reply", "om_followup", "om_reply", "omt_1", "om_reply"},
		{"first message of a topic-group topic", "om_topic", "", "omt_2", "om_topic"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			msg := &larkim.EventMessage{MessageId: strPtr(c.messageID), ChatType: &group}
			if c.rootID != "" {
				msg.RootId = strPtr(c.rootID)
			}
			if c.threadID != "" {
				msg.ThreadId = strPtr(c.threadID)
			}
			if got, want := p.makeSessionKey(msg, "oc_chat", "ou_user"), "feishu:oc_chat:root:"+c.want; got != want {
				t.Fatalf("makeSessionKey = %q, want %q", got, want)
			}
		})
	}
}

// The case that lost a task in production: someone posts a request in the
// main channel without mentioning the bot, and someone else replies to it
// (a plain reply, no thread yet) with only "@bot". The turn must run in the
// session of the thread the bot opens on that reply, with the request as
// its quoted context.
func TestOnMessagePlainMentionOnlyReplyRootsItsOwnThread(t *testing.T) {
	const (
		appID      = "cli_plain_reply"
		appSecret  = "secret-plain-reply"
		botOpenID  = "ou_bot"
		chatID     = "oc_chat"
		quotedID   = "om_request"
		replyID    = "om_mention_only"
		userOpenID = "ou_asker"
	)
	got := make(chan *core.Message, 1)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.URL.Path == "/open-apis/auth/v3/tenant_access_token/internal":
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "expire": 7200, "tenant_access_token": "tenant-token"})
		case r.URL.Path == "/open-apis/im/v1/messages/"+quotedID:
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success", "data": map[string]any{"items": []map[string]any{{
				"msg_type":  "text",
				"parent_id": "",
				"sender":    map[string]any{"id": "ou_writer", "sender_type": "user"},
				"body":      map[string]any{"content": `{"text":"读取 C798 的 enable_odometry_net"}`},
			}}}})
		case strings.HasPrefix(r.URL.Path, "/open-apis/contact/v3/users/"),
			strings.HasPrefix(r.URL.Path, "/open-apis/im/v1/chats/"):
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success"})
		default:
			t.Errorf("unexpected path %s", r.URL.Path)
			writeJSON(t, w, map[string]any{"code": 0, "msg": "success"})
		}
	}))
	defer srv.Close()

	p := &Platform{
		platformName:    "feishu",
		domain:          srv.URL,
		appID:           appID,
		appSecret:       appSecret,
		botOpenID:       botOpenID,
		threadIsolation: true,
		dedup:           &core.MessageDedup{},
		client: lark.NewClient(appID, appSecret,
			lark.WithOpenBaseUrl(srv.URL),
			lark.WithHttpClient(srv.Client()),
		),
		handler: func(_ core.Platform, msg *core.Message) { got <- msg },
	}
	chatType, senderType, msgType := "group", "user", "text"
	content := `{"text":"@_user_1"}`
	createTime := strconv.FormatInt(time.Now().Add(time.Second).UnixMilli(), 10)
	err := p.onMessage(context.Background(), &larkim.P2MessageReceiveV1{
		Event: &larkim.P2MessageReceiveV1Data{
			Sender: &larkim.EventSender{SenderId: &larkim.UserId{OpenId: strPtr(userOpenID)}, SenderType: &senderType},
			Message: &larkim.EventMessage{
				MessageId:   strPtr(replyID),
				RootId:      strPtr(quotedID),
				ParentId:    strPtr(quotedID),
				ChatId:      strPtr(chatID),
				ChatType:    &chatType,
				MessageType: &msgType,
				Content:     &content,
				CreateTime:  &createTime,
				Mentions: []*larkim.MentionEvent{{
					Key:  strPtr("@_user_1"),
					Id:   &larkim.UserId{OpenId: strPtr(botOpenID)},
					Name: strPtr("Bot"),
				}},
			},
		},
	})
	if err != nil {
		t.Fatalf("onMessage() error = %v", err)
	}
	select {
	case msg := <-got:
		if want := "feishu:" + chatID + ":root:" + replyID; msg.SessionKey != want {
			t.Fatalf("SessionKey = %q, want %q (the thread the bot opens on the reply)", msg.SessionKey, want)
		}
		if msg.Content != "" {
			t.Fatalf("Content = %q, want empty: the reply only mentions the bot", msg.Content)
		}
		if !strings.Contains(msg.ExtraContent, "读取 C798 的 enable_odometry_net") {
			t.Fatalf("ExtraContent = %q, want the quoted request", msg.ExtraContent)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for the mention-only reply")
	}
}
