package dingtalk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/chenhg5/cc-connect/core"
)

type dingLongFixture struct{ name, body, markdown string }

func dingLongFixtures() []dingLongFixture {
	var prose, code []string
	for i := 0; i < 160; i++ {
		prose = append(prose, fmt.Sprintf("row %03d 中文🚀 <tag>& link https://example.invalid/diff#L%d", i, i))
		code = append(code, fmt.Sprintf("    row_%03d = f(*args, **kwargs) * a*b*c <tag>&  ", i))
	}
	body := "```python3\n" + strings.Join(code, "\n") + "\n```"
	line := strings.Repeat("甲🚀", 4097) + " tail"
	return []dingLongFixture{
		{"prose", strings.Join(prose, "\n"), strings.Join(prose, "  \n")},
		{"fenced_code", body, body},
		{"multibyte_line", line, line},
	}
}

type dingLongRoute struct {
	name, path string
	rc         replyContext
}

func dingLongRoutes() []dingLongRoute {
	fresh, expired := time.Now().Add(time.Hour).UnixMilli(), time.Now().Add(-time.Minute).UnixMilli()
	base := replyContext{senderStaffId: "staff-fixture", senderNick: "fixture-nick", conversationId: "cid-fixture"}
	var routes []dingLongRoute
	for _, group := range []bool{false, true} {
		kind, api := "direct", "/v1.0/robot/oToMessages/batchSend"
		if group {
			kind, api = "group", "/v1.0/robot/groupMessages/send"
		}
		freshRC := base
		freshRC.isGroup = group
		freshRC.sessionWebhook = "https://webhook.fixture.invalid/session"
		freshRC.sessionWebhookExpiredTime = fresh
		routes = append(routes, dingLongRoute{"fresh_" + kind, "/session", freshRC})
		expiredRC := freshRC
		expiredRC.sessionWebhook = "https://webhook.fixture.invalid/expired"
		expiredRC.sessionWebhookExpiredTime = expired
		routes = append(routes, dingLongRoute{"expired_" + kind, api, expiredRC})
		proactiveRC := freshRC
		proactiveRC.proactive = true
		routes = append(routes, dingLongRoute{"explicit_" + kind, api, proactiveRC})
	}
	return routes
}

// DingTalk currently sends one complete payload, rather than splitting. The
// stress sizes here are fixtures, not claims about live gateway acceptance or
// a provider limit. Expected text is independent of the runtime preprocessor.
func TestLongDingTalkDeliveryContract(t *testing.T) {
	for _, op := range []string{"reply", "send"} {
		for _, route := range dingLongRoutes() {
			for _, fixture := range dingLongFixtures() {
				t.Run(op+"/"+route.name+"/"+fixture.name, func(t *testing.T) {
					f := newDingLongEndpoint(t, "")
					if err := f.send(op, route.rc, fixture.body); err != nil {
						t.Fatal(err)
					}
					requests := f.snapshot()
					if len(requests) != 1 {
						t.Fatalf("requests=%d, want one complete payload", len(requests))
					}
					checkDingLongRequest(t, requests[0], route, fixture.markdown)
				})
			}
		}
	}
}

func TestLongDingTalkRejectedContract(t *testing.T) {
	fixture := dingLongFixtures()[1]
	for _, op := range []string{"reply", "send"} {
		for _, route := range dingLongRoutes() {
			for _, rejection := range []string{"http_status", "logical_error"} {
				t.Run(op+"/"+route.name+"/"+rejection, func(t *testing.T) {
					f := newDingLongEndpoint(t, rejection)
					if err := f.send(op, route.rc, fixture.body); err == nil {
						t.Fatal("long-message rejection was treated as delivery success")
					}
					requests := f.snapshot()
					if len(requests) != 1 {
						t.Fatalf("rejection retried or changed delivery route: %d requests", len(requests))
					}
					checkDingLongRequest(t, requests[0], route, fixture.markdown)
				})
			}
		}
	}
}

func TestLongDingTalkMentionFallbackContract(t *testing.T) {
	var group dingLongRoute
	for _, route := range dingLongRoutes() {
		if route.name == "fresh_group" {
			group = route
		}
	}
	for _, path := range []string{"text", "markdown_fallback"} {
		for _, fixture := range dingLongFixtures() {
			t.Run(path+"/"+fixture.name, func(t *testing.T) {
				f := newDingLongEndpoint(t, path)
				f.platform.atGroups = true
				if err := f.platform.Send(context.Background(), group.rc, fixture.body); err != nil {
					t.Fatal(err)
				}
				requests := f.snapshot()
				want := 1
				if path == "markdown_fallback" {
					want = 2
				}
				if len(requests) != want {
					t.Fatalf("requests=%d, want %d", len(requests), want)
				}
				first := requests[0]
				if first.path != "/session" || first.payload.Type != "text" || first.payload.Text.Content != "@staff-fixture "+fixture.body || !reflect.DeepEqual(first.payload.At.UserIDs, []string{"staff-fixture"}) || first.payload.At.All {
					t.Fatal("long clickable-mention payload changed or lost recipient")
				}
				if want == 2 {
					checkDingLongRequest(t, requests[1], group, fixture.markdown)
				}
			})
		}
	}
}

type dingLongPayload struct {
	Type     string `json:"msgtype"`
	Markdown struct {
		Title string `json:"title"`
		Text  string `json:"text"`
	} `json:"markdown"`
	Text struct {
		Content string `json:"content"`
	} `json:"text"`
	At struct {
		UserIDs []string `json:"atUserIds"`
		All     bool     `json:"isAtAll"`
	} `json:"at"`
	RobotCode      string   `json:"robotCode"`
	ConversationID string   `json:"openConversationId"`
	UserIDs        []string `json:"userIds"`
	Key            string   `json:"msgKey"`
	Param          string   `json:"msgParam"`
}

type dingLongRequest struct {
	path    string
	payload dingLongPayload
}

type dingLongEndpoint struct {
	platform *Platform
	mu       sync.Mutex
	requests []dingLongRequest
}

func (f *dingLongEndpoint) snapshot() []dingLongRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]dingLongRequest(nil), f.requests...)
}
func (f *dingLongEndpoint) send(op string, rc replyContext, body string) error {
	return f.sendContext(context.Background(), op, rc, body)
}
func (f *dingLongEndpoint) sendContext(ctx context.Context, op string, rc replyContext, body string) error {
	if op == "reply" {
		return f.platform.Reply(ctx, rc, body)
	}
	return f.platform.Send(ctx, rc, body)
}

func checkDingLongRequest(t *testing.T, req dingLongRequest, route dingLongRoute, want string) {
	t.Helper()
	if req.path != route.path {
		t.Fatalf("route=%s, want %s", req.path, route.path)
	}
	body := req.payload.Markdown.Text
	if route.path == "/session" {
		if req.payload.Type != "markdown" || req.payload.Markdown.Title == "" || !utf8.ValidString(req.payload.Markdown.Title) {
			t.Fatal("invalid webhook markdown envelope")
		}
	} else {
		if req.payload.RobotCode != "robot-fixture" || req.payload.Key != "sampleMarkdown" {
			t.Fatal("wrong proactive robot or message type")
		}
		if route.rc.isGroup {
			if req.payload.ConversationID != "cid-fixture" || len(req.payload.UserIDs) != 0 {
				t.Fatal("wrong proactive group recipient")
			}
		} else if req.payload.ConversationID != "" || !reflect.DeepEqual(req.payload.UserIDs, []string{"staff-fixture"}) {
			t.Fatal("wrong proactive direct recipient")
		}
		var params map[string]string
		if err := json.Unmarshal([]byte(req.payload.Param), &params); err != nil {
			t.Fatal(err)
		}
		body = params["text"]
		if !route.rc.isGroup && (params["title"] == "" || !utf8.ValidString(params["title"])) {
			t.Fatal("missing direct-message title")
		}
	}
	if !utf8.ValidString(body) || body != want {
		t.Fatalf("long body changed: got %d bytes, want %d", len(body), len(want))
	}
}

func newDingLongEndpoint(t *testing.T, responseMode string) *dingLongEndpoint {
	t.Helper()
	f := &dingLongEndpoint{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		proactive := r.URL.Path == "/v1.0/robot/groupMessages/send" || r.URL.Path == "/v1.0/robot/oToMessages/batchSend"
		if r.Method != http.MethodPost || (!proactive && r.URL.Path != "/session") {
			t.Errorf("unexpected route %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected route", 400)
			return
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Error("missing JSON content type")
		}
		if proactive && r.Header.Get("x-acs-dingtalk-access-token") != "fixture-access-token" {
			t.Error("wrong proactive access-token field")
		}
		var payload dingLongPayload
		if err := json.NewDecoder(r.Body).Decode(&payload); err != nil {
			t.Error(err)
			http.Error(w, "bad JSON", 400)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, dingLongRequest{path: r.URL.Path, payload: payload})
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if responseMode == "http_status" {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
			_, _ = w.Write([]byte(`{"code":"PayloadTooLong"}`))
			return
		}
		if responseMode == "logical_error" {
			if proactive {
				_, _ = w.Write([]byte(`{"code":"MessageTooLong"}`))
			} else {
				_, _ = w.Write([]byte(`{"errcode":400,"errmsg":"message too long"}`))
			}
			return
		}
		if responseMode == "markdown_fallback" && payload.Type == "text" {
			_, _ = w.Write([]byte(`{"errcode":400,"errmsg":"fixture text rejection"}`))
			return
		}
		if proactive {
			_, _ = w.Write([]byte(`{"processQueryKey":"fixture-process"}`))
		} else {
			_, _ = w.Write([]byte(`{"errcode":0}`))
		}
	}))
	t.Cleanup(server.Close)
	t.Cleanup(server.Client().CloseIdleConnections)
	target, err := url.Parse(server.URL)
	if err != nil {
		t.Fatal(err)
	}
	transport := server.Client().Transport
	client := &http.Client{Timeout: 2 * time.Second, Transport: roundTripFunc(func(r *http.Request) (*http.Response, error) {
		allowed := r.URL.Scheme == "https" && ((r.URL.Host == "webhook.fixture.invalid" && r.URL.Path == "/session") || (r.URL.Host == "api.dingtalk.com" && (r.URL.Path == "/v1.0/robot/groupMessages/send" || r.URL.Path == "/v1.0/robot/oToMessages/batchSend")))
		if !allowed {
			t.Errorf("unexpected DingTalk destination %s %s", r.Method, r.URL.Host+r.URL.Path)
			return nil, fmt.Errorf("unexpected DingTalk destination")
		}
		request := r.Clone(r.Context())
		uri := *r.URL
		request.URL = &uri
		request.URL.Scheme, request.URL.Host = target.Scheme, target.Host
		return transport.RoundTrip(request)
	})}
	previous := core.HTTPClient
	core.HTTPClient = client
	t.Cleanup(func() { core.HTTPClient = previous })
	f.platform = &Platform{robotCode: "robot-fixture", httpClient: client, accessToken: "fixture-access-token", tokenExpiry: time.Now().Add(time.Hour)}
	return f
}

// Hold an actual loopback response so cancellation occurs after the full
// request is recorded. Count transport attempts as well as wire requests:
// a canceled fallback may otherwise be invisible at the HTTP server.
func TestLongDingTalkCancellationContract(t *testing.T) {
	type journey struct {
		op      string
		route   dingLongRoute
		mention bool
	}
	var journeys []journey
	for _, op := range []string{"reply", "send"} {
		for _, route := range dingLongRoutes() {
			journeys = append(journeys, journey{op, route, false})
			if op == "send" && route.name == "fresh_group" {
				journeys = append(journeys, journey{op, route, true})
			}
		}
	}
	for _, j := range journeys {
		for _, phase := range []string{"before", "during", "complete"} {
			name := j.op + "/" + j.route.name + "/" + phase
			if j.mention {
				name += "/mention"
			}
			t.Run(name, func(t *testing.T) {
				f := newDingLongEndpoint(t, "")
				f.platform.atGroups = j.mention
				ctx, cancel := context.WithCancel(context.Background())
				entered, release, finished := make(chan struct{}), make(chan struct{}), make(chan struct{})
				var once sync.Once
				unblock := func() { once.Do(func() { close(release) }) }
				var attempts atomic.Int32
				transport := f.platform.httpClient.Transport
				f.platform.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
					if attempts.Add(1) > 1 {
						return nil, errors.New("fixture: unexpected retry after cancellation")
					}
					if err := r.Context().Err(); err != nil {
						return nil, err
					}
					resp, err := transport.RoundTrip(r)
					if err != nil {
						return nil, err
					}
					close(entered)
					select {
					case <-r.Context().Done():
						_ = resp.Body.Close()
						return nil, r.Context().Err()
					case <-release:
						return resp, nil
					}
				})
				result := make(chan error, 1)
				t.Cleanup(func() {
					cancel()
					unblock()
					select {
					case <-finished:
					case <-time.After(3 * time.Second):
						t.Error("send did not stop during cleanup")
					}
				})
				if phase == "before" {
					cancel()
				}
				fixture := dingLongFixtures()[1]
				go func() { defer close(finished); result <- f.sendContext(ctx, j.op, j.route.rc, fixture.body) }()
				if phase != "before" {
					select {
					case <-entered:
					case <-time.After(3 * time.Second):
						t.Fatal("request did not reach the controlled response boundary")
					}
					if phase == "during" {
						cancel()
					} else {
						unblock()
					}
				}
				var err error
				select {
				case err = <-result:
				case <-time.After(3 * time.Second):
					t.Fatal("canceled delivery did not return")
				}
				if attempts.Load() > 1 {
					t.Fatalf("cancellation retried: %d transport attempts", attempts.Load())
				}
				if phase == "complete" {
					if err != nil {
						t.Fatal(err)
					}
				} else if !errors.Is(err, context.Canceled) {
					t.Fatalf("cancellation not propagated: %v", err)
				}
				requests := f.snapshot()
				if phase == "before" {
					if len(requests) != 0 {
						t.Fatal("pre-canceled delivery reached the wire")
					}
					return
				}
				if attempts.Load() != 1 || len(requests) != 1 {
					t.Fatalf("expected one already-started request: attempts=%d wire=%d", attempts.Load(), len(requests))
				}
				if j.mention {
					if requests[0].path != "/session" || requests[0].payload.Type != "text" || requests[0].payload.Text.Content != "@staff-fixture "+fixture.body {
						t.Fatal("mention cancellation changed the original payload")
					}
				} else {
					checkDingLongRequest(t, requests[0], j.route, fixture.markdown)
				}
			})
		}
	}
}
