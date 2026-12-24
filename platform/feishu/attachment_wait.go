package feishu

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
	larkim "github.com/larksuite/oapi-sdk-go/v3/service/im/v1"
)

// attachment_wait (issues #2186 and #2135) changes when attachment-only
// messages are dispatched.
//
//	"off"     — default; dispatch them immediately, unchanged #1099 behaviour.
//	"mention" — stage them per (thread, sender) and hand them over with the
//	            same sender's next @bot message in that thread. Staged items
//	            expire after attachment_wait_secs and are then dropped.
//
// "next" stages attachment-only messages until the same sender's next
// ordinary content message, or dispatches them alone after a short timeout.
const (
	attachmentWaitOff     = "off"
	attachmentWaitMention = "mention"
	attachmentWaitNext    = "next"

	defaultAttachmentWaitSecs = 1800
	maxAttachmentWaitSecs     = 86400
	defaultNextWaitSecs       = 20
	maxNextWaitSecs           = 3600

	// maxStagedAttachments bounds one (thread, sender) stage. Only metadata is
	// kept until release, so this guards against unbounded growth in a topic
	// where someone uploads many files and never mentions the bot.
	maxStagedAttachments = 20
)

func parseAttachmentWaitOptions(name string, opts map[string]any) (string, time.Duration, error) {
	mode := attachmentWaitOff
	if raw, ok := opts["attachment_wait"]; ok {
		s, isString := raw.(string)
		if !isString {
			return "", 0, fmt.Errorf("%s: attachment_wait must be a string, got %T", name, raw)
		}
		switch v := strings.ToLower(strings.TrimSpace(s)); v {
		case "", attachmentWaitOff:
			mode = attachmentWaitOff
		case attachmentWaitMention:
			mode = attachmentWaitMention
		case attachmentWaitNext:
			mode = attachmentWaitNext
		default:
			return "", 0, fmt.Errorf(`%s: attachment_wait must be "off", "mention" or "next", got %q`, name, s)
		}
	}
	secs := int64(defaultAttachmentWaitSecs)
	if mode == attachmentWaitNext {
		secs = defaultNextWaitSecs
	}
	if raw, ok := opts["attachment_wait_secs"]; ok {
		v, err := coerceMilliseconds(raw) // generic numeric coercion; the unit here is seconds
		if err != nil || v <= 0 || (mode != attachmentWaitNext && v > maxAttachmentWaitSecs) {
			return "", 0, fmt.Errorf("%s: attachment_wait_secs must be a positive integer (at most %d in mention mode)", name, maxAttachmentWaitSecs)
		}
		secs = v
	}
	if mode == attachmentWaitNext && secs > maxNextWaitSecs {
		secs = maxNextWaitSecs
	}
	return mode, time.Duration(secs) * time.Second, nil
}

// stagedAttachment is the metadata of one attachment message. Media bytes are
// fetched on release; mention-mode expiration drops metadata without IO.
type stagedAttachment struct {
	messageID    string
	strictToken  *core.InboundAdmission
	createTimeMs int64
	msgType      string
	content      string
	// next-mode timeout needs the original dispatch destination.
	sessionKey string
	userID     string
	chatID     string
	replyCtx   replyContext
	parentID   string
}

type attachmentStage struct {
	items []stagedAttachment
	timer *time.Timer
	gen   uint64
}

// Epochs exist only while a strict stage lease is in flight. A clear advances
// that key's epoch, so a late failed claim cannot restore pre-clear members.
type stageClearEpoch struct {
	value  uint64
	leases int
}

// A strict trigger borrows staged metadata until Core publishes the entire
// provider-member claim. Detaching under stageMu prevents a timer or another
// trigger from dispatching those same members while the claim is in flight.
type strictStageLease struct {
	p     *Platform
	key   string
	items []stagedAttachment
	epoch uint64
	done  bool
}

func (p *Platform) reserveStrictStage(sessionKey, userID string) *strictStageLease {
	key := attachmentStageKey(sessionKey, userID)
	p.attachmentStageMu.Lock()
	defer p.attachmentStageMu.Unlock()
	stage := p.attachmentStages[key]
	if stage == nil || len(stage.items) == 0 {
		return nil
	}
	delete(p.attachmentStages, key)
	if stage.timer != nil {
		stage.timer.Stop()
	}
	if p.attachmentStageEpochs == nil {
		p.attachmentStageEpochs = make(map[string]*stageClearEpoch)
	}
	clear := p.attachmentStageEpochs[key]
	if clear == nil {
		clear = &stageClearEpoch{}
		p.attachmentStageEpochs[key] = clear
	}
	clear.leases++
	return &strictStageLease{p: p, key: key, items: stage.items, epoch: clear.value}
}

func (lease *strictStageLease) finish(claimed bool) {
	if lease == nil {
		return
	}
	p := lease.p
	p.attachmentStageMu.Lock()
	defer p.attachmentStageMu.Unlock()
	if lease.done {
		return
	}
	lease.done = true
	clear := p.attachmentStageEpochs[lease.key]
	validEpoch := clear != nil && clear.value == lease.epoch
	if clear != nil {
		clear.leases--
		if clear.leases == 0 {
			delete(p.attachmentStageEpochs, lease.key)
		}
	}
	if claimed || p.attachmentStageStopped || !validEpoch {
		return
	}
	if p.attachmentStages == nil {
		p.attachmentStages = make(map[string]*attachmentStage)
	}
	stage := p.attachmentStages[lease.key]
	if stage == nil {
		stage = &attachmentStage{}
		p.attachmentStages[lease.key] = stage
	}
	if stage.timer != nil {
		stage.timer.Stop()
	}
	stage.items = append(append([]stagedAttachment(nil), lease.items...), stage.items...)
	stage.gen++
	ref, gen := stage, stage.gen
	stage.timer = time.AfterFunc(p.attachmentWaitWindow(), func() { p.expireAttachmentStage(lease.key, ref, gen) })
}

func (p *Platform) attachmentWaitMentionEnabled() bool {
	return p.attachmentWait == attachmentWaitMention
}

func (p *Platform) attachmentWaitNextEnabled() bool {
	return p.attachmentWait == attachmentWaitNext
}

func (p *Platform) attachmentWaitWindow() time.Duration {
	if p.attachmentWaitTTL > 0 {
		return p.attachmentWaitTTL
	}
	if p.attachmentWaitNextEnabled() {
		return defaultNextWaitSecs * time.Second
	}
	return defaultAttachmentWaitSecs * time.Second
}

// canStageAttachment reports whether an attachment type can be staged.
// Audio is excluded: a voice message is itself the
// instruction, and core.Message carries a single Audio field, so it keeps the
// current #1099 dispatch.
func canStageAttachment(msgType string) bool {
	switch msgType {
	case "image", "file", "media":
		return true
	}
	return false
}

func attachmentStageKey(sessionKey, userID string) string {
	return sessionKey + "\x00" + userID
}

// stageAttachment records an attachment for later release. It runs
// synchronously in onMessage so the same sender's next message sees it.
func (p *Platform) stageAttachment(sessionKey, userID string, item stagedAttachment) {
	key := attachmentStageKey(sessionKey, userID)
	p.attachmentStageMu.Lock()
	if p.attachmentStageStopped {
		p.attachmentStageMu.Unlock()
		return
	}
	if p.attachmentStages == nil {
		p.attachmentStages = make(map[string]*attachmentStage)
	}
	stage := p.attachmentStages[key]
	if stage == nil {
		stage = &attachmentStage{}
		p.attachmentStages[key] = stage
	}
	if stage.timer != nil {
		stage.timer.Stop()
	}
	stage.items = append(stage.items, item)
	var overflow []stagedAttachment
	if n := len(stage.items); n > maxStagedAttachments {
		if p.attachmentWaitNextEnabled() {
			overflow = append([]stagedAttachment(nil), stage.items[:n-maxStagedAttachments]...)
			p.attachmentStageWG.Add(1)
		} else {
			slog.Warn(p.tag()+": staged attachment limit reached, dropping oldest",
				"session_key", sessionKey, "dropped_message_id", stage.items[0].messageID)
		}
		stage.items = append([]stagedAttachment(nil), stage.items[n-maxStagedAttachments:]...)
	}
	ref := stage
	stage.gen++
	gen := stage.gen
	stage.timer = time.AfterFunc(p.attachmentWaitWindow(), func() {
		p.expireAttachmentStage(key, ref, gen)
	})
	stagedCount := len(stage.items)
	p.attachmentStageMu.Unlock()
	slog.Info(p.tag()+": staged attachment",
		"session_key", sessionKey, "message_id", item.messageID, "msg_type", item.msgType,
		"mode", p.attachmentWait, "staged", stagedCount, "wait", p.attachmentWaitWindow())
	if len(overflow) > 0 {
		go func() {
			defer p.attachmentStageWG.Done()
			p.releaseNextAttachments(overflow)
		}()
	}
}

// expireAttachmentStage drops the stage iff it has not been superseded,
// renewed, taken or cleared since the timer was armed.
func (p *Platform) expireAttachmentStage(key string, ref *attachmentStage, gen uint64) {
	p.attachmentStageMu.Lock()
	current, ok := p.attachmentStages[key]
	if !ok || current != ref || current.gen != gen {
		p.attachmentStageMu.Unlock()
		return
	}
	delete(p.attachmentStages, key)
	if p.attachmentWaitNextEnabled() {
		p.attachmentStageWG.Add(1)
	}
	p.attachmentStageMu.Unlock()
	if p.attachmentWaitNextEnabled() {
		defer p.attachmentStageWG.Done()
		p.releaseNextAttachments(ref.items)
		return
	}
	slog.Info(p.tag()+": staged attachments expired without @bot message", "count", len(ref.items))
}

// releaseNextAttachments dispatches a timed-out batch as one attachment-only
// message. Removing the stage under the mutex before calling this function
// makes timeout, next-content release and Stop mutually exclusive.
func (p *Platform) releaseNextAttachments(items []stagedAttachment) {
	if len(items) == 0 {
		return
	}
	var last stagedAttachment
	for _, item := range items {
		if !p.isMessageRecalled(item.messageID) {
			last = item
		}
	}
	if last.messageID == "" {
		return
	}
	rctx := last.replyCtx
	parentID := ""
	for _, item := range items {
		if item.replyCtx.bootstrapThread {
			rctx.bootstrapThread = true
			parentID = item.parentID
			break
		}
	}
	p.dispatchMessageWithHistory(context.Background(), "text", `{"text":""}`, nil,
		last.messageID, last.sessionKey, last.userID, last.chatID, rctx, parentID, last.createTimeMs,
		groupHistoryContext{}, items)
}

// takeStagedAttachments removes and returns the sender's staged attachments
// for this session. Called synchronously in onMessage for the releasing message.
func (p *Platform) takeStagedAttachments(sessionKey, userID string) []stagedAttachment {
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

func (p *Platform) hasStagedAttachments(sessionKey, userID string) bool {
	key := attachmentStageKey(sessionKey, userID)
	p.attachmentStageMu.Lock()
	defer p.attachmentStageMu.Unlock()
	stage := p.attachmentStages[key]
	return stage != nil && len(stage.items) > 0
}

func (p *Platform) clearStagedAttachments(sessionKey, userID string) {
	count := p.clearStagedAttachmentsState(sessionKey, userID)
	if count > 0 {
		slog.Info(p.tag()+": staged attachments cleared by /new", "session_key", sessionKey, "count", count)
	}
}

// clearStagedAttachmentsState is safe to call from the Core admission gate:
// it only takes the stage mutex and never logs, downloads or calls Core.
func (p *Platform) clearStagedAttachmentsState(sessionKey, userID string) int {
	key := attachmentStageKey(sessionKey, userID)
	p.attachmentStageMu.Lock()
	stage := p.attachmentStages[key]
	delete(p.attachmentStages, key)
	if stage != nil && stage.timer != nil {
		stage.timer.Stop()
	}
	if clear := p.attachmentStageEpochs[key]; clear != nil {
		clear.value++
	}
	p.attachmentStageMu.Unlock()
	if stage != nil && len(stage.items) > 0 {
		return len(stage.items)
	}
	return 0
}

// dropAllStagedAttachments is called from Stop(). Mention-mode stages are
// dropped; next-mode stages are dispatched as attachment-only messages.
func (p *Platform) dropAllStagedAttachments() {
	p.attachmentStageMu.Lock()
	p.attachmentStageStopped = true
	pending := p.attachmentStages
	p.attachmentStages = nil
	p.attachmentStageMu.Unlock()
	for _, stage := range pending {
		if stage.timer != nil {
			stage.timer.Stop()
		}
		if p.attachmentWaitNextEnabled() {
			p.releaseNextAttachments(stage.items)
		}
	}
	p.attachmentStageWG.Wait()
}

// nextContentMessage excludes commands and empty mentions. A staged batch is
// consumed only by an actual instruction from the same sender.
func (p *Platform) nextContentMessage(msgType, content string, mentions []*larkim.MentionEvent) bool {
	if msgType != "text" && msgType != "post" {
		return false
	}
	if p.mentionedCommand(msgType, content, mentions) != "" {
		return false
	}
	if msgType == "text" {
		var body struct {
			Text string `json:"text"`
		}
		if json.Unmarshal([]byte(content), &body) != nil {
			return false
		}
		text := strings.TrimSpace(stripMentions(body.Text, mentions, p.getBotOpenID()))
		return text != "" && !strings.HasPrefix(text, "!") &&
			!strings.HasPrefix(text, "askq:") && !strings.HasPrefix(text, "perm:") && !strings.HasPrefix(text, "cmd:")
	}
	return true // a rich-text post has content by definition
}

// mentionedCommand returns the lower-cased slash command of an @bot text
// message, or "" when the message is not a command.
func (p *Platform) mentionedCommand(msgType, content string, mentions []*larkim.MentionEvent) string {
	if msgType != "text" {
		return ""
	}
	var body struct {
		Text string `json:"text"`
	}
	if json.Unmarshal([]byte(content), &body) != nil {
		return ""
	}
	fields := strings.Fields(stripMentions(body.Text, mentions, p.getBotOpenID()))
	if len(fields) == 0 || !strings.HasPrefix(fields[0], "/") {
		return ""
	}
	return strings.ToLower(fields[0])
}

// downloadStagedAttachments fetches the bytes of released attachments.
// Recalled items are skipped. A failed download is reported as a note so the
// agent knows something the user referred to is missing.
func (p *Platform) downloadStagedAttachments(_ context.Context, items []stagedAttachment) ([]core.ImageAttachment, []core.FileAttachment, []string) {
	var images []core.ImageAttachment
	var files []core.FileAttachment
	var notes []string
	for _, item := range items {
		if p.isMessageRecalled(item.messageID) {
			slog.Debug(p.tag()+": recalled staged attachment skipped", "message_id", item.messageID)
			continue
		}
		var body struct {
			ImageKey string `json:"image_key"`
			FileKey  string `json:"file_key"`
			FileName string `json:"file_name"`
		}
		if err := json.Unmarshal([]byte(item.content), &body); err != nil {
			slog.Error(p.tag()+": failed to parse staged attachment", "message_id", item.messageID, "error", err)
			continue
		}
		switch item.msgType {
		case "image":
			data, mimeType, err := p.downloadImage(item.messageID, body.ImageKey)
			if err != nil {
				slog.Error(p.tag()+": download staged image failed", "message_id", item.messageID, "error", err)
				notes = append(notes, "[an earlier image could not be downloaded]")
				continue
			}
			images = append(images, core.ImageAttachment{MimeType: mimeType, Data: data})
		case "file", "media":
			name := body.FileName
			if name == "" && item.msgType == "media" {
				name = "video.mp4"
			}
			data, err := p.downloadResource(item.messageID, body.FileKey, "file")
			if err != nil {
				slog.Error(p.tag()+": download staged file failed", "message_id", item.messageID, "error", err)
				notes = append(notes, fmt.Sprintf("[earlier file %q could not be downloaded]", name))
				continue
			}
			mimeType := http.DetectContentType(data)
			if item.msgType == "media" {
				mimeType = "video/mp4"
			}
			files = append(files, core.FileAttachment{MimeType: mimeType, Data: data, FileName: name})
		}
	}
	return images, files, notes
}
