//go:build !unix

package piweb

// validateUnixSocket is a no-op on platforms without Unix domain sockets
// (Windows reaches pi-web through the tcp:// transport instead).
func validateUnixSocket(string) error { return nil }
