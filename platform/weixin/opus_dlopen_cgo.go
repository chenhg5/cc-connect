//go:build cgo && (linux || darwin)

package weixin

/*
#cgo linux LDFLAGS: -ldl
#include <dlfcn.h>
#include <stdint.h>
#include <stdlib.h>

typedef struct OpusDecoder OpusDecoder;

typedef OpusDecoder *(*fn_opus_decoder_create)(int32_t Fs, int channels, int *error);
typedef int (*fn_opus_decode)(OpusDecoder *st, const unsigned char *data, int32_t len, int16_t *pcm, int frame_size, int decode_fec);
typedef void (*fn_opus_decoder_destroy)(OpusDecoder *st);

static void *libopus_handle = NULL;
static fn_opus_decoder_create p_opus_decoder_create = NULL;
static fn_opus_decode p_opus_decode = NULL;
static fn_opus_decoder_destroy p_opus_decoder_destroy = NULL;

static int c_init_libopus(void) {
	if (libopus_handle != NULL && p_opus_decoder_create != NULL && p_opus_decode != NULL && p_opus_decoder_destroy != NULL) {
		return 0;
	}
	const char *candidates[] = {
		"libopus.so.0",
		"libopus.so",
		"libopus.0.dylib",
		"libopus.dylib",
		"/opt/homebrew/lib/libopus.dylib",
		"/usr/local/lib/libopus.dylib",
		NULL
	};
	for (int i = 0; candidates[i] != NULL; i++) {
		void *h = dlopen(candidates[i], RTLD_LAZY | RTLD_LOCAL);
		if (h == NULL) {
			continue;
		}
		fn_opus_decoder_create create_fn = (fn_opus_decoder_create)dlsym(h, "opus_decoder_create");
		fn_opus_decode decode_fn = (fn_opus_decode)dlsym(h, "opus_decode");
		fn_opus_decoder_destroy destroy_fn = (fn_opus_decoder_destroy)dlsym(h, "opus_decoder_destroy");
		if (create_fn != NULL && decode_fn != NULL && destroy_fn != NULL) {
			libopus_handle = h;
			p_opus_decoder_create = create_fn;
			p_opus_decode = decode_fn;
			p_opus_decoder_destroy = destroy_fn;
			return 0;
		}
		dlclose(h);
	}
	return -1;
}

static OpusDecoder *c_opus_decoder_create(int32_t fs, int channels, int *err) {
	return p_opus_decoder_create(fs, channels, err);
}

static int c_opus_decode(OpusDecoder *st, const unsigned char *data, int32_t len, int16_t *pcm, int frame_size, int decode_fec) {
	return p_opus_decode(st, data, len, pcm, frame_size, decode_fec);
}

static void c_opus_decoder_destroy(OpusDecoder *st) {
	p_opus_decoder_destroy(st);
}
*/
import "C"

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"sync"
	"unsafe"
)

var (
	libopusOnce      sync.Once
	libopusAvailable bool
)

func initLibopus() bool {
	libopusOnce.Do(func() {
		libopusAvailable = C.c_init_libopus() == 0
	})
	return libopusAvailable
}

func decodeOpusPacketsNative(packets [][]byte, sampleRate int) ([]byte, error) {
	if !initLibopus() {
		return nil, errLibopusUnavailable
	}
	if sampleRate <= 0 {
		sampleRate = defaultVoiceSampleRate
	}

	var decErr C.int
	dec := C.c_opus_decoder_create(C.int32_t(sampleRate), 1, &decErr)
	if dec == nil || decErr != 0 {
		if dec != nil {
			C.c_opus_decoder_destroy(dec)
		}
		return nil, fmt.Errorf("libopus opus_decoder_create failed (%d)", int(decErr))
	}
	defer C.c_opus_decoder_destroy(dec)

	// RFC 6716 allows up to 120 ms per Opus packet.
	maxFrameSamples := (sampleRate*120 + 999) / 1000
	frameBuf := make([]int16, maxFrameSamples)
	leBuf := make([]byte, maxFrameSamples*2)

	var pcm bytes.Buffer
	validFrames := 0
	for i, pkt := range packets {
		if len(pkt) == 0 {
			continue
		}
		ns := C.c_opus_decode(
			dec,
			(*C.uchar)(unsafe.Pointer(&pkt[0])),
			C.int32_t(len(pkt)),
			(*C.int16_t)(unsafe.Pointer(&frameBuf[0])),
			C.int(len(frameBuf)),
			0,
		)
		if ns < 0 {
			return nil, fmt.Errorf("libopus opus_decode failed (%d) on packet %d", int(ns), i)
		}
		n := int(ns)
		if n > len(frameBuf) {
			return nil, fmt.Errorf("libopus opus_decode returned %d samples exceeding buffer %d", n, len(frameBuf))
		}
		if n > 0 {
			for j := 0; j < n; j++ {
				binary.LittleEndian.PutUint16(leBuf[j*2:j*2+2], uint16(frameBuf[j]))
			}
			_, _ = pcm.Write(leBuf[:n*2])
			validFrames++
		}
	}

	if validFrames == 0 || pcm.Len() == 0 {
		return nil, errors.New("decoded 0 valid opus frames")
	}
	return pcm.Bytes(), nil
}
