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

	defaultAttachmentWaitSecs  = 20
	maxAttachmentWaitSecs      = 3600
	maxStagedAttachments       = 20
	maxInboundCoalesceWindowMS = 60000
	maxCoalesceItems           = 20
	maxMediaUploadSkewMs       = 15 * 60 * 1000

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

func parseNonNegativeInt64(v any) (int64, error) {
	switch x := v.(type) {
	case int:
		if x < 0 {
			return 0, fmt.Errorf("must be >= 0, got %d", x)
		}
		return int64(x), nil
	case int32:
		if x < 0 {
			return 0, fmt.Errorf("must be >= 0, got %d", x)
		}
		return int64(x), nil
	case int64:
		if x < 0 {
			return 0, fmt.Errorf("must be >= 0, got %d", x)
		}
		return x, nil
	case uint:
		if uint64(x) > math.MaxInt64 {
			return 0, fmt.Errorf("out of range: %d", x)
		}
		return int64(x), nil
	case uint32:
		return int64(x), nil
	case uint64:
		if x > math.MaxInt64 {
			return 0, fmt.Errorf("out of range: %d", x)
		}
		return int64(x), nil
	case float32:
		f := float64(x)
		if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || math.Trunc(f) != f || f >= float64(math.MaxInt64) {
			return 0, fmt.Errorf("must be a non-negative integer, got %v", x)
		}
		return int64(f), nil
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) || x < 0 || math.Trunc(x) != x || x >= float64(math.MaxInt64) {
			return 0, fmt.Errorf("must be a non-negative integer, got %v", x)
		}
		return int64(x), nil
	default:
		return 0, fmt.Errorf("expected non-negative integer, got %T", v)
	}
}

func parseInboundCoalesceWindow(opts map[string]any) (time.Duration, error) {
	raw, ok := opts["inbound_coalesce_window_ms"]
	if !ok {
		return 0, nil
	}
	ms, err := parseNonNegativeInt64(raw)
	if err != nil {
		return 0, fmt.Errorf("weixin: inbound_coalesce_window_ms %w", err)
	}
	if ms > maxInboundCoalesceWindowMS {
		return 0, fmt.Errorf("weixin: inbound_coalesce_window_ms must be <= %d, got %d", maxInboundCoalesceWindowMS, ms)
	}
	return time.Duration(ms) * time.Millisecond, nil
}

func (p *Platform) inboundCoalesceEnabled() bool {
	return p != nil && p.inboundCoalesceWindow > 0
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

func (p *Platform) hasOpenStageOrCoalesce(sessionKey, userID string) bool {
	key := attachmentStageKey(sessionKey, userID)
	p.attachmentStageMu.Lock()
	defer p.attachmentStageMu.Unlock()
	if p.attachmentStageStopped {
		return false
	}
	if stage := p.attachmentStages[key]; stage != nil && len(stage.items) > 0 {
		return true
	}
	if batch := p.coalesceBatches[key]; batch != nil && len(batch.entries) > 0 {
		return true
	}
	return false
}

func (p *Platform) sealInboundCommitted(sessionKey string) {
	p.inboundOrderMu.Lock()
	if p.inboundCommitted == nil {
		p.inboundCommitted = make(map[string]int64)
	}
	if hw := p.inboundOrder[sessionKey]; hw > p.inboundCommitted[sessionKey] {
		p.inboundCommitted[sessionKey] = hw
	}
	p.inboundOrderMu.Unlock()
}

// admitInboundMessage enforces a per-session monotonic high-water mark at
// synchronous ingress so stale/replayed deliveries cannot enter or consume a
// newer staged or coalesced batch. When a stage or coalesce burst is currently
// open, an incoming media attachment whose client-side create_time_ms is
// slightly older than the burst's high-water mark (still >= committedFloor and
// within maxMediaUploadSkewMs) is admitted so slow CDN uploads join the active
// burst.
func (p *Platform) admitInboundMessage(sessionKey, userID string, createTimeMs int64, kind inboundKind) bool {
	if createTimeMs < 0 {
		return false
	}
	if createTimeMs == 0 {
		return true
	}
	openBurst := kind == inboundStageableAttachment && p.hasOpenStageOrCoalesce(sessionKey, userID)

	p.inboundOrderMu.Lock()
	defer p.inboundOrderMu.Unlock()
	if p.inboundOrder == nil {
		p.inboundOrder = make(map[string]int64)
	}
	if p.inboundCommitted == nil {
		p.inboundCommitted = make(map[string]int64)
	}
	highWater := p.inboundOrder[sessionKey]
	committedFloor := p.inboundCommitted[sessionKey]

	if createTimeMs >= highWater {
		p.inboundOrder[sessionKey] = createTimeMs
		switch kind {
		case inboundResetCommand, inboundSlashCommand, inboundControlText, inboundVoice:
			p.inboundCommitted[sessionKey] = createTimeMs
		case inboundOrdinaryText:
			if !p.inboundCoalesceEnabled() {
				p.inboundCommitted[sessionKey] = createTimeMs
			}
		}
		return true
	}

	return openBurst && createTimeMs >= committedFloor && (highWater-createTimeMs) <= maxMediaUploadSkewMs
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

	resetGen uint64
	cancel   context.CancelFunc
	done     chan struct{}

	// Written exclusively by the slot's download goroutine before close(done);
	// read only after <-done.
	images      []core.ImageAttachment
	files       []core.FileAttachment
	failedNotes []string
	aborted     bool
}

type attachmentStage struct {
	items    []*stagedAttachment
	timer    *time.Timer
	gen      uint64
	resetGen uint64
	handler  core.MessageHandler
}

type attachmentGen struct {
	gen    uint64
	ctx    context.Context
	cancel context.CancelFunc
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

func (p *Platform) ensureAttachmentGenLocked(key string) *attachmentGen {
	if p.attachmentGens == nil {
		p.attachmentGens = make(map[string]*attachmentGen)
	}
	if g := p.attachmentGens[key]; g != nil {
		return g
	}
	stopCtx := p.ensureAttachmentStopCtxLocked()
	ctx, cancel := context.WithCancel(stopCtx)
	g := &attachmentGen{
		gen:    1,
		ctx:    ctx,
		cancel: cancel,
	}
	p.attachmentGens[key] = g
	return g
}

func (p *Platform) ensureAttachmentGen(sessionKey, userID string) (uint64, context.Context) {
	key := attachmentStageKey(sessionKey, userID)
	p.attachmentStageMu.Lock()
	defer p.attachmentStageMu.Unlock()
	if p.attachmentStageStopped {
		return 0, nil
	}
	g := p.ensureAttachmentGenLocked(key)
	return g.gen, g.ctx
}

func (p *Platform) isAttachmentGenCurrent(sessionKey, userID string, gen uint64) bool {
	key := attachmentStageKey(sessionKey, userID)
	p.attachmentStageMu.Lock()
	defer p.attachmentStageMu.Unlock()
	if p.attachmentStageStopped {
		return false
	}
	if gen == 0 {
		return true
	}
	g := p.attachmentGens[key]
	return g != nil && g.gen == gen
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

// startSlotDownloadLocked prepares slot's cancel/done channels and increments
// attachmentWG while attachmentStageMu is held. The returned function must be
// called after unlocking attachmentStageMu.
func (p *Platform) startSlotDownloadLocked(key string, slot *stagedAttachment, h core.MessageHandler) func() {
	g := p.ensureAttachmentGenLocked(key)
	dlCtx, cancel := context.WithCancel(g.ctx)
	slot.resetGen = g.gen
	slot.cancel = cancel
	slot.done = make(chan struct{})
	slot.handler = h
	p.attachmentWG.Add(1)
	return func() {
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
	}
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
	startDL := p.startSlotDownloadLocked(key, slot, h)

	stage := p.attachmentStages[key]
	if stage == nil {
		stage = &attachmentStage{}
		p.attachmentStages[key] = stage
	}
	if stage.timer != nil {
		stage.timer.Stop()
	}
	stage.handler = h
	stage.resetGen = slot.resetGen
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
	p.attachmentStageMu.Unlock()

	slog.Info("weixin: staged attachment",
		"session_key", sessionKey, "message_id", slot.msgID,
		"create_time_ms", slot.createTimeMs,
		"staged", stagedCount, "wait", p.attachmentWaitWindow())

	startDL()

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
	if sessionKey, _, ok := strings.Cut(key, "\x00"); ok {
		p.sealInboundCommitted(sessionKey)
	}
	p.dispatchStagedBatch(items, h)
}

func (p *Platform) takeStagedAttachments(sessionKey, userID string) ([]*stagedAttachment, uint64, context.Context) {
	key := attachmentStageKey(sessionKey, userID)
	p.attachmentStageMu.Lock()
	stage := p.attachmentStages[key]
	if stage == nil {
		p.attachmentStageMu.Unlock()
		return nil, 0, nil
	}
	delete(p.attachmentStages, key)
	if stage.timer != nil {
		stage.timer.Stop()
	}
	items := stage.items
	resetGen := stage.resetGen
	var genCtx context.Context
	if g := p.attachmentGens[key]; g != nil {
		if resetGen == 0 {
			resetGen = g.gen
		}
		if g.gen == resetGen {
			genCtx = g.ctx
		}
	}
	p.attachmentStageMu.Unlock()

	if !p.inboundCoalesceEnabled() {
		p.sealInboundCommitted(sessionKey)
	}
	return items, resetGen, genCtx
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

	batch := p.coalesceBatches[key]
	delete(p.coalesceBatches, key)
	var entries []*coalesceEntry
	if batch != nil {
		if batch.timer != nil {
			batch.timer.Stop()
		}
		entries = batch.entries
	}

	var prevCancel context.CancelFunc
	if g := p.attachmentGens[key]; g != nil {
		prevCancel = g.cancel
		if !p.attachmentStageStopped {
			stopCtx := p.ensureAttachmentStopCtxLocked()
			ctx, cancel := context.WithCancel(stopCtx)
			p.attachmentGens[key] = &attachmentGen{
				gen:    g.gen + 1,
				ctx:    ctx,
				cancel: cancel,
			}
		} else {
			delete(p.attachmentGens, key)
		}
	}
	p.attachmentStageMu.Unlock()

	p.sealInboundCommitted(sessionKey)
	if prevCancel != nil {
		prevCancel()
	}
	for _, item := range items {
		if item != nil && item.cancel != nil {
			item.cancel()
		}
	}
	for _, entry := range entries {
		if entry != nil && entry.slot != nil && entry.slot.cancel != nil {
			entry.slot.cancel()
		}
	}
	clearedCount := len(items) + len(entries)
	if len(items) > 0 {
		slog.Info("weixin: staged attachments cleared by /new", "session_key", sessionKey, "count", len(items))
	} else if len(entries) > 0 {
		slog.Info("weixin: coalesced batch cleared by /new", "session_key", sessionKey, "count", len(entries))
	} else if prevCancel != nil {
		slog.Info("weixin: attachment generation reset by /new", "session_key", sessionKey)
	}
	return clearedCount
}

func (p *Platform) waitStagedAttachments(ctx context.Context, items []*stagedAttachment) (images []core.ImageAttachment, files []core.FileAttachment, notes []string, cancelled bool) {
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
		if slot.aborted || p.isAttachmentStopped() {
			return nil, nil, nil, true
		}
		if slot.resetGen != 0 && !p.isAttachmentGenCurrent(slot.sessionKey, slot.userID, slot.resetGen) {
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
	images, files, notes, cancelled := p.waitStagedAttachments(p.attachmentWaitCtx(), items)
	if cancelled || p.isAttachmentStopped() {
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
	var last *stagedAttachment
	var batchResetGen uint64
	for _, item := range items {
		if item == nil {
			continue
		}
		last = item
		if batchResetGen == 0 && item.resetGen != 0 {
			batchResetGen = item.resetGen
		}
	}
	if last == nil {
		return
	}
	rc := p.batchReplyContext(items)
	var body, extra string
	if len(images) == 0 && len(files) == 0 {
		body = inboundMediaFailureNotice
	} else if len(notes) > 0 {
		extra = strings.Join(notes, "\n")
	}

	p.dispatchOrderMu.Lock()
	defer p.dispatchOrderMu.Unlock()
	if p.isAttachmentStopped() || (batchResetGen != 0 && !p.isAttachmentGenCurrent(last.sessionKey, last.userID, batchResetGen)) {
		return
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

type coalesceEntry struct {
	msgID        string
	createTimeMs int64
	sessionKey   string
	userID       string
	replyCtx     *replyContext
	body         string
	slot         *stagedAttachment
	resetGen     uint64
}

type coalesceBatch struct {
	entries []*coalesceEntry
	timer   *time.Timer
	gen     uint64
	handler core.MessageHandler
}

func (p *Platform) appendCoalesceEntriesLocked(key string, newEntries []*coalesceEntry, h core.MessageHandler) (overflow []*coalesceEntry) {
	if p.coalesceBatches == nil {
		p.coalesceBatches = make(map[string]*coalesceBatch)
	}
	g := p.ensureAttachmentGenLocked(key)
	batch := p.coalesceBatches[key]
	if batch == nil {
		batch = &coalesceBatch{}
		p.coalesceBatches[key] = batch
	}
	if batch.timer != nil {
		batch.timer.Stop()
	}
	batch.handler = h
	for _, entry := range newEntries {
		if entry != nil && entry.resetGen == 0 {
			entry.resetGen = g.gen
		}
	}
	batch.entries = append(batch.entries, newEntries...)

	if n := len(batch.entries); n > maxCoalesceItems {
		overflow = append([]*coalesceEntry(nil), batch.entries[:n-maxCoalesceItems]...)
		batch.entries = append([]*coalesceEntry(nil), batch.entries[n-maxCoalesceItems:]...)
		p.attachmentWG.Add(1)
	}

	batch.gen++
	ref, gen := batch, batch.gen
	batch.timer = time.AfterFunc(p.inboundCoalesceWindow, func() {
		p.expireCoalesceBatch(key, ref, gen)
	})
	return overflow
}

func (p *Platform) appendAttachmentToActiveCoalesce(sessionKey, userID string, slot *stagedAttachment, h core.MessageHandler) bool {
	if slot == nil {
		return false
	}
	key := attachmentStageKey(sessionKey, userID)

	p.attachmentStageMu.Lock()
	if p.attachmentStageStopped || p.coalesceBatches == nil || p.coalesceBatches[key] == nil {
		p.attachmentStageMu.Unlock()
		return false
	}
	startDL := p.startSlotDownloadLocked(key, slot, h)
	entry := &coalesceEntry{
		msgID:        slot.msgID,
		createTimeMs: slot.createTimeMs,
		sessionKey:   sessionKey,
		userID:       userID,
		replyCtx:     slot.replyCtx,
		slot:         slot,
		resetGen:     slot.resetGen,
	}
	overflow := p.appendCoalesceEntriesLocked(key, []*coalesceEntry{entry}, h)
	entryCount := len(p.coalesceBatches[key].entries)
	p.attachmentStageMu.Unlock()

	slog.Info("weixin: coalescing inbound message",
		"session_key", sessionKey, "message_id", slot.msgID,
		"create_time_ms", slot.createTimeMs,
		"entries", entryCount, "window", p.inboundCoalesceWindow)

	startDL()
	if len(overflow) > 0 {
		go func() {
			defer p.attachmentWG.Done()
			p.dispatchCoalesceBatch(overflow, h)
		}()
	}
	return true
}

func (p *Platform) enqueueCoalesce(sessionKey, userID string, staged []*stagedAttachment, entry *coalesceEntry, h core.MessageHandler) bool {
	key := attachmentStageKey(sessionKey, userID)

	p.attachmentStageMu.Lock()
	if p.attachmentStageStopped {
		p.attachmentStageMu.Unlock()
		return false
	}
	if staged == nil && p.attachmentWaitNextEnabled() {
		if stage := p.attachmentStages[key]; stage != nil {
			delete(p.attachmentStages, key)
			if stage.timer != nil {
				stage.timer.Stop()
			}
			staged = stage.items
		}
	}

	var entries []*coalesceEntry
	for _, s := range staged {
		if s == nil {
			continue
		}
		entries = append(entries, &coalesceEntry{
			msgID:        s.msgID,
			createTimeMs: s.createTimeMs,
			sessionKey:   s.sessionKey,
			userID:       s.userID,
			replyCtx:     s.replyCtx,
			slot:         s,
			resetGen:     s.resetGen,
		})
	}
	var startDL func()
	g := p.ensureAttachmentGenLocked(key)
	if entry != nil {
		entry.resetGen = g.gen
		if entry.slot != nil {
			startDL = p.startSlotDownloadLocked(key, entry.slot, h)
		}
		entries = append(entries, entry)
	}
	overflow := p.appendCoalesceEntriesLocked(key, entries, h)
	entryCount := len(p.coalesceBatches[key].entries)
	p.attachmentStageMu.Unlock()

	if entry != nil {
		slog.Info("weixin: coalescing inbound message",
			"session_key", sessionKey, "message_id", entry.msgID,
			"create_time_ms", entry.createTimeMs,
			"entries", entryCount, "window", p.inboundCoalesceWindow)
	}

	if startDL != nil {
		startDL()
	}
	if len(overflow) > 0 {
		go func() {
			defer p.attachmentWG.Done()
			p.dispatchCoalesceBatch(overflow, h)
		}()
	}
	return true
}

func (p *Platform) expireCoalesceBatch(key string, ref *coalesceBatch, gen uint64) {
	p.attachmentStageMu.Lock()
	if p.attachmentStageStopped {
		p.attachmentStageMu.Unlock()
		return
	}
	current, ok := p.coalesceBatches[key]
	if !ok || current != ref || current.gen != gen {
		p.attachmentStageMu.Unlock()
		return
	}
	delete(p.coalesceBatches, key)
	entries := ref.entries
	h := ref.handler
	p.attachmentWG.Add(1)
	p.attachmentStageMu.Unlock()

	defer p.attachmentWG.Done()
	if sessionKey, _, ok := strings.Cut(key, "\x00"); ok {
		p.sealInboundCommitted(sessionKey)
	}
	p.dispatchCoalesceBatch(entries, h)
}

func (p *Platform) takeCoalesceBatch(sessionKey, userID string) ([]*coalesceEntry, core.MessageHandler) {
	key := attachmentStageKey(sessionKey, userID)
	p.attachmentStageMu.Lock()
	batch := p.coalesceBatches[key]
	if batch == nil {
		p.attachmentStageMu.Unlock()
		return nil, nil
	}
	delete(p.coalesceBatches, key)
	if batch.timer != nil {
		batch.timer.Stop()
	}
	entries := batch.entries
	h := batch.handler
	p.attachmentStageMu.Unlock()

	p.sealInboundCommitted(sessionKey)
	return entries, h
}

func (p *Platform) coalesceReplyContext(entries []*coalesceEntry) *replyContext {
	if len(entries) == 0 {
		return nil
	}
	last := entries[len(entries)-1]
	var tok string
	for i := len(entries) - 1; i >= 0; i-- {
		if entries[i] != nil && entries[i].replyCtx != nil {
			if t := strings.TrimSpace(entries[i].replyCtx.contextToken); t != "" {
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

func (p *Platform) dispatchCoalesceBatch(entries []*coalesceEntry, h core.MessageHandler) {
	if len(entries) == 0 {
		return
	}
	p.coalesceDeliverMu.Lock()
	defer p.coalesceDeliverMu.Unlock()

	var slots []*stagedAttachment
	var textParts []string
	var last *coalesceEntry
	var batchResetGen uint64
	for _, e := range entries {
		if e == nil {
			continue
		}
		last = e
		if batchResetGen == 0 && e.resetGen != 0 {
			batchResetGen = e.resetGen
		}
		if t := strings.TrimSpace(e.body); t != "" {
			textParts = append(textParts, t)
		}
		if e.slot != nil {
			if batchResetGen == 0 && e.slot.resetGen != 0 {
				batchResetGen = e.slot.resetGen
			}
			slots = append(slots, e.slot)
		}
	}
	if last == nil {
		return
	}
	var images []core.ImageAttachment
	var files []core.FileAttachment
	var notes []string
	if len(slots) > 0 {
		var cancelled bool
		images, files, notes, cancelled = p.waitStagedAttachments(p.attachmentWaitCtx(), slots)
		if cancelled || p.isAttachmentStopped() {
			return
		}
	} else if p.isAttachmentStopped() {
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

	body := strings.Join(textParts, "\n")
	extra := strings.Join(notes, "\n")
	if strings.TrimSpace(body) == "" && len(images) == 0 && len(files) == 0 {
		body = inboundMediaFailureNotice
		extra = ""
	}
	rc := p.coalesceReplyContext(entries)

	p.dispatchOrderMu.Lock()
	defer p.dispatchOrderMu.Unlock()
	if p.isAttachmentStopped() || (batchResetGen != 0 && !p.isAttachmentGenCurrent(last.sessionKey, last.userID, batchResetGen)) {
		return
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
	pendingCoalesce := p.coalesceBatches
	p.coalesceBatches = nil
	gens := p.attachmentGens
	p.attachmentGens = nil
	cancel := p.attachmentStopCancel
	p.attachmentStageMu.Unlock()

	if cancel != nil {
		cancel()
	}
	for _, g := range gens {
		if g != nil && g.cancel != nil {
			g.cancel()
		}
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
	for _, batch := range pendingCoalesce {
		if batch == nil {
			continue
		}
		if batch.timer != nil {
			batch.timer.Stop()
		}
		for _, entry := range batch.entries {
			if entry != nil && entry.slot != nil && entry.slot.cancel != nil {
				entry.slot.cancel()
			}
		}
	}
	p.attachmentWG.Wait()
}
