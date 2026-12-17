package dingtalk

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// The official AI template gates the visibility of msgContent on flowStatus.
// A successful /card/streaming write alone can leave a blank card.
const (
	aiTemplateID   = "02fcf2f4-5e02-4a85-b672-46d1f715543e.schema"
	flowProcessing = "1"
	flowInputting  = "2"
	flowFinished   = "3"
)

func (p *Platform) usesFlowStatus() bool {
	return p.cardTemplateID == aiTemplateID && p.cardTemplateKey == "msgContent"
}

// WantsCardPreviews enables incremental answer drafts for the AI template.
func (p *Platform) WantsCardPreviews() bool { return p.usesFlowStatus() }

func flowParams(status, content string) map[string]string {
	return map[string]string{
		"flowStatus":        status,
		"msgContent":        content,
		"staticMsgContent":  "",
		"sys_full_json_obj": `{"order":["msgContent"]}`,
		"config":            `{"autoLayout":true,"enableForward":true}`,
	}
}

// aiCard implements core.StreamingCard for DingTalk AI Card streaming.
type aiCard struct {
	cardInstanceId string
	outTrackId     string
	templateKey    string // 卡片模板变量名，默认 "content"
	platform       *Platform
	replyCtx       replyContext

	mu              sync.Mutex
	state           string // "processing" | "finished" | "failed"
	lastSentContent string
	lastSentAt      time.Time
	inputStarted    bool // accessed only by the single in-flight stream operation

	// 节流控制（single-flight + latest-wins 语义）
	throttleMs     int
	pendingContent string
	pendingCtx     context.Context
	timer          *time.Timer
	inFlight       bool
	inFlightCancel context.CancelFunc
	done           chan struct{} // closed when finalized or failed
}

// Ensure aiCard implements core.StreamingCard
var _ core.StreamingCard = (*aiCard)(nil)

// generateOutTrackID generates a unique outTrackId for AI Card.
func generateOutTrackID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return fmt.Sprintf("card_%d_%s", time.Now().UnixMilli(), hex.EncodeToString(b))
}

// generateGUID generates a UUID-like string for API requests.
func generateGUID() string {
	b := make([]byte, 16)
	_, _ = rand.Read(b)
	// Set version (4) and variant bits
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

// createAICard creates a new AI Card instance and delivers it to the conversation.
func (p *Platform) createAICard(ctx context.Context, rc replyContext) (*aiCard, error) {
	token, err := p.getAccessToken()
	if err != nil {
		return nil, fmt.Errorf("get access token: %w", err)
	}

	outTrackId := generateOutTrackID()
	isGroup := rc.isGroup

	// Build openSpaceId based on conversation type
	// See: https://open.dingtalk.com/document/development/create-and-deliver-cards
	var openSpaceId string
	if isGroup {
		openSpaceId = fmt.Sprintf("dtv1.card//IM_GROUP.%s", rc.conversationId)
	} else {
		openSpaceId = fmt.Sprintf("dtv1.card//IM_ROBOT.%s", rc.senderStaffId)
	}

	// Build card data
	cardParamMap := map[string]string{
		"config":          `{"autoLayout":true,"enableForward":true}`,
		p.cardTemplateKey: "",
	}

	if p.usesFlowStatus() {
		cardParamMap = flowParams(flowProcessing, "")
	}

	payload := map[string]any{
		"cardTemplateId": p.cardTemplateID,
		"outTrackId":     outTrackId,
		"cardData": map[string]any{
			"cardParamMap": cardParamMap,
		},
		"callbackType":          "STREAM",
		"imGroupOpenSpaceModel": map[string]any{"supportForward": true},
		"imRobotOpenSpaceModel": map[string]any{"supportForward": true},
		"openSpaceId":           openSpaceId,
		"userIdType":            1,
	}

	// Set delivery model based on conversation type
	if isGroup {
		payload["imGroupOpenDeliverModel"] = map[string]any{
			"robotCode": p.robotCode,
		}
	} else {
		payload["imRobotOpenDeliverModel"] = map[string]any{
			"spaceType": "IM_ROBOT",
			"robotCode": p.robotCode,
		}
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return nil, fmt.Errorf("marshal payload: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPost,
		"https://api.dingtalk.com/v1.0/card/instances/createAndDeliver",
		bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-acs-dingtalk-access-token", token)

	slog.Debug("dingtalk: creating AI card", "outTrackId", outTrackId, "isGroup", isGroup)

	resp, err := p.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("do request: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))

	slog.Debug("dingtalk: createAndDeliver response",
		"status", resp.StatusCode,
		"body_bytes", len(respBody))

	if resp.StatusCode != http.StatusOK {
		failure := core.HTTPError("create AI card", resp.StatusCode, respBody, token, p.clientSecret)
		slog.Error("dingtalk: create AI card failed",
			"error", failure)
		// Check if we should trigger degrade
		if resp.StatusCode == 403 || resp.StatusCode == 429 || resp.StatusCode >= 500 {
			p.activateCardDegrade(fmt.Sprintf("card.create:%d", resp.StatusCode))
		}
		return nil, failure
	}

	// Parse response to get cardInstanceId
	var result struct {
		Result struct {
			CardInstanceId  string `json:"cardInstanceId"`
			OutTrackId      string `json:"outTrackId"`
			ProcessQueryKey string `json:"processQueryKey"`
		} `json:"result"`
		CardInstanceId string `json:"cardInstanceId"`
		OutTrackId     string `json:"outTrackId"`
	}
	if err := json.Unmarshal(respBody, &result); err != nil {
		slog.Warn("dingtalk: failed to parse createAndDeliver response", "error", err, "body_bytes", len(respBody))
	}

	cardInstanceId := result.Result.CardInstanceId
	if cardInstanceId == "" {
		cardInstanceId = result.CardInstanceId
	}
	if cardInstanceId == "" {
		cardInstanceId = outTrackId
	}

	resolvedOutTrackId := result.Result.OutTrackId
	if resolvedOutTrackId == "" {
		resolvedOutTrackId = result.OutTrackId
	}
	if resolvedOutTrackId == "" {
		resolvedOutTrackId = outTrackId
	}

	// Check deliverResults for actual delivery success
	var deliverCheck struct {
		Result struct {
			DeliverResults []struct {
				Success  bool   `json:"success"`
				ErrorMsg string `json:"errorMsg"`
			} `json:"deliverResults"`
		} `json:"result"`
	}
	if err := json.Unmarshal(respBody, &deliverCheck); err == nil {
		for _, dr := range deliverCheck.Result.DeliverResults {
			if !dr.Success {
				message := core.HTTPErrorMessage(dr.ErrorMsg, token, p.clientSecret)
				slog.Warn("dingtalk: AI card delivery failed",
					"outTrackId", outTrackId,
					"isGroup", isGroup,
					"errmsg", message)
				if message != "" {
					return nil, fmt.Errorf("AI card delivery failed: %s", message)
				}
				return nil, fmt.Errorf("AI card delivery failed")
			}
		}
	}

	slog.Info("dingtalk: AI card created",
		"cardInstanceId", cardInstanceId,
		"outTrackId", resolvedOutTrackId)

	card := &aiCard{
		cardInstanceId: cardInstanceId,
		outTrackId:     resolvedOutTrackId,
		templateKey:    p.cardTemplateKey,
		platform:       p,
		replyCtx:       rc,
		state:          "processing",
		throttleMs:     p.cardThrottleMs,
		done:           make(chan struct{}),
	}

	return card, nil
}

// Update replaces the card content with the given markdown.
// Implements throttling using single-flight + latest-wins semantics.
func (c *aiCard) Update(ctx context.Context, content string) error {
	c.mu.Lock()
	if c.state == "finished" || c.state == "failed" {
		c.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		c.finishLocked("failed")
		c.mu.Unlock()
		return err
	}
	if c.pendingCtx != nil {
		if err := c.pendingCtx.Err(); err != nil {
			c.finishLocked("failed")
			c.mu.Unlock()
			return err
		}
	}
	c.pendingContent, c.pendingCtx = content, ctx
	if c.inFlight {
		c.scheduleFlushLocked()
		c.mu.Unlock()
		return nil
	}
	if c.timer == nil && time.Since(c.lastSentAt) >= time.Duration(c.throttleMs)*time.Millisecond {
		c.mu.Unlock()
		c.flush(ctx)
		return nil
	}
	c.scheduleFlushLocked()
	c.mu.Unlock()
	return nil
}

// scheduleFlushLocked schedules a flush after throttleMs. Must be called with mu held.
func (c *aiCard) scheduleFlushLocked() {
	if c.timer != nil {
		return
	}
	delay := time.Duration(c.throttleMs)*time.Millisecond - time.Since(c.lastSentAt)
	if delay < 0 {
		delay = 0
	}
	c.timer = time.AfterFunc(delay, func() {
		c.mu.Lock()
		c.timer = nil
		ctx := c.pendingCtx
		c.mu.Unlock()
		if ctx == nil {
			ctx = context.Background()
		}
		c.flush(ctx)
	})
}

// flush sends the pending content to the DingTalk streaming API.
func (c *aiCard) flush(ctx context.Context) {
	c.mu.Lock()
	if c.state == "finished" || c.state == "failed" || c.pendingContent == "" {
		c.mu.Unlock()
		return
	}
	// Consume content and its caller context together, including timer flushes.
	if c.pendingCtx != nil {
		ctx = c.pendingCtx
	}
	if ctx.Err() != nil {
		c.finishLocked("failed")
		c.mu.Unlock()
		return
	}
	if c.inFlight {
		c.mu.Unlock()
		return
	}
	content := c.pendingContent
	c.pendingContent, c.pendingCtx = "", nil
	c.inFlight = true
	requestCtx, cancel := context.WithCancel(ctx)
	c.inFlightCancel = cancel
	c.mu.Unlock()

	err := c.doStream(requestCtx, content, false)
	cancel()
	c.mu.Lock()
	defer c.mu.Unlock()
	c.inFlight = false
	c.inFlightCancel = nil
	if c.state == "finished" || c.state == "failed" {
		return
	}
	if ctx.Err() != nil {
		c.finishLocked("failed")
		return
	}
	if err != nil {
		slog.Error("dingtalk: AI card stream update failed", "error", err)
	} else {
		c.lastSentContent, c.lastSentAt = content, time.Now()
	}
	if c.pendingContent != "" {
		c.scheduleFlushLocked()
	}
}

// clearPendingLocked drops drafts and timers superseded by cancellation/finalization.
// The caller must hold mu; an already-running timer rechecks terminal state.
func (c *aiCard) clearPendingLocked() {
	if c.timer != nil {
		c.timer.Stop()
		c.timer = nil
	}
	c.pendingContent, c.pendingCtx = "", nil
}

func (c *aiCard) finishLocked(state string) {
	if c.state == "finished" || c.state == "failed" {
		return
	}
	c.state = state
	c.clearPendingLocked()
	if c.inFlightCancel != nil {
		c.inFlightCancel()
	}
	if c.done != nil {
		select {
		case <-c.done:
		default:
			close(c.done)
		}
	}
}

func (c *aiCard) degradeOnFailure(operation string, status int) {
	if status == http.StatusForbidden || status == http.StatusTooManyRequests || status >= 500 {
		c.platform.activateCardDegrade(fmt.Sprintf("%s:%d", operation, status))
		c.mu.Lock()
		c.finishLocked("failed")
		c.mu.Unlock()
	}
}

// updateFlow runs inside the same cancellable operation as the stream write.
// Include the canonical text when finishing, even if no preview was emitted.
func (c *aiCard) updateFlow(ctx context.Context, token, status, content string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	body, err := json.Marshal(map[string]any{
		"outTrackId":        c.outTrackId,
		"cardData":          map[string]any{"cardParamMap": flowParams(status, content)},
		"cardUpdateOptions": map[string]bool{"updateCardDataByKey": true},
	})
	if err != nil {
		return fmt.Errorf("encode card state: %w", err)
	}
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPut,
		"https://api.dingtalk.com/v1.0/card/instances", bytes.NewReader(body))
	if err != nil {
		return fmt.Errorf("create card state request: %w", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-acs-dingtalk-access-token", token)
	resp, err := c.platform.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("update card state: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		c.degradeOnFailure("card.update", resp.StatusCode)
		return fmt.Errorf("update card state %s: HTTP %d", status, resp.StatusCode)
	}
	var res struct {
		Success *bool           `json:"success"`
		Result  json.RawMessage `json:"result"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 8<<10)).Decode(&res); err != nil {
		return fmt.Errorf("decode card state response: %w", err)
	}
	ok := string(res.Result) == "true"
	if res.Success != nil {
		ok = *res.Success && string(res.Result) != "false"
	}
	if !ok {
		return fmt.Errorf("card state %s rejected", status)
	}
	return nil
}

// doStream sends content to the DingTalk streaming API.
func (c *aiCard) doStream(ctx context.Context, content string, isFinalize bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	token, err := c.platform.getAccessToken()
	if err != nil {
		return fmt.Errorf("get access token: %w", err)
	}
	// Token acquisition can outlive the card. Terminal transitions cancel the
	// entire reserved operation, including work that has not reached HTTP yet.
	if err := ctx.Err(); err != nil {
		return err
	}

	if c.platform.usesFlowStatus() && !isFinalize && !c.inputStarted {
		if err := c.updateFlow(ctx, token, flowInputting, content); err != nil {
			return err
		}
		c.inputStarted = true
		if err := ctx.Err(); err != nil {
			return err
		}
	}

	payload := map[string]any{
		"outTrackId": c.outTrackId,
		"key":        c.templateKey,
		"content":    content,
		"isFull":     true,
		"isFinalize": isFinalize,
		"isError":    false,
		"guid":       generateGUID(),
	}

	bodyBytes, err := json.Marshal(payload)
	if err != nil {
		return fmt.Errorf("marshal payload: %w", err)
	}

	reqCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(reqCtx, http.MethodPut,
		"https://api.dingtalk.com/v1.0/card/streaming",
		bytes.NewReader(bodyBytes))
	if err != nil {
		return fmt.Errorf("create request: %w", err)
	}

	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("x-acs-dingtalk-access-token", token)

	slog.Debug("dingtalk: streaming AI card",
		"outTrackId", c.outTrackId,
		"contentLen", len(content),
		"isFinalize", isFinalize)

	resp, err := c.platform.httpClient.Do(req)
	if err != nil {
		return fmt.Errorf("do request: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<10))

	slog.Debug("dingtalk: streaming response",
		"status", resp.StatusCode,
		"body_bytes", len(respBody),
		"isFinalize", isFinalize)

	if resp.StatusCode != http.StatusOK {
		failure := core.HTTPError("stream AI card", resp.StatusCode, respBody, token, c.platform.clientSecret, content)
		slog.Error("dingtalk: stream AI card failed",
			"error", failure)
		c.degradeOnFailure("card.stream", resp.StatusCode)
		return failure
	}

	if isFinalize && c.platform.usesFlowStatus() {
		return c.updateFlow(ctx, token, flowFinished, content)
	}
	slog.Debug("dingtalk: AI card streamed successfully", "isFinalize", isFinalize)
	return nil
}

// Finalize sends the final content and marks the card as complete.
func (c *aiCard) Finalize(ctx context.Context, content string) error {
	c.mu.Lock()
	if c.state == "finished" || c.state == "failed" {
		c.mu.Unlock()
		return nil
	}
	if err := ctx.Err(); err != nil {
		c.finishLocked("failed")
		c.mu.Unlock()
		return err
	}
	if c.pendingCtx != nil {
		if err := c.pendingCtx.Err(); err != nil {
			c.finishLocked("failed")
			c.mu.Unlock()
			return err
		}
	}
	c.clearPendingLocked()
	for c.inFlight {
		c.mu.Unlock()
		select {
		case <-c.done:
			return ctx.Err()
		case <-ctx.Done():
			c.mu.Lock()
			c.finishLocked("failed")
			c.mu.Unlock()
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		c.mu.Lock()
	}
	// An in-flight update may have failed or been canceled while we waited.
	if c.state == "finished" || c.state == "failed" {
		c.mu.Unlock()
		return ctx.Err()
	}
	if err := ctx.Err(); err != nil {
		c.finishLocked("failed")
		c.mu.Unlock()
		return err
	}
	c.clearPendingLocked()
	c.inFlight = true
	requestCtx, cancel := context.WithCancel(ctx)
	c.inFlightCancel = cancel
	c.mu.Unlock()

	err := c.doStream(requestCtx, content, true)
	if err == nil {
		err = ctx.Err()
	}
	cancel()
	c.mu.Lock()
	c.inFlight = false
	c.inFlightCancel = nil
	if c.state == "finished" || c.state == "failed" {
		state := c.state
		c.mu.Unlock()
		if err != nil {
			return err
		}
		if state == "failed" {
			return context.Canceled
		}
		return nil
	}
	if err != nil {
		c.finishLocked("failed")
	} else {
		c.lastSentContent, c.lastSentAt = content, time.Now()
		c.finishLocked("finished")
	}
	c.mu.Unlock()
	if err != nil {
		return err
	}
	// The optional preview is part of the same caller operation.
	if c.platform.cardFinalPreviewMessage {
		if err := ctx.Err(); err != nil {
			return err
		}
		if sendErr := c.platform.Reply(ctx, c.replyCtx, content); sendErr != nil {
			slog.Warn("dingtalk: final preview message failed", "error", sendErr, "outTrackId", c.outTrackId)
		} else {
			slog.Info("dingtalk: final preview message sent", "outTrackId", c.outTrackId)
		}
	}
	return nil
}

// Failed returns true if the card has entered a failed state.
func (c *aiCard) Failed() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.state == "failed"
}

// isCardDegraded returns true if card API is temporarily degraded.
func (p *Platform) isCardDegraded() bool {
	p.degradeMu.Lock()
	defer p.degradeMu.Unlock()
	return time.Now().Before(p.degradeUntil)
}

// activateCardDegrade activates card API degradation for 30 minutes.
func (p *Platform) activateCardDegrade(reason string) {
	p.degradeMu.Lock()
	defer p.degradeMu.Unlock()
	p.degradeUntil = time.Now().Add(30 * time.Minute)
	slog.Warn("dingtalk: AI card API degraded",
		"reason", reason,
		"until", p.degradeUntil.Format(time.RFC3339))
}
