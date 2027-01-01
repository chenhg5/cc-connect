package core

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type providerSnapshotGateAgent struct {
	apiModelTestAgent
	providerReads atomic.Int32
	snapshotTaken chan struct{}
	resumeSwitch  chan struct{}
}

func (a *providerSnapshotGateAgent) GetActiveProvider() *ProviderConfig {
	active := a.apiModelTestAgent.GetActiveProvider()
	// The first lookup is part of the provider switch under modelMu. Pause
	// the next lookup after it has captured the old provider configuration.
	if a.providerReads.Add(1) == 2 {
		close(a.snapshotTaken)
		<-a.resumeSwitch
	}
	return active
}

func TestSwitchProvider_PreservesConcurrentRuntimeModelUpdate(t *testing.T) {
	p := &stubPlatformEngine{n: "plain"}
	a := &providerSnapshotGateAgent{
		apiModelTestAgent: apiModelTestAgent{
			model:          "model-a",
			activeProvider: "prov-a",
			providers: []ProviderConfig{
				{Name: "prov-a", Model: "model-a"},
				{Name: "prov-b", Model: "model-b"},
			},
		},
		snapshotTaken: make(chan struct{}),
		resumeSwitch:  make(chan struct{}),
	}
	e := NewEngine("test", a, []Platform{p}, "", LangEnglish)
	a.providerReads.Store(0)
	release := sync.OnceFunc(func() { close(a.resumeSwitch) })
	defer release()

	switchDone := make(chan struct{})
	go func() {
		defer close(switchDone)
		e.cmdProvider(p, &Message{SessionKey: "test:switch", ReplyCtx: "ctx"}, []string{"switch", "prov-b"})
	}()

	select {
	case <-a.snapshotTaken:
	case <-switchDone:
		// A switch that completes without the second lookup needs no gate.
		release()
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for provider switch or its second lookup")
	}

	updateDone := make(chan error, 1)
	go func() {
		model := "model-a"
		_, _, err := e.SetRuntimeModelAndEffort(&model, nil)
		updateDone <- err
	}()
	select {
	case err := <-updateDone:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out updating the runtime model")
	}
	release()
	select {
	case <-switchDone:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out completing the provider switch")
	}

	key := "test:launch"
	if _, err := e.startRelayAgentSession(e.ctx, a, e.sessions.GetOrCreateActive(key), e.sessions, key); err != nil {
		t.Fatal(err)
	}
	launches := a.recordedLaunches()
	if len(launches) != 1 {
		t.Fatalf("recorded %d launches, want 1", len(launches))
	}
	launch := launches[0]
	if launch.activeProvider != "prov-b" || launch.providerModel != "model-a" || launch.rawModel != "model-a" {
		t.Fatalf("launch caught provider/model mismatch: activeProvider=%q providerModel=%q rawModel=%q",
			launch.activeProvider, launch.providerModel, launch.rawModel)
	}
}
