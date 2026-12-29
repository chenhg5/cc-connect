package core

import (
	"strings"
	"testing"
)

func TestSessionPickerScope_ReferencesCannotCrossStoresOrGenerations(t *testing.T) {
	a, b := NewSessionManager(""), NewSessionManager("")
	candidates := []AgentSessionInfo{{ID: localSessionPrefix + "s1"}, {ID: "s1"}, {ID: "1"}}
	for _, candidate := range candidates {
		query := sessionPickerQuery(a, candidate.ID)
		selected, explicit := matchSessionPicker(candidates, a, query)
		if !explicit || selected == nil || selected.ID != candidate.ID {
			t.Fatalf("original store: %q resolved to %+v", query, selected)
		}
		if selected, explicit := matchSessionPicker(candidates, b, query); !explicit || selected != nil {
			t.Fatalf("reference crossed stores: %+v", selected)
		}
		a.invalidatePickerScope()
		if selected, _ := matchSessionPicker(candidates, a, query); selected != nil {
			t.Fatal("reference survived a working-directory generation change")
		}
	}
}

func TestSessionPickerScope_CallbackBudgetAndExactTargets(t *testing.T) {
	sm := NewSessionManager("")
	id := strings.Repeat("长ID", 100)
	query := sessionPickerQuery(sm, id)
	if len("act:/switch "+query) > 64 || len("cmd:/switch "+query) > 64 {
		t.Fatalf("callback too long: %d", len("act:/switch "+query))
	}
	if selected, _ := matchSessionPicker([]AgentSessionInfo{{ID: id + "-new"}}, sm, query); selected != nil {
		t.Fatal("missing target fell back to a different ID")
	}
	if selected, _ := matchSessionPicker([]AgentSessionInfo{{ID: id}}, sm, query); selected == nil {
		t.Fatal("long ID cannot be selected")
	}
}

func TestSessionPickerScope_DirChangeExpiresChoices(t *testing.T) {
	agent := &stubWorkDirAgent{workDir: t.TempDir()}
	e := NewEngine("test", agent, nil, "", LangEnglish)
	t.Cleanup(func() { _ = e.Stop() })
	const key = "test:user"
	local := e.sessions.NewSession(key, "draft")
	candidate := AgentSessionInfo{ID: localSessionPrefix + local.ID}
	for _, args := range [][]string{{t.TempDir()}, {"reset"}} {
		query := sessionPickerQuery(e.sessions, candidate.ID)
		if errMsg, _ := e.dirApply(agent, e.sessions, key, key, args); errMsg != "" {
			t.Fatal(errMsg)
		}
		if selected := e.matchSession([]AgentSessionInfo{candidate}, e.sessions, query); selected != nil {
			t.Fatalf("old directory choice stayed valid after %v", args)
		}
	}
}

func TestSessionPickerScope_PreservesOrdinaryIDPrefixedNames(t *testing.T) {
	e := newTestEngine()
	e.sessions.SetSessionName("old-task", "id:my draft")
	candidate := []AgentSessionInfo{{ID: "old-task"}}
	if got := e.matchSession(candidate, e.sessions, "id:my draft"); got == nil || got.ID != "old-task" {
		t.Fatalf("ordinary custom name changed meaning: %+v", got)
	}
}

func TestSessionPickerScope_SurvivesStoreRecreation(t *testing.T) {
	path := t.TempDir() + "/sessions.json"
	a := NewSessionManager(path)
	candidates := []AgentSessionInfo{{ID: "s1"}, {ID: localSessionPrefix + "s2"}}
	query := sessionPickerQuery(a, candidates[0].ID)

	// Simulate idle workspace reaping: the manager is discarded and rebuilt
	// from the same store file before any other state change is saved.
	b := NewSessionManager(path)
	selected, explicit := matchSessionPicker(candidates, b, query)
	if !explicit || selected == nil || selected.ID != "s1" {
		t.Fatalf("card from before store recreation resolved to %+v (explicit=%v)", selected, explicit)
	}
	// The rebuilt manager keeps using the persisted scope for new cards.
	if got := sessionPickerQuery(b, candidates[1].ID); got == query {
		t.Fatal("different targets must not share a picker reference")
	}
	if selected, _ := matchSessionPicker(candidates, b, sessionPickerQuery(b, candidates[1].ID)); selected == nil || selected.ID != candidates[1].ID {
		t.Fatalf("new card after recreation resolved to %+v", selected)
	}
}

func TestSessionPickerScope_DirChangeRotatesPersistedScope(t *testing.T) {
	path := t.TempDir() + "/sessions.json"
	a := NewSessionManager(path)
	candidates := []AgentSessionInfo{{ID: "s1"}}
	query := sessionPickerQuery(a, candidates[0].ID)

	a.invalidatePickerScope()
	if selected, _ := matchSessionPicker(candidates, a, query); selected != nil {
		t.Fatal("reference survived a working-directory generation change")
	}
	b := NewSessionManager(path)
	if selected, _ := matchSessionPicker(candidates, b, query); selected != nil {
		t.Fatal("reference survived a working-directory change across store recreation")
	}
}

func TestSessionPickerScope_StoreWithoutPickerRejectsForeignReferences(t *testing.T) {
	path := t.TempDir() + "/sessions.json"
	a := NewSessionManager(path)
	candidates := []AgentSessionInfo{{ID: "s1"}}
	query := sessionPickerQuery(a, "s1")

	// A fresh store that never showed a picker must not mint a scope just to
	// compare against an incoming reference.
	b := NewSessionManager("")
	if selected, explicit := matchSessionPicker(candidates, b, query); !explicit || selected != nil {
		t.Fatalf("reference resolved in unrelated store: %+v (explicit=%v)", selected, explicit)
	}
}
