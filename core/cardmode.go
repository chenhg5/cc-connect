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

// taskCardFooterCtxKey carries the unified main card's terminal footer text
// (model · ctx · elapsed) to post-reply hooks, so a separately delivered card
// can reuse the same footer instead of inventing a bespoke label.
type taskCardFooterCtxKey struct{}

// WithTaskCardFooter attaches the main task card's footer text to ctx.
func WithTaskCardFooter(ctx context.Context, footer string) context.Context {
	return context.WithValue(ctx, taskCardFooterCtxKey{}, footer)
}

// TaskCardFooterFromContext returns the main task card's footer text.
func TaskCardFooterFromContext(ctx context.Context) string {
	v, _ := ctx.Value(taskCardFooterCtxKey{}).(string)
	return v
}
