package slack

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
	slackapi "github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
)

const slackActionThread = "1700000000.000100"

var slackActionSequence atomic.Int64

func TestSlackActionFallbackCapabilities(t *testing.T) {
	var p any = &Platform{}
	if _, ok := p.(core.StreamingCardPlatform); !ok {
		t.Fatal("Slack lost its existing streaming-text card capability")
	}
	_, cards := p.(core.CardSender)
	_, buttons := p.(core.InlineButtonSender)
	_, navigation := p.(core.CardNavigable)
	_, actorNavigation := p.(core.UserAwareCardNavigable)
	if cards || buttons || navigation || actorNavigation {
		t.Fatal("new native action capability needs its own real callback contracts")
	}
}

// Slack has no native button callback today. Exercise the real fallback journey:
// decoded Slack event -> actual actor -> Engine -> SDK -> local HTTP payload.
func TestSlackActionFallbackModelJourney(t *testing.T) {
	for _, entry := range []string{"slash", "mention"} {
		for _, scope := range []string{"user", "channel", "thread"} {
			for _, lang := range []core.Language{core.LangEnglish, core.LangChinese} {
				t.Run(fmt.Sprintf("%s/%s/%s", entry, scope, lang), func(t *testing.T) {
					f := newSlackActionFixture(t, scope, lang, "")
					menu := f.command(t, entry, "U-owner", "/model")
					if !strings.Contains(menu.Get("text"), "2. Deep - contract-model-b") || strings.Contains(menu.Get("text"), "cmd:") {
						t.Fatal("model fallback lost its visible target or exposed callback internals")
					}
					// Use the actual hint from the response, not a fabricated button ID.
					match := regexp.MustCompile("`(/model switch <[^>]+>)`").FindStringSubmatch(menu.Get("text"))
					if len(match) != 2 {
						t.Fatal("model menu has no copyable switch command")
					}
					command := regexp.MustCompile(`<[^>]+>`).ReplaceAllString(match[1], "2")
					selected := f.command(t, entry, "U-owner", command)
					if !strings.Contains(selected.Get("text"), "contract-model-b") {
						t.Fatal("selection confirmation lost the actual model target")
					}
					f.agent.assertSelection(t, []string{"contract-model-b"})
					denied := f.command(t, entry, "U-viewer", "/model switch 1")
					if !strings.Contains(denied.Get("text"), "/model") || strings.Contains(denied.Get("text"), "contract-model-a") {
						t.Fatal("restricted actor received model options instead of a denial")
					}
					reason := "disabled"
					if lang == core.LangChinese {
						reason = "禁用"
					}
					if !strings.Contains(denied.Get("text"), reason) {
						t.Fatal("restricted actor did not receive a clear policy denial")
					}
					f.agent.assertSelection(t, []string{"contract-model-b"})
					current := f.command(t, entry, "U-owner", "/model")
					if !strings.Contains(current.Get("text"), "> 2. Deep - contract-model-b") {
						t.Fatal("follow-up menu did not preserve the selected model")
					}
					f.assertProjection(t, entry, []string{"U-owner", "U-owner", "U-viewer", "U-owner"})
					f.assertRouteAndTextOnly(t, entry, 4)
				})
			}
		}
	}
}

func TestSlackActionFallbackMissingActor(t *testing.T) {
	for _, entry := range []string{"slash", "mention"} {
		for _, scope := range []string{"user", "channel", "thread"} {
			t.Run(entry+"/"+scope, func(t *testing.T) {
				f := newSlackActionFixture(t, scope, core.LangEnglish, "")
				f.dispatch(entry, "", "/model switch 2")
				f.agent.assertSelection(t, nil)
				if entry == "mention" {
					if len(f.observedMessages()) != 0 || f.attempts.Load() != 0 {
						t.Fatal("an app mention without a user entered the engine")
					}
				} else {
					f.waitReply(t, 0)
					f.assertProjection(t, entry, []string{""})
					f.assertRouteAndTextOnly(t, entry, 1)
				}
			})
		}
	}
}

// A failed confirmation must not replay a command that already committed.
func TestSlackActionFallbackFailedConfirmationDoesNotReplay(t *testing.T) {
	for _, entry := range []string{"slash", "mention"} {
		for _, mode := range []string{"api", "http", "rate", "transport"} {
			t.Run(entry+"/"+mode, func(t *testing.T) {
				f := newSlackActionFixture(t, "channel", core.LangEnglish, mode)
				f.dispatch(entry, "U-owner", "/model switch 2")
				f.agent.assertSelection(t, []string{"contract-model-b"})
				if f.attempts.Load() != 1 {
					t.Fatalf("failed confirmation retried: attempts=%d", f.attempts.Load())
				}
				current := f.command(t, entry, "U-owner", "/model")
				if !strings.Contains(current.Get("text"), "> 2. Deep - contract-model-b") {
					t.Fatal("read after confirmation failure lost the committed action")
				}
				f.agent.assertSelection(t, []string{"contract-model-b"})
				if f.attempts.Load() != 2 {
					t.Fatal("read command replayed the failed action or confirmation")
				}
				wantWire := 2
				if mode == "transport" {
					wantWire--
				}
				f.assertProjection(t, entry, []string{"U-owner", "U-owner"})
				f.assertRouteAndTextOnly(t, entry, wantWire)
			})
		}
	}
}

func TestSlackActionFallbackUnsupportedInteraction(t *testing.T) {
	for _, actor := range []string{"U-owner", "U-viewer", ""} {
		t.Run("actor_"+actor, func(t *testing.T) {
			f := newSlackActionFixture(t, "channel", core.LangEnglish, "")
			f.platform.handleEvent(socketmode.Event{
				Type: socketmode.EventTypeInteractive,
				Data: slackapi.InteractionCallback{
					Type: slackapi.InteractionTypeBlockActions,
					User: slackapi.User{ID: actor}, Channel: slackapi.Channel{GroupConversation: slackapi.GroupConversation{Conversation: slackapi.Conversation{ID: "C-actions"}}},
					ActionCallback: slackapi.ActionCallbacks{BlockActions: []*slackapi.BlockAction{{ActionID: "fixture-action", Value: "cmd:/model switch 2"}}},
				},
			})
			if len(f.observedMessages()) != 0 || f.attempts.Load() != 0 {
				t.Fatal("unsupported interaction was treated as a command")
			}
			f.agent.assertSelection(t, nil)
		})
	}
}

type slackActionObserved struct{ actor, key string }

type slackActionFixture struct {
	platform *Platform
	agent    *slackActionAgent
	engine   *core.Engine
	scope    string
	mu       sync.Mutex
	requests []url.Values
	messages []slackActionObserved
	sent     chan struct{}
	attempts atomic.Int32
}

func newSlackActionFixture(t *testing.T, scope string, lang core.Language, failure string) *slackActionFixture {
	t.Helper()
	f := &slackActionFixture{scope: scope, sent: make(chan struct{}, 16)}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/api/chat.postMessage" {
			t.Error("unexpected API request in text-action fixture")
			http.Error(w, "not allowed", http.StatusForbidden)
			return
		}
		if err := r.ParseForm(); err != nil {
			t.Error(err)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, r.PostForm)
		n := len(f.requests)
		f.mu.Unlock()
		select {
		case f.sent <- struct{}{}:
		default:
		}
		w.Header().Set("Content-Type", "application/json")
		if n == 1 {
			switch failure {
			case "api":
				_, _ = io.WriteString(w, `{"ok":false,"error":"channel_not_found"}`)
				return
			case "http":
				http.Error(w, "fixture unavailable", http.StatusServiceUnavailable)
				return
			case "rate":
				w.Header().Set("Retry-After", "9")
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C-actions", "ts": fmt.Sprintf("1700000000.%06d", n)})
	}))
	t.Cleanup(server.Close)
	allowed, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := http.DefaultTransport.(*http.Transport).Clone()
	transport.Proxy = nil
	t.Cleanup(transport.CloseIdleConnections)
	client := &http.Client{Transport: slackActionRoundTrip(func(r *http.Request) (*http.Response, error) {
		if r.URL.Scheme != allowed.Scheme || r.URL.Host != allowed.Host || r.Method != http.MethodPost || r.URL.Path != "/api/chat.postMessage" {
			return nil, errors.New("action fixture refused non-loopback or unexpected request")
		}
		if f.attempts.Add(1) == 1 && failure == "transport" {
			return nil, errors.New("fixture transport failure")
		}
		return transport.RoundTrip(r)
	}), Timeout: 5 * time.Second}
	f.platform = &Platform{client: slackapi.New("xoxb-fixture", slackapi.OptionAPIURL(server.URL+"/api/"), slackapi.OptionHTTPClient(client)), sessionScope: scope, channelNameCache: map[string]string{"C-actions": "fixture-room"}}
	f.platform.userNameCache.Store("U-owner", "Fixture Owner")
	f.platform.userNameCache.Store("U-viewer", "Fixture Viewer")
	f.agent = &slackActionAgent{model: "contract-model-a"}
	f.engine = core.NewEngine("slack-actions", f.agent, []core.Platform{f.platform}, "", lang)
	roles := core.NewUserRoleManager()
	roles.Configure("viewer", []core.RoleInput{{Name: "owner", UserIDs: []string{"U-owner"}}, {Name: "viewer", DisabledCommands: []string{"model"}}})
	f.engine.SetUserRoles(roles)
	f.platform.handler = func(p core.Platform, msg *core.Message) {
		f.mu.Lock()
		f.messages = append(f.messages, slackActionObserved{actor: msg.UserID, key: msg.SessionKey})
		f.mu.Unlock()
		f.engine.ReceiveMessage(p, msg)
	}
	t.Cleanup(func() { _ = f.engine.Stop() })
	return f
}

func (f *slackActionFixture) dispatch(entry, actor, command string) {
	if entry == "slash" {
		name, text, _ := strings.Cut(command, " ")
		f.platform.handleEvent(socketmode.Event{Type: socketmode.EventTypeSlashCommand, Data: slackapi.SlashCommand{Command: name, Text: text, UserID: actor, UserName: "fixture", ChannelID: "C-actions"}})
		return
	}
	f.platform.handleEvent(socketmode.Event{Type: socketmode.EventTypeEventsAPI, Data: slackevents.EventsAPIEvent{Type: slackevents.CallbackEvent, InnerEvent: slackevents.EventsAPIInnerEvent{Type: "app_mention", Data: &slackevents.AppMentionEvent{User: actor, Channel: "C-actions", Text: "<@B-fixture> " + command, TimeStamp: fmt.Sprintf("%d.%06d", time.Now().Unix(), slackActionSequence.Add(1)), ThreadTimeStamp: slackActionThread}}}})
}

func (f *slackActionFixture) command(t *testing.T, entry, actor, command string) url.Values {
	t.Helper()
	before := len(f.snapshot())
	f.dispatch(entry, actor, command)
	return f.waitReply(t, before)
}

func (f *slackActionFixture) waitReply(t *testing.T, before int) url.Values {
	t.Helper()
	deadline := time.NewTimer(5 * time.Second)
	defer deadline.Stop()
	for {
		if requests := f.snapshot(); len(requests) > before {
			return requests[len(requests)-1]
		}
		select {
		case <-f.sent:
		case <-deadline.C:
			t.Fatal("text action produced no HTTP reply")
		}
	}
}

func (f *slackActionFixture) snapshot() []url.Values {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]url.Values(nil), f.requests...)
}

func (f *slackActionFixture) observedMessages() []slackActionObserved {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]slackActionObserved(nil), f.messages...)
}

func (f *slackActionFixture) assertProjection(t *testing.T, entry string, actors []string) {
	t.Helper()
	got := f.observedMessages()
	if len(got) != len(actors) {
		t.Fatalf("projected messages=%d want=%d", len(got), len(actors))
	}
	for i, actor := range actors {
		key := "slack:C-actions:" + actor
		if f.scope == "channel" {
			key = "slack:C-actions"
		} else if f.scope == "thread" && entry == "mention" {
			key = "slack:C-actions:t:" + slackActionThread
		}
		if got[i].actor != actor || got[i].key != key {
			t.Fatalf("actor/session projection[%d]=%+v want actor=%q key=%q", i, got[i], actor, key)
		}
	}
}

func (f *slackActionFixture) assertRouteAndTextOnly(t *testing.T, entry string, count int) {
	t.Helper()
	requests := f.snapshot()
	if len(requests) != count {
		t.Fatalf("requests=%d want=%d", len(requests), count)
	}
	thread := ""
	if entry == "mention" {
		thread = slackActionThread
	}
	for _, r := range requests {
		if r.Get("channel") != "C-actions" || r.Get("thread_ts") != thread || r.Get("text") == "" || r.Get("blocks") != "" || r.Get("attachments") != "" {
			t.Fatal("text fallback changed route or fabricated native action blocks")
		}
	}
}

type slackActionRoundTrip func(*http.Request) (*http.Response, error)

func (f slackActionRoundTrip) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

type slackActionAgent struct {
	mu       sync.Mutex
	model    string
	selected []string
	starts   atomic.Int32
}

func (*slackActionAgent) Name() string { return "contract-agent" }
func (a *slackActionAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	a.starts.Add(1)
	return nil, errors.New("action contract unexpectedly started an agent")
}
func (*slackActionAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*slackActionAgent) Stop() error { return nil }
func (a *slackActionAgent) SetModel(model string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.model = model
	a.selected = append(a.selected, model)
}
func (a *slackActionAgent) GetModel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.model
}
func (*slackActionAgent) AvailableModels(context.Context) []core.ModelOption {
	return []core.ModelOption{{Name: "contract-model-a", Alias: "Fast"}, {Name: "contract-model-b", Alias: "Deep"}}
}
func (a *slackActionAgent) assertSelection(t *testing.T, want []string) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	expected := "contract-model-a"
	if len(want) > 0 {
		expected = want[len(want)-1]
	}
	if !reflect.DeepEqual(a.selected, want) || a.model != expected || a.starts.Load() != 0 {
		t.Fatalf("action effects=%v model=%q starts=%d want=%v", a.selected, a.model, a.starts.Load(), want)
	}
}
