// Package imaction supplies in-memory collaborators for adapter action journeys.
// It never starts a provider or authenticates to a real messaging service.
package imaction

import (
	"context"
	"errors"
	"reflect"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

// Agent records effects, including duplicate writes that a final-state check misses.
type Agent struct {
	mu       sync.Mutex
	model    string
	selected []string
	starts   atomic.Int32
}

func (*Agent) Name() string { return "contract-agent" }
func (a *Agent) StartSession(context.Context, string) (core.AgentSession, error) {
	a.starts.Add(1)
	return nil, errors.New("action contract unexpectedly started an agent")
}
func (*Agent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) { return nil, nil }
func (*Agent) Stop() error                                                   { return nil }
func (a *Agent) SetModel(s string) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.model = s
	a.selected = append(a.selected, s)
}
func (a *Agent) GetModel() string {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.model == "" {
		return "contract-model-a"
	}
	return a.model
}
func (*Agent) AvailableModels(context.Context) []core.ModelOption {
	return []core.ModelOption{{Name: "contract-model-a", Alias: "Fast"}, {Name: "contract-model-b", Alias: "Deep"}}
}
func (a *Agent) Check(t *testing.T, want []string) {
	t.Helper()
	a.mu.Lock()
	defer a.mu.Unlock()
	expected := ""
	if len(want) > 0 {
		expected = want[len(want)-1]
	}
	if !reflect.DeepEqual(a.selected, want) || a.model != expected || a.starts.Load() != 0 {
		t.Fatalf("action sequence=%v model=%q starts=%d want=%v", a.selected, a.model, a.starts.Load(), want)
	}
}

// Harness uses adapter receive entry points and the real public Engine boundary.
// Dispatch is synchronous for the text commands covered here; no AgentSession exists.
type Harness struct {
	Agent          *Agent
	Dispatch       func(actor, command string)
	Bodies         func() []string
	Check          func(t *testing.T, actors, replyActors []string)
	FailureReplies int
	MissingDropped bool
}

func Engine(t *testing.T, p core.Platform, a *Agent, lang core.Language) *core.Engine {
	t.Helper()
	e := core.NewEngine("action-contract", a, []core.Platform{p}, "", lang)
	roles := core.NewUserRoleManager()
	roles.Configure("viewer", []core.RoleInput{{Name: "owner", UserIDs: []string{"owner"}}, {Name: "viewer", DisabledCommands: []string{"model"}}})
	e.SetUserRoles(roles)
	t.Cleanup(func() { _ = e.Stop() })
	return e
}
func (h *Harness) command(t *testing.T, actor, command string) string {
	t.Helper()
	before := len(h.Bodies())
	h.Dispatch(actor, command)
	b := h.Bodies()
	if len(b) != before+1 {
		t.Fatalf("command replies=%d want=%d", len(b), before+1)
	}
	return b[len(b)-1]
}

// Run checks text-action semantics, independently of each platform's payload shape.
func Run(t *testing.T, scopes []string, newHarness func(*testing.T, string, core.Language, string) *Harness) {
	for _, scope := range scopes {
		for _, lang := range []core.Language{core.LangEnglish, core.LangChinese} {
			t.Run("journey/"+scope+"/"+string(lang), func(t *testing.T) {
				h := newHarness(t, scope, lang, "")
				menu := h.command(t, "owner", "/model")
				if !strings.Contains(menu, "2. Deep - contract-model-b") || strings.Contains(menu, "cmd:") {
					t.Fatal("model menu lost target or leaked callback internals")
				}
				hint := regexp.MustCompile(`(/model switch <[^>\n]+>)`).FindStringSubmatch(menu)
				if len(hint) != 2 {
					t.Fatal("missing copyable switch action")
				}
				command := regexp.MustCompile(`<[^>]+>`).ReplaceAllString(hint[1], "2")
				selected := h.command(t, "owner", command)
				if !strings.Contains(selected, "contract-model-b") {
					t.Fatal("confirmation lost actual target")
				}
				h.Agent.Check(t, []string{"contract-model-b"})
				denied := h.command(t, "viewer", "/model switch 1")
				reason := "disabled"
				if lang == core.LangChinese {
					reason = "禁用"
				}
				if !strings.Contains(denied, reason) || strings.Contains(denied, "contract-model-a") {
					t.Fatal("restricted actor did not receive policy denial")
				}
				h.Agent.Check(t, []string{"contract-model-b"})
				current := h.command(t, "owner", "/model")
				currentLabel := "Current model: "
				if lang == core.LangChinese {
					currentLabel = "当前模型: "
				}
				if !strings.Contains(current, currentLabel+"contract-model-b") {
					t.Fatal("readback lost committed selection")
				}
				h.Agent.Check(t, []string{"contract-model-b"})
				h.Check(t, []string{"owner", "owner", "viewer", "owner"}, []string{"owner", "owner", "viewer", "owner"})
			})
		}
		t.Run("missing_actor/"+scope, func(t *testing.T) {
			h := newHarness(t, scope, core.LangEnglish, "")
			h.Dispatch("", "/model switch 2")
			h.Agent.Check(t, nil)
			if h.MissingDropped {
				h.Check(t, nil, nil)
			} else {
				b := h.Bodies()
				if len(b) != 1 || !strings.Contains(b[0], "disabled") {
					t.Fatal("configured missing actor policy was bypassed")
				}
				h.Check(t, []string{""}, []string{""})
			}
		})
		for _, failure := range []string{"api", "http", "rate", "transport"} {
			t.Run("failed_confirmation/"+scope+"/"+failure, func(t *testing.T) {
				h := newHarness(t, scope, core.LangEnglish, failure)
				h.Dispatch("owner", "/model switch 2")
				h.Agent.Check(t, []string{"contract-model-b"})
				if len(h.Bodies()) != h.FailureReplies {
					t.Fatal("failed confirmation changed request/notice count")
				}
				current := h.command(t, "owner", "/model")
				if !strings.Contains(current, "Current model: contract-model-b") {
					t.Fatal("confirmation failure lost committed action")
				}
				h.Agent.Check(t, []string{"contract-model-b"})
				replies := make([]string, h.FailureReplies+1)
				for i := range replies {
					replies[i] = "owner"
				}
				h.Check(t, []string{"owner", "owner"}, replies)
				if h.FailureReplies == 2 && !strings.Contains(h.Bodies()[0], "contract-model-b") {
					t.Fatal("failed confirmation body lost target")
				}
			})
		}
	}
}
