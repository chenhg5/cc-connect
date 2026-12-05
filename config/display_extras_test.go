package config

import "testing"

func extrasBoolPtr(v bool) *bool { return &v }
func extrasIntPtr(v int) *int    { return &v }

func TestEffectiveDisplayExtrasDefaults(t *testing.T) {
	got := EffectiveDisplayExtras(&Config{}, &ProjectConfig{})
	if !got.ToolResultMessages || got.ToolResultMaxLen != 160 ||
		got.CardMaxRows != 40 || got.CardMaxBytes != 20000 || !got.ProcessAttachment {
		t.Fatalf("defaults = %+v", got)
	}
}

func TestEffectiveDisplayExtrasPrecedence(t *testing.T) {
	cfg := &Config{Display: DisplayConfig{
		ToolResultMessages: extrasBoolPtr(false),
		ToolResultMaxLen:   extrasIntPtr(300),
		CardMaxRows:        extrasIntPtr(60),
		CardMaxBytes:       extrasIntPtr(24000),
		ProcessAttachment:  extrasBoolPtr(false),
	}}
	proj := &ProjectConfig{Display: &DisplayConfig{
		ToolResultMessages: extrasBoolPtr(true),
		ToolResultMaxLen:   extrasIntPtr(200),
	}}
	got := EffectiveDisplayExtras(cfg, proj)
	if !got.ToolResultMessages {
		t.Fatal("project override must win")
	}
	if got.ToolResultMaxLen != 200 {
		t.Fatalf("max len = %d, want project 200", got.ToolResultMaxLen)
	}
	if got.CardMaxRows != 60 || got.CardMaxBytes != 24000 || got.ProcessAttachment {
		t.Fatalf("unset project fields must fall back to global: %+v", got)
	}
}

func TestEffectiveDisplayExtrasClamps(t *testing.T) {
	cfg := &Config{Display: DisplayConfig{
		ToolResultMaxLen: extrasIntPtr(9999),
		CardMaxRows:      extrasIntPtr(1),
		CardMaxBytes:     extrasIntPtr(100000),
	}}
	got := EffectiveDisplayExtras(cfg, &ProjectConfig{})
	if got.ToolResultMaxLen != 2000 {
		t.Fatalf("max len = %d, want 2000", got.ToolResultMaxLen)
	}
	if got.CardMaxRows != 10 {
		t.Fatalf("rows = %d, want 10", got.CardMaxRows)
	}
	if got.CardMaxBytes != 27000 {
		t.Fatalf("bytes = %d, want 27000", got.CardMaxBytes)
	}

	cfg.Display.CardMaxBytes = extrasIntPtr(100)
	got = EffectiveDisplayExtras(cfg, &ProjectConfig{})
	if got.CardMaxBytes != 8000 {
		t.Fatalf("bytes = %d, want 8000", got.CardMaxBytes)
	}
}
