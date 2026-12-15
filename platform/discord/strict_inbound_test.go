package discord

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"sync/atomic"
	"testing"
	"time"

	"github.com/bwmarrin/discordgo"
	"github.com/chenhg5/cc-connect/core"
)

type strictDiscordAgent struct {
	sent        chan string
	attachments chan [2]int
}

func (*strictDiscordAgent) Name() string { return "strict-discord-test" }
func (a *strictDiscordAgent) StartSession(context.Context, string) (core.AgentSession, error) {
	return &strictDiscordSession{sent: a.sent, attachments: a.attachments, events: make(chan core.Event, 1)}, nil
}
func (*strictDiscordAgent) ListSessions(context.Context) ([]core.AgentSessionInfo, error) {
	return nil, nil
}
func (*strictDiscordAgent) Stop() error { return nil }

type strictDiscordSession struct {
	sent        chan string
	attachments chan [2]int
	events      chan core.Event
}

func (s *strictDiscordSession) Send(_ string, id string, images []core.ImageAttachment, files []core.FileAttachment) error {
	s.sent <- id
	s.attachments <- [2]int{len(images), len(files)}
	s.events <- core.Event{Type: core.EventResult, Done: true}
	return nil
}
func (*strictDiscordSession) RespondPermission(string, core.PermissionResult) error { return nil }
func (s *strictDiscordSession) Events() <-chan core.Event                           { return s.events }
func (*strictDiscordSession) CurrentSessionID() string                              { return "strict-discord-test" }
func (*strictDiscordSession) Alive() bool                                           { return true }
func (*strictDiscordSession) Close() error                                          { return nil }

func strictDiscordHarness(t *testing.T, store string) (*Platform, *core.Engine, *strictDiscordAgent) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"id":"reply"}`)
	}))
	t.Cleanup(server.Close)
	created, err := New(map[string]any{
		"token": "test-token", "allow_from": "user-1",
		"progress_style": "legacy", "strict_inbound_admission": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	p := created.(*Platform)
	p.session = newTestDiscordSession(t, server)
	p.channelNameCache.Store("channel-1", "Test Channel")
	p.botID = "bot-1"
	a := &strictDiscordAgent{sent: make(chan string, 16), attachments: make(chan [2]int, 16)}
	e := core.NewEngine("strict-discord", a, []core.Platform{p}, store, core.LangEnglish)
	e.SetSkipGit(true)
	e.SetDisplayConfig(core.DisplayCfg{Mode: "quiet"})
	if err := e.EnableStrictInboundAdmission(); err != nil {
		t.Fatal(err)
	}
	p.BindStrictInboundEngine(e)
	p.handler = e.ReceiveMessage
	t.Cleanup(func() {
		waitStrictDiscordIdle(t, e)
		if err := e.Stop(); err != nil {
			t.Error(err)
		}
	})
	return p, e, a
}

func waitStrictDiscordIdle(t *testing.T, e *core.Engine) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		busy := false
		for _, s := range e.GetSessions().AllSessions() {
			busy = busy || s.Busy()
		}
		if !busy {
			return
		}
		if time.Now().After(deadline) {
			t.Fatal("Discord turn did not finish before cleanup")
		}
		runtime.Gosched()
	}
}

func discordSnowflake(at time.Time, sequence int64) string {
	return strconv.FormatInt(((at.UnixMilli()-1420070400000)<<22)|sequence, 10)
}
func strictDiscordMessage(id string, at time.Time) *discordgo.MessageCreate {
	return &discordgo.MessageCreate{Message: &discordgo.Message{
		ID: id, ChannelID: "channel-1", Author: &discordgo.User{ID: "user-1", Username: "Tester"},
		Timestamp: at, Content: "do work",
	}}
}
func strictDiscordButton(id string) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: id, AppID: "bot-1", Token: "token-1", Type: discordgo.InteractionMessageComponent,
		ChannelID: "channel-1", User: &discordgo.User{ID: "user-1", Username: "Tester"},
		Message: &discordgo.Message{ID: "button-message", Content: "choose"},
		Data:    discordgo.MessageComponentInteractionData{CustomID: "cmd:do more work"},
	}}
}
func strictDiscordSlash(id string) *discordgo.InteractionCreate {
	return &discordgo.InteractionCreate{Interaction: &discordgo.Interaction{
		ID: id, AppID: "bot-1", Token: "token-1", Type: discordgo.InteractionApplicationCommand,
		ChannelID: "channel-1", User: &discordgo.User{ID: "user-1", Username: "Tester"},
		Data: discordgo.ApplicationCommandInteractionData{Name: "doctor"},
	}}
}
func expectStrictDiscordSend(t *testing.T, a *strictDiscordAgent, id string) {
	t.Helper()
	select {
	case got := <-a.sent:
		if got != id {
			t.Fatalf("Agent.Send ID=%q want %q", got, id)
		}
	case <-time.After(3 * time.Second):
		t.Fatalf("Agent.Send(%q) did not happen", id)
	}
}
func expectNoStrictDiscordSend(t *testing.T, a *strictDiscordAgent) {
	t.Helper()
	select {
	case got := <-a.sent:
		t.Fatalf("unexpected Agent.Send(%q)", got)
	default:
	}
}

func TestStrictDiscordMessageAndButtonReplay(t *testing.T) {
	store := filepath.Join(t.TempDir(), "sessions.json")
	p, e, a := strictDiscordHarness(t, store)
	now := time.Now()
	first := discordSnowflake(now, 1)
	button := discordSnowflake(now, 2)
	p.handleMessageCreate(p.session, strictDiscordMessage(first, now))
	expectStrictDiscordSend(t, a, first)
	waitStrictDiscordIdle(t, e)
	p.handleInteraction(p.session, strictDiscordButton(button))
	expectStrictDiscordSend(t, a, button)
	waitStrictDiscordIdle(t, e)
	if err := e.Stop(); err != nil {
		t.Fatal(err)
	}
	restarted, _, next := strictDiscordHarness(t, store)
	restarted.handleMessageCreate(restarted.session, strictDiscordMessage(first, now))
	restarted.handleInteraction(restarted.session, strictDiscordButton(button))
	expectNoStrictDiscordSend(t, next)
	third := discordSnowflake(time.Now(), 3)
	restarted.handleMessageCreate(restarted.session, strictDiscordMessage(third, time.Now()))
	expectStrictDiscordSend(t, next, third)
}

func TestStrictDiscordOldAndInvalidDoNotClaim(t *testing.T) {
	dir := t.TempDir()
	p, _, a := strictDiscordHarness(t, filepath.Join(dir, "sessions.json"))
	old := core.StartTime.Add(-time.Minute)
	var downloads atomic.Int32
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		downloads.Add(1)
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("image"))
	}))
	t.Cleanup(media.Close)
	oldMessage := strictDiscordMessage(discordSnowflake(old, 1), old)
	oldMessage.Attachments = []*discordgo.MessageAttachment{{URL: media.URL, ContentType: "image/png"}}
	p.handleMessageCreate(p.session, oldMessage)
	p.handleInteraction(p.session, strictDiscordButton(discordSnowflake(old, 2)))
	missing := strictDiscordMessage(discordSnowflake(time.Now(), 3), time.Time{})
	p.handleMessageCreate(p.session, missing)
	unauthorized := strictDiscordMessage(discordSnowflake(time.Now(), 4), time.Now())
	unauthorized.Author.ID = "other"
	p.handleMessageCreate(p.session, unauthorized)
	expectNoStrictDiscordSend(t, a)
	if got := downloads.Load(); got != 0 {
		t.Fatalf("old event downloaded media before admission: %d requests", got)
	}
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); !os.IsNotExist(err) {
		t.Fatalf("old or invalid event reached durable claim: %v", err)
	}
}

func TestStrictDiscordClaimFailureStopsMessageAndButton(t *testing.T) {
	dir := t.TempDir()
	p, _, a := strictDiscordHarness(t, filepath.Join(dir, "sessions.json"))
	if err := os.Mkdir(filepath.Join(dir, "sessions-replay-claims.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	p.handleMessageCreate(p.session, strictDiscordMessage(discordSnowflake(now, 1), now))
	p.handleInteraction(p.session, strictDiscordButton(discordSnowflake(now, 2)))
	p.handleInteraction(p.session, strictDiscordSlash(discordSnowflake(now, 3)))
	expectNoStrictDiscordSend(t, a)
}

func TestStrictDiscordSlashCommitted(t *testing.T) {
	dir := t.TempDir()
	p, e, a := strictDiscordHarness(t, filepath.Join(dir, "sessions.json"))
	id := discordSnowflake(time.Now(), 4)
	p.handleInteraction(p.session, strictDiscordSlash(id))
	waitStrictDiscordIdle(t, e)
	expectNoStrictDiscordSend(t, a) // /doctor is handled by Core, not Agent.Send.
	if _, err := os.Stat(filepath.Join(dir, "sessions-replay-claims.json")); err != nil {
		t.Fatalf("slash command did not commit an inbound claim: %v", err)
	}
}

func TestStrictDiscordMediaCommitted(t *testing.T) {
	p, _, a := strictDiscordHarness(t, filepath.Join(t.TempDir(), "sessions.json"))
	media := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "image/png")
		_, _ = w.Write([]byte("image"))
	}))
	t.Cleanup(media.Close)
	now := time.Now()
	id := discordSnowflake(now, 5)
	message := strictDiscordMessage(id, now)
	message.Attachments = []*discordgo.MessageAttachment{{URL: media.URL, ContentType: "image/png"}}
	p.handleMessageCreate(p.session, message)
	expectStrictDiscordSend(t, a, id)
	if got := <-a.attachments; got[0] != 1 {
		t.Fatalf("committed image attachments=%v, want one image", got)
	}
}

func TestStrictDiscordActorAndConfig(t *testing.T) {
	created, err := New(map[string]any{"token": "test-token", "progress_style": "legacy"})
	if err != nil {
		t.Fatal(err)
	}
	if created.(*Platform).RequiresStrictInboundAdmission() {
		t.Fatal("strict admission must default off")
	}
	if _, err := New(map[string]any{"token": "test-token", "strict_inbound_admission": true, "thread_isolation": true}); err == nil {
		t.Fatal("strict admission with thread isolation must fail at startup")
	}
	p := &Platform{strictInbound: true, allowFrom: "user-1"}
	if !p.SessionActorAllowed("discord:channel-1:user-1", "user-1") || p.SessionActorAllowed("discord:channel-1:user-1", "other") ||
		p.SessionActorAllowed("discord:channel-1:other", "user-1") || p.SessionIsShared("discord:channel-1:user-1") {
		t.Fatal("per-actor Discord policy failed")
	}
	p.shareSessionInChannel = true
	if !p.SessionIsShared("discord:channel-1") || !p.SessionActorAllowed("discord:channel-1", "user-1") ||
		p.SessionActorAllowed("discord:channel-1", "other") {
		t.Fatal("shared Discord policy failed")
	}
}
