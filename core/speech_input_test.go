package core

import (
	"bytes"
	"context"
	"encoding/binary"
	"math"
	"os/exec"
	"strings"
	"testing"
)

// plainSTT is a fake provider that does not declare which input formats it
// accepts. It records what TranscribeAudio handed it.
type plainSTT struct {
	format string
	data   []byte
}

func (p *plainSTT) Transcribe(_ context.Context, audio []byte, format string, _ string) (string, error) {
	p.format = format
	p.data = append([]byte(nil), audio...)
	return "synthetic transcript", nil
}

// declaringSTT is a fake provider that declares the formats it accepts.
type declaringSTT struct {
	plainSTT
	accepted []string
}

func (d *declaringSTT) AcceptedFormats() []string { return d.accepted }

// synthWavFixture builds a 16-bit mono PCM WAV in memory: silence, then a
// 1 kHz burst that starts at burstStart and lasts burstFrames frames. The
// burst start is the known audio boundary of the fixture.
func synthWavFixture(sampleRate, frames, burstStart, burstFrames int) []byte {
	dataLen := frames * 2
	buf := make([]byte, 0, 44+dataLen)
	buf = append(buf, []byte("RIFF")...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(36+dataLen))
	buf = append(buf, []byte("WAVE")...)
	buf = append(buf, []byte("fmt ")...)
	buf = binary.LittleEndian.AppendUint32(buf, 16)
	buf = binary.LittleEndian.AppendUint16(buf, 1) // PCM
	buf = binary.LittleEndian.AppendUint16(buf, 1) // mono
	buf = binary.LittleEndian.AppendUint32(buf, uint32(sampleRate))
	buf = binary.LittleEndian.AppendUint32(buf, uint32(sampleRate*2))
	buf = binary.LittleEndian.AppendUint16(buf, 2)
	buf = binary.LittleEndian.AppendUint16(buf, 16)
	buf = append(buf, []byte("data")...)
	buf = binary.LittleEndian.AppendUint32(buf, uint32(dataLen))
	for i := 0; i < frames; i++ {
		v := 0.0
		if i >= burstStart && i < burstStart+burstFrames {
			v = 20000 * math.Sin(2*math.Pi*1000*float64(i-burstStart)/float64(sampleRate))
		}
		buf = binary.LittleEndian.AppendUint16(buf, uint16(int16(v)))
	}
	return buf
}

// synthOggOpusFixture returns a real Ogg/Opus payload built from the PCM
// fixture above. It skips the test when ffmpeg is unavailable.
func synthOggOpusFixture(t *testing.T) []byte {
	t.Helper()
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not in PATH")
	}
	// 0.1 s at 48 kHz; the burst starts at frame 2400 (50 ms) and lasts 10 ms.
	wav := synthWavFixture(48000, 4800, 2400, 480)
	cmd := exec.Command("ffmpeg", "-f", "wav", "-i", "pipe:0", "-c:a", "libopus", "-f", "ogg", "-y", "pipe:1")
	cmd.Stdin = bytes.NewReader(wav)
	var out, errOut bytes.Buffer
	cmd.Stdout = &out
	cmd.Stderr = &errOut
	if err := cmd.Run(); err != nil {
		t.Fatalf("build ogg fixture: %v (stderr: %s)", err, errOut.String())
	}
	return out.Bytes()
}

type wavInfo struct {
	formatTag  uint16
	channels   uint16
	sampleRate uint32
	dataOff    int
	dataBytes  int
}

func parseWav(t *testing.T, b []byte) wavInfo {
	t.Helper()
	if len(b) < 12 || string(b[0:4]) != "RIFF" || string(b[8:12]) != "WAVE" {
		t.Fatalf("not a RIFF/WAVE payload: %d bytes", len(b))
	}
	var info wavInfo
	off := 12
	for off+8 <= len(b) {
		id := string(b[off : off+4])
		size := int(binary.LittleEndian.Uint32(b[off+4 : off+8]))
		body := off + 8
		if body+size > len(b) {
			size = len(b) - body
		}
		switch id {
		case "fmt ":
			if size < 16 {
				t.Fatalf("short fmt chunk: %d bytes", size)
			}
			info.formatTag = binary.LittleEndian.Uint16(b[body : body+2])
			info.channels = binary.LittleEndian.Uint16(b[body+2 : body+4])
			info.sampleRate = binary.LittleEndian.Uint32(b[body+4 : body+8])
		case "data":
			info.dataOff = body
			info.dataBytes = size
		}
		off = body + size
		if size%2 == 1 {
			off++ // RIFF pads odd-sized chunks
		}
	}
	return info
}

// firstLoudFrame returns the index of the first 16-bit mono frame whose
// magnitude exceeds the threshold, or -1 when there is none.
func firstLoudFrame(b []byte, info wavInfo, threshold int16) int {
	for i := 0; i+1 < info.dataBytes; i += 2 {
		v := int16(binary.LittleEndian.Uint16(b[info.dataOff+i : info.dataOff+i+2]))
		if v > threshold || v < -threshold {
			return i / 2
		}
	}
	return -1
}

// A provider that declares the source format must receive the original bytes:
// no transcoding step runs, so the audio the provider sees is the audio the
// platform delivered.
func TestTranscribeAudio_PassesThroughDeclaredFormat(t *testing.T) {
	payload := []byte("synthetic-ogg-payload")
	stt := &declaringSTT{accepted: []string{"ogg", "wav"}}

	if _, err := TranscribeAudio(context.Background(), stt, &AudioAttachment{Format: "ogg", Data: payload}, ""); err != nil {
		t.Fatalf("TranscribeAudio: %v", err)
	}
	if stt.format != "ogg" {
		t.Fatalf("provider got format %q, want %q (declared as accepted, so no conversion)", stt.format, "ogg")
	}
	if !bytes.Equal(stt.data, payload) {
		t.Fatalf("provider got %d bytes, want the original %d bytes untouched", len(stt.data), len(payload))
	}
}

// A provider accepting both conversion targets receives 16 kHz mono PCM WAV.
func TestTranscribeAudio_PrefersWavWhenDeclared(t *testing.T) {
	ogg := synthOggOpusFixture(t)
	stt := &declaringSTT{accepted: []string{"mp3", "wav"}}

	text, err := TranscribeAudio(context.Background(), stt, &AudioAttachment{Format: "ogg", Data: ogg}, "en")
	if err != nil {
		t.Fatalf("TranscribeAudio: %v", err)
	}
	if text != "synthetic transcript" {
		t.Fatalf("transcript = %q, want %q", text, "synthetic transcript")
	}
	if stt.format != "wav" {
		t.Fatalf("provider got format %q, want %q", stt.format, "wav")
	}
	info := parseWav(t, stt.data)
	if info.formatTag != 1 || info.channels != 1 || info.sampleRate != 16000 {
		t.Fatalf("converted payload is formatTag=%d channels=%d sampleRate=%d, want PCM/1/16000",
			info.formatTag, info.channels, info.sampleRate)
	}
	// Reported, not asserted: the burst starts at 50 ms in the source, which
	// is frame 800 at 16 kHz. No timing claim is made here.
	t.Logf("fixture boundary: burst starts at 50ms (frame 2400 @48kHz, frame 800 @16kHz); converted payload has %d data bytes, first loud frame %d",
		info.dataBytes, firstLoudFrame(stt.data, info, 8000))
}

// A provider that declares MP3 as its only format receives MP3.
func TestTranscribeAudio_FallsBackToMP3WhenProviderRejectsWav(t *testing.T) {
	ogg := synthOggOpusFixture(t)
	stt := &declaringSTT{accepted: []string{"mp3"}}

	if _, err := TranscribeAudio(context.Background(), stt, &AudioAttachment{Format: "ogg", Data: ogg}, ""); err != nil {
		t.Fatalf("TranscribeAudio: %v", err)
	}
	if stt.format != "mp3" {
		t.Fatalf("provider got format %q, want %q", stt.format, "mp3")
	}
}

func TestTranscribeAudio_OversizeWavFallback(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not in PATH")
	}
	// 525 seconds of 16-bit, 16 kHz mono PCM exceeds the 16 MiB limit.
	cmd := exec.Command("ffmpeg", "-v", "error", "-f", "lavfi", "-i", "anullsrc=r=16000:cl=mono",
		"-t", "525", "-c:a", "libopus", "-compression_level", "0", "-f", "ogg", "pipe:1")
	ogg, err := cmd.Output()
	if err != nil {
		t.Fatalf("build long Ogg fixture: %v", err)
	}
	audio := &AudioAttachment{Format: "ogg", Data: ogg}

	t.Run("declared MP3 fallback", func(t *testing.T) {
		stt := &declaringSTT{accepted: []string{"wav", "mp3"}}
		_, err := TranscribeAudio(context.Background(), stt, audio, "")
		if err != nil {
			t.Fatal(err)
		}
		isMP3 := bytes.HasPrefix(stt.data, []byte("ID3")) ||
			(len(stt.data) >= 2 && stt.data[0] == 0xff && stt.data[1]&0xe0 == 0xe0)
		if stt.format != "mp3" || !isMP3 {
			t.Errorf("provider got format %q and MP3 signature=%v, want both to indicate MP3", stt.format, isMP3)
		}
	})
	t.Run("WAV only", func(t *testing.T) {
		stt := &declaringSTT{accepted: []string{"wav"}}
		_, err := TranscribeAudio(context.Background(), stt, audio, "")
		if err == nil || !strings.Contains(err.Error(), "does not accept MP3") {
			t.Errorf("expected WAV size error identifying unsupported MP3 fallback, got %v", err)
		}
		if stt.format != "" || len(stt.data) != 0 {
			t.Errorf("provider was called with format %q and %d bytes", stt.format, len(stt.data))
		}
	})
}

func TestTranscribeAudio_RespectsDeclaredFormats(t *testing.T) {
	ogg := synthOggOpusFixture(t)
	t.Run("MP3 to WAV only", func(t *testing.T) {
		mp3, err := ConvertAudioToMP3(context.Background(), ogg, "ogg")
		if err != nil {
			t.Fatal(err)
		}
		stt := &declaringSTT{accepted: []string{"wav"}}
		_, err = TranscribeAudio(context.Background(), stt, &AudioAttachment{Format: "mp3", Data: mp3}, "")
		if err != nil {
			t.Fatal(err)
		}
		if stt.format != "wav" {
			t.Fatalf("provider got %q, want wav", stt.format)
		}
		parseWav(t, stt.data)
	})
	t.Run("no compatible target", func(t *testing.T) {
		stt := &declaringSTT{accepted: []string{"flac"}}
		_, err := TranscribeAudio(context.Background(), stt, &AudioAttachment{Format: "ogg", Data: ogg}, "")
		if err == nil || !strings.Contains(err.Error(), "no compatible STT format") {
			t.Errorf("expected an error identifying no compatible STT format, got %v", err)
		}
		if stt.format != "" || len(stt.data) != 0 {
			t.Errorf("provider was called with format %q and %d bytes", stt.format, len(stt.data))
		}
	})
}

func TestTranscribeAudio_PreservesLegacyMP3WithoutDeclaredFormats(t *testing.T) {
	ctx := context.Background()
	ogg := synthOggOpusFixture(t)
	want, err := ConvertAudioToMP3(ctx, ogg, "ogg")
	if err != nil {
		t.Fatal(err)
	}
	audio := &AudioAttachment{Format: "OGG", Data: ogg}

	plain := &plainSTT{}
	empty := &declaringSTT{}
	blank := &declaringSTT{accepted: []string{" ", ""}}
	for _, tc := range []struct {
		name string
		stt  SpeechToText
		got  *plainSTT
	}{
		{name: "no capability", stt: plain, got: plain},
		{name: "empty declaration", stt: empty, got: &empty.plainSTT},
		{name: "blank declaration", stt: blank, got: &blank.plainSTT},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := TranscribeAudio(ctx, tc.stt, audio, "en"); err != nil {
				t.Fatal(err)
			}
			got := tc.got
			sameBytes := bytes.Equal(got.data, want)
			isWAV := len(got.data) >= 12 && string(got.data[:4]) == "RIFF" && string(got.data[8:12]) == "WAVE"
			if got.format != "mp3" || !sameBytes {
				t.Fatalf("provider got format %q (RIFF/WAVE=%v, matches legacy MP3=%v), want format mp3 and legacy bytes", got.format, isWAV, sameBytes)
			}
			t.Logf("provider got format %q and the legacy MP3 bytes (%d bytes)", got.format, len(got.data))
		})
	}
}
