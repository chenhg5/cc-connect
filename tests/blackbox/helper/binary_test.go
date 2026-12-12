package helper

import (
	"fmt"
	"net"
	"testing"
)

func TestFreeBridgePortReleasesReservation(t *testing.T) {
	port := freeBridgePort(t)
	if port <= 0 {
		t.Fatalf("expected an ephemeral port, got %d", port)
	}
	listener, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		t.Fatal(err)
	}
	if err := listener.Close(); err != nil {
		t.Fatal(err)
	}
}
