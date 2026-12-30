package dingtalk

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func TestOfficialCardFlowStatus(t *testing.T) {
	var steps []string
	p := &Platform{
		accessToken: "test", tokenExpiry: time.Now().Add(time.Hour), robotCode: "mock",
		cardTemplateID: "02fcf2f4-5e02-4a85-b672-46d1f715543e.schema", cardTemplateKey: "msgContent",
	}
	var track string
	p.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
		var msg struct {
			CardData                 struct{ CardParamMap map[string]string }
			CardUpdateOptions        struct{ UpdateCardDataByKey bool }
			OutTrackID, Key, Content string
			IsFinalize               bool
		}
		if err := json.NewDecoder(req.Body).Decode(&msg); err != nil {
			t.Fatal(err)
		}
		m := msg.CardData.CardParamMap
		if track == "" {
			track = msg.OutTrackID
		}
		if track == "" || track != msg.OutTrackID {
			t.Fatalf("unexpected card tracking ID %q", msg.OutTrackID)
		}
		switch req.Method + " " + req.URL.Path {
		case "PUT /v1.0/card/streaming":
			if msg.Key != "msgContent" {
				t.Fatal(msg.Key)
			}
			if msg.IsFinalize {
				steps = append(steps, "end "+msg.Content)
			} else {
				steps = append(steps, "update "+msg.Content)
			}
		case "PUT /v1.0/card/instances":
			if !msg.CardUpdateOptions.UpdateCardDataByKey {
				t.Fatal("state change would replace unrelated card data")
			}
			steps = append(steps, m["flowStatus"]+" "+m["msgContent"])
		case "POST /v1.0/card/instances/createAndDeliver":
			steps = append(steps, m["flowStatus"]+" "+m["msgContent"])
		default:
			t.Fatalf("unexpected request %s %s", req.Method, req.URL.Path)
		}
		return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"success":true,"result":{}}`))}, nil
	})}
	ctx := context.Background()
	card, err := p.createAICard(ctx, replyContext{senderStaffId: "demo"})
	if err != nil {
		t.Fatal(err)
	}
	if err = card.Update(ctx, "一"); err != nil {
		t.Fatal(err)
	}
	if err = card.Update(ctx, "一二"); err != nil {
		t.Fatal(err)
	}
	if err = card.Finalize(ctx, "一二三"); err != nil {
		t.Fatal(err)
	}
	if err = card.Update(ctx, "ignored"); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(steps, ","); got != "1 ,2 一,update 一,update 一二,end 一二三,3 一二三" {
		t.Fatal(got)
	}
}

func TestOfficialCardTemplateDefaults(t *testing.T) {
	for _, tc := range []struct {
		template, key, want string
		previews            bool
	}{
		{aiTemplateID, "", "msgContent", true},
		{aiTemplateID, "custom", "custom", false},
		{"other.schema", "", "content", false},
		{"other.schema", "msgContent", "msgContent", false},
	} {
		p, err := New(map[string]any{
			"client_id": "cid", "client_secret": "secret",
			"card_template_id": tc.template, "card_template_key": tc.key,
		})
		if err != nil {
			t.Fatal(err)
		}
		plat := p.(*Platform)
		if plat.cardTemplateKey != tc.want || plat.WantsCardPreviews() != tc.previews {
			t.Fatalf("template %q key %q got %q, previews=%t", tc.template, tc.key, plat.cardTemplateKey, plat.WantsCardPreviews())
		}
	}
}

func TestOfficialCardFinalizeWithoutPreview(t *testing.T) {
	for _, tc := range []struct {
		name, response string
		status         int
		failed         bool
	}{
		{"success", `{"success":true,"result":true}`, 200, false},
		{"rejected", `{"success":false}`, 200, true},
		{"forbidden", `{}`, 403, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p := &Platform{accessToken: "test", tokenExpiry: time.Now().Add(time.Hour), cardTemplateID: aiTemplateID, cardTemplateKey: "msgContent"}
			var paths []string
			p.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
				paths = append(paths, req.URL.Path)
				code, body := 200, `{"success":true}`
				if req.URL.Path == "/v1.0/card/instances" {
					code, body = tc.status, tc.response
				}
				return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body))}, nil
			})}
			card := &aiCard{platform: p, outTrackId: "test", templateKey: "msgContent", state: "processing"}
			err := card.Finalize(context.Background(), "answer")
			if (err != nil) != tc.failed || card.Failed() != tc.failed || p.isCardDegraded() != (tc.status == 403) {
				t.Fatalf("finalize error %v, failed=%t, degraded=%t", err, card.Failed(), p.isCardDegraded())
			}
			if got := strings.Join(paths, ","); got != "/v1.0/card/streaming,/v1.0/card/instances" {
				t.Fatalf("unexpected calls %q", got)
			}
		})
	}
}

func TestOfficialCardCancellationStopsNextWrite(t *testing.T) {
	for _, finalize := range []bool{false, true} {
		ctx, cancel := context.WithCancel(context.Background())
		p := &Platform{accessToken: "test", tokenExpiry: time.Now().Add(time.Hour), cardTemplateID: aiTemplateID, cardTemplateKey: "msgContent"}
		var paths []string
		p.httpClient = &http.Client{Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			paths = append(paths, req.URL.Path)
			cancel()
			return &http.Response{StatusCode: 200, Body: io.NopCloser(strings.NewReader(`{"success":true}`))}, nil
		})}
		card := &aiCard{platform: p, outTrackId: "test", templateKey: "msgContent", state: "processing"}
		want := "/v1.0/card/instances"
		if finalize {
			want = "/v1.0/card/streaming"
			_ = card.Finalize(ctx, "final")
		} else {
			_ = card.Update(ctx, "draft")
		}
		cancel()
		if !card.Failed() || strings.Join(paths, ",") != want {
			t.Fatalf("finalize=%t, failed=%t, requests %v", finalize, card.Failed(), paths)
		}
	}
}
