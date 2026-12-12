package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/slack-go/slack"
)

func TestBuildEquationSheetTex_SanitizesUnsafeCommands(t *testing.T) {
	tex, err := buildEquationSheetTex([]string{
		`E = mc^2`,
		`\begin{align*} a &= b \\ c &= d \end{align*}`,
	}, 5)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if strings.Count(tex, `\begin{equation}`) != 2 || !strings.Contains(tex, `\begin{aligned}`) || !strings.Contains(tex, `\setcounter{equation}{4}`) {
		t.Fatalf("unexpected TeX layout:\n%s", tex)
	}

	for _, bad := range []string{
		`\immediate\write18{id}`,
		`\input{/etc/passwd}`,
		`\catcode0=12`,
		`\usepackage{evil}`,
	} {
		if _, err := buildEquationSheetTex([]string{bad}, 1); err == nil {
			t.Fatalf("expected error for unsafe TeX %q", bad)
		}
	}
}

func TestFinalize_UploadsEquationPNGAndFallsBackOnError(t *testing.T) {
	var (
		mu             sync.Mutex
		postedTexts    []string
		uploadedCalled bool
		completedFile  string
	)
	var srvURL string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/chat.postMessage":
			_ = r.ParseForm()
			mu.Lock()
			postedTexts = append(postedTexts, r.FormValue("text"))
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "channel": "C1", "ts": "1700.100"})
		case "/files.getUploadURLExternal":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":         true,
				"upload_url": srvURL + "/upload-target",
				"file_id":    "F123",
			})
		case "/upload-target":
			mu.Lock()
			uploadedCalled = true
			mu.Unlock()
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("OK"))
		case "/files.completeUploadExternal":
			_ = r.ParseForm()
			mu.Lock()
			completedFile = r.FormValue("files")
			mu.Unlock()
			_ = json.NewEncoder(w).Encode(map[string]any{
				"ok":    true,
				"files": []map[string]any{{"id": "F123", "title": "Equations"}},
			})
		default:
			t.Fatalf("unexpected Slack path %q", r.URL.Path)
		}
	}))
	defer srv.Close()
	srvURL = srv.URL

	fakePNG := []byte("\x89PNG\r\n\x1a\nfake-png-bytes")
	p := &Platform{
		client:            slack.New("xoxb-test", slack.OptionAPIURL(srv.URL+"/")),
		renderLatexImages: true,
		latexRenderer: func(_ context.Context, blocks []string) ([][]byte, error) {
			if len(blocks) != 1 {
				t.Fatalf("blocks = %d, want 1", len(blocks))
			}
			return [][]byte{fakePNG}, nil
		},
	}

	card := &slackStreamingCard{
		platform: p,
		rc:       replyContext{channel: "C1", timestamp: "1700.001"},
		client:   p.client,
		channel:  "C1",
		threadTS: "1700.001",
	}
	err := card.Finalize(context.Background(), "Inline $\\alpha_i$ and block:\n$$\n\\frac{a}{b}\n$$")
	if err != nil {
		t.Fatalf("Finalize error: %v", err)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(postedTexts) != 1 || !strings.Contains(postedTexts[0], "αᵢ") || !strings.Contains(postedTexts[0], "*(Eq. 1)* `\\frac{a}{b}`") {
		t.Fatalf("unexpected posted text: %#v", postedTexts)
	}
	if !uploadedCalled || !strings.Contains(completedFile, "F123") {
		t.Fatalf("expected equation PNG upload: uploaded=%v completed=%q", uploadedCalled, completedFile)
	}

	// Verify renderer error falls back cleanly to Unicode text without broken *(Eq. 1)*.
	p.latexRenderer = func(_ context.Context, _ []string) ([][]byte, error) {
		return nil, errors.New("syntax error")
	}
	fallback, sheets := p.prepareSlackMathMessage(context.Background(), "Result:\n$$\n\\frac{a}{b}\n$$")
	if len(sheets) != 0 || strings.Contains(fallback, "*(Eq. 1)*") || !strings.Contains(fallback, "a/b") {
		t.Fatalf("expected Unicode fallback on render failure: text=%q sheets=%d", fallback, len(sheets))
	}
}

func TestRenderLatexBlocksPNG_RealTeXIfInstalled(t *testing.T) {
	if _, _, ok := latexToolPaths(); !ok {
		t.Skip("latex/dvipng not installed on this runner")
	}
	sheets, err := renderLatexBlocksPNG(context.Background(), []string{
		`\mathcal{L}(\theta) = \frac{1}{N}\sum_{i=1}^N \ell(f_\theta(x_i), y_i)`,
		`\begin{align*} \nabla_\theta J(\theta) &= 0 \end{align*}`,
		`E = mc^2`,
		`A^\top P + PA + Q = 0`,
		`M(q)\ddot{q} + g(q) = \tau`,
	})
	if err != nil {
		t.Fatalf("real latex+dvipng render failed: %v", err)
	}
	if len(sheets) != 2 {
		t.Fatalf("expected 5 equations to split into 2 landscape sheets (4+1), got %d", len(sheets))
	}
	for i, png := range sheets {
		if !bytes.HasPrefix(png, []byte("\x89PNG\r\n\x1a\n")) || len(png) < 500 {
			t.Fatalf("invalid PNG output for sheet %d: len=%d", i+1, len(png))
		}
	}
}
