package telegram

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/chenhg5/cc-connect/core"
	tgbot "github.com/go-telegram/bot"
	"github.com/go-telegram/bot/models"
)

type strictAlbumBot struct {
	*albumTestBot
	reactions atomic.Int32
}

func (b *strictAlbumBot) SetMessageReaction(context.Context, *tgbot.SetMessageReactionParams) (bool, error) {
	b.reactions.Add(1)
	return true, nil
}

func strictAlbumHarness(t *testing.T, dir string) (*Platform, *strictAlbumBot, *strictTelegramAgent) {
	t.Helper()
	p, _, a := strictTelegramHarness(t, filepath.Join(dir, "sessions.json"))
	mock, bot, _ := newAlbumTestPlatform()
	b := &strictAlbumBot{albumTestBot: bot}
	p.bot, p.selfUser, p.httpClient, p.enableReactions = b, mock.selfUser, mock.httpClient, true
	p.handler = func(core.Platform, *core.Message) {
		t.Error("strict album used the ordinary message handler")
	}
	return p, b, a
}

func strictAlbumMember(id int, caption string) *models.Message {
	m := albumTestMessage(id, "album", caption)
	m.From.ID = 123
	m.Date = int(time.Now().Unix())
	return m
}

func (b *strictAlbumBot) expectQuiet(t *testing.T, a *strictTelegramAgent, downloads ...string) {
	t.Helper()
	synctest.Wait()
	requests, notices := b.calls()
	if !slices.Equal(requests, downloads) || len(notices) != 0 || b.reactions.Load() != 0 {
		t.Fatalf("unexpected album effects: downloads=%v want=%v notices=%d reactions=%d", requests, downloads, len(notices), b.reactions.Load())
	}
	expectNoStrictTelegramSend(t, a)
}

func expectAlbumReceipt(t *testing.T, ledger string) {
	t.Helper()
	data, err := os.ReadFile(ledger)
	var claims map[string]struct {
		Receipt string `json:"receipt_id"`
	}
	if err != nil || json.Unmarshal(data, &claims) != nil || len(claims) != 2 {
		t.Fatalf("expected two claims in the replay ledger: %v", err)
	}
	var receipt string
	for _, c := range claims {
		if c.Receipt == "" || (receipt != "" && receipt != c.Receipt) {
			t.Error("album members did not share a receipt")
		}
		receipt = c.Receipt
	}
}

func TestTelegramAlbumStrictDeliveryAndReplay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		p, b, a := strictAlbumHarness(t, dir)
		ctx := context.Background()
		first := strictAlbumMember(11, "")
		first.Document = nil
		first.Photo = []models.PhotoSize{{FileID: "11"}}
		second := strictAlbumMember(12, "compare")
		second.Date++
		ledger := filepath.Join(dir, "sessions-replay-claims.json")
		b.getFile = func(context.Context) {
			if _, err := os.Stat(ledger); !os.IsNotExist(err) || b.reactions.Load() != 0 {
				t.Error("album claimed or reacted to before downloads finished")
			}
		}
		p.handleMessage(ctx, first)
		p.handleMessage(ctx, first)
		p.handleMessage(ctx, second)
		b.expectQuiet(t, a)
		for _, id := range []string{"11", "12"} {
			_, err := p.strictEngine.AdmitInbound(core.InboundAdmissionRequest{
				Platform: p, Namespace: "100", SessionKey: "telegram:100:123",
				ActorID: "123", MessageID: id, CreateTimeMs: int64(second.Date) * 1000, TTL: time.Hour,
			})
			if !errors.Is(err, core.ErrInboundDuplicate) {
				t.Errorf("member %s was not admitted before download: %v", id, err)
			}
		}
		time.Sleep(testAlbumWindow)
		synctest.Wait()
		expectStrictTelegramSend(t, a, "12")
		expectNoStrictTelegramSend(t, a)
		expectAlbumReceipt(t, ledger)
		p.handleMessage(ctx, first)
		p.handleMessage(ctx, second)
		time.Sleep(testAlbumWindow)
		synctest.Wait()
		expectNoStrictTelegramSend(t, a)
		if got, _ := b.calls(); !slices.Equal(got, []string{"11", "12"}) || b.reactions.Load() != 2 {
			t.Fatalf("downloads=%v reactions=%d", got, b.reactions.Load())
		}
		if err := p.strictEngine.Stop(); err != nil {
			t.Fatal(err)
		}
		// Replaying each ID alone after restart also exercises the durable ledger.
		next, bot, agent := strictAlbumHarness(t, dir)
		for i, m := range []*models.Message{first, second} {
			// Keep the replay inside the startup age cutoff so it reaches the ledger.
			m.Date = int(time.Now().Unix())
			next.handleMessage(ctx, m)
			time.Sleep(testAlbumWindow)
			bot.expectQuiet(t, agent, []string{"11", "12"}[:i+1]...)
		}
	})
}

func TestTelegramAlbumStrictDuplicateMemberAfterRestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		p, _, a := strictAlbumHarness(t, dir)
		ctx := context.Background()
		m := strictTelegramMessage(42, 123, int(time.Now().Unix()))
		m.Chat.ID = 100
		p.handleMessage(ctx, m)
		expectStrictTelegramSend(t, a, "42")
		synctest.Wait()
		if err := p.strictEngine.Stop(); err != nil {
			t.Fatal(err)
		}
		// A previously claimed non-anchor must reject the entire new batch.
		next, b, agent := strictAlbumHarness(t, dir)
		next.handleMessage(ctx, strictAlbumMember(41, "caption"))
		next.handleMessage(ctx, strictAlbumMember(42, ""))
		time.Sleep(testAlbumWindow)
		b.expectQuiet(t, agent, "41", "42")
	})
}

// Pending tokens contribute to the session watermark. An earlier delivery
// can be admitted only after every member of the abandoned batch is gone.
func expectAlbumReleased(t *testing.T, p *Platform, date int) {
	t.Helper()
	token, err := p.strictEngine.AdmitInbound(core.InboundAdmissionRequest{
		Platform: p, Namespace: "100", SessionKey: "telegram:100:123",
		ActorID: "123", MessageID: "99", CreateTimeMs: int64(date-1) * 1000, TTL: time.Hour,
	})
	if err != nil {
		t.Fatalf("pending album survived cleanup: %v", err)
	}
	_ = p.strictEngine.CancelInbound(token)
}

func TestTelegramAlbumStrictClaimFailure(t *testing.T) {
	for _, secondID := range []string{"22", "missing"} {
		t.Run(secondID, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				p, b, a := strictAlbumHarness(t, dir)
				first, second := strictAlbumMember(21, "compare"), strictAlbumMember(22, "")
				second.Document.FileID = secondID
				p.handleMessage(context.Background(), first)
				p.handleMessage(context.Background(), second)
				b.expectQuiet(t, a)
				// Admission succeeded. Fail only the atomic replacement at flush.
				if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0700); err != nil {
					t.Fatal(err)
				}
				time.Sleep(testAlbumWindow)
				// GetFile is allowed before the claim, as for a single document.
				// Even a partial download must not send a notice if the claim fails.
				b.expectQuiet(t, a, "21", secondID)
				expectAlbumReleased(t, p, first.Date)
			})
		})
	}
}

func TestTelegramAlbumStrictPartialDownload(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		dir := t.TempDir()
		p, b, a := strictAlbumHarness(t, dir)
		first, second := strictAlbumMember(61, "compare"), strictAlbumMember(62, "")
		first.Document.FileID = "missing"
		p.handleMessage(context.Background(), first)
		p.handleMessage(context.Background(), second)
		time.Sleep(testAlbumWindow)
		synctest.Wait()
		expectStrictTelegramSend(t, a, "61")
		expectNoStrictTelegramSend(t, a)
		expectAlbumReceipt(t, filepath.Join(dir, "sessions-replay-claims.json"))
		// The engine can also send a normal reply for the delivered turn.
		_, messages := b.calls()
		notices := 0
		for _, msg := range messages {
			if msg.Text == p.attachmentNoticeText(core.MsgAttachmentDownloadFailed) {
				notices++
				if msg.ReplyParameters == nil || msg.ReplyParameters.MessageID != first.ID {
					t.Error("download notice did not reference the missing member")
				}
			}
		}
		if notices != 1 {
			t.Fatalf("got %d download notices, want 1", notices)
		}
	})
}

func TestTelegramAlbumStrictInvalidAndDiscarded(t *testing.T) {
	for _, reason := range []string{"invalid", "unaddressed", "stop", "disconnect", "cancel", "reset"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				p, b, a := strictAlbumHarness(t, t.TempDir())
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				m := strictAlbumMember(31, "old")
				switch reason {
				case "invalid":
					m.Date = 0
				case "unaddressed":
					m.Chat.Type = models.ChatTypeGroup
				}
				p.handleMessage(ctx, m)
				switch reason {
				case "stop":
					if err := p.Stop(); err != nil {
						t.Fatal(err)
					}
				case "disconnect":
					p.clearBot(p.generation, b)
				case "cancel":
					cancel()
				case "reset":
					reset := strictTelegramMessage(32, 123, int(time.Now().Unix()))
					reset.Chat, reset.Text = m.Chat, "/new"
					p.enableReactions = false
					p.handleMessage(ctx, reset)
					synctest.Wait()
					if len(p.albums) != 0 {
						t.Fatal("reset left staged album members behind")
					}
					return
				}
				time.Sleep(testAlbumWindow)
				b.expectQuiet(t, a)
				if reason != "invalid" {
					expectAlbumReleased(t, p, m.Date)
				}
			})
		})
	}
}

func TestTelegramAlbumStrictDownloadAborted(t *testing.T) {
	for _, reason := range []string{"all failed", "disconnect", "cancel"} {
		t.Run(reason, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				dir := t.TempDir()
				p, b, a := strictAlbumHarness(t, dir)
				ctx, cancel := context.WithCancel(context.Background())
				defer cancel()
				first, second := strictAlbumMember(51, "caption"), strictAlbumMember(52, "")
				downloads := []string{"51"}
				switch reason {
				case "all failed":
					first.Document.FileID, second.Document.FileID = "missing", "missing"
					downloads = []string{"missing", "missing"}
				case "disconnect":
					b.getFile = func(context.Context) { p.clearBot(p.generation, b) }
				case "cancel":
					b.getFile = func(context.Context) { cancel() }
				}
				p.handleMessage(ctx, first)
				p.handleMessage(ctx, second)
				time.Sleep(testAlbumWindow)
				b.expectQuiet(t, a, downloads...)
				if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
					t.Fatalf("unexpected claim after aborted download: %v", err)
				}
				expectAlbumReleased(t, p, first.Date)
			})
		})
	}
}
