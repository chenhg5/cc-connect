package core

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"log/slog"
	"time"
	"unicode/utf8"
)

const (
	finalDeliveryPreparationTimeout = 2 * time.Second
	finalDeliveryReceiptBudget      = 4096
)

// MessageIDSender is an optional capability that returns an outbound message
// ID when the platform confirms a Send. An empty ID means no ID was confirmed.
type MessageIDSender interface {
	SendWithMessageID(ctx context.Context, replyCtx any, content string) (string, error)
}

// FinalDeliveryPreparation describes the final plain-text response before sending.
type FinalDeliveryPreparation struct {
	ResponseID      string
	Platform        string
	SourceMessageID string
	Text            string
}

// FinalDeliveryPreparer returns optional UTF-8 metadata for one final response.
// Implementations may be called concurrently and must stop promptly when ctx
// is cancelled. A result returned after the deadline is ignored.
type FinalDeliveryPreparer func(ctx context.Context, response FinalDeliveryPreparation) (string, error)

// FinalDeliveryReceipt identifies one confirmed part of a final text response.
// The engine limits the JSON encoding of each emitted receipt to 4096 bytes.
type FinalDeliveryReceipt struct {
	ResponseID      string
	PartIndex       int // One-based index in the planned response.
	PartCount       int
	Platform        string
	MessageID       string
	SourceMessageID string // Optional bounded correlation with the input message.
	Metadata        string `json:",omitempty"` // Optional response metadata shared by all emitted parts.
}

// SetFinalDeliveryReceipts enables best-effort observation on the plain final
// text path. Pass a buffered channel and keep it open while the engine is
// running. A nil channel disables observation. Delivery never waits for the
// receiver, and a full channel drops the receipt. When preparation provides
// metadata, confirmed receipts are offered after the final send attempt so
// they can share one decision about whether the metadata fits.
func (e *Engine) SetFinalDeliveryReceipts(receipts chan<- FinalDeliveryReceipt) {
	if receipts == nil {
		e.finalDeliveryReceipts.Store(nil)
		return
	}
	e.finalDeliveryReceipts.Store(&receipts)
}

// SetFinalDeliveryPreparer enables preparation for observed plain-text final
// responses. A nil preparer disables it. The engine waits at most two seconds
// before sending as usual, with basic receipts if preparation does not succeed.
func (e *Engine) SetFinalDeliveryPreparer(prepare FinalDeliveryPreparer) {
	if prepare == nil {
		e.finalDeliveryPreparer.Store(nil)
		return
	}
	e.finalDeliveryPreparer.Store(&prepare)
}

func (e *Engine) prepareFinalDelivery(response FinalDeliveryPreparation) string {
	prepare := e.finalDeliveryPreparer.Load()
	if prepare == nil || e.ctx.Err() != nil {
		return ""
	}
	ctx, cancel := context.WithTimeout(e.ctx, finalDeliveryPreparationTimeout)
	defer cancel()
	deadline, _ := ctx.Deadline()
	type preparationResult struct {
		metadata string
		err      error
	}
	result := make(chan preparationResult, 1)
	go func() {
		metadata, err := (*prepare)(ctx, response)
		result <- preparationResult{metadata: metadata, err: err}
	}()
	select {
	case candidate := <-result:
		if ctx.Err() == nil && time.Now().Before(deadline) {
			if candidate.err != nil {
				slog.Warn("final delivery preparation failed")
			} else if len(candidate.metadata) <= finalDeliveryReceiptBudget && utf8.ValidString(candidate.metadata) {
				return candidate.metadata
			}
		}
	case <-ctx.Done():
	}
	return ""
}

func (receipt FinalDeliveryReceipt) fitsBudget() bool {
	if len(receipt.ResponseID)+len(receipt.Platform)+len(receipt.MessageID)+len(receipt.SourceMessageID)+len(receipt.Metadata) > finalDeliveryReceiptBudget {
		return false
	}
	encoded, err := json.Marshal(receipt)
	return err == nil && len(encoded) <= finalDeliveryReceiptBudget
}

func offerFinalDeliveryReceipt(out chan<- FinalDeliveryReceipt, receipt FinalDeliveryReceipt) {
	if !receipt.fitsBudget() {
		receipt.SourceMessageID = ""
		if !receipt.fitsBudget() {
			return
		}
	}
	select {
	case out <- receipt:
	default:
	}
}

func offerPreparedFinalDeliveryReceipts(out chan<- FinalDeliveryReceipt, pending []FinalDeliveryReceipt) {
	keepMetadata := true
	for _, receipt := range pending {
		if !receipt.fitsBudget() {
			keepMetadata = false
			break
		}
	}
	for _, receipt := range pending {
		if !keepMetadata {
			receipt.Metadata = ""
		}
		offerFinalDeliveryReceipt(out, receipt)
	}
}

func (e *Engine) sendFinalText(p Platform, replyCtx any, body, footer, sourceID, workspaceDir string, fallback func(Platform, any, string) error) bool {
	receipts := e.finalDeliveryReceipts.Load()
	sender, supported := p.(MessageIDSender)
	if receipts == nil || !supported || footer != "" {
		return sendChunksWithStatusFooter(e.ctx, p, replyCtx, body, footer, fallback)
	}
	if len(sourceID) > 256 || !utf8.ValidString(sourceID) {
		sourceID = ""
	}
	chunks := SplitMessageCodeFenceAware(body, maxPlatformMessageLen)
	receipt := FinalDeliveryReceipt{
		ResponseID:      rand.Text(),
		PartCount:       len(chunks),
		Platform:        p.Name(),
		SourceMessageID: sourceID,
	}
	receipt.Metadata = e.prepareFinalDelivery(FinalDeliveryPreparation{
		ResponseID: receipt.ResponseID, Platform: receipt.Platform, SourceMessageID: sourceID, Text: body,
	})
	var pending []FinalDeliveryReceipt
	if receipt.Metadata != "" {
		defer func() { offerPreparedFinalDeliveryReceipts(*receipts, pending) }()
	}
	for index, chunk := range chunks {
		if err := e.waitOutgoing(p); err != nil {
			slog.Warn("outgoing rate limit: context cancelled", "platform", p.Name(), "error", err)
			return false
		}
		messageID, err := sender.SendWithMessageID(e.ctx, replyCtx, e.renderOutgoingContentForWorkspace(p, chunk, workspaceDir))
		if err != nil {
			slog.Error("platform send failed", "platform", p.Name(), "error", err)
			return false
		}
		if messageID != "" {
			receipt.PartIndex = index + 1
			receipt.MessageID = messageID
			if receipt.Metadata != "" {
				pending = append(pending, receipt)
			} else {
				offerFinalDeliveryReceipt(*receipts, receipt)
			}
		}
	}
	return true
}
