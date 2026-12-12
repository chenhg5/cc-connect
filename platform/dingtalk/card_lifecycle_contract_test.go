package dingtalk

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
