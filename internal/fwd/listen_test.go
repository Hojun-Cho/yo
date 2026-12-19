package fwd

import (
	"context"
	"net"
	"strconv"
	"testing"
)

func TestListenLoopback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	// Explicit port conflict on IPv6 must roll back IPv4 listener and return error.
	if busy6, err6 := net.Listen("tcp6", "[::1]:0"); err6 == nil {
		defer busy6.Close()
		p6 := busy6.Addr().(*net.TCPAddr).Port
		if lns2, _, err := listenLoopback(ctx, p6); err == nil {
			for _, ln := range lns2 {
				_ = ln.Close()
			}
			t.Fatalf("listenLoopback(%d) succeeded despite occupied [::1]:%d", p6, p6)
		}
		// Verify IPv4 listener was rolled back cleanly.
		l4, err4 := net.Listen("tcp4", net.JoinHostPort("127.0.0.1", strconv.Itoa(p6)))
		if err4 != nil {
			t.Fatalf("127.0.0.1:%d still bound after IPv6 rollback: %v", p6, err4)
		}
		_ = l4.Close()
	}
}
