package core

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

type hookTestTransport func(*http.Request) (*http.Response, error)

func (f hookTestTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestHookHTTPContext(t *testing.T) {
	for _, tc := range []struct {
		name        string
		async       bool
		cancelOwner bool
		timeout     int
	}{
		{name: "completed", timeout: 5},
		{name: "skips cancelled owner", cancelOwner: true, timeout: 5},
		{name: "asynchronous after owner cancellation", async: true, cancelOwner: true, timeout: 1},
		{name: "synchronous timeout", timeout: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			results := make(chan error, 1)
			manager := NewHookManager("test", []HookConfig{
				{Event: string(HookEventMessageReceived), Type: "http", URL: "http://example.invalid", Timeout: tc.timeout, Async: &tc.async},
			}, "", "", "")
			manager.client.Transport = hookTestTransport(func(req *http.Request) (*http.Response, error) {
				if tc.timeout == 1 {
					<-req.Context().Done()
					err := req.Context().Err()
					results <- err
					return nil, err
				}
				results <- req.Context().Err()
				return &http.Response{StatusCode: http.StatusNoContent, Body: io.NopCloser(strings.NewReader(""))}, nil
			})

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelOwner {
				cancel()
			}
			manager.EmitContext(ctx, HookEvent{Event: HookEventMessageReceived})
			if tc.cancelOwner && !tc.async {
				select {
				case <-results:
					t.Fatal("synchronous hook was started for a cancelled owner")
				default:
				}
				return
			}
			select {
			case err := <-results:
				var want error
				if tc.timeout == 1 {
					want = context.DeadlineExceeded
				}
				if err != want {
					t.Fatalf("request context error = %v, want %v", err, want)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("hook did not finish")
			}
		})
	}
}

func TestHookHTTPFollowsOwnerDeadline(t *testing.T) {
	manager := NewHookManager("test", []HookConfig{
		{Event: string(HookEventMessageReceived), Type: "http", URL: "http://example.invalid", Timeout: 10, Async: boolPtr(false)},
	}, "", "", "")
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	deadline, _ := ctx.Deadline()
	called := false
	manager.client.Transport = hookTestTransport(func(req *http.Request) (*http.Response, error) {
		called = true
		if got, ok := req.Context().Deadline(); !ok || !got.Equal(deadline) {
			t.Errorf("request deadline = %v, want the owner deadline %v", got, deadline)
		}
		<-req.Context().Done()
		if err := req.Context().Err(); err != context.DeadlineExceeded {
			t.Errorf("request context error = %v, want deadline exceeded", err)
		}
		return nil, req.Context().Err()
	})
	manager.EmitContext(ctx, HookEvent{Event: HookEventMessageReceived})
	if !called {
		t.Fatal("hook did not start")
	}
}
