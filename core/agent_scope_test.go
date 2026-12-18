package core

import "testing"

func uint64Ptr(v uint64) *uint64 { return &v }

func TestClassifyScope(t *testing.T) {
	cases := []struct {
		name  string
		state ScopeState
		want  ScopeStatus
	}{
		{
			name: "oom-kill result always wins",
			state: ScopeState{
				LoadState:   "loaded",
				ActiveState: "failed",
				Result:      "oom-kill",
				OOMKills:    uint64Ptr(1),
				Populated:   boolPtr(false),
			},
			want: ScopeStatusOOMKilled,
		},
		{
			name: "oom-kill result wins even if activeState still deactivating",
			state: ScopeState{
				LoadState:   "loaded",
				ActiveState: "deactivating",
				Result:      "oom-kill",
			},
			want: ScopeStatusOOMKilled,
		},
		{
			name: "not-found load state is gone",
			state: ScopeState{
				LoadState:   "not-found",
				ActiveState: "inactive",
				Result:      "success",
			},
			want: ScopeStatusGone,
		},
		{
			name: "inactive active state is gone",
			state: ScopeState{
				LoadState:   "loaded",
				ActiveState: "inactive",
			},
			want: ScopeStatusGone,
		},
		{
			name: "failed non-oom is gone",
			state: ScopeState{
				LoadState:   "loaded",
				ActiveState: "failed",
				Result:      "exit-code",
			},
			want: ScopeStatusGone,
		},
		{
			name: "deactivating is stopping",
			state: ScopeState{
				LoadState:   "loaded",
				ActiveState: "deactivating",
				Populated:   boolPtr(true),
			},
			want: ScopeStatusStopping,
		},
		{
			name: "active with oom_kill event stays stopping until result settles",
			state: ScopeState{
				LoadState:   "loaded",
				ActiveState: "active",
				OOMKills:    uint64Ptr(1),
				Populated:   boolPtr(true),
			},
			want: ScopeStatusStopping,
		},
		{
			name: "active but unpopulated remains stopping",
			state: ScopeState{
				LoadState:   "loaded",
				ActiveState: "active",
				Populated:   boolPtr(false),
			},
			want: ScopeStatusStopping,
		},
		{
			name: "loaded active populated zero oom is running",
			state: ScopeState{
				LoadState:   "loaded",
				ActiveState: "active",
				OOMKills:    uint64Ptr(0),
				Populated:   boolPtr(true),
			},
			want: ScopeStatusRunning,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := ClassifyScope(tc.state); got != tc.want {
				t.Fatalf("ClassifyScope(%+v) = %q, want %q", tc.state, got, tc.want)
			}
		})
	}
}

func TestFallbackScopeManagerRefusesNonEmptyScopeUnit(t *testing.T) {
	mgr := newFallbackScopeManager()
	if err := mgr.StopScope(""); err != nil {
		t.Fatalf("empty unit StopScope should return nil, got %v", err)
	}
	if err := mgr.KillScope(""); err != nil {
		t.Fatalf("empty unit KillScope should return nil, got %v", err)
	}
	if err := mgr.StopScope("cc-connect-orphan.scope"); err == nil {
		t.Fatalf("fallbackScopeManager.StopScope must return error for non-empty scope unit")
	}
	if err := mgr.KillScope("cc-connect-orphan.scope"); err == nil {
		t.Fatalf("fallbackScopeManager.KillScope must return error for non-empty scope unit")
	}
}
