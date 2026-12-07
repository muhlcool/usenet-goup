package nntp

import (
	"errors"
	"net"
	"testing"
)

// Unbekannter Servername: sofort aufgeben statt Wiederholungen abzuwarten.
func TestUnknownHostIsFatal(t *testing.T) {
	_, err := dialNNTP(ServerConfig{Host: "goup-test.invalid", Port: 119, Connections: 1})
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) || !dnsErr.IsNotFound {
		t.Skipf("Namensauflösung hier nicht eindeutig (offline?): %v", err)
	}
	if !IsFatal(err) {
		t.Fatalf("unbekannter Host muss endgültig sein: %v", err)
	}
}
