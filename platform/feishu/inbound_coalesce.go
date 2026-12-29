package feishu

import (
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

type inboundBatch struct {
	messages    []*core.Message
	memberCount int
	timer       *time.Timer
	sequence    uint64
}

// Only plain text and images participate. Commands, permission decisions,
// AskUserQuestion answers, quoted context and other attachment types preserve
// immediate dispatch.
func canCoalesceInbound(msg *core.Message) bool {
	// Ingress rejected this delivery's original create_time. Keep it
	// separate so a newer text cannot lend its timestamp to stale media.
	// Core still makes the final watermark decision on the original message.
	if rctx, ok := msg.ReplyCtx.(replyContext); ok && !rctx.admittedBeforeAsync && msg.UserMessageTimeMs > 0 {
		return false
	}
	content := strings.TrimSpace(msg.Content)
	return msg.SessionKey != "" && msg.UserID != "" &&
		!msg.IsPermissionResponse && !msg.FromVoice && msg.ModeOverride == "" &&
		msg.ExtraContent == "" && len(msg.Files) == 0 && msg.Audio == nil && msg.Location == nil &&
		!strings.HasPrefix(content, "/") && !strings.HasPrefix(content, "askq:") &&
		(content != "" || len(msg.Images) > 0)
}

// dispatchControlMessage delivers a card control callback (askq:, perm:,
// cmd:) on its own, never merged into a coalesced burst. Core recognises these
// callbacks by their exact content, so joining one with neighbouring text
// would turn an option click into free text. A burst already buffered for the
// session is flushed first so the callback cannot overtake messages the user
// sent before clicking.
func (p *Platform) dispatchControlMessage(msg *core.Message) {
	if p.inboundCoalesceWindow <= 0 || msg == nil {
		p.deliverCoreMessage(msg)
		return
	}
	p.inboundDispatchMu.Lock()
	defer p.inboundDispatchMu.Unlock()
	p.populateWorkspaceChannelKeys(msg)
	p.flushInboundSession(msg.SessionKey)
	p.deliverCoreMessage(msg)
}

func (p *Platform) coalesceInboundMessage(msg *core.Message) {
	if p.getHandler() == nil || p.isMessageRecalled(msg.MessageID) {
		return
	}
	if !canCoalesceInbound(msg) {
		p.flushInboundSession(msg.SessionKey)
		p.deliverCoreMessage(msg)
		return
	}
	p.inboundCoalesceMu.Lock()
	if p.inboundCoalesceStopped {
		p.inboundCoalesceMu.Unlock()
		p.deliverCoreMessage(msg)
		return
	}
	if p.inboundCoalesce == nil {
		p.inboundCoalesce = make(map[string]*inboundBatch)
	}
	batch := p.inboundCoalesce[msg.SessionKey]
	members := 1
	if p.strictInbound {
		if rc, ok := msg.ReplyCtx.(replyContext); ok {
			members = len(rc.strictTokens)
		}
	}
	if batch != nil {
		first := batch.messages[0]
		if first.UserID != msg.UserID || first.ChannelKey != msg.ChannelKey || first.LegacyChannelKey != msg.LegacyChannelKey ||
			(p.strictInbound && batch.memberCount+members > 64) {
			delete(p.inboundCoalesce, msg.SessionKey)
			batch.timer.Stop()
			p.inboundCoalesceMu.Unlock()
			p.deliverInboundBatch(batch)
			p.coalesceInboundMessage(msg)
			return
		}
	} else {
		batch = &inboundBatch{}
		p.inboundCoalesce[msg.SessionKey] = batch
	}
	if batch.timer != nil {
		batch.timer.Stop()
	}
	copy := *msg
	copy.Images = append([]core.ImageAttachment(nil), msg.Images...)
	copy.ReplayIDs = append([]string(nil), msg.ReplayIDs...)
	batch.messages = append(batch.messages, &copy)
	batch.memberCount += members
	batch.sequence++
	sequence := batch.sequence
	sessionKey := msg.SessionKey
	batch.timer = time.AfterFunc(p.inboundCoalesceWindow, func() {
		p.inboundDispatchMu.Lock()
		defer p.inboundDispatchMu.Unlock()
		p.inboundCoalesceMu.Lock()
		if p.inboundCoalesce[sessionKey] != batch || batch.sequence != sequence {
			p.inboundCoalesceMu.Unlock()
			return
		}
		delete(p.inboundCoalesce, sessionKey)
		p.inboundCoalesceMu.Unlock()
		p.deliverInboundBatch(batch)
	})
	p.inboundCoalesceMu.Unlock()
}

func (p *Platform) flushInboundSession(session string) {
	p.inboundCoalesceMu.Lock()
	batch := p.inboundCoalesce[session]
	delete(p.inboundCoalesce, session)
	if batch != nil && batch.timer != nil {
		batch.timer.Stop()
	}
	p.inboundCoalesceMu.Unlock()
	if batch != nil {
		p.deliverInboundBatch(batch)
	}
}

func (p *Platform) flushInboundCoalesced() {
	p.inboundDispatchMu.Lock()
	defer p.inboundDispatchMu.Unlock()
	p.inboundCoalesceMu.Lock()
	p.inboundCoalesceStopped = true
	pending := p.inboundCoalesce
	p.inboundCoalesce = nil
	for _, batch := range pending {
		batch.timer.Stop()
	}
	p.inboundCoalesceMu.Unlock()
	for _, batch := range pending {
		p.deliverInboundBatch(batch)
	}
}

func (p *Platform) deliverInboundBatch(batch *inboundBatch) {
	var merged *core.Message
	var callbacks []func()
	var strictTokens []*core.InboundAdmission
	for _, msg := range batch.messages {
		if p.isMessageRecalled(msg.MessageID) {
			if rc, ok := msg.ReplyCtx.(replyContext); ok && p.strictEngine != nil {
				for _, token := range rc.strictTokens {
					_ = p.strictEngine.CancelInbound(token)
				}
			}
			continue
		}
		if p.strictInbound {
			if rc, ok := msg.ReplyCtx.(replyContext); ok {
				strictTokens = append(strictTokens, rc.strictTokens...)
			}
		}
		if merged == nil {
			copy := *msg
			copy.Images = append([]core.ImageAttachment(nil), msg.Images...)
			copy.ReplayIDs = append([]string(nil), msg.ReplayIDs...)
			merged = &copy
		} else {
			merged.Content = joinFeishuExtraContent(merged.Content, msg.Content)
			merged.Images = append(merged.Images, msg.Images...)
			merged.ReplayIDs = append(merged.ReplayIDs, msg.ReplayIDs...)
			if msg.UserMessageTimeMs >= merged.UserMessageTimeMs {
				merged.MessageID = msg.MessageID
				merged.UserMessageTimeMs = msg.UserMessageTimeMs
				merged.ReplyCtx = msg.ReplyCtx
			}
		}
		if msg.MessageID != "" {
			merged.ReplayIDs = append(merged.ReplayIDs, msg.MessageID)
		}
		if msg.OnAccepted != nil {
			callbacks = append(callbacks, msg.OnAccepted)
		}
	}
	if merged == nil {
		return
	}
	if p.strictInbound {
		rc, ok := merged.ReplyCtx.(replyContext)
		if !ok {
			return
		}
		rc.strictTokens = strictTokens
		merged.ReplyCtx = rc
	}
	var once sync.Once
	merged.OnAccepted = func() {
		once.Do(func() {
			for _, callback := range callbacks {
				callback()
			}
		})
	}
	p.deliverCoreMessage(merged)
}
