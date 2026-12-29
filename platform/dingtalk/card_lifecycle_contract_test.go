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

	"github.com/chenhg5/cc-connect/core"
)

// These exercise the existing StreamingCard capability. They do not fabricate
// command/permission button callbacks, which this adapter does not implement.
func TestDingTalkCardLifecycleContract(t *testing.T) {
	for _, group := range []bool{false, true} {
		for _, preview := range []string{"disabled", "webhook", "proactive"} {
			for _, shape := range []string{"nested", "flat"} {
				for _, fixture := range cardContractFixtures() {
					name := fmt.Sprintf("group_%t/%s/%s/%s", group, preview, shape, fixture.name)
					t.Run(name, func(t *testing.T) {
						f := newCardContractEndpoint(t, shape, "", 0)
						f.platform.cardFinalPreviewMessage = preview != "disabled"
						rc := cardContractContext(group, preview)
						card, err := f.platform.CreateStreamingCard(context.Background(), rc)
						if err != nil {
							t.Fatal(err)
						}
						for _, text := range []string{"draft <>&", fixture.body + "\nintermediate"} {
							if err := card.Update(context.Background(), text); err != nil {
								t.Fatal(err)
							}
						}
						if err := card.Finalize(context.Background(), fixture.body); err != nil {
							t.Fatal(err)
						}
						if card.Failed() {
							t.Fatal("successful final card marked failed")
						}
						if err := card.Update(context.Background(), "late edit"); err != nil {
							t.Fatal(err)
						}
						if err := card.Finalize(context.Background(), "late final"); err != nil {
							t.Fatal(err)
						}
						requests := f.snapshot()
						want := 4
						if preview != "disabled" {
							want = 5
						}
						if len(requests) != want {
							t.Fatalf("requests=%d, want %d (including terminal idempotence)", len(requests), want)
						}
						checkCardContractCreate(t, requests[0], group)
						seen := map[string]bool{}
						for i, text := range []string{"draft <>&", fixture.body + "\nintermediate", fixture.body} {
							guid := checkCardContractStream(t, requests[i+1], text, i == 2)
							if seen[guid] {
								t.Fatal("stream request GUID reused")
							}
							seen[guid] = true
						}
						if preview != "disabled" {
							checkCardContractPreview(t, requests[4], group, preview, fixture.preview)
						}
					})
				}
			}
		}
	}
}

func TestDingTalkCardFailureContract(t *testing.T) {
	fixture := cardContractFixtures()[1]
	for _, group := range []bool{false, true} {
		for _, phase := range []string{"create", "update", "finalize"} {
			for _, status := range []int{403, 429, 503} {
				t.Run(fmt.Sprintf("group_%t/%s/%d", group, phase, status), func(t *testing.T) {
					f := newCardContractEndpoint(t, "nested", phase, status)
					f.platform.cardFinalPreviewMessage = true
					rc := cardContractContext(group, "webhook")
					card, err := f.platform.CreateStreamingCard(context.Background(), rc)
					if phase == "create" {
						// A failed creation must propagate its error. The interface may
						// hold a typed nil; callers must ignore the result on error.
						if err == nil {
							t.Fatal("rejected creation did not propagate an error")
						}
					} else {
						if err != nil {
							t.Fatal(err)
						}
						if phase == "update" {
							_ = card.Update(context.Background(), fixture.body)
						} else if err := card.Finalize(context.Background(), fixture.body); err == nil {
							t.Fatal("rejected finalization returned success")
						}
						if !card.Failed() {
							t.Fatal("hard stream rejection did not expose Failed state")
						}
						if err := card.Update(context.Background(), "late edit"); err != nil {
							t.Fatal(err)
						}
						if err := card.Finalize(context.Background(), "late final"); err != nil {
							t.Fatal(err)
						}
					}
					before := len(f.snapshot())
					if _, err := f.platform.CreateStreamingCard(context.Background(), rc); err == nil {
						t.Fatal("degraded platform attempted another card")
					}
					if len(f.snapshot()) != before {
						t.Fatal("degrade/idempotence made another Card HTTP request")
					}
					// This explicitly checks availability of the public text fallback;
					// it is not a claim that the core engine initiated that fallback.
					if err := f.platform.Send(context.Background(), rc, fixture.body); err != nil {
						t.Fatal(err)
					}
					requests := f.snapshot()
					want := 2
					if phase != "create" {
						want = 3
					}
					if len(requests) != want {
						t.Fatalf("requests=%d, want %d; failed card must not emit a preview/replay", len(requests), want)
					}
					checkCardContractCreate(t, requests[0], group)
					if phase != "create" {
						checkCardContractStream(t, requests[1], fixture.body, phase == "finalize")
					}
					checkCardContractPreview(t, requests[len(requests)-1], group, "webhook", fixture.preview)
				})
			}
		}
	}
}

func TestDingTalkCardCapabilityGates(t *testing.T) {
	for _, gate := range []string{"unconfigured", "group_mention", "bad_context"} {
		t.Run(gate, func(t *testing.T) {
			f := newCardContractEndpoint(t, "nested", "", 0)
			var rc any = cardContractContext(true, "webhook")
			switch gate {
			case "unconfigured":
				f.platform.cardTemplateID = ""
			case "group_mention":
				f.platform.atGroups = true
			case "bad_context":
				rc = "invalid fixture context"
			}
			if card, err := f.platform.CreateStreamingCard(context.Background(), rc); err == nil || card != nil {
				t.Fatal("unsupported card path returned a usable card")
			}
			if len(f.snapshot()) != 0 {
				t.Fatal("capability gate reached HTTP")
			}
		})
	}
}

type cardContractFixture struct{ name, body, preview string }

func cardContractFixtures() []cardContractFixture {
	var lines, code []string
	for i := 0; i < 140; i++ {
		lines = append(lines, fmt.Sprintf("row %03d 中文🚀 <tag>&", i))
		code = append(code, fmt.Sprintf("    item_%03d = f(*args, **kwargs) * a*b*c  ", i))
	}
	body := "```python3\n" + strings.Join(code, "\n") + "\n```"
	return []cardContractFixture{{"prose", strings.Join(lines, "\n"), strings.Join(lines, "  \n")}, {"code", body, body}}
}
func cardContractContext(group bool, preview string) replyContext {
	rc := replyContext{sessionWebhook: "https://webhook.fixture.invalid/session", sessionWebhookExpiredTime: time.Now().Add(time.Hour).UnixMilli(), conversationId: "cid-fixture", senderStaffId: "staff-fixture", isGroup: group}
	if preview == "proactive" {
		rc.sessionWebhookExpiredTime = 1
	}
	return rc
}

type cardContractPacket struct {
	Template   string `json:"cardTemplateId"`
	Track      string `json:"outTrackId"`
	Space      string `json:"openSpaceId"`
	UserIDType int    `json:"userIdType"`
	Callback   string `json:"callbackType"`
	Data       struct {
		Params map[string]string `json:"cardParamMap"`
	} `json:"cardData"`
	GroupDeliver map[string]string `json:"imGroupOpenDeliverModel"`
	RobotDeliver map[string]string `json:"imRobotOpenDeliverModel"`
	Key          string            `json:"key"`
	Content      string            `json:"content"`
	Full         bool              `json:"isFull"`
	Final        bool              `json:"isFinalize"`
	Error        bool              `json:"isError"`
	GUID         string            `json:"guid"`
	Type         string            `json:"msgtype"`
	Markdown     struct {
		Text string `json:"text"`
	} `json:"markdown"`
	Robot        string   `json:"robotCode"`
	Conversation string   `json:"openConversationId"`
	Users        []string `json:"userIds"`
	MessageKey   string   `json:"msgKey"`
	Param        string   `json:"msgParam"`
}
type cardContractRequest struct {
	method, path string
	packet       cardContractPacket
}
type cardContractEndpoint struct {
	platform *Platform
	mu       sync.Mutex
	requests []cardContractRequest
}

func (f *cardContractEndpoint) snapshot() []cardContractRequest {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]cardContractRequest(nil), f.requests...)
}

func checkCardContractCreate(t *testing.T, request cardContractRequest, group bool) {
	t.Helper()
	p := request.packet
	if request.method != "POST" || request.path != "/v1.0/card/instances/createAndDeliver" || p.Template != "fixture-template.schema" || !strings.HasPrefix(p.Track, "card_") || p.UserIDType != 1 || p.Callback != "STREAM" {
		t.Fatal("wrong Card creation envelope")
	}
	if value, ok := p.Data.Params["answer"]; !ok || value != "" {
		t.Fatal("configured template key lost")
	}
	if group {
		if p.Space != "dtv1.card//IM_GROUP.cid-fixture" || p.GroupDeliver["robotCode"] != "robot-fixture" || len(p.RobotDeliver) != 0 {
			t.Fatal("wrong group Card target")
		}
	} else if p.Space != "dtv1.card//IM_ROBOT.staff-fixture" || p.RobotDeliver["robotCode"] != "robot-fixture" || p.RobotDeliver["spaceType"] != "IM_ROBOT" || len(p.GroupDeliver) != 0 {
		t.Fatal("wrong direct Card target")
	}
}
func checkCardContractStream(t *testing.T, request cardContractRequest, want string, final bool) string {
	t.Helper()
	p := request.packet
	if request.method != "PUT" || request.path != "/v1.0/card/streaming" || p.Track != "server-track" || p.Key != "answer" || !p.Full || p.Final != final || p.Error || p.Content != want || p.GUID == "" {
		t.Fatalf("wrong full/final stream payload (bytes=%d, want=%d, final=%t)", len(p.Content), len(want), final)
	}
	return p.GUID
}
func checkCardContractPreview(t *testing.T, request cardContractRequest, group bool, mode, want string) {
	t.Helper()
	p := request.packet
	if request.method != "POST" {
		t.Fatal("preview method changed")
	}
	if mode == "webhook" {
		if request.path != "/session" || p.Type != "markdown" || p.Markdown.Text != want {
			t.Fatal("webhook preview body/route changed")
		}
		return
	}
	path := "/v1.0/robot/oToMessages/batchSend"
	if group {
		path = "/v1.0/robot/groupMessages/send"
	}
	if request.path != path || p.Robot != "robot-fixture" || p.MessageKey != "sampleMarkdown" {
		t.Fatal("proactive preview route/robot changed")
	}
	if group {
		if p.Conversation != "cid-fixture" || len(p.Users) != 0 {
			t.Fatal("wrong group preview recipient")
		}
	} else if p.Conversation != "" || !reflect.DeepEqual(p.Users, []string{"staff-fixture"}) {
		t.Fatal("wrong direct preview recipient")
	}
	var params map[string]string
	if err := json.Unmarshal([]byte(p.Param), &params); err != nil {
		t.Fatal(err)
	}
	if params["text"] != want {
		t.Fatal("proactive preview body changed")
	}
}

func newCardContractEndpoint(t *testing.T, shape, failurePhase string, status int) *cardContractEndpoint {
	t.Helper()
	f := &cardContractEndpoint{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		create := r.URL.Path == "/v1.0/card/instances/createAndDeliver"
		stream := r.URL.Path == "/v1.0/card/streaming"
		preview := r.URL.Path == "/session" || r.URL.Path == "/v1.0/robot/groupMessages/send" || r.URL.Path == "/v1.0/robot/oToMessages/batchSend"
		if (!create && !stream && !preview) || (stream && r.Method != "PUT") || (!stream && r.Method != "POST") {
			t.Errorf("unexpected Card route %s %s", r.Method, r.URL.Path)
			http.Error(w, "unexpected route", 400)
			return
		}
		if r.Header.Get("Content-Type") != "application/json" {
			t.Error("missing JSON content type")
		}
		if r.URL.Path != "/session" && r.Header.Get("x-acs-dingtalk-access-token") != "fixture-access-token" {
			t.Error("wrong Card/preview access-token field")
		}
		var packet cardContractPacket
		if err := json.NewDecoder(r.Body).Decode(&packet); err != nil {
			t.Error(err)
			http.Error(w, "bad JSON", 400)
			return
		}
		f.mu.Lock()
		f.requests = append(f.requests, cardContractRequest{method: r.Method, path: r.URL.Path, packet: packet})
		f.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		failed := (create && failurePhase == "create") || (stream && failurePhase == "update" && !packet.Final) || (stream && failurePhase == "finalize" && packet.Final)
		if failed {
			w.WriteHeader(status)
			_, _ = w.Write([]byte(`{"code":"fixture-rejection"}`))
			return
		}
		if create {
			if shape == "flat" {
				_, _ = w.Write([]byte(`{"cardInstanceId":"server-instance","outTrackId":"server-track"}`))
			} else {
				_, _ = w.Write([]byte(`{"result":{"cardInstanceId":"server-instance","outTrackId":"server-track","deliverResults":[{"success":true}]}}`))
			}
			return
		}
		if stream {
			_, _ = w.Write([]byte(`{}`))
			return
		}
		if r.URL.Path == "/session" {
			_, _ = w.Write([]byte(`{"errcode":0}`))
		} else {
			_, _ = w.Write([]byte(`{"processQueryKey":"fixture-process"}`))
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
		allowed := r.URL.Scheme == "https" && ((r.URL.Host == "webhook.fixture.invalid" && r.URL.Path == "/session") || (r.URL.Host == "api.dingtalk.com" && (r.URL.Path == "/v1.0/card/instances/createAndDeliver" || r.URL.Path == "/v1.0/card/streaming" || r.URL.Path == "/v1.0/robot/groupMessages/send" || r.URL.Path == "/v1.0/robot/oToMessages/batchSend")))
		if !allowed {
			t.Errorf("unexpected Card destination %s %s", r.Method, r.URL.Host+r.URL.Path)
			return nil, fmt.Errorf("unexpected Card destination")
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
	f.platform = &Platform{robotCode: "robot-fixture", httpClient: client, accessToken: "fixture-access-token", tokenExpiry: time.Now().Add(time.Hour), cardTemplateID: "fixture-template.schema", cardTemplateKey: "answer", cardThrottleMs: 0}
	return f
}

// The driver advances the real timer installed by public Update, rather than
// sleeping for a negative observation window or calling flush directly.
func TestDingTalkCardQueuedUpdateControl(t *testing.T) {
	for _, group := range []bool{false, true} {
		t.Run(fmt.Sprintf("group_%t", group), func(t *testing.T) {
			f := newCardContractEndpoint(t, "nested", "", 0)
			f.platform.cardThrottleMs = int(time.Hour / time.Millisecond)
			f.platform.cardFinalPreviewMessage = true
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			card, err := f.platform.CreateStreamingCard(ctx, cardContractContext(group, "webhook"))
			if err != nil {
				t.Fatal(err)
			}
			c := card.(*aiCard)
			g := newCardContractGate(t, f, ctx, false)
			t.Cleanup(func() { retireCardContractTimer(c) })
			if err := card.Update(ctx, "seed"); err != nil {
				t.Fatal(err)
			}
			if err := card.Update(ctx, "queued"); err != nil {
				t.Fatal(err)
			}
			advanceCardContractTimer(t, c)
			for {
				select {
				case n := <-g.arrived:
					if n == 2 {
						goto flushed
					}
				case <-time.After(5 * time.Second):
					t.Fatal("uncanceled queued update never reached HTTP")
				}
			}
		flushed:
			if err := card.Finalize(ctx, "final"); err != nil {
				t.Fatal(err)
			}
			requests := f.snapshot()
			if len(requests) != 5 || card.Failed() {
				t.Fatalf("uncanceled lifecycle lost a request: %d", len(requests))
			}
			checkCardContractStream(t, requests[2], "queued", false)
			checkCardContractStream(t, requests[3], "final", true)
			checkCardContractPreview(t, requests[4], group, "webhook", "final")
		})
	}
}

func TestDingTalkCardCancellationContract(t *testing.T) {
	for _, group := range []bool{false, true} {
		for _, phase := range []string{"queued_update", "inflight_update", "finalize_wait", "finalize_wait_shared_context", "finalize_wait_hard_failure", "finalize_request"} {
			t.Run(fmt.Sprintf("group_%t/%s", group, phase), func(t *testing.T) {
				failure, status := "", 0
				if phase == "finalize_wait_hard_failure" {
					failure, status = "update", 403
				}
				f := newCardContractEndpoint(t, "nested", failure, status)
				f.platform.cardThrottleMs = int(time.Hour / time.Millisecond)
				f.platform.cardFinalPreviewMessage = true
				f.platform.httpClient.Timeout = 15 * time.Second
				ctx, cancel := context.WithCancel(context.Background())
				card, err := f.platform.CreateStreamingCard(context.Background(), cardContractContext(group, "webhook"))
				if err != nil {
					t.Fatal(err)
				}
				c := card.(*aiCard)
				g := newCardContractGate(t, f, ctx, phase != "queued_update")
				var running []<-chan struct{}
				start := func(call func() error) <-chan error {
					result, finished := make(chan error, 1), make(chan struct{})
					running = append(running, finished)
					go func() { defer close(finished); result <- call() }()
					return result
				}
				t.Cleanup(func() {
					retireCardContractTimer(c)
					cancel()
					g.unblock()
					for _, finished := range running {
						select {
						case <-finished:
						case <-time.After(5 * time.Second):
							t.Error("card call did not stop during cleanup")
						}
					}
					c.mu.Lock()
					select {
					case <-c.done:
					default:
						close(c.done)
					}
					c.mu.Unlock()
				})
				waitResult := func(result <-chan error, requireCanceled bool) {
					t.Helper()
					select {
					case err := <-result:
						if requireCanceled && !errors.Is(err, context.Canceled) {
							t.Fatalf("cancellation not returned: %v", err)
						}
						if !requireCanceled && err != nil && !errors.Is(err, context.Canceled) {
							t.Fatal(err)
						}
					case <-time.After(5 * time.Second):
						t.Fatal("canceled card call waited for the held response")
					}
				}
				switch phase {
				case "queued_update":
					if err := card.Update(ctx, "seed"); err != nil {
						t.Fatal(err)
					}
					if err := card.Update(ctx, "must disappear"); err != nil {
						t.Fatal(err)
					}
					cancel()
					advanceCardContractTimer(t, c)
				case "finalize_request":
					result := start(func() error { return card.Finalize(ctx, "final") })
					waitCardContractBoundary(t, g.entered)
					cancel()
					waitResult(result, true)
				default:
					updateCtx := context.Context(context.Background())
					if phase == "inflight_update" || phase == "finalize_wait_shared_context" {
						updateCtx = ctx
					}
					update := start(func() error { return card.Update(updateCtx, "seed") })
					waitCardContractBoundary(t, g.entered)
					if err := card.Update(context.Background(), "must disappear"); err != nil {
						t.Fatal(err)
					}
					if phase == "inflight_update" {
						cancel()
						waitResult(update, false)
					} else {
						observed := &cardContractObservedContext{Context: ctx, observed: make(chan struct{})}
						result := start(func() error { return card.Finalize(observed, "final") })
						// Done is queried only after Finalize has reached its wait
						// boundary; cancellation cannot race its initial Err check.
						waitCardContractBoundary(t, observed.observed)
						cancel()
						waitResult(result, true)
						g.unblock()
						waitResult(update, false)
					}
				}
				select {
				case <-c.done:
				case action := <-g.late:
					t.Fatalf("late request after cancellation: %s", action)
				case <-time.After(5 * time.Second):
					t.Fatal("canceled card retained pending work")
				}
				if !card.Failed() {
					t.Fatal("canceled card did not expose terminal failure")
				}
				if err := card.Update(context.Background(), "late update"); err != nil {
					t.Fatal(err)
				}
				if err := card.Finalize(context.Background(), "late final"); err != nil {
					t.Fatal(err)
				}
				if g.lateCount.Load() != 0 || g.attempts.Load() != 1 || len(f.snapshot()) != 2 {
					t.Fatalf("cancellation emitted a stream/preview/replay: attempts=%d late=%d wire=%d", g.attempts.Load(), g.lateCount.Load(), len(f.snapshot()))
				}
				c.mu.Lock()
				pending := c.timer != nil || c.pendingContent != ""
				c.mu.Unlock()
				if pending {
					t.Fatal("canceled card left a timer or queued content")
				}
			})
		}
	}
}

type cardContractObservedContext struct {
	context.Context
	observed chan struct{}
	once     sync.Once
}

func (c *cardContractObservedContext) Done() <-chan struct{} {
	c.once.Do(func() { close(c.observed) })
	return c.Context.Done()
}
func waitCardContractBoundary(t *testing.T, boundary <-chan struct{}) {
	t.Helper()
	select {
	case <-boundary:
	case <-time.After(5 * time.Second):
		t.Fatal("card did not reach the controlled context/HTTP boundary")
	}
}
func advanceCardContractTimer(t *testing.T, c *aiCard) {
	t.Helper()
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Reset(0)
		return
	}
	select {
	case <-c.done:
		return
	default:
		t.Fatal("public Update did not install a pending timer")
	}
}
func retireCardContractTimer(c *aiCard) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.pendingContent = ""
	if c.state != "finished" {
		c.state = "failed"
	}
}

type cardContractGate struct {
	entered, release             chan struct{}
	arrived                      chan int32
	late                         chan string
	once                         sync.Once
	attempts, streams, lateCount atomic.Int32
}

func (g *cardContractGate) unblock() { g.once.Do(func() { close(g.release) }) }
func newCardContractGate(t *testing.T, f *cardContractEndpoint, monitor context.Context, holdFirst bool) *cardContractGate {
	t.Helper()
	g := &cardContractGate{entered: make(chan struct{}), release: make(chan struct{}), arrived: make(chan int32, 8), late: make(chan string, 8)}
	transport := f.platform.httpClient.Transport
	f.platform.httpClient.Transport = roundTripFunc(func(r *http.Request) (*http.Response, error) {
		g.attempts.Add(1)
		if monitor.Err() != nil {
			g.lateCount.Add(1)
			select {
			case g.late <- r.Method + " " + r.URL.Path:
			default:
			}
			return nil, monitor.Err()
		}
		resp, err := transport.RoundTrip(r)
		if err != nil {
			return nil, err
		}
		if r.URL.Path == "/v1.0/card/streaming" {
			n := g.streams.Add(1)
			g.arrived <- n
			if n == 1 {
				close(g.entered)
				if holdFirst {
					select {
					case <-r.Context().Done():
						_ = resp.Body.Close()
						return nil, r.Context().Err()
					case <-g.release:
					}
				}
			}
		}
		return resp, nil
	})
	t.Cleanup(g.unblock)
	return g
}
