package slack

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/chenhg5/cc-connect/core"

	"github.com/slack-go/slack"
	"github.com/slack-go/slack/slackevents"
	"github.com/slack-go/slack/socketmode"
)

func init() {
	core.RegisterPlatform("slack", New)
}

type replyContext struct {
	channel   string
	timestamp string // thread_ts for threading replies
	msgTS     string // ts of the message that triggered this turn (reaction target)
}

// reactionTS returns the timestamp reactions should target: the triggering
// message itself when known, otherwise the thread root. This matters in
// threads, where the root can be an unrelated message posted days earlier by
// someone else — the working indicator belongs on the message that summoned
// the bot.
func (rc replyContext) reactionTS() string {
	if rc.msgTS != "" {
		return rc.msgTS
	}
	return rc.timestamp
}

// defaultSlackReconnectMaxBackoff caps slack-go's internal exponential
// reconnect backoff (slack-go@v0.16.0's internal/backoff omits clamping to Max,
// causing 2^n multi-hour sleep intervals after prolonged network outages).
const defaultSlackReconnectMaxBackoff = 30 * time.Minute

type Platform struct {
	botToken                     string
	appToken                     string
	allowFrom                    string
	strictInbound                bool
	strictEngine                 *core.Engine
	sessionScope                 string   // "user" (default) | "channel" | "thread"
	apiURL                       string   // Web API root override (base_url); "" = SDK default
	dmThreads                    bool     // dm_threads: thread top-level DMs like top-level channel messages
	requireMention               bool     // channels reply only when @-mentioned (DMs always pass)
	threadRequireExplicitMention bool     // if true, disable thread auto-follow (require @ on every msg)
	botUserID                    string   // our own user id (auth.test), for <@bot> mention detection
	participatedThreads          sync.Map // key "channel:thread_ts"; threads the bot has replied in
	client                       *slack.Client
	socket                       *socketmode.Client
	handler                      core.MessageHandler
	cancel                       context.CancelFunc
	reconnectMaxBackoff          time.Duration
	socketRunWG                  sync.WaitGroup
	socketRunMu                  sync.Mutex
	socketRunCancel              context.CancelFunc
	socketCapTimer               *time.Timer
	socketRunGen                 uint64
	channelNameCache             map[string]string
	channelCacheMu               sync.RWMutex
	userNameCache                sync.Map // userID -> display name
	// dedup drops the second delivery of a message that Slack reports through
	// more than one subscription. A message that @-mentions the bot arrives as
	// BOTH an app_mention event and a message event, and the two are handled
	// independently below; without this guard each mention starts a turn and
	// then queues a duplicate against the still-busy session.
	dedup core.MessageDedup
}

func New(opts map[string]any) (core.Platform, error) {
	botToken, _ := opts["bot_token"].(string)
	appToken, _ := opts["app_token"].(string)
	allowFrom, _ := opts["allow_from"].(string)
	core.CheckAllowFrom("slack", allowFrom)
	shareSessionInChannel, _ := opts["share_session_in_channel"].(bool)
	strictInbound, _ := opts["strict_inbound_admission"].(bool)
	if botToken == "" || appToken == "" {
		return nil, fmt.Errorf("slack: bot_token and app_token are required")
	}
	apiURL, err := apiURLOption(opts)
	if err != nil {
		return nil, err
	}
	reconnectMaxBackoff, err := parseReconnectMaxBackoff(opts["reconnect_max_backoff"])
	if err != nil {
		return nil, err
	}
	dmThreads := false
	if v, present := opts["dm_threads"]; present && v != nil {
		b, ok := v.(bool)
		if !ok {
			return nil, fmt.Errorf("slack: dm_threads must be a boolean, got %T", v)
		}
		dmThreads = b
	}
	if apiURL != "" {
		// Log where both tokens will go, so a typo in base_url is visible.
		slog.Info("slack: using custom Web API root", "base_url", describeAPIURL(apiURL))
	}
	scope := normalizeSessionScope(opts["session_scope"], shareSessionInChannel)
	if scope == "thread" {
		slog.Warn("slack: session_scope=thread gives each Slack thread its own session; " +
			"if your agent runtime is tmux, also set window_per_session=true — " +
			"without it, concurrent threads share a single pane and their output will interleave")
	}
	// require_mention (default true): in channels/groups the bot replies only when
	// @-mentioned (or in a thread it already joined — see thread auto-follow); DMs
	// are always answered. Set false to reply to every readable channel message.
	requireMention := true
	if v, ok := opts["require_mention"].(bool); ok {
		requireMention = v
	}
	// thread_require_explicit_mention (default false): disables thread auto-follow,
	// so every channel/thread message needs an explicit @ even after the bot joins.
	threadRequireExplicitMention, _ := opts["thread_require_explicit_mention"].(bool)
	return &Platform{
		botToken:                     botToken,
		appToken:                     appToken,
		allowFrom:                    allowFrom,
		strictInbound:                strictInbound,
		sessionScope:                 scope,
		apiURL:                       apiURL,
		reconnectMaxBackoff:          reconnectMaxBackoff,
		dmThreads:                    dmThreads,
		requireMention:               requireMention,
		threadRequireExplicitMention: threadRequireExplicitMention,
		channelNameCache:             make(map[string]string),
	}, nil
}

func (p *Platform) RequiresStrictInboundAdmission() bool   { return p.strictInbound }
func (p *Platform) BindStrictInboundEngine(e *core.Engine) { p.strictEngine = e }

func (p *Platform) SessionIsShared(key string) bool {
	if !p.strictInbound {
		return false
	}
	parts := strings.Split(key, ":")
	if len(parts) < 2 || parts[0] != "slack" || parts[1] == "" {
		return false
	}
	switch p.sessionScope {
	case "channel":
		return len(parts) == 2
	case "thread":
		return len(parts) == 4 && parts[2] == "t" && parts[3] != ""
	default:
		return false
	}
}

func (p *Platform) SessionActorAllowed(key, actor string) bool {
	if !p.strictInbound {
		return true
	}
	if actor == "" || !core.AllowList(p.allowFrom, actor) {
		return false
	}
	if p.SessionIsShared(key) {
		return true
	}
	parts := strings.Split(key, ":")
	return len(parts) == 3 && parts[0] == "slack" && parts[1] != "" && parts[2] == actor && p.sessionScope != "channel"
}

// Slack message ts is seconds with six decimal digits. Keep the original ts
// as provider ID and convert only its time component for Core's watermark.
func slackMessageTimeMs(ts string) (int64, bool) {
	parts := strings.Split(ts, ".")
	if len(parts) != 2 || len(parts[1]) != 6 {
		return 0, false
	}
	sec, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || sec <= 0 {
		return 0, false
	}
	micro, err := strconv.ParseInt(parts[1], 10, 64)
	if err != nil || micro < 0 || micro >= 1_000_000 {
		return 0, false
	}
	return sec*1000 + micro/1000, true
}

func (p *Platform) admitSlackMessage(channel, session, actor, ts string) (*core.InboundAdmission, int64, error) {
	if p.strictEngine == nil || p.handler == nil || channel == "" || actor == "" || ts == "" {
		return nil, 0, core.ErrInboundUnavailable
	}
	created, ok := slackMessageTimeMs(ts)
	if !ok || core.IsOldMessage(time.UnixMilli(created)) {
		return nil, 0, core.ErrInboundUnavailable
	}
	token, err := p.strictEngine.AdmitInbound(core.InboundAdmissionRequest{
		Platform: p, Namespace: channel, SessionKey: session, ActorID: actor,
		MessageID: ts, CreateTimeMs: created, TTL: 25 * time.Hour,
	})
	return token, created, err
}

func (p *Platform) deliverSlackMessage(msg *core.Message, token *core.InboundAdmission, created int64, channel string) bool {
	if created > 0 {
		msg.SentAtMs = created
	} else if ms, ok := slackMessageTimeMs(msg.MessageID); ok {
		msg.SentAtMs = ms
	}
	if !p.strictInbound {
		p.handler(p, msg)
		return true
	}
	msg.ChatID = channel
	msg.ChannelKey = channel
	msg.UserMessageTimeMs = created
	var err error
	if msg.Audio != nil {
		err = p.strictEngine.ReceiveAdmittedVoice(p, msg, token)
	} else {
		err = p.strictEngine.ReceiveAdmittedMessage(p, msg, []*core.InboundAdmission{token})
	}
	if err != nil {
		slog.Warn("slack: strict inbound claim rejected", "message_id", msg.MessageID, "error", err)
		return false
	}
	return true
}

// normalizeSessionScope resolves the configured session_scope option to one of
// "user" | "channel" | "thread". For backward compatibility, when session_scope
// is unset, share_session_in_channel = true maps to "channel"; otherwise the
// default is "user". Unknown values fall back to the share-derived default.
func normalizeSessionScope(raw any, shareInChannel bool) string {
	fallback := "user"
	if shareInChannel {
		fallback = "channel"
	}
	s, _ := raw.(string)
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "user":
		return "user"
	case "channel":
		return "channel"
	case "thread":
		return "thread"
	case "":
		return fallback
	default:
		slog.Warn("slack: unknown session_scope, falling back", "session_scope", s, "using", fallback)
		return fallback
	}
}

// buildSessionKey derives the engine session key for an incoming Slack event
// according to the configured session_scope:
//   - "channel": one session per channel            -> slack:<channel>
//   - "thread":  one session per thread (parent ts)  -> slack:<channel>:t:<threadTS>
//   - "user":    one session per (channel, user)     -> slack:<channel>:<user>  (default)
//
// threadTS must be the thread root timestamp; pass "" when no thread context is
// available (e.g. slash commands), in which case "thread" falls back to "user".
func (p *Platform) buildSessionKey(channel, user, threadTS string) string {
	switch p.sessionScope {
	case "channel":
		return fmt.Sprintf("slack:%s", channel)
	case "thread":
		if threadTS != "" {
			return fmt.Sprintf("slack:%s:t:%s", channel, threadTS)
		}
		return fmt.Sprintf("slack:%s:%s", channel, user)
	default:
		return fmt.Sprintf("slack:%s:%s", channel, user)
	}
}

// dedupKey identifies one Slack message. A message ts is only unique within its
// channel, so both parts are needed. An empty ts yields an empty key, which
// core.MessageDedup never treats as a duplicate.
func dedupKey(channel, ts string) string {
	if ts == "" {
		return ""
	}
	return channel + ":" + ts
}

// threadRootTS returns the thread parent timestamp for an event: the existing
// thread_ts when the message is already in a thread, otherwise the message's
// own ts (which becomes the thread root once the bot replies in-thread).
func threadRootTS(threadTS, msgTS string) string {
	if threadTS != "" {
		return threadTS
	}
	return msgTS
}

// mentionsSlackBot reports whether text contains an explicit <@BOT> mention of
// this bot. Slack encodes a user mention as "<@U123ABC>".
func mentionsSlackBot(text, botUserID string) bool {
	return botUserID != "" && strings.Contains(text, "<@"+botUserID+">")
}

// threadParticipationKey identifies a Slack thread for auto-follow tracking.
func threadParticipationKey(channel, threadTS string) string {
	return channel + ":" + threadTS
}

// markThreadParticipated records that the bot is engaged in a thread (it was
// @-mentioned there, or accepted a message in it), so later non-mention messages
// in that thread are auto-followed — independent of how the bot replies (Send or
// the streaming preview, which bypasses Send).
func (p *Platform) markThreadParticipated(channel, threadTS string) {
	if channel == "" || threadTS == "" {
		return
	}
	p.participatedThreads.Store(threadParticipationKey(channel, threadTS), struct{}{})
}

// botInThread reports whether the bot has already replied in the given thread.
func (p *Platform) botInThread(channel, threadTS string) bool {
	if threadTS == "" {
		return false
	}
	_, ok := p.participatedThreads.Load(threadParticipationKey(channel, threadTS))
	return ok
}

// shouldForwardSlackMessage is the deterministic reply gate for inbound message.*
// events (NOT app_mention, which is handled separately and is always relevant):
//   - DMs (channel_type "im") always pass — a DM is 1:1 and addressed to us.
//   - require_mention off => every channel/group message passes.
//   - bot user id unknown => fail OPEN (don't mute the bot in every channel).
//   - explicit <@bot> mention => pass.
//   - otherwise pass only when autoFollow is set: the message is in a thread the
//     bot has already replied in (and thread_require_explicit_mention is off), so a
//     conversation continues in-thread without re-@-ing while unrelated channel
//     cross-talk stays ignored.
func shouldForwardSlackMessage(channelType, text, botUserID string, requireMention, autoFollow bool) bool {
	if channelType == "im" {
		return true
	}
	if !requireMention {
		return true
	}
	if botUserID == "" {
		return true
	}
	if mentionsSlackBot(text, botUserID) {
		return true
	}
	return autoFollow
}

func (p *Platform) Name() string { return "slack" }

func (p *Platform) Start(handler core.MessageHandler) error {
	p.handler = handler

	p.client = p.newClient()
	p.socket = socketmode.New(p.client)

	// Resolve our own bot user id so the mention gate can detect <@bot> mentions.
	// On failure the gate fails open (see shouldForwardSlackMessage) rather than
	// muting the bot in every channel.
	if auth, err := p.client.AuthTest(); err != nil {
		slog.Warn("slack: auth.test failed; mention gate will fail open", "error", err)
	} else {
		p.botUserID = auth.UserID
		slog.Info("slack: resolved bot identity", "bot_user_id", auth.UserID)
	}

	ctx, cancel := context.WithCancel(context.Background())
	p.cancel = cancel

	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case evt := <-p.socket.Events:
				p.handleEvent(evt)
			}
		}
	}()

	p.socketRunWG.Add(1)
	go func() {
		defer p.socketRunWG.Done()
		p.runSocketMode(ctx, p.socket.RunContext)
	}()

	slog.Info("slack: socket mode connected", "reconnect_max_backoff", p.effectiveReconnectMaxBackoff())
	return nil
}

// parseReconnectMaxBackoff resolves the optional reconnect_max_backoff setting.
// Accepts a Go duration string (e.g. "30m", "5m", "45s") or positive seconds
// as an integer/float. Defaults to defaultSlackReconnectMaxBackoff (30m).
func parseReconnectMaxBackoff(raw any) (time.Duration, error) {
	if raw == nil {
		return defaultSlackReconnectMaxBackoff, nil
	}
	switch v := raw.(type) {
	case string:
		s := strings.TrimSpace(v)
		if s == "" {
			return defaultSlackReconnectMaxBackoff, nil
		}
		d, err := time.ParseDuration(s)
		if err != nil || d <= 0 {
			return 0, fmt.Errorf("slack: invalid reconnect_max_backoff %q (expected positive duration like \"30m\" or \"60s\")", v)
		}
		return d, nil
	case int:
		if v <= 0 {
			return 0, fmt.Errorf("slack: invalid reconnect_max_backoff %d (must be positive seconds)", v)
		}
		return time.Duration(v) * time.Second, nil
	case int64:
		if v <= 0 {
			return 0, fmt.Errorf("slack: invalid reconnect_max_backoff %d (must be positive seconds)", v)
		}
		return time.Duration(v) * time.Second, nil
	case float64:
		if math.IsNaN(v) || math.IsInf(v, 0) || v <= 0 {
			return 0, fmt.Errorf("slack: invalid reconnect_max_backoff %v (must be positive seconds)", v)
		}
		return time.Duration(v * float64(time.Second)), nil
	default:
		return 0, fmt.Errorf("slack: invalid reconnect_max_backoff type %T (expected duration string or seconds)", raw)
	}
}

func (p *Platform) effectiveReconnectMaxBackoff() time.Duration {
	if p.reconnectMaxBackoff > 0 {
		return p.reconnectMaxBackoff
	}
	return defaultSlackReconnectMaxBackoff
}

// runSocketMode supervises Socket Mode's RunContext loop. Because slack-go's
// internal backoff omits clamping to Max, prolonged outages can stall reconnect
// attempts for hours. When capReconnectBackoff cancels runCtx after
// reconnectMaxBackoff, RunContext restarts immediately with a fresh backoff.
func (p *Platform) runSocketMode(ctx context.Context, runner func(context.Context) error) {
	for {
		if ctx.Err() != nil {
			return
		}
		runCtx, runCancel := context.WithCancel(ctx)
		p.socketRunMu.Lock()
		p.socketRunGen++
		p.socketRunCancel = runCancel
		p.stopSocketCapTimerLocked()
		p.socketRunMu.Unlock()

		err := runner(runCtx)

		p.socketRunMu.Lock()
		p.stopSocketCapTimerLocked()
		p.socketRunCancel = nil
		p.socketRunMu.Unlock()
		runCancel()

		if ctx.Err() != nil {
			return
		}
		if runCtx.Err() != nil {
			slog.Info("slack: restarting socket mode to cap reconnect backoff",
				"max_backoff", p.effectiveReconnectMaxBackoff())
			continue
		}
		if err != nil {
			slog.Error("slack: socket mode error", "error", err)
		}
		return
	}
}

func (p *Platform) capReconnectBackoff(reported time.Duration) {
	maxBackoff := p.effectiveReconnectMaxBackoff()
	if reported <= maxBackoff {
		return
	}
	p.socketRunMu.Lock()
	defer p.socketRunMu.Unlock()
	if p.socketRunCancel == nil {
		return
	}
	p.stopSocketCapTimerLocked()
	gen := p.socketRunGen
	cancel := p.socketRunCancel
	slog.Info("slack: capping socket mode reconnect backoff",
		"reported_backoff", reported, "capped_backoff", maxBackoff)
	p.socketCapTimer = time.AfterFunc(maxBackoff, func() {
		p.socketRunMu.Lock()
		defer p.socketRunMu.Unlock()
		if p.socketRunGen != gen || p.socketRunCancel == nil {
			return
		}
		p.socketCapTimer = nil
		cancel()
	})
}

func (p *Platform) clearReconnectCapTimer() {
	p.socketRunMu.Lock()
	p.stopSocketCapTimerLocked()
	p.socketRunMu.Unlock()
}

func (p *Platform) stopSocketCapTimerLocked() {
	if p.socketCapTimer != nil {
		p.socketCapTimer.Stop()
		p.socketCapTimer = nil
	}
}

func (p *Platform) handleEvent(evt socketmode.Event) {
	slog.Debug("slack: raw event received", "type", evt.Type)
	switch evt.Type {
	case socketmode.EventTypeEventsAPI:
		data, ok := evt.Data.(slackevents.EventsAPIEvent)
		if !ok {
			slog.Debug("slack: EventsAPI type assertion failed")
			return
		}
		slog.Debug("slack: EventsAPI event", "outer_type", data.Type, "inner_type", data.InnerEvent.Type)
		if evt.Request != nil {
			p.socket.Ack(*evt.Request)
		}

		if data.Type == slackevents.CallbackEvent {
			switch ev := data.InnerEvent.Data.(type) {
			case *slackevents.AppMentionEvent:
				if ev.BotID != "" || ev.User == "" {
					return
				}

				// Editing a mention re-fires a fresh app_mention with Edited set;
				// ignore it rather than reprocessing the edit as a new prompt.
				// This also drops edit-to-add-mention (a message edited to newly
				// @-mention the bot) — an accepted limitation, matching how
				// Telegram and Discord ignore all inbound edits.
				if ev.Edited != nil {
					slog.Debug("slack: ignoring edited app_mention", "user", ev.User, "channel", ev.Channel)
					return
				}

				if ts := ev.TimeStamp; ts != "" {
					if dotIdx := strings.IndexByte(ts, '.'); dotIdx > 0 {
						if sec, err := strconv.ParseInt(ts[:dotIdx], 10, 64); err == nil {
							if core.IsOldMessage(time.Unix(sec, 0)) {
								slog.Debug("slack: ignoring old app_mention after restart", "ts", ts)
								return
							}
						}
					}
				}

				slog.Debug("slack: app_mention received", "user", ev.User, "channel", ev.Channel)

				if !core.AllowList(p.allowFrom, ev.User) {
					slog.Debug("slack: app_mention from unauthorized user", "user", ev.User)
					return
				}

				if p.dedup.IsDuplicate(dedupKey(ev.Channel, ev.TimeStamp)) {
					slog.Debug("slack: duplicate message ignored", "source", "app_mention",
						"channel", ev.Channel, "ts", ev.TimeStamp)
					return
				}

				threadTS := threadRootTS(ev.ThreadTimeStamp, ev.TimeStamp)
				sessionKey := p.buildSessionKey(ev.Channel, ev.User, threadTS)
				var token *core.InboundAdmission
				var created int64
				var committed bool
				if p.strictInbound {
					var err error
					token, created, err = p.admitSlackMessage(ev.Channel, sessionKey, ev.User, ev.TimeStamp)
					if err != nil {
						return
					}
					defer func() {
						if !committed {
							_ = p.strictEngine.CancelInbound(token)
						}
					}()
				} else {
					// Existing auto-follow behavior is unchanged when strict mode is off.
					p.markThreadParticipated(ev.Channel, threadTS)
				}

				var shareFiles []slackevents.File
				var richExtra string
				if cb, ok := data.Data.(*slackevents.EventsAPICallbackEvent); ok {
					shareFiles = parseSlackInnerEventFiles(cb.InnerEvent)
					richExtra = extractRichContent(cb.InnerEvent, ev.TimeStamp)
				}
				images, audio, docFiles := p.processSlackFileShares(shareFiles)
				content := appendRichContent(stripAppMentionText(ev.Text), richExtra)
				if content == "" && len(images) == 0 && audio == nil && len(docFiles) == 0 {
					return
				}
				msg := &core.Message{
					SessionKey: sessionKey, Platform: "slack",
					UserID: ev.User, UserName: p.resolveUserName(ev.User),
					ChatName:  p.resolveChannelNameForMsg(ev.Channel),
					Content:   content,
					Images:    images,
					Files:     docFiles,
					Audio:     audio,
					MessageID: ev.TimeStamp,
					ReplyCtx:  replyContext{channel: ev.Channel, timestamp: threadTS, msgTS: ev.TimeStamp},
				}
				committed = p.deliverSlackMessage(msg, token, created, ev.Channel)
				if p.strictInbound && committed {
					p.markThreadParticipated(ev.Channel, threadTS)
				}

			case *slackevents.AssistantThreadStartedEvent:
				// User opened a Slack Assistant Chat thread for this app.
				// Subsequent messages arrive with ThreadTimeStamp set;
				// assistantOrThreadTS() routes replies into that thread (Chat tab UI).
				slog.Info("slack: assistant_thread_started",
					"user", ev.AssistantThread.UserID,
					"channel", ev.AssistantThread.ChannelID,
					"thread_ts", ev.AssistantThread.ThreadTimeStamp)
				_ = p.client.SetAssistantThreadsStatus(slack.AssistantThreadsSetStatusParameters{
					ChannelID: ev.AssistantThread.ChannelID,
					ThreadTS:  ev.AssistantThread.ThreadTimeStamp,
					Status:    "",
				})

			case *slackevents.MessageEvent:
				if ev.BotID != "" || ev.User == "" {
					return
				}

				if ts := ev.TimeStamp; ts != "" {
					if dotIdx := strings.IndexByte(ts, '.'); dotIdx > 0 {
						if sec, err := strconv.ParseInt(ts[:dotIdx], 10, 64); err == nil {
							if core.IsOldMessage(time.Unix(sec, 0)) {
								slog.Debug("slack: ignoring old message after restart", "ts", ts)
								return
							}
						}
					}
				}

				slog.Debug("slack: message received", "user", ev.User, "channel", ev.Channel)

				if !core.AllowList(p.allowFrom, ev.User) {
					slog.Debug("slack: message from unauthorized user", "user", ev.User)
					return
				}

				// Deterministic mention gate. In channels/groups the bot replies
				// only when explicitly @-mentioned, or (auto-follow) when the message
				// is in a thread the bot has already replied in. DMs always pass;
				// app_mention events are handled separately above.
				autoFollow := !p.threadRequireExplicitMention && p.botInThread(ev.Channel, ev.ThreadTimeStamp)
				if !shouldForwardSlackMessage(ev.ChannelType, ev.Text, p.botUserID, p.requireMention, autoFollow) {
					slog.Info("slack: skipping channel message (not addressed to bot)",
						"user", ev.User, "channel", ev.Channel, "thread_ts", ev.ThreadTimeStamp)
					return
				}

				if p.dedup.IsDuplicate(dedupKey(ev.Channel, ev.TimeStamp)) {
					slog.Debug("slack: duplicate message ignored", "source", "message",
						"channel", ev.Channel, "ts", ev.TimeStamp)
					return
				}

				// Use the same timestamp the reply will be routed to
				// (assistantOrThreadTS): thread root in a thread, the message ts
				// for a top-level channel message, and "" for a top-level DM —
				// so DMs fall back to the user-scoped key and stay continuous,
				// unless dm_threads is set, in which case they are threaded too.
				threadTS := assistantOrThreadTS(ev, p.dmThreads)
				sessionKey := p.buildSessionKey(ev.Channel, ev.User, threadTS)
				ts := ev.TimeStamp
				var token *core.InboundAdmission
				var created int64
				var committed bool
				if p.strictInbound {
					var err error
					token, created, err = p.admitSlackMessage(ev.Channel, sessionKey, ev.User, ts)
					if err != nil {
						return
					}
					defer func() {
						if !committed {
							_ = p.strictEngine.CancelInbound(token)
						}
					}()
				} else {
					p.markThreadParticipated(ev.Channel, threadTS)
				}

				images, audio, docFiles := p.processSlackFileShares(ev.Files)

				var richExtra string
				if cb, ok := data.Data.(*slackevents.EventsAPICallbackEvent); ok {
					richExtra = extractRichContent(cb.InnerEvent, ev.TimeStamp)
				}
				text := appendRichContent(ev.Text, richExtra)

				if text == "" && len(images) == 0 && audio == nil && len(docFiles) == 0 {
					return
				}

				msg := &core.Message{
					SessionKey: sessionKey, Platform: "slack",
					UserID: ev.User, UserName: p.resolveUserName(ev.User),
					ChatName: p.resolveChannelNameForMsg(ev.Channel),
					Content:  text, Images: images, Files: docFiles, Audio: audio,
					MessageID: ts,
					ReplyCtx:  replyContext{channel: ev.Channel, timestamp: threadTS, msgTS: ts},
				}
				committed = p.deliverSlackMessage(msg, token, created, ev.Channel)
				if p.strictInbound && committed {
					p.markThreadParticipated(ev.Channel, threadTS)
				}
			}
		}

	case socketmode.EventTypeSlashCommand:
		cmd, ok := evt.Data.(slack.SlashCommand)
		if !ok {
			slog.Debug("slack: slash command type assertion failed")
			return
		}
		if evt.Request != nil {
			p.socket.Ack(*evt.Request)
		}

		if !core.AllowList(p.allowFrom, cmd.UserID) {
			slog.Debug("slack: slash command from unauthorized user", "user", cmd.UserID)
			return
		}
		if p.strictInbound && (cmd.TriggerID == "" || p.handler == nil) {
			return
		}

		// Convert slash command to a regular message with / prefix so the
		// engine's command handling picks it up.
		cmdName := strings.TrimPrefix(cmd.Command, "/")
		content := "/" + cmdName
		if cmd.Text != "" {
			content += " " + cmd.Text
		}

		sessionKey := p.buildSessionKey(cmd.ChannelID, cmd.UserID, "")

		msg := &core.Message{
			SessionKey: sessionKey, Platform: "slack",
			UserID: cmd.UserID, UserName: cmd.UserName,
			Content:  content,
			ReplyCtx: replyContext{channel: cmd.ChannelID},
		}
		if p.strictInbound {
			// Slash commands have a unique provider trigger ID but no original
			// user-message timestamp. Core's trusted single-entry path enforces
			// actor binding and durable replay protection before the command.
			msg.MessageID = cmd.TriggerID
			msg.ChatID = cmd.ChannelID
			msg.ChannelKey = cmd.ChannelID
			msg.ProviderTimestampAbsent = true
		}
		slog.Debug("slack: slash command", "command", cmd.Command, "text_len", len(cmd.Text), "user", cmd.UserID)
		p.handler(p, msg)

	case socketmode.EventTypeConnecting:
		slog.Debug("slack: connecting...")
	case socketmode.EventTypeConnected:
		slog.Info("slack: connected")
		p.clearReconnectCapTimer()
	case socketmode.EventTypeConnectionError:
		if ce, ok := evt.Data.(*slack.ConnectionErrorEvent); ok && ce != nil {
			slog.Error("slack: connection error",
				"attempt", ce.Attempt, "backoff", ce.Backoff, "error", ce.ErrorObj)
			p.capReconnectBackoff(ce.Backoff)
		} else {
			slog.Error("slack: connection error")
		}
	}
}

func stripAppMentionText(text string) string {
	if idx := strings.Index(text, "> "); idx != -1 && strings.HasPrefix(text, "<@") {
		return strings.TrimSpace(text[idx+2:])
	}
	return text
}

// parseSlackInnerEventFiles extracts the files array from a raw Events API inner
// event. AppMentionEvent is unmarshaled without a Files field in slack-go, but
// Slack still includes "files" in the JSON when a mention is sent with uploads.
func parseSlackInnerEventFiles(raw *json.RawMessage) []slackevents.File {
	if raw == nil || len(*raw) == 0 {
		return nil
	}
	var wrapper struct {
		Files []slackevents.File `json:"files"`
	}
	if err := json.Unmarshal(*raw, &wrapper); err != nil {
		slog.Debug("slack: parse inner event files", "error", err)
		return nil
	}
	return wrapper.Files
}

// processSlackFileShares downloads Slack file shares and maps them to core
// attachments. Non-audio/non-image types (e.g. PDF, text) become FileAttachment
// so the engine can persist them and pass paths to the agent.
func (p *Platform) processSlackFileShares(files []slackevents.File) (images []core.ImageAttachment, audio *core.AudioAttachment, docFiles []core.FileAttachment) {
	for _, f := range files {
		fileURL := f.URLPrivateDownload
		if fileURL == "" {
			fileURL = f.URLPrivate
		}
		if fileURL == "" {
			slog.Warn("slack: file has no download URL", "file_id", f.ID, "name", f.Name)
			continue
		}

		mt := strings.TrimSpace(strings.ToLower(f.Mimetype))
		switch {
		case strings.HasPrefix(mt, "audio/"):
			data, err := p.downloadSlackFile(fileURL)
			if err != nil {
				slog.Error("slack: download audio failed", "error", err, "url", core.RedactToken(fileURL, p.botToken))
				continue
			}
			format := "mp3"
			if parts := strings.SplitN(mt, "/", 2); len(parts) == 2 {
				format = parts[1]
			}
			audioMime := f.Mimetype
			if audioMime == "" {
				audioMime = mt
			}
			audio = &core.AudioAttachment{
				MimeType: audioMime, Data: data, Format: format,
			}
		case strings.HasPrefix(mt, "image/"):
			imgData, err := p.downloadSlackFile(fileURL)
			if err != nil {
				slog.Error("slack: download image failed", "error", err, "url", core.RedactToken(fileURL, p.botToken))
				continue
			}
			images = append(images, core.ImageAttachment{
				MimeType: f.Mimetype, Data: imgData, FileName: slackFileDisplayName(f),
			})
		default:
			data, err := p.downloadSlackFile(fileURL)
			if err != nil {
				slog.Error("slack: download file failed", "error", err, "url", core.RedactToken(fileURL, p.botToken))
				continue
			}
			if mt == "" {
				mt = "application/octet-stream"
			}
			docFiles = append(docFiles, core.FileAttachment{
				MimeType: mt,
				Data:     data,
				FileName: slackFileDisplayName(f),
			})
		}
	}
	return images, audio, docFiles
}

func slackFileDisplayName(f slackevents.File) string {
	if f.Name != "" {
		return f.Name
	}
	return f.Title
}

// assistantOrThreadTS returns the thread_ts to use for the bot's reply.
//
// For Slack Assistant apps (Agent toggle on), the user's "Chat" tab is a
// dedicated thread. Messages typed there arrive as message.im events with
// ThreadTimeStamp set to the assistant thread's root ts. The bot's reply
// MUST include that thread_ts on chat.postMessage to land in the Chat tab
// — without it, the reply goes to the DM root and surfaces in the History
// tab feed instead, breaking the conversational UX.
//
// For regular channel messages (not DM, not already in a thread): use the
// message's own TimeStamp so replies are threaded under the user's message,
// preserving the old behavior of keeping conversations in threads.
//
// For DM messages (channel_type=im) that are not in an Assistant thread:
// return empty so replies go top-level (natural 1-on-1 conversation), unless
// dmThreads is set (the dm_threads option): then a top-level DM is treated like
// a top-level channel message, so the reply is threaded under it and, with
// session_scope = "thread", that thread is its own session.
func assistantOrThreadTS(ev *slackevents.MessageEvent, dmThreads bool) string {
	if ev.ThreadTimeStamp != "" {
		// Already in a thread (Assistant Chat tab or regular thread reply).
		return ev.ThreadTimeStamp
	}
	// For non-DM channels (and DMs when dm_threads is on), thread under the user's message.
	if ev.ChannelType != "im" || dmThreads {
		return ev.TimeStamp
	}
	// DM top-level: top-level reply is natural.
	return ""
}

func (p *Platform) Reply(ctx context.Context, rctx any, content string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("slack: invalid reply context type %T", rctx)
	}

	return p.sendText(ctx, rc, content)
}

// Send sends a new message (or threaded reply if rctx has timestamp).
// Patched 2026-05-03: use thread_ts when present so replies in Slack Assistant
// Chat tab land in the right thread (not the History tab feed).
func (p *Platform) Send(ctx context.Context, rctx any, content string) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("slack: invalid reply context type %T", rctx)
	}

	return p.sendText(ctx, rc, content)
}

// SendImage uploads and sends an image to the channel.
// Implements core.ImageSender.
func (p *Platform) SendImage(ctx context.Context, rctx any, img core.ImageAttachment) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("slack: SendImage: invalid reply context type %T", rctx)
	}

	name := img.FileName
	if name == "" {
		name = "image.png"
	}

	_, err := p.client.UploadFileV2Context(ctx, slack.UploadFileV2Parameters{
		Reader:          bytes.NewReader(img.Data),
		FileSize:        len(img.Data),
		Filename:        name,
		Channel:         rc.channel,
		ThreadTimestamp: rc.timestamp,
	})
	if err != nil {
		return fmt.Errorf("slack: send image: %w", err)
	}
	return nil
}

var _ core.ImageSender = (*Platform)(nil)
var _ core.ObserverTarget = (*Platform)(nil)

// SendObservation implements core.ObserverTarget for terminal session observation.
func (p *Platform) SendObservation(ctx context.Context, channelID, text string) error {
	_, _, err := p.client.PostMessageContext(ctx, channelID,
		slack.MsgOptionText(text, false),
		slack.MsgOptionDisableLinkUnfurl(),
	)
	if err != nil {
		return fmt.Errorf("slack: send observation: %w", err)
	}
	return nil
}

// SendFile uploads and sends a generic file to the channel.
// Implements core.FileSender.
func (p *Platform) SendFile(ctx context.Context, rctx any, file core.FileAttachment) error {
	rc, ok := rctx.(replyContext)
	if !ok {
		return fmt.Errorf("slack: SendFile: invalid reply context type %T", rctx)
	}

	name := file.FileName
	if name == "" {
		name = "attachment"
	}

	_, err := p.client.UploadFileV2Context(ctx, slack.UploadFileV2Parameters{
		Reader:          bytes.NewReader(file.Data),
		FileSize:        len(file.Data),
		Filename:        name,
		Channel:         rc.channel,
		ThreadTimestamp: rc.timestamp,
	})
	if err != nil {
		return fmt.Errorf("slack: send file: %w", err)
	}
	return nil
}

var _ core.FileSender = (*Platform)(nil)

func (p *Platform) downloadSlackFile(url string) ([]byte, error) {
	if url == "" {
		return nil, fmt.Errorf("empty URL")
	}
	req, _ := http.NewRequest("GET", url, nil)
	req.Header.Set("Authorization", "Bearer "+p.botToken)
	resp, err := core.HTTPClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("%s", core.RedactToken(err.Error(), p.botToken))
	}
	defer resp.Body.Close()

	// Check if we got an unexpected status code (e.g., redirect to login page)
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return nil, core.HTTPError("slack: download", resp.StatusCode, body, p.botToken)
	}

	data, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response body: %w", err)
	}

	// Basic sanity check: detect if we received HTML instead of binary data
	if len(data) > 0 && (bytes.HasPrefix(data, []byte("<!DOCTYPE")) || bytes.HasPrefix(data, []byte("<html"))) {
		return nil, fmt.Errorf("received HTML response (likely missing auth, body_bytes=%d)", len(data))
	}

	return data, nil
}

func (p *Platform) ReconstructReplyCtx(sessionKey string) (any, error) {
	// slack:{channel}:{user}  |  slack:{channel}:t:{threadTS}  |  slack:{channel}
	parts := strings.SplitN(sessionKey, ":", 3)
	if len(parts) < 2 || parts[0] != "slack" {
		return nil, fmt.Errorf("slack: invalid session key %q", sessionKey)
	}
	rc := replyContext{channel: parts[1]}
	// Thread-scoped keys carry the thread root ts as a "t:<ts>" suffix; preserve
	// it so proactive replies (cron, send-to-session, restart/model/delete
	// notifications) post into the original thread instead of the channel root.
	if len(parts) == 3 && strings.HasPrefix(parts[2], "t:") {
		rc.timestamp = strings.TrimPrefix(parts[2], "t:")
	}
	return rc, nil
}

func (p *Platform) resolveUserName(userID string) string {
	if cached, ok := p.userNameCache.Load(userID); ok {
		return cached.(string)
	}
	user, err := p.client.GetUserInfo(userID)
	if err != nil {
		slog.Debug("slack: resolve user name failed", "user", userID, "error", err)
		return userID
	}
	name := user.RealName
	if name == "" {
		name = user.Profile.DisplayName
	}
	if name == "" {
		name = userID
	}
	p.userNameCache.Store(userID, name)
	return name
}

func (p *Platform) resolveChannelNameForMsg(channelID string) string {
	name, err := p.ResolveChannelName(channelID)
	if err != nil || name == "" {
		return channelID
	}
	return name
}

func (p *Platform) ResolveChannelName(channelID string) (string, error) {
	p.channelCacheMu.RLock()
	if name, ok := p.channelNameCache[channelID]; ok {
		p.channelCacheMu.RUnlock()
		return name, nil
	}
	p.channelCacheMu.RUnlock()

	info, err := p.client.GetConversationInfo(&slack.GetConversationInfoInput{
		ChannelID: channelID,
	})
	if err != nil {
		return "", fmt.Errorf("slack: resolve channel name for %s: %w", channelID, err)
	}

	p.channelCacheMu.Lock()
	p.channelNameCache[channelID] = info.Name
	p.channelCacheMu.Unlock()

	return info.Name, nil
}

// FormattingInstructions returns Slack mrkdwn formatting guidance for the agent.
func (p *Platform) FormattingInstructions() string {
	return `You are responding in Slack. Use Slack's mrkdwn format, NOT standard Markdown:
- Bold: *text* (single asterisks, not double; no spaces inside, and add spaces outside when adjacent to CJK text or full-width punctuation)
- Italic: _text_
- Strikethrough: ~text~
- Code: ` + "`text`" + `
- Code block: ` + "```text```" + `
- Blockquote: > text
- Lists: use bullet (•) or numbered lists normally
- Links: <url|display text>
- Do NOT use ## headings — Slack does not render them. Use *bold text* on its own line instead.
- Do NOT use Markdown tables (| col | col |) — Slack does not render them. Use bullet points (•) instead.
- Do NOT use file:// links — Slack does not render them as clickable links. Format local file paths as inline code (` + "`path/to/file`" + `).`
}

// StartTyping adds emoji reactions to the user's message as a heartbeat
// indicator so the user knows the bot is still working.
//
// Timeline:
//   - Immediately: eyes
//   - After 2 minutes: clock
//   - Every 5 minutes after that: one more emoji (sequential from extras list)
//
// All reactions are removed when the returned stop function is called.
func (p *Platform) StartTyping(ctx context.Context, rctx any) (stop func()) {
	rc, ok := rctx.(replyContext)
	if !ok || rc.channel == "" || rc.reactionTS() == "" {
		return func() {}
	}

	// Native AI status indicator ("is thinking…") via assistant.threads.setStatus
	// — the hermes/Hopper pattern. Best-effort: if the app lacks the Agents & AI
	// Apps feature or the scope, it silently no-ops and the emoji reactions below
	// remain the visible "working" cue.
	_ = p.client.SetAssistantThreadsStatus(slack.AssistantThreadsSetStatusParameters{
		ChannelID: rc.channel,
		ThreadTS:  rc.timestamp,
		Status:    "is thinking…",
	})

	ref := slack.ItemRef{Channel: rc.channel, Timestamp: rc.reactionTS()}
	var mu sync.Mutex
	var added []string

	addReaction := func(emoji string) {
		if err := p.client.AddReaction(emoji, ref); err != nil {
			slog.Debug("slack: add reaction failed", "emoji", emoji, "error", err)
			return
		}
		mu.Lock()
		added = append(added, emoji)
		mu.Unlock()
	}

	// Immediately add eyes
	addReaction("eyes")

	extras := []string{
		"hourglass_flowing_sand", "hourglass", "gear", "hammer_and_wrench",
		"mag", "bulb", "rocket", "zap", "fire", "sparkles",
		"brain", "crystal_ball", "jigsaw", "microscope", "satellite",
	}

	done := make(chan struct{})
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()

		// After 2 minutes, add clock
		timer := time.NewTimer(2 * time.Minute)
		defer timer.Stop()
		select {
		case <-timer.C:
			addReaction("clock1")
		case <-done:
			return
		}

		// Every 5 minutes, add a random extra emoji
		ticker := time.NewTicker(5 * time.Minute)
		defer ticker.Stop()
		idx := 0
		for {
			select {
			case <-ticker.C:
				if idx < len(extras) {
					addReaction(extras[idx])
					idx++
				}
			case <-done:
				return
			}
		}
	}()

	return func() {
		close(done)
		wg.Wait()
		// Clear the "is thinking…" status (also auto-clears on reply / 2-min timeout).
		_ = p.client.SetAssistantThreadsStatus(slack.AssistantThreadsSetStatusParameters{
			ChannelID: rc.channel,
			ThreadTS:  rc.timestamp,
			Status:    "",
		})
		mu.Lock()
		emojis := make([]string, len(added))
		copy(emojis, added)
		mu.Unlock()
		for _, emoji := range emojis {
			if err := p.client.RemoveReaction(emoji, ref); err != nil {
				slog.Debug("slack: remove reaction failed", "emoji", emoji, "error", err)
			}
		}
	}
}

func (p *Platform) Stop() error {
	if p.cancel != nil {
		p.cancel()
	}
	p.socketRunWG.Wait()
	return nil
}
