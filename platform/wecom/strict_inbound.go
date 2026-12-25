package wecom

import (
	"log/slog"
	"strings"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// WeCom HTTP and WebSocket both timestamp original deliveries in Unix seconds.
// A token is issued before any asynchronous media fetch and follows that
// exact provider member to the final Core claim or cancellation.
func admitWeComInbound(p core.Platform, e *core.Engine, namespace, session, actor, id string, createdSec int64) (*core.InboundAdmission, error) {
	if e == nil || namespace == "" || session == "" || actor == "" || id == "" || id == "0" ||
		createdSec <= 0 || core.IsOldMessage(time.Unix(createdSec, 0)) {
		return nil, core.ErrInboundUnavailable
	}
	return e.AdmitInbound(core.InboundAdmissionRequest{
		Platform: p, Namespace: namespace, SessionKey: session, ActorID: actor,
		MessageID: id, CreateTimeMs: createdSec * 1000, TTL: 25 * time.Hour,
	})
}

func dispatchWeComInbound(p core.Platform, e *core.Engine, handler core.MessageHandler, msg *core.Message, token *core.InboundAdmission, createdSec int64, namespace string) {
	if createdSec > 0 {
		msg.SentAtMs = createdSec * 1000
	}
	if token == nil {
		handler(p, msg)
		return
	}
	msg.ChatID = namespace
	msg.UserMessageTimeMs = createdSec * 1000
	var err error
	if msg.Audio != nil {
		err = e.ReceiveAdmittedVoice(p, msg, token)
	} else {
		err = e.ReceiveAdmittedMessage(p, msg, []*core.InboundAdmission{token})
	}
	if err != nil {
		_ = e.CancelInbound(token)
		slog.Warn("wecom: strict inbound claim rejected", "message_id", msg.MessageID, "error", err)
	}
}

func weComHTTPActorAllowed(allowFrom, key, actor string) bool {
	return actor != "" && core.AllowList(allowFrom, actor) && key == "wecom:"+actor
}

func weComWSActorAllowed(allowFrom, key, actor string) bool {
	if actor == "" || !core.AllowList(allowFrom, actor) || !strings.HasPrefix(key, "wecom:") {
		return false
	}
	parts := strings.Split(key, ":")
	return len(parts) == 3 && parts[1] != "" && parts[2] == actor
}
