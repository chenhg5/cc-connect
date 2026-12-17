package core

import (
	"testing"
	"time"
)

type modelListTimeoutTestAgent struct {
	Agent
	timeout time.Duration
}

func (a modelListTimeoutTestAgent) ModelListTimeout() time.Duration { return a.timeout }

func TestModelListTimeoutFor(t *testing.T) {
	tests := []struct {
		name     string
		agent    Agent
		fallback time.Duration
		want     time.Duration
	}{
		{name: "plain agent keeps fallback", agent: modelListTimeoutTestAgent{}, fallback: 3 * time.Second, want: 3 * time.Second},
		{name: "agent override wins", agent: modelListTimeoutTestAgent{timeout: 20 * time.Second}, fallback: 3 * time.Second, want: 20 * time.Second},
		{name: "zero override keeps fallback", agent: modelListTimeoutTestAgent{timeout: 0}, fallback: 10 * time.Second, want: 10 * time.Second},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := modelListTimeoutFor(tt.agent, tt.fallback); got != tt.want {
				t.Fatalf("modelListTimeoutFor() = %v, want %v", got, tt.want)
			}
		})
	}
}
