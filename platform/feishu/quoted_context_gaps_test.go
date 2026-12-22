package feishu

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
)

// newQuotedGapPlatform points both the Feishu API client and the chunked
// resource downloader at one stub server. All fixtures below are synthetic.
func newQuotedGapPlatform(t *testing.T, srv *httptest.Server) *Platform {
	t.Helper()
	p := newTestPlatformForDownload(srv.URL, 8*1024*1024, 512*1024*1024)
	p.client = lark.NewClient("test-quote-gap", "unused",
		lark.WithOpenBaseUrl(srv.URL), lark.WithHttpClient(srv.Client()))
	return p
}

func quotedGapItem(id, parent, msgType, content string) map[string]any {
	return map[string]any{
		"message_id": id,
		"parent_id":  parent,
		"msg_type":   msgType,
		"sender":     map[string]any{"id": "cli_stub_bot", "sender_type": "app"},
		"body":       map[string]any{"content": content},
	}
}

// A readable parent whose older ancestors cannot be read must keep the part
// that was read and say that the rest is missing.
func TestQuotedPartialChainIsMarked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case strings.Contains(r.URL.Path, "tenant_access_token"):
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "XXXXXXXXXXXXXXXX"})
		case r.URL.Path == "/open-apis/im/v1/messages/om_parent":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": []any{
				quotedGapItem("om_parent", "om_grand", "text", `{"text":"direct parent text"}`),
			}}})
		case r.URL.Path == "/open-apis/im/v1/messages/om_grand":
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 230002, "msg": "no permission"})
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := newQuotedGapPlatform(t, srv)
	quoted := p.fetchQuotedMessage(context.Background(), "om_parent")
	if !strings.Contains(quoted.text, "direct parent text") {
		t.Fatalf("quoted text = %q, want the readable parent kept", quoted.text)
	}
	if !strings.Contains(strings.ToLower(quoted.text), "unavailable") {
		t.Fatalf("quoted text = %q, want an explicit unavailable indication for the unreadable ancestor", quoted.text)
	}
}

// A quoted image whose bytes cannot be downloaded must not be presented as a
// plain image placeholder, which reads as if the image were attached.
func TestQuotedImageDownloadFailureIsMarked(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "tenant_access_token"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "XXXXXXXXXXXXXXXX"})
		case r.URL.Path == "/open-apis/im/v1/messages/om_parent":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": []any{
				quotedGapItem("om_parent", "", "image", `{"image_key":"img_quote"}`),
			}}})
		case strings.Contains(r.URL.Path, "/resources/img_quote"):
			w.WriteHeader(http.StatusInternalServerError)
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := newQuotedGapPlatform(t, srv)
	msg := p.fetchSingleMessage(context.Background(), "om_parent")
	if msg == nil {
		t.Fatal("quoted image message was dropped")
	}
	if len(msg.images) != 0 {
		t.Fatalf("quoted images = %d, want none", len(msg.images))
	}
	if !strings.Contains(strings.ToLower(msg.text), "unavailable") {
		t.Fatalf("quoted text = %q, want an explicit unavailable indication", msg.text)
	}
}

// Control: a quoted image that downloads keeps the existing placeholder and
// the attachment bytes.
func TestQuotedImageDownloadSuccessKeepsPlaceholder(t *testing.T) {
	imageData := []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.Contains(r.URL.Path, "tenant_access_token"):
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "expire": 7200, "tenant_access_token": "XXXXXXXXXXXXXXXX"})
		case r.URL.Path == "/open-apis/im/v1/messages/om_parent":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"code": 0, "data": map[string]any{"items": []any{
				quotedGapItem("om_parent", "", "image", `{"image_key":"img_quote"}`),
			}}})
		case strings.Contains(r.URL.Path, "/resources/img_quote"):
			w.Header().Set("Content-Type", "image/png")
			if _, err := w.Write(imageData); err != nil {
				t.Errorf("write image: %v", err)
			}
		default:
			t.Errorf("unexpected request: %s", r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	defer srv.Close()

	p := newQuotedGapPlatform(t, srv)
	msg := p.fetchSingleMessage(context.Background(), "om_parent")
	if msg == nil {
		t.Fatal("quoted image message was dropped")
	}
	if msg.text != "[image]" {
		t.Fatalf("quoted text = %q, want %q", msg.text, "[image]")
	}
	if len(msg.images) != 1 || string(msg.images[0].Data) != string(imageData) {
		t.Fatalf("quoted images = %+v, want the downloaded bytes", msg.images)
	}
}

// Card text nested in a column set must be extracted, in both the flat and
// the property-wrapped column shapes.
func TestQuotedCardColumnSetText(t *testing.T) {
	cases := []struct {
		name, card string
		want       []string
	}{
		{
			name: "flat_columns",
			card: `{"schema":"2.0","body":{"elements":[{"tag":"column_set","columns":[` +
				`{"tag":"column","elements":[{"tag":"markdown","content":"left column text"}]},` +
				`{"tag":"column","elements":[{"tag":"markdown","content":"right column text"}]}]}]}}`,
			want: []string{"left column text", "right column text"},
		},
		{
			name: "property_columns",
			card: `{"body":{"property":{"elements":[{"tag":"column_set","property":{"columns":[` +
				`{"tag":"column","elements":[{"tag":"div","text":{"tag":"plain_text","content":"nested column text"}}]}]}}]}}}`,
			want: []string{"nested column text"},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := extractInteractiveCardText(tc.card)
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Fatalf("card text = %q, want it to contain %q", got, want)
				}
			}
		})
	}
}
