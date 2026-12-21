package host

import (
	"bytes"
	"net"
	"testing"
	"time"
)

func TestBroadcastWoL(t *testing.T) {
	t.Parallel()
	rx, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP rx: %v", err)
	}
	defer rx.Close()
	tx, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 0})
	if err != nil {
		t.Fatalf("ListenUDP tx: %v", err)
	}
	defer tx.Close()

	dst := rx.LocalAddr()
	mac := net.HardwareAddr{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff}
	sent, errs := broadcastWoL(tx, dst, []net.HardwareAddr{mac})
	if !sent || len(errs) != 0 {
		t.Fatalf("broadcastWoL = (sent=%v, errs=%v), want (true, nil)", sent, errs)
	}
	_ = rx.SetReadDeadline(time.Now().Add(2 * time.Second))
	var buf [256]byte
	n, _, err := rx.ReadFromUDP(buf[:])
	if err != nil || n != 102 {
		t.Fatalf("ReadFromUDP = (%d, %v), want 102 bytes", n, err)
	}
	wantPkt := append(bytes.Repeat([]byte{0xff}, 6), bytes.Repeat([]byte(mac), 16)...)
	if !bytes.Equal(buf[:n], wantPkt) {
		t.Errorf("magic packet mismatch")
	}

	_ = tx.Close()
	if sent, errs := broadcastWoL(tx, dst, []net.HardwareAddr{mac}); sent || len(errs) != 1 {
		t.Errorf("broadcastWoL(closed) = (%v, %v), want (false, 1 error)", sent, errs)
	}
}
