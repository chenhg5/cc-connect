package weixin

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"log/slog"
	"os/exec"
	"strings"
	"unsafe"

	"github.com/wdvxdr1123/go-silk/sdk"
	"modernc.org/libc"
	"modernc.org/libc/sys/types"
)

const (
	defaultVoiceSampleRate = 24000
	maxOpusPacketBytes     = 8192
	maxSilkFrameBytes      = 4096
)

var errLibopusUnavailable = errors.New("libopus shared library unavailable")

func isSilkData(data []byte) bool {
	if len(data) >= 10 && data[0] == 0x02 && string(data[1:10]) == "#!SILK_V3" {
		return true
	}
	if len(data) >= 9 && string(data[:9]) == "#!SILK_V3" {
		return true
	}
	return false
}

func isWAVData(data []byte) bool {
	return len(data) >= 12 && string(data[:4]) == "RIFF" && string(data[8:12]) == "WAVE"
}

func isMP3Data(data []byte) bool {
	if len(data) >= 3 && string(data[:3]) == "ID3" {
		return true
	}
	return len(data) >= 2 && data[0] == 0xFF && (data[1]&0xE0) == 0xE0
}

func isOGGData(data []byte) bool {
	return len(data) >= 4 && string(data[:4]) == "OggS"
}

func isAMRData(data []byte) bool {
	return (len(data) >= 6 && string(data[:6]) == "#!AMR\n") ||
		(len(data) >= 9 && string(data[:9]) == "#!AMR-WB\n")
}

func isOpusRawData(data []byte) bool {
	if len(data) >= 14 && data[0] == 0x02 && string(data[1:14]) == "#!OPUS_RAW_V1" {
		return true
	}
	return len(data) >= 13 && string(data[:13]) == "#!OPUS_RAW_V1"
}

func parseOpusRawPackets(src []byte) ([][]byte, error) {
	var offset int
	switch {
	case len(src) >= 14 && src[0] == 0x02 && string(src[1:14]) == "#!OPUS_RAW_V1":
		offset = 17
	case len(src) >= 13 && string(src[:13]) == "#!OPUS_RAW_V1":
		offset = 16
	default:
		return nil, errors.New("not an OPUS_RAW_V1 stream")
	}
	if len(src) <= offset {
		return nil, fmt.Errorf("truncated OPUS_RAW_V1 voice payload (%d bytes)", len(src))
	}

	var packets [][]byte
	pos := offset
	for pos < len(src) {
		if pos+2 > len(src) {
			if len(packets) == 0 {
				return nil, errors.New("truncated OPUS_RAW_V1 frame length")
			}
			break
		}
		nBytes := int(binary.LittleEndian.Uint16(src[pos : pos+2]))
		pos += 2
		if nBytes == 0 || nBytes == 0xFFFF {
			break
		}
		if nBytes > maxOpusPacketBytes {
			return nil, fmt.Errorf("opus frame length %d exceeds cap %d", nBytes, maxOpusPacketBytes)
		}
		if pos+nBytes > len(src) {
			if len(packets) == 0 {
				return nil, fmt.Errorf("truncated OPUS_RAW_V1 frame: need %d bytes, have %d", nBytes, len(src)-pos)
			}
			break
		}
		packets = append(packets, src[pos:pos+nBytes])
		pos += nBytes
	}

	if len(packets) == 0 {
		return nil, errors.New("OPUS_RAW_V1 contains 0 valid packets")
	}
	return packets, nil
}

func oggCRC32(data []byte) uint32 {
	var crc uint32
	for _, b := range data {
		crc ^= uint32(b) << 24
		for i := 0; i < 8; i++ {
			if (crc & 0x80000000) != 0 {
				crc = (crc << 1) ^ 0x04C11DB7
			} else {
				crc <<= 1
			}
		}
	}
	return crc
}

func appendOggPage(dst *bytes.Buffer, headerType byte, granule int64, serial, seq uint32, packets [][]byte) {
	var segs []byte
	var body bytes.Buffer
	for _, pkt := range packets {
		rem := len(pkt)
		for rem >= 255 {
			segs = append(segs, 255)
			rem -= 255
		}
		segs = append(segs, byte(rem))
		body.Write(pkt)
	}

	var page bytes.Buffer
	page.Grow(27 + len(segs) + body.Len())
	page.WriteString("OggS")
	page.WriteByte(0)
	page.WriteByte(headerType)
	_ = binary.Write(&page, binary.LittleEndian, granule)
	_ = binary.Write(&page, binary.LittleEndian, serial)
	_ = binary.Write(&page, binary.LittleEndian, seq)
	_ = binary.Write(&page, binary.LittleEndian, uint32(0))
	page.WriteByte(byte(len(segs)))
	page.Write(segs)
	page.Write(body.Bytes())

	pageBytes := page.Bytes()
	binary.LittleEndian.PutUint32(pageBytes[22:26], oggCRC32(pageBytes))
	dst.Write(pageBytes)
}

func opusPacketSamples48k(pkt []byte) int64 {
	if len(pkt) == 0 {
		return 0
	}
	toc := pkt[0]
	cfg := toc >> 3
	var frameSamples int64
	switch {
	case cfg < 12:
		switch cfg & 3 {
		case 0:
			frameSamples = 480 // 10 ms
		case 1:
			frameSamples = 960 // 20 ms
		case 2:
			frameSamples = 1920 // 40 ms
		case 3:
			frameSamples = 2880 // 60 ms
		}
	case cfg < 16:
		if (cfg & 1) == 0 {
			frameSamples = 480 // 10 ms
		} else {
			frameSamples = 960 // 20 ms
		}
	default:
		switch cfg & 3 {
		case 0:
			frameSamples = 120 // 2.5 ms
		case 1:
			frameSamples = 240 // 5 ms
		case 2:
			frameSamples = 480 // 10 ms
		case 3:
			frameSamples = 960 // 20 ms
		}
	}

	var frameCount int64
	switch toc & 3 {
	case 0:
		frameCount = 1
	case 1, 2:
		frameCount = 2
	case 3:
		if len(pkt) > 1 {
			frameCount = int64(pkt[1] & 0x3F)
		} else {
			frameCount = 1
		}
	}
	return frameSamples * frameCount
}

func wrapOpusPacketsInOgg(packets [][]byte, sampleRate int) []byte {
	if sampleRate <= 0 {
		sampleRate = defaultVoiceSampleRate
	}
	const serial uint32 = 0x57584F50 // "WXOP"

	var opusHead bytes.Buffer
	opusHead.WriteString("OpusHead")
	opusHead.WriteByte(1) // version
	opusHead.WriteByte(1) // mono
	_ = binary.Write(&opusHead, binary.LittleEndian, uint16(0))
	_ = binary.Write(&opusHead, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&opusHead, binary.LittleEndian, int16(0))
	opusHead.WriteByte(0) // mapping family

	var opusTags bytes.Buffer
	opusTags.WriteString("OpusTags")
	_ = binary.Write(&opusTags, binary.LittleEndian, uint32(8))
	opusTags.WriteString("cc-voice")
	_ = binary.Write(&opusTags, binary.LittleEndian, uint32(0))

	var out bytes.Buffer
	appendOggPage(&out, 0x02, 0, serial, 0, [][]byte{opusHead.Bytes()})
	appendOggPage(&out, 0x00, 0, serial, 1, [][]byte{opusTags.Bytes()})

	var (
		granule   int64
		seq       uint32 = 2
		batch     [][]byte
		batchSegs int
	)
	for _, pkt := range packets {
		nsegs := len(pkt)/255 + 1
		if len(batch) > 0 && batchSegs+nsegs > 255 {
			appendOggPage(&out, 0x00, granule, serial, seq, batch)
			seq++
			batch = batch[:0]
			batchSegs = 0
		}
		batch = append(batch, pkt)
		batchSegs += nsegs
		granule += opusPacketSamples48k(pkt)
	}
	if len(batch) > 0 {
		appendOggPage(&out, 0x04, granule, serial, seq, batch)
	}
	return out.Bytes()
}

func decodeOpusPacketsViaFFmpeg(packets [][]byte, sampleRate int) ([]byte, error) {
	if len(packets) == 0 {
		return nil, errors.New("no opus packets to decode")
	}
	ogg := wrapOpusPacketsInOgg(packets, sampleRate)
	wav, err := transcodeAnyToWAV(ogg, "ogg")
	if err != nil {
		return nil, fmt.Errorf("ffmpeg ogg/opus decode failed: %w", err)
	}
	if !isWAVData(wav) || len(wav) <= 44 {
		return nil, fmt.Errorf("ffmpeg returned invalid wav (%d bytes)", len(wav))
	}
	return wav, nil
}

func decodeOpusRawToWAV(src []byte, sampleRate int) ([]byte, error) {
	if sampleRate <= 0 {
		sampleRate = defaultVoiceSampleRate
	}
	packets, err := parseOpusRawPackets(src)
	if err != nil {
		return nil, err
	}
	pcm, err := decodeOpusPacketsNative(packets, sampleRate)
	if err == nil {
		return pcmToWAV(pcm, sampleRate, 1, 16), nil
	}
	if errors.Is(err, errLibopusUnavailable) {
		return decodeOpusPacketsViaFFmpeg(packets, sampleRate)
	}
	return nil, err
}

func parseSilkFrames(src []byte) ([][]byte, error) {
	var offset int
	switch {
	case len(src) >= 10 && src[0] == 0x02 && string(src[1:10]) == "#!SILK_V3":
		offset = 10
	case len(src) >= 9 && string(src[:9]) == "#!SILK_V3":
		offset = 9
	default:
		return nil, errors.New("not a SILK_V3 stream")
	}
	if len(src) <= offset {
		return nil, fmt.Errorf("truncated SILK_V3 voice payload (%d bytes)", len(src))
	}

	var frames [][]byte
	pos := offset
	for pos < len(src) {
		if pos+2 > len(src) {
			if len(frames) == 0 {
				return nil, errors.New("truncated SILK_V3 frame length")
			}
			break
		}
		nBytes := int(int16(binary.LittleEndian.Uint16(src[pos : pos+2])))
		pos += 2
		if nBytes <= 0 {
			// Standard SILK EOF marker (-1) or empty frame.
			break
		}
		if nBytes > maxSilkFrameBytes {
			return nil, fmt.Errorf("silk frame length %d exceeds cap %d", nBytes, maxSilkFrameBytes)
		}
		if pos+nBytes > len(src) {
			if len(frames) == 0 {
				return nil, fmt.Errorf("truncated SILK_V3 frame: need %d bytes, have %d", nBytes, len(src)-pos)
			}
			break
		}
		frames = append(frames, src[pos:pos+nBytes])
		pos += nBytes
	}

	if len(frames) == 0 {
		return nil, errors.New("SILK_V3 contains 0 valid frames")
	}
	return frames, nil
}

// decodeSilkToPCM decodes a Tencent or standard SILK v3 stream into 16-bit LE mono PCM
// at sampleRate Hz using pure-Go transpiled SILK SDK (no CGo / no ffmpeg required).
func decodeSilkToPCM(src []byte, sampleRate int) ([]byte, error) {
	if sampleRate <= 0 {
		sampleRate = defaultVoiceSampleRate
	}
	frames, err := parseSilkFrames(src)
	if err != nil {
		return nil, err
	}

	// Allocate generous per-frame buffers (up to 100ms per frame in 16-bit PCM).
	maxOutSamples := sampleRate / 1000 * 100
	if maxOutSamples <= 0 {
		return nil, fmt.Errorf("invalid silk sample rate %d", sampleRate)
	}

	tls := libc.NewTLS()
	defer tls.Close()

	// All pointers passed into transpiled go-silk/sdk functions must live in
	// libc-managed memory rather than Go stack/heap memory so Go's -race /
	// checkptr instrumentation does not abort on uintptr->unsafe.Pointer casts.
	decSizePtr := libc.Xcalloc(tls, 1, types.Size_t(unsafe.Sizeof(int32(0))))
	if decSizePtr == 0 {
		return nil, errors.New("calloc decSize failed")
	}
	defer libc.Xfree(tls, decSizePtr)

	sdk.SDK_Get_Decoder_Size(tls, decSizePtr)
	decSize := int32(binary.NativeEndian.Uint32(libc.GoBytes(decSizePtr, 4)))
	if decSize <= 0 {
		return nil, fmt.Errorf("invalid silk decoder size %d", decSize)
	}
	decState := libc.Xcalloc(tls, 1, types.Size_t(decSize))
	if decState == 0 {
		return nil, errors.New("calloc decState failed")
	}
	defer libc.Xfree(tls, decState)

	if rc := sdk.Init_decoder(tls, decState); rc != 0 {
		return nil, fmt.Errorf("init_decoder returned %d", rc)
	}

	decControlSize := int(unsafe.Sizeof(sdk.SDK_DecControlStruct{}))
	decControlPtr := libc.Xcalloc(tls, 1, types.Size_t(decControlSize))
	if decControlPtr == 0 {
		return nil, errors.New("calloc decControl failed")
	}
	defer libc.Xfree(tls, decControlPtr)

	decControlBuf := libc.GoBytes(decControlPtr, decControlSize)
	sampleRateOff := int(unsafe.Offsetof(sdk.SDK_DecControlStruct{}.FAPI_sampleRate))
	framesPerPktOff := int(unsafe.Offsetof(sdk.SDK_DecControlStruct{}.FframesPerPacket))
	moreFramesOff := int(unsafe.Offsetof(sdk.SDK_DecControlStruct{}.FmoreInternalDecoderFrames))
	binary.NativeEndian.PutUint32(decControlBuf[sampleRateOff:sampleRateOff+4], uint32(int32(sampleRate)))
	binary.NativeEndian.PutUint32(decControlBuf[framesPerPktOff:framesPerPktOff+4], 1)

	inBufPtr := libc.Xcalloc(tls, 1, types.Size_t(maxSilkFrameBytes))
	if inBufPtr == 0 {
		return nil, errors.New("calloc inBuf failed")
	}
	defer libc.Xfree(tls, inBufPtr)
	inBuf := libc.GoBytes(inBufPtr, maxSilkFrameBytes)

	outBufBytes := maxOutSamples * 2
	outBufPtr := libc.Xcalloc(tls, 1, types.Size_t(outBufBytes))
	if outBufPtr == 0 {
		return nil, errors.New("calloc outBuf failed")
	}
	defer libc.Xfree(tls, outBufPtr)
	outBuf := libc.GoBytes(outBufPtr, outBufBytes)

	outSamplesPtr := libc.Xcalloc(tls, 1, types.Size_t(unsafe.Sizeof(int16(0))))
	if outSamplesPtr == 0 {
		return nil, errors.New("calloc outSamples failed")
	}
	defer libc.Xfree(tls, outSamplesPtr)
	outSamplesBuf := libc.GoBytes(outSamplesPtr, 2)

	var pcm bytes.Buffer
	leScratch := make([]byte, outBufBytes)
	validFrames := 0

	for _, frame := range frames {
		copy(inBuf, frame)
		for {
			binary.NativeEndian.PutUint16(outSamplesBuf, 0)
			rc := sdk.SDK_Decode(
				tls,
				decState,
				decControlPtr,
				0,
				inBufPtr,
				int32(len(frame)),
				outBufPtr,
				outSamplesPtr,
			)
			if rc != 0 {
				return nil, fmt.Errorf("SDK_Decode returned %d", rc)
			}
			outSamples := int16(binary.NativeEndian.Uint16(outSamplesBuf))
			if outSamples > 0 && int(outSamples) <= maxOutSamples {
				n := int(outSamples)
				for i := 0; i < n; i++ {
					sample := binary.NativeEndian.Uint16(outBuf[i*2 : i*2+2])
					binary.LittleEndian.PutUint16(leScratch[i*2:i*2+2], sample)
				}
				_, _ = pcm.Write(leScratch[:n*2])
				validFrames++
			}
			moreFrames := int32(binary.NativeEndian.Uint32(decControlBuf[moreFramesOff : moreFramesOff+4]))
			if moreFrames == 0 {
				break
			}
		}
	}

	if validFrames == 0 || pcm.Len() == 0 {
		return nil, errors.New("decoded 0 valid frames")
	}
	return pcm.Bytes(), nil
}

func pcmToWAV(pcm []byte, sampleRate, channels, bitsPerSample int) []byte {
	byteRate := sampleRate * channels * bitsPerSample / 8
	blockAlign := channels * bitsPerSample / 8
	dataSize := len(pcm)
	riffSize := 36 + dataSize

	var buf bytes.Buffer
	buf.Grow(44 + dataSize)
	buf.WriteString("RIFF")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(riffSize))
	buf.WriteString("WAVE")
	buf.WriteString("fmt ")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(16))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(1)) // PCM
	_ = binary.Write(&buf, binary.LittleEndian, uint16(channels))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(sampleRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint32(byteRate))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(blockAlign))
	_ = binary.Write(&buf, binary.LittleEndian, uint16(bitsPerSample))
	buf.WriteString("data")
	_ = binary.Write(&buf, binary.LittleEndian, uint32(dataSize))
	buf.Write(pcm)
	return buf.Bytes()
}

// decodeWeixinVoiceChecked decodes a WeChat voice payload and returns an explicit error
// when the payload is empty, truncated, or fails SILK decoding so callers never silently
// swallow corrupted audio.
func decodeWeixinVoiceChecked(raw []byte, targetFormat string) (data []byte, fileName, mimeType string, err error) {
	if len(raw) == 0 {
		return nil, "", "", errors.New("empty voice payload")
	}
	targetFormat = strings.ToLower(strings.TrimSpace(targetFormat))
	if targetFormat != "mp3" {
		targetFormat = "wav"
	}

	if isWAVData(raw) {
		return raw, "voice.wav", "audio/wav", nil
	}
	if isMP3Data(raw) {
		return raw, "voice.mp3", "audio/mpeg", nil
	}
	if isOGGData(raw) {
		return raw, "voice.ogg", "audio/ogg", nil
	}

	if isOpusRawData(raw) {
		wav, decErr := decodeOpusRawToWAV(raw, defaultVoiceSampleRate)
		if decErr != nil {
			slog.Warn("weixin: OPUS_RAW_V1 decode failed", "bytes", len(raw), "error", decErr)
			return nil, "", "", fmt.Errorf("OPUS_RAW_V1 decode failed: %w", decErr)
		}
		if targetFormat == "mp3" {
			if mp3, mp3Err := transcodeWAVToMP3(wav); mp3Err == nil && len(mp3) > 0 {
				return mp3, "voice.mp3", "audio/mpeg", nil
			}
		}
		return wav, "voice.wav", "audio/wav", nil
	}

	if isSilkData(raw) {
		pcm, decErr := decodeSilkToPCM(raw, defaultVoiceSampleRate)
		if decErr != nil {
			slog.Warn("weixin: pure-Go SILK decode failed", "bytes", len(raw), "error", decErr)
			return nil, "", "", fmt.Errorf("SILK decode failed: %w", decErr)
		}
		wav := pcmToWAV(pcm, defaultVoiceSampleRate, 1, 16)
		if targetFormat == "mp3" {
			if mp3, mp3Err := transcodeWAVToMP3(wav); mp3Err == nil && len(mp3) > 0 {
				return mp3, "voice.mp3", "audio/mpeg", nil
			}
		}
		return wav, "voice.wav", "audio/wav", nil
	}

	if isAMRData(raw) {
		if wav, amrErr := transcodeAnyToWAV(raw, "amr"); amrErr == nil && len(wav) > 0 {
			return wav, "voice.wav", "audio/wav", nil
		}
		return raw, "voice.amr", "audio/amr", nil
	}

	if len(raw) < 16 {
		return nil, "", "", fmt.Errorf("unrecognized or truncated voice payload (%d bytes)", len(raw))
	}
	slog.Warn("weixin: unrecognized voice header, keeping raw payload", "bytes", len(raw))
	return raw, "voice.silk", "audio/silk", nil
}

func transcodeWAVToMP3(wav []byte) ([]byte, error) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, err
	}
	cmd := exec.Command(ffmpegPath, "-hide_banner", "-loglevel", "error", "-f", "wav", "-i", "pipe:0", "-f", "mp3", "pipe:1")
	cmd.Stdin = bytes.NewReader(wav)
	return cmd.Output()
}

func transcodeAnyToWAV(raw []byte, inputFormat string) ([]byte, error) {
	ffmpegPath, err := exec.LookPath("ffmpeg")
	if err != nil {
		return nil, err
	}
	args := []string{"-hide_banner", "-loglevel", "error"}
	if inputFormat != "" {
		args = append(args, "-f", inputFormat)
	}
	args = append(args, "-i", "pipe:0", "-ar", "24000", "-ac", "1", "-f", "wav", "pipe:1")
	cmd := exec.Command(ffmpegPath, args...)
	cmd.Stdin = bytes.NewReader(raw)
	return cmd.Output()
}
