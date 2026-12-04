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

// summaryMergedCtxKey reports that the alert summary (the
// CC_DELIVER_FILE_ALERT_SUMMARY payload) was rendered into the unified main
// card body. Platforms use it to skip the standalone summary delivery, so the
// same summary never appears twice (main card + a second, headerless card).
type summaryMergedCtxKey struct{}

// WithSummaryMerged marks ctx as "the alert summary is already in the main card".
func WithSummaryMerged(ctx context.Context) context.Context {
	return context.WithValue(ctx, summaryMergedCtxKey{}, true)
}

// SummaryMergedFromContext reports whether the alert summary was merged into
// the unified main card body for this reply.
func SummaryMergedFromContext(ctx context.Context) bool {
	v, _ := ctx.Value(summaryMergedCtxKey{}).(bool)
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
