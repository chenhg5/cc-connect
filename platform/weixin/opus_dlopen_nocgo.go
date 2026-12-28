//go:build !cgo || (!linux && !darwin)

package weixin

func decodeOpusPacketsNative(packets [][]byte, sampleRate int) ([]byte, error) {
	return nil, errLibopusUnavailable
}
