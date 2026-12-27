package core

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestBackgroundCompletion_UsefulResultAndNextAction(t *testing.T) {
	for _, lang := range []Language{LangEnglish, LangChinese, LangTraditionalChinese, LangJapanese, LangSpanish} {
		t.Run(string(lang), func(t *testing.T) {
			e := NewEngine("test", &stubAgent{}, nil, "", lang)
			t.Cleanup(func() { _ = e.Stop() })
			p := &stubPlatformEngine{n: "test"}
			const key = "test:notice"
			s := e.sessions.GetOrCreateActive(key)
			s.AddHistory("user", "fix build")
			_, _, err := e.sessions.RotateForeground(key, key, "default", LaneStatusRunning, "fix build", "", 3)
			if err != nil {
				t.Fatal(err)
			}
			st := &interactiveState{laneKey: key, laneID: 1, baseSessionKey: key, currentQuestion: "fix build", platform: p}
			e.deliverBackgroundCompletion(st, e.sessions, s, "full answer", false, LaneStatusCompleted, "")
			got := strings.Join(p.getSent(), "")
			for _, want := range []string{e.i18n.Tf(MsgBgDoneHeading, 1), "fix build", "full answer", "/fg 1", "/bg show 1"} {
				if !strings.Contains(got, want) || strings.Contains(got, "%!") {
					t.Fatalf("completion lacks %q: %s", want, got)
				}
			}
			l := e.sessions.LaneByKey(key)
			if l.StartedAt.IsZero() || l.FinishedAt.Before(l.StartedAt) || l.Delivery != DeliveryDelivered {
				t.Fatalf("invalid delivery: %+v", l)
			}
		})
	}
}

func TestBackgroundCompletion_CardAndDelivery(t *testing.T) {
	e, _, _, key, _ := newBackgroundTestEngine(t, 3)
	s := e.sessions.GetOrCreateActive(key)
	if _, _, err := e.sessions.RotateForeground(key, key, "default", LaneStatusRunning, "test", "", 3); err != nil {
		t.Fatal(err)
	}
	p := &stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	state := &interactiveState{laneKey: key, laneID: 1, baseSessionKey: key, currentQuestion: strings.Repeat("问", 120), platform: p}
	e.deliverBackgroundCompletion(state, e.sessions, s, "NO_REPLY", true, LaneStatusCompleted, "")
	if len(p.sentCards) != 1 {
		t.Fatalf("no result card: %v", p.getSent())
	}
	card := p.sentCards[0]
	text := card.RenderText()
	if !strings.Contains(text, "Took") || !strings.Contains(text, "no output") || strings.Contains(text, "NO_REPLY") ||
		strings.Contains(text, strings.Repeat("问", 100)) || len(card.CollectButtons()) == 0 {
		t.Fatalf("unexpected result card: %s", text)
	}
}

func TestBackgroundCompletion_DeliveryDoesNotChangeExecution(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want TaskDelivery
	}{
		{ErrMaybeDelivered, DeliveryUnknown}, {context.DeadlineExceeded, DeliveryUnknown}, {errors.New("chat unavailable"), DeliveryFailed},
	} {
		e, _, _, key, _ := newBackgroundTestEngine(t, 1)
		s := e.sessions.GetOrCreateActive(key)
		if _, _, err := e.sessions.RotateForeground(key, key, "default", LaneStatusRunning, "example", "", 1); err != nil {
			t.Fatal(err)
		}
		p := &outcomePlatform{stubPlatformEngine: &stubPlatformEngine{n: "test"}, sendErr: tc.err}
		state := &interactiveState{laneKey: key, laneID: 1, baseSessionKey: key, currentQuestion: "example", platform: p}
		e.deliverBackgroundCompletion(state, e.sessions, s, "result", false, LaneStatusCompleted, "")
		l := e.sessions.LaneByKey(key)
		if l.Status != LaneStatusCompleted || l.Delivery != tc.want {
			t.Fatalf("%v: %+v", tc.err, l)
		}
	}
}

func TestBackgroundCompletion_ApprovalDoesNotResetElapsedTime(t *testing.T) {
	sm := NewSessionManager("")
	const key = "test:elapsed"
	if _, _, err := sm.RotateForeground(key, key, "default", LaneStatusRunning, "x", "", 1); err != nil {
		t.Fatal(err)
	}
	start := sm.LaneByKey(key).StartedAt
	sm.SetLaneStatus(key, LaneStatusWaitingPermission, "")
	sm.SetLaneStatus(key, LaneStatusRunning, "")
	if start.IsZero() || !sm.LaneByKey(key).StartedAt.Equal(start) || time.Since(start) < 0 {
		t.Fatal("approval reset turn start")
	}
}

func TestBackgroundCompletion_ChineseTimingAndInlineFallback(t *testing.T) {
	e, _, _, _, _ := newBackgroundTestEngine(t, 3)
	e.i18n.SetLang(LangChinese)
	result := e.backgroundResult(4, LaneStatusCompleted, "修复显示错误", "已修复", "", 12*time.Second)
	want := "✅ [后台 #4] 已完成 · 用时 12 秒\n原问题：修复显示错误\n\n已修复\n\n/fg 4 继续对话 · /bg show 4 查看详情"
	if result.text() != want {
		t.Fatalf("got %q, want %q", result.text(), want)
	}
	p := &stubInlineButtonPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}}
	if err := e.sendBackgroundResult(p, "ctx", "", result); err != nil {
		t.Fatal(err)
	}
	if len(p.buttonRows) != 1 || len(p.buttonRows[0]) != 2 || p.buttonRows[0][0].Data != "cmd:/foreground 4" || p.buttonRows[0][1].Data != "cmd:/background show 4" {
		t.Fatalf("wrong completion controls: %#v", p.buttonRows)
	}
	large := strings.Repeat("答", maxPlatformMessageLen+50) + "结尾"
	result.body = large
	if err := e.sendBackgroundResult(p, "ctx", "", result); err != nil {
		t.Fatal(err)
	}
	if len(p.getSent()) < 2 || !strings.Contains(strings.Join(p.getSent(), ""), "结尾") {
		t.Fatal("long completion lost its tail")
	}
}

func TestBackgroundCommands_CardRejectedFallsBackToText(t *testing.T) {
	e, _, _, key, _ := newBackgroundTestEngine(t, 3)
	seedBackgroundConversation(t, e.sessions, key, "task summary", LaneStatusCompleted)
	p := &stubCardPlatform{stubPlatformEngine: stubPlatformEngine{n: "test"}, cardErr: errors.New("card too large")}
	e.cmdBgList(p, &Message{SessionKey: key, ReplyCtx: "ctx"})
	if got := strings.Join(p.getSent(), ""); !strings.Contains(got, "task summary") || !strings.Contains(got, "/fg 1") {
		t.Fatalf("missing text fallback: %q", got)
	}
	p.clearSent()
	p.cardErr = ErrMaybeDelivered
	e.cmdBgList(p, &Message{SessionKey: key, ReplyCtx: "ctx"})
	if len(p.getSent()) != 0 {
		t.Fatal("uncertain card was delivered twice")
	}
}
