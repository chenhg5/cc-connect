package feishu

import (
	"context"
	"strings"
	"testing"

	"github.com/chenhg5/cc-connect/core"
)

func TestParseDocCommentEvent_NestedAndFlattened(t *testing.T) {
	nested := []byte(`{
		"schema": "2.0",
		"header": {"event_id": "evt_nested_1", "event_type": "drive.notice.comment_add_v1"},
		"event": {
			"notice_meta": {
				"file_type": "docx",
				"file_token": "doxcnABC",
				"from_user_id": {"open_id": "ou_sender"},
				"to_user_id": {"open_id": "ou_bot"},
				"notice_type": "add_comment"
			},
			"comment_id": "7001",
			"reply_id": "8001",
			"is_mentioned": true
		}
	}`)
	ev, err := parseDocCommentEvent(nested)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ev.EventID != "evt_nested_1" || ev.FileToken != "doxcnABC" || ev.FileType != "docx" ||
		ev.FromOpenID != "ou_sender" || ev.ToOpenID != "ou_bot" || ev.CommentID != "7001" ||
		ev.ReplyID != "8001" || ev.NoticeType != "add_comment" || !ev.IsMentioned {
		t.Fatalf("unexpected parsed nested event: %+v", ev)
	}

	flattened := []byte(`{
		"header": {"event_id": "evt_flat_1"},
		"event": {
			"file_type": "sheet",
			"file_token": "shtcnXYZ",
			"from_open_id": "ou_sender2",
			"to_open_id": "ou_bot",
			"notice_type": "add_reply",
			"comment_id": "7002",
			"reply_id": "8002",
			"is_mentioned": false
		}
	}`)
	ev2, err := parseDocCommentEvent(flattened)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if ev2.EventID != "evt_flat_1" || ev2.FileToken != "shtcnXYZ" || ev2.FileType != "sheet" ||
		ev2.FromOpenID != "ou_sender2" || ev2.ToOpenID != "ou_bot" || ev2.NoticeType != "add_reply" || ev2.IsMentioned {
		t.Fatalf("unexpected parsed flattened event: %+v", ev2)
	}
}

func TestOnDocCommentNotice_RoutingDedupAndFilters(t *testing.T) {
	var received []*core.Message
	p := &Platform{
		platformName:     "feishu",
		allowFrom:        "ou_allowed",
		botOpenID:        "ou_bot",
		enableDocComment: true,
		docCommentDedup:  core.NewMessageDedup(docCommentDedupTTL),
		handler: func(_ core.Platform, msg *core.Message) {
			received = append(received, msg)
		},
		docCommentFetcher: func(_ context.Context, fileToken, fileType, commentID, replyID string) docCommentDetail {
			return docCommentDetail{
				DocTitle:    "Design Doc",
				DocURL:      "https://example.feishu.cn/docx/" + fileToken,
				Quote:       "quoted line",
				CommentText: "@Atlas please revise this paragraph",
			}
		},
	}

	// 1. Valid @mention event -> dispatches once.
	validPayload := []byte(`{
		"header": {"event_id": "evt_1"},
		"event": {
			"notice_meta": {
				"file_type": "docx",
				"file_token": "doxcn123",
				"from_user_id": {"open_id": "ou_allowed"},
				"to_user_id": {"open_id": "ou_bot"},
				"notice_type": "add_comment"
			},
			"comment_id": "cmt_1",
			"reply_id": "rep_1",
			"is_mentioned": true
		}
	}`)
	if err := p.onDocCommentNotice(context.Background(), validPayload); err != nil {
		t.Fatalf("unexpected err: %v", err)
	}
	if len(received) != 1 {
		t.Fatalf("expected 1 message, got %d", len(received))
	}
	msg := received[0]
	if msg.SessionKey != "feishu:doc:doxcn123:cmt_1" {
		t.Fatalf("unexpected sessionKey: %s", msg.SessionKey)
	}
	rc, ok := msg.ReplyCtx.(replyContext)
	if !ok || rc.chatID != "ou_allowed" || rc.receiveIDType != "open_id" {
		t.Fatalf("unexpected replyCtx: %+v", msg.ReplyCtx)
	}
	if !strings.Contains(msg.Content, "Design Doc") || !strings.Contains(msg.Content, "quoted line") ||
		!strings.Contains(msg.Content, "@Atlas please revise this paragraph") {
		t.Fatalf("unexpected prompt content:\n%s", msg.Content)
	}

	// 2. Duplicate event_id -> ignored.
	_ = p.onDocCommentNotice(context.Background(), validPayload)
	if len(received) != 1 {
		t.Fatalf("duplicate event should be ignored, got %d", len(received))
	}

	// 3. Self comment (from_open_id == botOpenID) -> ignored.
	selfPayload := []byte(`{
		"header": {"event_id": "evt_self"},
		"event": {
			"file_token": "doxcn123",
			"from_open_id": "ou_bot",
			"to_open_id": "ou_bot",
			"notice_type": "add_reply",
			"comment_id": "cmt_1",
			"is_mentioned": true
		}
	}`)
	_ = p.onDocCommentNotice(context.Background(), selfPayload)
	if len(received) != 1 {
		t.Fatalf("self comment should be ignored, got %d", len(received))
	}

	// 4. Unauthorized user -> ignored.
	unauthPayload := []byte(`{
		"header": {"event_id": "evt_unauth"},
		"event": {
			"file_token": "doxcn123",
			"from_open_id": "ou_stranger",
			"to_open_id": "ou_bot",
			"notice_type": "add_comment",
			"comment_id": "cmt_2",
			"is_mentioned": true
		}
	}`)
	_ = p.onDocCommentNotice(context.Background(), unauthPayload)
	if len(received) != 1 {
		t.Fatalf("unauthorized user should be ignored, got %d", len(received))
	}

	// 5. Non-mention add_comment -> ignored.
	nonMentionPayload := []byte(`{
		"header": {"event_id": "evt_nomention"},
		"event": {
			"file_token": "doxcn123",
			"from_open_id": "ou_allowed",
			"to_open_id": "ou_bot",
			"notice_type": "add_comment",
			"comment_id": "cmt_3",
			"is_mentioned": false
		}
	}`)
	_ = p.onDocCommentNotice(context.Background(), nonMentionPayload)
	if len(received) != 1 {
		t.Fatalf("non-mention add_comment should be ignored, got %d", len(received))
	}

	// 6. Reply to bot's thread (is_mentioned=false, notice_type=add_reply) + degraded fetch -> dispatched with fallback hint.
	p.docCommentFetcher = func(_ context.Context, fileToken, fileType, commentID, replyID string) docCommentDetail {
		return docCommentDetail{FetchWarning: "no permission"}
	}
	replyPayload := []byte(`{
		"header": {"event_id": "evt_reply"},
		"event": {
			"file_token": "doxcn123",
			"from_open_id": "ou_allowed",
			"to_open_id": "ou_bot",
			"notice_type": "add_reply",
			"comment_id": "cmt_1",
			"reply_id": "rep_2",
			"is_mentioned": false
		}
	}`)
	_ = p.onDocCommentNotice(context.Background(), replyPayload)
	if len(received) != 2 {
		t.Fatalf("expected add_reply to dispatch, got %d", len(received))
	}
	if !strings.Contains(received[1].Content, "no permission") || !strings.Contains(received[1].Content, "lark-cli drive +batch-query-comments") {
		t.Fatalf("expected degraded fallback hint in prompt:\n%s", received[1].Content)
	}
}
