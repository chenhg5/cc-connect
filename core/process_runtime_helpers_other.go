//go:build !linux

package core

func pidTaggedForSession(_ int, _, _, _ string) bool {
	return false
}
