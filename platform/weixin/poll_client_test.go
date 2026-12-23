package weixin

import (
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestGetUpdatesUsesConfiguredProxy(t *testing.T) {
	type seen struct{ url, auth string }
	requests := make(chan seen, 1)
	const clientTimeout = 100 * time.Millisecond
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(3 * clientTimeout) // a poll may last longer than a normal API call
		requests <- seen{r.URL.String(), r.Header.Get("Proxy-Authorization")}
		_, _ = io.WriteString(w, `{"ret":0,"get_updates_buf":"next"}`)
	}))
	defer proxy.Close()

	// The .invalid host never resolves, so only the proxy can answer.
	p, err := New(map[string]any{
		"token": "t", "allow_from": "*", "base_url": "http://ilink.invalid",
		"proxy": proxy.URL, "proxy_username": "user", "proxy_password": "pass",
	})
	if err != nil {
		t.Fatal(err)
	}
	wx := p.(*Platform)
	wx.httpClient.Timeout = clientTimeout
	resp, err := wx.api.getUpdates(context.Background(), "", 5000)
	if err != nil {
		t.Fatalf("getUpdates did not go through the proxy: %v", err)
	}
	if resp.GetUpdatesBuf != "next" {
		t.Fatalf("get_updates_buf = %q, want the proxy's answer", resp.GetUpdatesBuf)
	}
	got := <-requests
	if want := "http://ilink.invalid/ilink/bot/getupdates"; got.url != want {
		t.Errorf("proxied URL = %q, want %q", got.url, want)
	}
	if want := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:pass")); got.auth != want {
		t.Error("the poll did not send the configured proxy login")
	}
}

func TestGetUpdatesReusesConnectionBeyondClientTimeout(t *testing.T) {
	const clientTimeout = 100 * time.Millisecond
	var connections atomic.Int32
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		time.Sleep(3 * clientTimeout) // a poll may last longer than a normal API call
		_, _ = io.WriteString(w, `{"ret":0,"get_updates_buf":"next"}`)
	}))
	server.Config.ConnState = func(_ net.Conn, state http.ConnState) {
		if state == http.StateNew {
			connections.Add(1)
		}
	}
	server.Start()
	defer server.Close()

	httpClient := server.Client()
	httpClient.Timeout = clientTimeout
	client := newAPIClient(server.URL, "t", "", httpClient)
	for range 3 {
		resp, err := client.getUpdates(context.Background(), "", 5000)
		if err != nil {
			t.Fatal(err)
		}
		// A timed-out poll returns the old buffer without an error.
		if resp.GetUpdatesBuf != "next" {
			t.Fatal("poll was cut off by the timeout of normal API calls")
		}
	}
	if got := connections.Load(); got != 1 {
		t.Errorf("3 polls opened %d connections, want 1", got)
	}
	if httpClient.Timeout != clientTimeout {
		t.Errorf("poll changed the shared client's timeout to %v", httpClient.Timeout)
	}
}

func TestGetUpdatesWithoutConfiguredProxy(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"ret":0,"get_updates_buf":"next"}`)
	}))
	defer server.Close()

	before := *http.DefaultClient
	for name, httpClient := range map[string]*http.Client{
		"nil client":     nil,
		"default client": http.DefaultClient,
		"no transport":   {Timeout: defaultAPITimeout},
	} {
		t.Run(name, func(t *testing.T) {
			resp, err := newAPIClient(server.URL, "t", "", httpClient).getUpdates(context.Background(), "", 5000)
			if err != nil {
				t.Fatal(err)
			}
			if resp.GetUpdatesBuf != "next" {
				t.Fatalf("get_updates_buf = %q, want %q", resp.GetUpdatesBuf, "next")
			}
		})
	}
	if http.DefaultClient.Timeout != before.Timeout || http.DefaultClient.Transport != before.Transport {
		t.Error("a poll changed http.DefaultClient")
	}
}
