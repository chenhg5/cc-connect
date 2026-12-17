package weixin

import (
	"net/http"
	"testing"
)

func cdnProxyFor(t *testing.T, p *Platform) string {
	t.Helper()
	tr, ok := p.cdnHttpClient.Transport.(*http.Transport)
	if !ok || tr.Proxy == nil {
		return ""
	}
	req, _ := http.NewRequest(http.MethodGet, "https://novac2c.cdn.weixin.qq.com/c2c/upload", nil)
	u, err := tr.Proxy(req)
	if err != nil || u == nil {
		return ""
	}
	return u.String()
}

func TestCDNUseProxy(t *testing.T) {
	base := map[string]any{"token": "t", "allow_from": "*"}
	with := func(extra map[string]any) map[string]any {
		m := map[string]any{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range extra {
			m[k] = v
		}
		return m
	}

	p, err := New(with(map[string]any{"proxy": "http://127.0.0.1:19081"}))
	if err != nil {
		t.Fatal(err)
	}
	if got := cdnProxyFor(t, p.(*Platform)); got != "" {
		t.Fatalf("CDN must stay direct by default, got proxy %q", got)
	}

	p, err = New(with(map[string]any{"proxy": "http://127.0.0.1:19081", "cdn_use_proxy": true}))
	if err != nil {
		t.Fatal(err)
	}
	if got := cdnProxyFor(t, p.(*Platform)); got != "http://127.0.0.1:19081" {
		t.Fatalf("cdn_use_proxy: want proxy, got %q", got)
	}

	if _, err := New(with(map[string]any{"cdn_use_proxy": true})); err == nil {
		t.Fatal("cdn_use_proxy without proxy must fail")
	}
}
