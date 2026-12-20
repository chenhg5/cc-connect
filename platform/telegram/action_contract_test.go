package telegram

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

// Round-trip the keyboard actually emitted by SendWithButtons through the same
// update boundary used by polling. Expected actions/actors/keys are independent
// literals; no formatter or routing helper computes the expected result.
func TestActionJourneyContract(t *testing.T) {
	actions := []struct {
		name, label, data, content string
		permission                 bool
	}{
		{"command", "历史 📜", "cmd:/history stable-ref", "/history stable-ref", false},
		{"question", "选项 B", "askq:0:1", "askq:0:1", false},
		{"permission", "拒绝", "perm:deny", "deny", true},
		{"scoped_permission", "拒绝", "perm:request:deny", "perm:request:deny", true},
	}
	routes := []struct {
		name, session, channel string
		typ                    models.ChatType
		thread                 int
		shared                 bool
	}{
		{"private", "telegram:1234:77", "1234", models.ChatTypePrivate, 0, false},
		{"group", "telegram:1234:77", "1234", models.ChatTypeSupergroup, 0, false},
		// IsForum is deliberately absent in the callback message: the thread
		// still identifies a topic. Another topic must retain a different key.
		{"topic_55", "telegram:1234:55:77", "1234:55", models.ChatTypeSupergroup, 55, false},
		{"topic_56", "telegram:1234:56:77", "1234:56", models.ChatTypeSupergroup, 56, false},
		{"shared_topic", "telegram:1234:55", "1234:55", models.ChatTypeSupergroup, 55, true},
	}
	for _, path := range []string{"rich", "html", "plain"} {
		for _, route := range routes {
			for _, action := range actions {
				t.Run(path+"/"+route.name+"/"+action.name, func(t *testing.T) {
					f := newActionEndpoint(t, path, false)
					f.platform.shareSessionInChannel = route.shared
					rc := replyContext{chatID: 1234, threadID: route.thread, messageID: 9}
					if err := f.platform.SendWithButtons(context.Background(), rc, "Choose <one> & keep context", [][]core.ButtonOption{{{Text: "Other action", Data: "cmd:/status"}}, {{Text: action.label, Data: action.data}}}); err != nil {
						t.Fatal(err)
					}
					requests := f.snapshot()
					wantModes := []string{"rich"}
					if path == "html" {
						wantModes = append(wantModes, "HTML")
					}
					if path == "plain" {
						wantModes = append(wantModes, "HTML", "")
					}
					if len(requests) != len(wantModes) {
						t.Fatalf("send attempts = %d, want %d", len(requests), len(wantModes))
					}
					for i, req := range requests {
						wantKeyboard := models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{{Text: "Other action", CallbackData: "cmd:/status"}}, {{Text: action.label, CallbackData: action.data}}}}
						if req.mode != wantModes[i] || req.chat != "1234" || req.thread != route.thread || req.reply != "" || !reflect.DeepEqual(req.markup, wantKeyboard) {
							t.Fatalf("attempt %d lost action/destination: %+v", i, req)
						}
					}
					last := requests[len(requests)-1]
					var delivered []*core.Message
					f.platform.handler = func(_ core.Platform, msg *core.Message) { delivered = append(delivered, msg) }
					f.platform.processUpdate(context.Background(), actionUpdate(last.markup, route.typ, route.thread, 77))
					if len(delivered) != 1 {
						t.Fatalf("dispatch count = %d, want 1", len(delivered))
					}
					msg := delivered[0]
					if msg.Content != action.content || msg.UserID != "77" || msg.UserName != "actual-clicker" || msg.SessionKey != route.session || msg.ChannelKey != route.channel || msg.Platform != "telegram" || msg.MessageID != "99" || msg.IsPermissionResponse != action.permission {
						t.Fatalf("wrong action dispatch: %+v", msg)
					}
					if got, ok := msg.ReplyCtx.(replyContext); !ok || got != (replyContext{chatID: 1234, threadID: route.thread, messageID: 99}) {
						t.Fatalf("reply context = %#v", msg.ReplyCtx)
					}
					if got := f.callbackSnapshot(); !reflect.DeepEqual(got, []string{"answerCallbackQuery", "editMessageText"}) {
						t.Fatalf("callback API calls = %v", got)
					}
				})
			}
		}
	}
}

func TestActionJourneyCallbackBoundaries(t *testing.T) {
	for _, tc := range []struct {
		name, allow, data       string
		apiFailure              bool
		wantDispatch, wantCalls int
	}{
		{"unauthorized", "88", "cmd:/history stable-ref", false, 0, 0},
		{"unknown", "77", "not-a-command", false, 0, 1},
		{"display_api_failure", "77", "cmd:/history stable-ref", true, 1, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newActionEndpoint(t, "rich", tc.apiFailure)
			f.platform.allowFrom = tc.allow
			dispatched := 0
			f.platform.handler = func(_ core.Platform, msg *core.Message) {
				dispatched++
				if msg.UserID != "77" || msg.Content != "/history stable-ref" {
					t.Errorf("wrong dispatch: %+v", msg)
				}
			}
			markup := models.InlineKeyboardMarkup{InlineKeyboard: [][]models.InlineKeyboardButton{{{Text: "History", CallbackData: tc.data}}}}
			f.platform.processUpdate(context.Background(), actionUpdate(markup, models.ChatTypeSupergroup, 55, 77))
			if dispatched != tc.wantDispatch || len(f.callbackSnapshot()) != tc.wantCalls {
				t.Fatalf("dispatches=%d, API calls=%v", dispatched, f.callbackSnapshot())
			}
		})
	}
}

func actionUpdate(markup models.InlineKeyboardMarkup, typ models.ChatType, thread int, actor int64) *models.Update {
	return &models.Update{CallbackQuery: &models.CallbackQuery{
		ID: "fixture-callback", From: models.User{ID: actor, Username: "actual-clicker"},
		Data: markup.InlineKeyboard[len(markup.InlineKeyboard)-1][0].CallbackData,
		Message: models.MaybeInaccessibleMessage{Message: &models.Message{
			ID: 99, Chat: models.Chat{ID: 1234, Type: typ, Title: "Fixture group"},
			From:            &models.User{ID: 999, Username: "card-author-bot"},
			MessageThreadID: thread, Text: "Choose", ReplyMarkup: &markup,
		}},
	}}
}

type actionRequest struct {
	mode, chat, reply string
	thread            int
	markup            models.InlineKeyboardMarkup
}

type actionEndpoint struct {
	platform  *Platform
	mu        sync.Mutex
	requests  []actionRequest
	callbacks []string
}

func (f *actionEndpoint) snapshot() []actionRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]actionRequest(nil), f.requests...)
}
func (f *actionEndpoint) callbackSnapshot() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.callbacks...)
}

func newActionEndpoint(t *testing.T, path string, apiFailure bool) *actionEndpoint {
	t.Helper()
	f := &actionEndpoint{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method != http.MethodPost {
			t.Errorf("unexpected method %s", r.Method)
			w.WriteHeader(400)
			return
		}
		method := strings.TrimPrefix(r.URL.Path, "/botfixture-only/")
		var req actionRequest
		switch method {
		case "sendRichMessage":
			var payload struct {
				ChatID int64                       `json:"chat_id"`
				Thread int                         `json:"message_thread_id"`
				Reply  json.RawMessage             `json:"reply_parameters"`
				Markup models.InlineKeyboardMarkup `json:"reply_markup"`
			}
			if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			req = actionRequest{mode: "rich", chat: fmt.Sprint(payload.ChatID), thread: payload.Thread, markup: payload.Markup, reply: string(payload.Reply)}
		case "sendMessage", "answerCallbackQuery", "editMessageText":
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				w.WriteHeader(400)
				return
			}
			if r.MultipartForm != nil {
				defer func() {
					if err := r.MultipartForm.RemoveAll(); err != nil {
						t.Error(err)
					}
				}()
			}
			if method != "sendMessage" {
				f.mu.Lock()
				f.callbacks = append(f.callbacks, method)
				f.mu.Unlock()
				if method == "answerCallbackQuery" && r.FormValue("callback_query_id") != "fixture-callback" {
					t.Error("wrong callback acknowledgement target")
				}
				if method == "editMessageText" {
					var markup models.InlineKeyboardMarkup
					if err := json.Unmarshal([]byte(r.FormValue("reply_markup")), &markup); err != nil || len(markup.InlineKeyboard) != 0 || r.FormValue("chat_id") != "1234" || r.FormValue("message_id") != "99" {
						t.Error("wrong keyboard removal/card target")
					}
				}
				if apiFailure {
					w.WriteHeader(400)
					_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"fixture display error"}`))
					return
				}
				if method == "answerCallbackQuery" {
					_, _ = w.Write([]byte(`{"ok":true,"result":true}`))
					return
				}
				_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":99,"chat":{"id":1234,"type":"private"}}}`))
				return
			}
			req.mode, req.chat, req.reply = r.FormValue("parse_mode"), r.FormValue("chat_id"), r.FormValue("reply_parameters")
			if _, err := fmt.Sscan(r.FormValue("message_thread_id"), &req.thread); err != nil && r.FormValue("message_thread_id") != "" {
				t.Error(err)
			}
			if err := json.Unmarshal([]byte(r.FormValue("reply_markup")), &req.markup); err != nil {
				t.Error(err)
			}
		default:
			t.Errorf("unexpected route %s", r.URL.Path)
			w.WriteHeader(400)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, req)
		f.mu.Unlock()
		if method == "sendRichMessage" && path != "rich" {
			w.WriteHeader(404)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":404,"description":"unknown method"}`))
			return
		}
		if method == "sendMessage" && req.mode == "HTML" && path == "plain" {
			w.WriteHeader(400)
			_, _ = w.Write([]byte(`{"ok":false,"error_code":400,"description":"Bad Request: can't parse entities"}`))
			return
		}
		_, _ = w.Write([]byte(`{"ok":true,"result":{"message_id":99,"chat":{"id":1234,"type":"private"}}}`))
	}))
	t.Cleanup(server.Close)
	bot, err := tgbot.New("fixture-only", tgbot.WithSkipGetMe(), tgbot.WithServerURL(server.URL), tgbot.WithHTTPClient(2*time.Second, server.Client()))
	if err != nil {
		t.Fatal(err)
	}
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := server.Client().Transport
	f.platform = &Platform{token: "fixture-only", bot: bot, httpClient: &http.Client{Timeout: 2 * time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		if r.URL.Host != "api.telegram.org" {
			return nil, fmt.Errorf("unexpected native host %q", r.URL.Host)
		}
		request := r.Clone(r.Context())
		uri := *r.URL
		request.URL = &uri
		request.URL.Scheme, request.URL.Host = target.Scheme, target.Host
		return transport.RoundTrip(request)
	})}}
	return f
}
