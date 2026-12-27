package feishu

import (
	"testing"

	lark "github.com/larksuite/oapi-sdk-go/v3"
	larkcore "github.com/larksuite/oapi-sdk-go/v3/core"
)

func TestFeishuClientOptionsSetRequestTimeout(t *testing.T) {
	for name, opts := range map[string][]lark.ClientOptionFunc{
		"main":   feishuClientOptions(lark.FeishuBaseUrl),
		"replay": newFeishuReplayClientOptions(lark.FeishuBaseUrl),
	} {
		cfg := &larkcore.Config{}
		for _, opt := range opts {
			opt(cfg)
		}
		if cfg.ReqTimeout != feishuRequestTimeout {
			t.Fatalf("%s client ReqTimeout = %s, want %s", name, cfg.ReqTimeout, feishuRequestTimeout)
		}
	}
}
