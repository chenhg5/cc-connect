package weixin

import (
	"context"
	"fmt"
	"log/slog"
	"math"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

const (
	attachmentWaitOff  = "off"
	attachmentWaitNext = "next"

	defaultAttachmentWaitSecs = 20
	maxAttachmentWaitSecs     = 3600
	maxStagedAttachments      = 20

	inboundMediaFailureNotice = "[收到媒体消息：CDN 下载或解密失败，或未配置 cdn_base_url；请改用文字说明。]"
)

type inboundKind uint8

const (
	inboundEmpty inboundKind = iota
	inboundVoice
	inboundStageableAttachment
	inboundResetCommand
	inboundSlashCommand
	inboundControlText
	inboundOrdinaryText
)

func parsePositiveInt64(v any) (int64, error) {
	switch x := v.(type) {
	case int:
		if x <= 0 {
			return 0, fmt.Errorf("must be > 0, got %d", x)
		}
		return int64(x), nil
	case int32:
		if x <= 0 {
			return 0, fmt.Errorf("must be > 0, got %d", x)
		}
		return int64(x), nil
	case int64:
		if x <= 0 {
			return 0, fmt.Errorf("must be > 0, got %d", x)
		}
		return x, nil
	case uint:
		if x == 0 || uint64(x) > math.MaxInt64 {
			return 0, fmt.Errorf("out of range: %d", x)
		}
		return int64(x), nil
	case uint32:
		if x == 0 {
			return 0, fmt.Errorf("must be > 0, got %d", x)
		}
		return int64(x), nil
	case uint64:
		if x == 0 || x > math.MaxInt64 {
			return 0, fmt.Errorf("out of range: %d", x)
		}
		return int64(x), nil
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) || f <= 0 || math.Trunc(f) != f || f >= float64(math.MaxInt64) {
			return 0, fmt.Errorf("must be a positive integer, got %v", x)
		}
		return int64(f), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x <= 0 || math.Trunc(x) != x || x >= float64(math.MaxInt64) {
			return 0, fmt.Errorf("must be a positive integer, got %v", x)
		}
		return int64(x), nil
	default:
		return 0, fmt.Errorf("expected positive integer, got %T", v)
	}
}

func parseAttachmentWaitOptions(opts map[string]any) (string, time.Duration, error) {
	mode := attachmentWaitOff
	if raw, ok := opts["attachment_wait"]; ok {
		s, isString := raw.(string)
		if !isString {
			return "", 0, fmt.Errorf("weixin: attachment_wait must be a string, got %T", raw)
		}
		switch v := strings.ToLower(strings.TrimSpace(s)); v {
		case "", attachmentWaitOff:
			mode = attachmentWaitOff
		case attachmentWaitNext:
			mode = attachmentWaitNext
		default:
			return "", 0, fmt.Errorf(`weixin: attachment_wait must be "off" or "next", got %q`, s)
		}
	}

	secs := int64(defaultAttachmentWaitSecs)
	if raw, ok := opts["attachment_wait_secs"]; ok {
		v, err := parsePositiveInt64(raw)
		if err != nil {
			return "", 0, fmt.Errorf("weixin: attachment_wait_secs must be a positive integer: %w", err)
		}
		if v > maxAttachmentWaitSecs {
			v = maxAttachmentWaitSecs
		}
		secs = v
	}

	return mode, time.Duration(secs) * time.Second, nil
}

func (p *Platform) attachmentWaitNextEnabled() bool {
	return p != nil && p.attachmentWait == attachmentWaitNext
}

func (p *Platform) attachmentWaitWindow() time.Duration {
	if p != nil && p.attachmentWaitTTL > 0 {
		return p.attachmentWaitTTL
	}
	return defaultAttachmentWaitSecs * time.Second
}

func hasStageableMedia(items []messageItem) bool {
	for _, it := range items {
		switch it.Type {
		case messageItemImage, messageItemFile, messageItemVideo:
			return true
		}
	}
	return false
}

func hasVoiceItem(items []messageItem) bool {
	for _, it := range items {
		if it.Type == messageItemVoice {
			return true
		}
	}
	return false
}

func hasAnyMediaItem(items []messageItem) bool {
	for _, it := range items {
		if isMediaItemType(it.Type) {
			return true
		}
	}
	return false
}

func hasNonEmptyTextItem(items []messageItem) bool {
	for _, it := range items {
		if it.Type == messageItemText {
			if strings.TrimSpace(bodyFromItemList([]messageItem{it})) != "" {
				return true
			}
		}
	}
	return false
}

func leadingSlashCommand(body string) string {
	fields := strings.Fields(strings.TrimSpace(body))
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return ""
	}
	return strings.ToLower(fields[0])
}

func isControlText(body string) bool {
	trimmed := strings.TrimSpace(body)
	return strings.HasPrefix(trimmed, "!") ||
		strings.HasPrefix(trimmed, "askq:") ||
		strings.HasPrefix(trimmed, "perm:") ||
		strings.HasPrefix(trimmed, "cmd:")
}

func classifyInboundItems(items []messageItem, body string) inboundKind {
	if hasVoiceItem(items) && !hasNonEmptyTextItem(items) {
		return inboundVoice
	}
	trimmed := strings.TrimSpace(body)
	if trimmed == "" {
		if hasStageableMedia(items) && !hasVoiceItem(items) {
			return inboundStageableAttachment
		}
		return inboundEmpty
	}
	if cmd := leadingSlashCommand(trimmed); cmd != "" {
		if cmd == "/new" {
			return inboundResetCommand
		}
		return inboundSlashCommand
	}
	if isControlText(trimmed) {
		return inboundControlText
	}
	return inboundOrdinaryText
}

// admitInboundCreateTime enforces a per-session monotonic high-water mark at
// synchronous ingress so stale/replayed deliveries cannot enter or consume a
// newer staged batch.
func (p *Platform) admitInboundCreateTime(sessionKey string, createTimeMs int64) bool {
	if createTimeMs < 0 {
		return false
	}
	if createTimeMs == 0 {
		return true
	}
	p.inboundOrderMu.Lock()
	defer p.inboundOrderMu.Unlock()
	if p.inboundOrder == nil {
		p.inboundOrder = make(map[string]int64)
	}
	if createTimeMs < p.inboundOrder[sessionKey] {
		return false
	}
	p.inboundOrder[sessionKey] = createTimeMs
	return true
}

// stagedAttachment represents a pre-registered attachment slot in ingress order.
// Its download runs in the background so slow downloads still join the batch
// that was open when the message arrived.
type stagedAttachment struct {
	msgID        string
	createTimeMs int64
	sessionKey   string
	userID       string
	replyCtx     *replyContext
	items        []messageItem
	handler      core.MessageHandler

	cancel context.CancelFunc
	done   chan struct{}

	// Written exclusively by the slot's download goroutine before close(done);
	// read only after <-done.
	images      []core.ImageAttachment
	files       []core.FileAttachment
	failedNotes []string
	aborted     bool
}

type attachmentStage struct {
	items   []*stagedAttachment
	timer   *time.Timer
	gen     uint64
	handler core.MessageHandler
}

func attachmentStageKey(sessionKey, userID string) string {
	return sessionKey + "\x00" + userID
}

func (p *Platform) ensureAttachmentStopCtxLocked() context.Context {
	if p.attachmentStopCtx == nil {
		p.attachmentStopCtx, p.attachmentStopCancel = context.WithCancel(context.Background())
	}
	return p.attachmentStopCtx
}

func (p *Platform) attachmentWaitCtx() context.Context {
	p.attachmentStageMu.Lock()
	ctx := p.ensureAttachmentStopCtxLocked()
	p.attachmentStageMu.Unlock()
	return ctx
}

func (p *Platform) isAttachmentStopped() bool {
	p.attachmentStageMu.Lock()
	stopped := p.attachmentStageStopped
	p.attachmentStageMu.Unlock()
	return stopped
}

// stageAttachment appends slot to the (sessionKey, userID) stage, arms/resets
// the batch timer, and starts slot's background download.
func (p *Platform) stageAttachment(sessionKey, userID string, slot *stagedAttachment, h core.MessageHandler) bool {
	if slot == nil {
		return false
	}
	key := attachmentStageKey(sessionKey, userID)

	p.attachmentStageMu.Lock()
	if p.attachmentStageStopped {
		p.attachmentStageMu.Unlock()
		return false
	}
	if p.attachmentStages == nil {
		p.attachmentStages = make(map[string]*attachmentStage)
	}
	stopCtx := p.ensureAttachmentStopCtxLocked()
	dlCtx, cancel := context.WithCancel(stopCtx)
	slot.cancel = cancel
	slot.done = make(chan struct{})
	slot.handler = h

	stage := p.attachmentStages[key]
	if stage == nil {
		stage = &attachmentStage{}
		p.attachmentStages[key] = stage
	}
	if stage.timer != nil {
		stage.timer.Stop()
	}
	stage.handler = h
	stage.items = append(stage.items, slot)

	var overflow []*stagedAttachment
	if n := len(stage.items); n > maxStagedAttachments {
		overflow = append([]*stagedAttachment(nil), stage.items[:n-maxStagedAttachments]...)
		stage.items = append([]*stagedAttachment(nil), stage.items[n-maxStagedAttachments:]...)
		p.attachmentWG.Add(1)
	}

	stage.gen++
	ref, gen := stage, stage.gen
	stage.timer = time.AfterFunc(p.attachmentWaitWindow(), func() {
		p.expireAttachmentStage(key, ref, gen)
	})
	stagedCount := len(stage.items)
	p.attachmentWG.Add(1)
	p.attachmentStageMu.Unlock()

	slog.Info("weixin: staged attachment",
		"session_key", sessionKey, "message_id", slot.msgID,
		"staged", stagedCount, "wait", p.attachmentWaitWindow())

	go func() {
		defer p.attachmentWG.Done()
		defer cancel()
		defer close(slot.done)
		images, files, _, notes := p.collectInboundMediaDetailed(dlCtx, slot.items)
		if dlCtx.Err() != nil {
			slot.aborted = true
			return
		}
		slot.images = images
		slot.files = files
		slot.failedNotes = notes
	}()

	if len(overflow) > 0 {
		go func() {
			defer p.attachmentWG.Done()
			p.dispatchStagedBatch(overflow, h)
		}()
	}

	return true
}

// expireAttachmentStage dispatches the staged batch iff it has not been
// superseded, renewed, taken, or cleared since the timer was armed.
func (p *Platform) expireAttachmentStage(key string, ref *attachmentStage, gen uint64) {
	p.attachmentStageMu.Lock()
	if p.attachmentStageStopped {
		p.attachmentStageMu.Unlock()
		return
	}
	current, ok := p.attachmentStages[key]
	if !ok || current != ref || current.gen != gen {
		p.attachmentStageMu.Unlock()
		return
	}
	delete(p.attachmentStages, key)
	items := ref.items
	h := ref.handler
	p.attachmentWG.Add(1)
	p.attachmentStageMu.Unlock()

	defer p.attachmentWG.Done()
	p.dispatchStagedBatch(items, h)
}

func (p *Platform) takeStagedAttachments(sessionKey, userID string) []*stagedAttachment {
	key := attachmentStageKey(sessionKey, userID)
	p.attachmentStageMu.Lock()
	defer p.attachmentStageMu.Unlock()
	stage := p.attachmentStages[key]
	if stage == nil {
		return nil
	}
	delete(p.attachmentStages, key)
	if stage.timer != nil {
		stage.timer.Stop()
	}
	return stage.items
}

func (p *Platform) clearStagedAttachments(sessionKey, userID string) int {
	key := attachmentStageKey(sessionKey, userID)
	p.attachmentStageMu.Lock()
	stage := p.attachmentStages[key]
	delete(p.attachmentStages, key)
	var items []*stagedAttachment
	if stage != nil {
		if stage.timer != nil {
			stage.timer.Stop()
		}
		items = stage.items
	}
	p.attachmentStageMu.Unlock()

	for _, item := range items {
		if item != nil && item.cancel != nil {
			item.cancel()
		}
	}
	if len(items) > 0 {
		slog.Info("weixin: staged attachments cleared by /new", "session_key", sessionKey, "count", len(items))
	}
	return len(items)
}

func (p *Platform) waitStagedAttachments(ctx context.Context, items []*stagedAttachment) (images []core.ImageAttachment, files []core.FileAttachment, notes []string, stopped bool) {
	for _, slot := range items {
		if slot == nil {
			continue
		}
		if slot.done != nil {
			select {
			case <-slot.done:
			case <-ctx.Done():
				return nil, nil, nil, true
			}
		}
		if slot.aborted && p.isAttachmentStopped() {
			return nil, nil, nil, true
		}
		images = append(images, slot.images...)
		files = append(files, slot.files...)
		notes = append(notes, slot.failedNotes...)
	}
	return images, files, notes, false
}

func (p *Platform) batchReplyContext(items []*stagedAttachment) *replyContext {
	if len(items) == 0 {
		return nil
	}
	last := items[len(items)-1]
	var tok string
	for i := len(items) - 1; i >= 0; i-- {
		if items[i] != nil && items[i].replyCtx != nil {
			if t := strings.TrimSpace(items[i].replyCtx.contextToken); t != "" {
				tok = t
				break
			}
		}
	}
	if tok == "" {
		tok = p.getContextToken(last.userID)
	}
	return &replyContext{
		peerUserID:   last.userID,
		contextToken: tok,
		inbound:      true,
	}
}

func (p *Platform) dispatchStagedBatch(items []*stagedAttachment, h core.MessageHandler) {
	if len(items) == 0 {
		return
	}
	images, files, notes, stopped := p.waitStagedAttachments(p.attachmentWaitCtx(), items)
	if stopped || p.isAttachmentStopped() {
		return
	}
	if h == nil {
		p.mu.RLock()
		h = p.handler
		p.mu.RUnlock()
	}
	if h == nil {
		return
	}
	last := items[len(items)-1]
	rc := p.batchReplyContext(items)
	var body, extra string
	if len(images) == 0 && len(files) == 0 {
		body = inboundMediaFailureNotice
	} else if len(notes) > 0 {
		extra = strings.Join(notes, "\n")
	}
	h(p, &core.Message{
		SessionKey:   last.sessionKey,
		Platform:     p.Name(),
		MessageID:    last.msgID,
		UserID:       last.userID,
		UserName:     shortWeixinUser(last.userID),
		Content:      body,
		ExtraContent: extra,
		Images:       images,
		Files:        files,
		ReplyCtx:     rc,
	})
}

func (p *Platform) stopAttachmentWait() {
	p.attachmentStageMu.Lock()
	p.attachmentStageStopped = true
	pending := p.attachmentStages
	p.attachmentStages = nil
	cancel := p.attachmentStopCancel
	p.attachmentStageMu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, stage := range pending {
		if stage == nil {
			continue
		}
		if stage.timer != nil {
			stage.timer.Stop()
		}
		for _, item := range stage.items {
			if item != nil && item.cancel != nil {
				item.cancel()
			}
		}
	}
	p.attachmentWG.Wait()
}
