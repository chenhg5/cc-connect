package core

import "context"

// cardModeCtxKey carries the effective [display] card_mode to platform
// post-reply hooks, so optional card styling can be limited to unified mode.
type cardModeCtxKey struct{}

// WithCardMode attaches the effective card mode to ctx.
func WithCardMode(ctx context.Context, mode string) context.Context {
	return context.WithValue(ctx, cardModeCtxKey{}, mode)
}

// CardModeFromContext returns the effective card mode carried by ctx.
func CardModeFromContext(ctx context.Context) string {
	v, _ := ctx.Value(cardModeCtxKey{}).(string)
	return v
}
