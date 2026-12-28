package weixin

import (
	"context"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"testing"
	"time"

	"github.com/chenhg5/cc-connect/core"
)

// validTestOpusRawV1Payload returns a synthetic #!OPUS_RAW_V1 stream containing
// two RFC 6716 CELT fullband 20 ms silence packets (960 samples total at 24 kHz).
func validTestOpusRawV1Payload() []byte {
	return []byte("#!OPUS_RAW_V1\x02\x01\x00\x03\x00\xb8\xff\xfe\x03\x00\xb8\xff\xfe")
}

// validTestSilkV3Payload returns a minimal Tencent-prefixed #!SILK_V3 stream
// containing two 20 ms 24 kHz tone frames (960 samples total at 24 kHz).
func validTestSilkV3Payload() []byte {
	return []byte{
		0x02, '#', '!', 'S', 'I', 'L', 'K', '_', 'V', '3',
		0x24, 0x00, 0x87, 0xde, 0xb6, 0x94, 0x5a, 0xbc, 0x96, 0xef, 0x4a, 0x16, 0x88, 0x46, 0xc4, 0xad, 0x2e, 0x43, 0x79, 0x4d, 0x27, 0xe5, 0x4b, 0xc8, 0x45, 0xe2, 0x97, 0xf4, 0x55, 0x61, 0x43, 0x6f, 0x5a, 0xea, 0xb4, 0xd2, 0xf5, 0xff,
		0x20, 0x00, 0x97, 0xa4, 0x6a, 0x37, 0xe5, 0xc0, 0x25, 0x38, 0x2e, 0xf5, 0x8c, 0xe9, 0xed, 0x7c, 0x1a, 0x17, 0x18, 0x85, 0xa7, 0x18, 0xca, 0x4c, 0xbf, 0xe7, 0x14, 0x6d, 0x28, 0x89, 0x94, 0xd5, 0xd2, 0xbf,
	}
}

func requireOpusDecoder(t *testing.T) {
	t.Helper()
	if _, err := decodeOpusPacketsNative(nil, defaultVoiceSampleRate); !errors.Is(err, errLibopusUnavailable) {
		return
	}
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("neither libopus nor ffmpeg is available")
	}
}

func parseWAVInfo(wav []byte) (channels uint16, sampleRate uint32, bitsPerSample uint16, dataSize int, ok bool) {
	if !isWAVData(wav) {
		return 0, 0, 0, 0, false
	}
	var gotFmt, gotData bool
	pos := 12
	for pos+8 <= len(wav) {
		id := string(wav[pos : pos+4])
		sizeU32 := binary.LittleEndian.Uint32(wav[pos+4 : pos+8])
		pos += 8
		if id == "data" && sizeU32 == 0xFFFFFFFF {
			// Streaming WAV piped from ffmpeg uses 0xFFFFFFFF for unknown length.
			dataSize = len(wav) - pos
			gotData = true
			break
		}
		size := int(sizeU32)
		if size < 0 || pos+size > len(wav) {
			return 0, 0, 0, 0, false
		}
		switch id {
		case "fmt ":
			if size < 16 {
				return 0, 0, 0, 0, false
			}
			channels = binary.LittleEndian.Uint16(wav[pos+2 : pos+4])
			sampleRate = binary.LittleEndian.Uint32(wav[pos+4 : pos+8])
			bitsPerSample = binary.LittleEndian.Uint16(wav[pos+14 : pos+16])
			gotFmt = true
		case "data":
			dataSize = size
			gotData = true
		}
		pos += size
		if size%2 == 1 && pos < len(wav) {
			pos++
		}
	}
	return channels, sampleRate, bitsPerSample, dataSize, gotFmt && gotData
}

func TestDecodeWeixinVoiceChecked_OpusRawV1ToWAV(t *testing.T) {
	requireOpusDecoder(t)
	data, fname, mt, err := decodeWeixinVoiceChecked(validTestOpusRawV1Payload(), "wav")
	if err != nil {
		t.Fatalf("decodeWeixinVoiceChecked failed: %v", err)
	}
	if fname != "voice.wav" || mt != "audio/wav" || !isWAVData(data) {
		t.Fatalf("got (%q, %q, wav=%v), want (voice.wav, audio/wav, true)", fname, mt, isWAVData(data))
	}
	channels, sampleRate, bitsPerSample, dataSize, ok := parseWAVInfo(data)
	if !ok {
		t.Fatalf("failed to parse wav header (len=%d)", len(data))
	}
	if dataSize != 960*2 {
		t.Fatalf("wav data size = %d, want %d", dataSize, 960*2)
	}
	if channels != 1 || sampleRate != defaultVoiceSampleRate || bitsPerSample != 16 {
		t.Fatalf("wav format = (%d ch, %d Hz, %d bit), want (1 ch, %d Hz, 16 bit)",
			channels, sampleRate, bitsPerSample, defaultVoiceSampleRate)
	}
}

func TestDecodeWeixinVoiceChecked_OpusRawV1WithLeadingByte(t *testing.T) {
	requireOpusDecoder(t)
	payload := append([]byte{0x02}, validTestOpusRawV1Payload()...)
	data, fname, mt, err := decodeWeixinVoiceChecked(payload, "wav")
	if err != nil {
		t.Fatalf("decodeWeixinVoiceChecked with 0x02 prefix failed: %v", err)
	}
	channels, sampleRate, bitsPerSample, dataSize, ok := parseWAVInfo(data)
	if fname != "voice.wav" || mt != "audio/wav" || !ok || dataSize != 960*2 ||
		channels != 1 || sampleRate != defaultVoiceSampleRate || bitsPerSample != 16 {
		t.Fatalf("unexpected output: fname=%q mt=%q ok=%v dataSize=%d fmt=(%dch,%dHz,%dbit)",
			fname, mt, ok, dataSize, channels, sampleRate, bitsPerSample)
	}
}

func TestDecodeWeixinVoiceChecked_SilkV3ToWAV(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
	}{
		{name: "tencent prefix", raw: validTestSilkV3Payload()},
		{name: "standard prefix", raw: validTestSilkV3Payload()[1:]},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data, fname, mt, err := decodeWeixinVoiceChecked(tc.raw, "wav")
			if err != nil {
				t.Fatalf("decodeWeixinVoiceChecked failed: %v", err)
			}
			channels, sampleRate, bitsPerSample, dataSize, ok := parseWAVInfo(data)
			if fname != "voice.wav" || mt != "audio/wav" || !ok || dataSize == 0 ||
				channels != 1 || sampleRate != defaultVoiceSampleRate || bitsPerSample != 16 {
				t.Fatalf("unexpected silk wav output: fname=%q mt=%q ok=%v dataSize=%d fmt=(%dch,%dHz,%dbit)",
					fname, mt, ok, dataSize, channels, sampleRate, bitsPerSample)
			}
		})
	}
}

func TestDecodeWeixinVoiceChecked_OpusRawV1ToMP3(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	data, fname, mt, err := decodeWeixinVoiceChecked(validTestOpusRawV1Payload(), "mp3")
	if err != nil {
		t.Fatalf("decodeWeixinVoiceChecked mp3 failed: %v", err)
	}
	if fname != "voice.mp3" || mt != "audio/mpeg" || !isMP3Data(data) {
		t.Fatalf("unexpected mp3 output: fname=%q mt=%q len=%d isMP3=%v", fname, mt, len(data), isMP3Data(data))
	}
}

func TestDecodeOpusPacketsViaFFmpeg(t *testing.T) {
	if _, err := exec.LookPath("ffmpeg"); err != nil {
		t.Skip("ffmpeg not installed")
	}
	packets, err := parseOpusRawPackets(validTestOpusRawV1Payload())
	if err != nil {
		t.Fatalf("parseOpusRawPackets failed: %v", err)
	}
	wav, err := decodeOpusPacketsViaFFmpeg(packets, defaultVoiceSampleRate)
	if err != nil {
		t.Fatalf("decodeOpusPacketsViaFFmpeg failed: %v", err)
	}
	if !isWAVData(wav) || len(wav) <= 44 {
		t.Fatalf("invalid ffmpeg wav output: len=%d isWAV=%v", len(wav), isWAVData(wav))
	}
	channels := binary.LittleEndian.Uint16(wav[22:24])
	sampleRate := binary.LittleEndian.Uint32(wav[24:28])
	if channels != 1 || sampleRate != defaultVoiceSampleRate {
		t.Fatalf("ffmpeg wav format = (%d ch, %d Hz), want (1 ch, %d Hz)",
			channels, sampleRate, defaultVoiceSampleRate)
	}
}

func TestDecodeWeixinVoiceChecked_Errors(t *testing.T) {
	cases := []struct {
		name string
		raw  []byte
	}{
		{name: "truncated opus header", raw: []byte("#!OPUS_RAW_V1\x02\x01\x00")},
		{name: "truncated first frame length", raw: []byte("#!OPUS_RAW_V1\x02\x01\x00\x05")},
		{name: "truncated first frame payload", raw: []byte("#!OPUS_RAW_V1\x02\x01\x00\x10\x00\xb8\xff\xfe")},
		{name: "eof marker with zero packets", raw: []byte("#!OPUS_RAW_V1\x02\x01\x00\xff\xff")},
		{name: "corrupted opus packet", raw: []byte("#!OPUS_RAW_V1\x02\x01\x00\x02\x00\xff\xff")},
		{name: "corrupted silk header", raw: []byte("\x02#!SILK_V3\xff\xff")},
		{name: "truncated silk header", raw: []byte("\x02#!SILK_V3")},
		{name: "truncated silk frame length", raw: []byte("\x02#!SILK_V3\x05")},
		{name: "truncated silk frame payload", raw: []byte("\x02#!SILK_V3\x10\x00\x01\x02")},
		{name: "empty silk frame", raw: []byte("#!SILK_V3\x00\x00")},
		{name: "oversized silk frame", raw: []byte("#!SILK_V3\x01\x10\x00\x00")},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, _, err := decodeWeixinVoiceChecked(tc.raw, "wav"); err == nil {
				t.Fatalf("expected error for %s, got nil", tc.name)
			}
		})
	}
}

func newVoiceTestPlatform(t *testing.T, cdnURL string, extraOpts map[string]any) *Platform {
	t.Helper()
	opts := map[string]any{
		"token":        "tok",
		"base_url":     "http://127.0.0.1:1",
		"cdn_base_url": cdnURL,
		"allow_from":   "*",
	}
	for k, v := range extraOpts {
		opts[k] = v
	}
	plat, err := New(opts)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	return plat.(*Platform)
}

func TestVoiceMode_WechatASRDefault(t *testing.T) {
	key := []byte("0123456789abcdef")
	cipherBytes, err := encryptAESECB(validTestSilkV3Payload(), key)
	if err != nil {
		t.Fatalf("encryptAESECB: %v", err)
	}
	cdnHits := 0
	cdnSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		cdnHits++
		_, _ = w.Write(cipherBytes)
	}))
	defer cdnSrv.Close()

	p := newVoiceTestPlatform(t, cdnSrv.URL, nil)
	p.cdnHttpClient = cdnSrv.Client()

	// 1) When VoiceItem.Text is present, default wechat_asr mode skips CDN download.
	var got *core.Message
	p.dispatchInbound(context.Background(), &weixinMessage{
		MessageID:    1,
		FromUserID:   "u@im.wechat",
		MessageType:  messageTypeUser,
		CreateTimeMs: time.Now().UnixMilli(),
		ItemList: []messageItem{{
			Type: messageItemVoice,
			VoiceItem: &voiceItem{
				Text: "hello from asr",
				Media: &cdnMedia{
					EncryptQueryParam: "enc-1",
					AESKey:            base64.StdEncoding.EncodeToString(key),
				},
			},
		}},
	}, func(_ core.Platform, m *core.Message) { got = m })
	if cdnHits != 0 || got == nil || got.Content != "hello from asr" || got.Audio != nil {
		t.Fatalf("wechat_asr with text: cdnHits=%d got=%+v", cdnHits, got)
	}

	// 2) When VoiceItem.Text is empty, downloads and decodes SILK_V3 to WAV audio.
	got = nil
	p.dispatchInbound(context.Background(), &weixinMessage{
		MessageID:    2,
		FromUserID:   "u@im.wechat",
		MessageType:  messageTypeUser,
		CreateTimeMs: time.Now().UnixMilli(),
		ItemList: []messageItem{{
			Type: messageItemVoice,
			VoiceItem: &voiceItem{
				Media: &cdnMedia{
					EncryptQueryParam: "enc-2",
					AESKey:            base64.StdEncoding.EncodeToString(key),
				},
			},
		}},
	}, func(_ core.Platform, m *core.Message) { got = m })
	if cdnHits != 1 || got == nil || got.Audio == nil || got.Audio.Format != "wav" || got.Audio.MimeType != "audio/wav" || !isWAVData(got.Audio.Data) {
		t.Fatalf("wechat_asr empty text: cdnHits=%d got=%+v", cdnHits, got)
	}
}

func TestVoiceMode_STTAndAttachmentWithFallback(t *testing.T) {
	key := []byte("0123456789abcdef")
	cipherBytes, err := encryptAESECB(validTestSilkV3Payload(), key)
	if err != nil {
		t.Fatalf("encryptAESECB: %v", err)
	}
	okCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(cipherBytes)
	}))
	defer okCDN.Close()
	failCDN := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer failCDN.Close()

	makeMsg := func(id int64) *weixinMessage {
		return &weixinMessage{
			MessageID:    id,
			FromUserID:   "u@im.wechat",
			MessageType:  messageTypeUser,
			CreateTimeMs: time.Now().UnixMilli(),
			ItemList: []messageItem{{
				Type: messageItemVoice,
				VoiceItem: &voiceItem{
					Text: "fallback asr text",
					Media: &cdnMedia{
						EncryptQueryParam: "enc-voice",
						AESKey:            base64.StdEncoding.EncodeToString(key),
					},
				},
			}},
		}
	}

	// stt mode decodes audio even when VoiceItem.Text is present.
	pSTT := newVoiceTestPlatform(t, okCDN.URL, map[string]any{"voice_mode": "stt"})
	pSTT.cdnHttpClient = okCDN.Client()
	var gotSTT *core.Message
	pSTT.dispatchInbound(context.Background(), makeMsg(10), func(_ core.Platform, m *core.Message) { gotSTT = m })
	if gotSTT == nil || gotSTT.Audio == nil || gotSTT.Audio.Format != "wav" || gotSTT.Audio.MimeType != "audio/wav" || gotSTT.FromVoice {
		t.Fatalf("stt mode failed: got=%+v", gotSTT)
	}

	// stt mode falls back to VoiceItem.Text on CDN error.
	pSTTFail := newVoiceTestPlatform(t, failCDN.URL, map[string]any{"voice_mode": "stt"})
	pSTTFail.cdnHttpClient = failCDN.Client()
	var gotSTTFail *core.Message
	pSTTFail.dispatchInbound(context.Background(), makeMsg(11), func(_ core.Platform, m *core.Message) { gotSTTFail = m })
	if gotSTTFail == nil || gotSTTFail.Audio != nil || gotSTTFail.Content != "fallback asr text" {
		t.Fatalf("stt fallback failed: got=%+v", gotSTTFail)
	}

	// attachment mode attaches decoded voice.wav and keeps Audio nil.
	pAtt := newVoiceTestPlatform(t, okCDN.URL, map[string]any{"voice_mode": "attachment"})
	pAtt.cdnHttpClient = okCDN.Client()
	var gotAtt *core.Message
	pAtt.dispatchInbound(context.Background(), makeMsg(12), func(_ core.Platform, m *core.Message) { gotAtt = m })
	if gotAtt == nil || gotAtt.Audio != nil || len(gotAtt.Files) != 1 || gotAtt.Files[0].FileName != "voice.wav" || gotAtt.Files[0].MimeType != "audio/wav" || !isWAVData(gotAtt.Files[0].Data) || !gotAtt.FromVoice {
		t.Fatalf("attachment mode failed: got=%+v", gotAtt)
	}

	// attachment mode falls back to VoiceItem.Text on CDN error.
	pAttFail := newVoiceTestPlatform(t, failCDN.URL, map[string]any{"voice_mode": "attachment"})
	pAttFail.cdnHttpClient = failCDN.Client()
	var gotAttFail *core.Message
	pAttFail.dispatchInbound(context.Background(), makeMsg(13), func(_ core.Platform, m *core.Message) { gotAttFail = m })
	if gotAttFail == nil || len(gotAttFail.Files) != 0 || gotAttFail.Content != "fallback asr text" {
		t.Fatalf("attachment fallback failed: got=%+v", gotAttFail)
	}
}
