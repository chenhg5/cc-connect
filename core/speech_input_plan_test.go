package core

import (
	"context"
	"os/exec"
	"testing"
)

func TestPlanSTTInput(t *testing.T) {
	cases := []struct {
		name            string
		stt             SpeechToText
		format          string
		wantTarget      string
		wantMP3Fallback bool
		wantError       bool
	}{
		{"declared source format passes through", &declaringSTT{accepted: []string{"ogg", "wav"}}, "ogg", "", false, false},
		{"declared alias passes through", &declaringSTT{accepted: []string{" Ogg "}}, "opus", "", false, false},
		{"declared alias passes through among others", &declaringSTT{accepted: []string{"mp3", "ogg"}}, "oga", "", false, false},
		{"provider without wav keeps mp3", &declaringSTT{accepted: []string{"mp3"}}, "ogg", "mp3", false, false},
		{"provider accepting both prefers wav and allows fallback", &declaringSTT{accepted: []string{"mp3", "wav"}}, "amr", "wav", true, false},
		{"provider accepting only wav converts mp3 without fallback", &declaringSTT{accepted: []string{"wav"}}, "mp3", "wav", false, false},
		{"provider accepting only flac gets flac", &declaringSTT{accepted: []string{"flac"}}, "flac", "", false, false},
		{"provider accepting only flac cannot take ogg", &declaringSTT{accepted: []string{"flac"}}, "ogg", "", false, true},
		{"raw aac is not m4a", &declaringSTT{accepted: []string{"m4a", "wav"}}, "aac", "wav", false, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			target, allowMP3Fallback, err := planSTTInput(declaredSTTFormats(tc.stt), tc.format)
			if target != tc.wantTarget || allowMP3Fallback != tc.wantMP3Fallback || (err != nil) != tc.wantError {
				t.Fatalf("planSTTInput(%T, %q) = (%q, %v, %v), want (%q, %v, error=%v)",
					tc.stt, tc.format, target, allowMP3Fallback, err, tc.wantTarget, tc.wantMP3Fallback, tc.wantError)
			}
		})
	}
}

// TestConvertAudioToWav_HonorsContextCancellation asserts that a cancelled
// context aborts the ffmpeg subprocess rather than running it to completion.
// Skips when ffmpeg is not installed (the conversion helper returns the
// "not found" error before the context is ever consulted).
func TestConvertAudioToWav_HonorsContextCancellation(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not in PATH")
	}

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	if _, err := ConvertAudioToWav(ctx, []byte{0, 1, 2, 3}, "mp3"); err == nil {
		t.Fatal("expected error after context cancellation, got nil")
	}
}
