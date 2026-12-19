package peer

import (
	"context"
	"io"
	"net"
	"net/netip"
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func pipePair(t *testing.T) (tracked, peerEnd net.Conn) {
	t.Helper()
	c1, c2 := net.Pipe()
	t.Cleanup(func() { _ = c2.Close() })
	return c1, c2
}

func wantEOF(t *testing.T, c net.Conn) {
	t.Helper()
	if _, err := c.Read(make([]byte, 1)); err != io.EOF {
		t.Errorf("peer read = %v, want io.EOF", err)
	}
}

func TestStreamGateLifecycle(t *testing.T) {
	t.Parallel()

	var g StreamGate
	c1, p1 := pipePair(t)
	c2, p2 := pipePair(t)
	u1, ok := g.Track(c1)
	if !ok {
		t.Fatal("Track c1 failed")
	}
	u2, ok := g.Track(c2)
	if !ok {
		t.Fatal("Track c2 failed")
	}

	if !g.SetPaused(true) || !g.Paused() {
		t.Errorf("SetPaused(true) failed: paused=%v", g.Paused())
	}
	wantEOF(t, p1)
	wantEOF(t, p2)
	if g.SetPaused(true) {
		t.Error("duplicate SetPaused(true) returned true")
	}
	u1()
	u2()

	c3, p3 := pipePair(t)
	if _, ok := g.Track(c3); ok {
		t.Error("Track while paused must reject")
	}
	wantEOF(t, p3)
	if !g.SetPaused(false) || g.Paused() {
		t.Error("SetPaused(false) failed")
	}
	if g.SetPaused(false) {
		t.Error("duplicate SetPaused(false) returned true")
	}

	c4, p4 := pipePair(t)
	_, _ = g.Track(c4)
	closeCtx := g.CloseContext()
	if closeCtx.Err() != nil {
		t.Error("CloseContext canceled prematurely")
	}
	g.Close()
	if !g.Closed() || !g.Paused() || closeCtx.Err() == nil {
		t.Errorf("Close state: closed=%v paused=%v ctx=%v", g.Closed(), g.Paused(), closeCtx.Err())
	}
	wantEOF(t, p4)
	if g.SetPaused(false) {
		t.Error("SetPaused after Close returned true")
	}
	if g.waitOpen(context.Background()) {
		t.Error("waitOpen after Close returned true")
	}

	synctest.Test(t, func(t *testing.T) {
		var g2 StreamGate
		g2.SetPaused(true)
		cctx, ccancel := context.WithCancel(context.Background())
		ccancel()
		if g2.waitOpen(cctx) {
			t.Error("waitOpen returned true on canceled ctx while paused")
		}
		woke := make(chan bool, 1)
		go func() { woke <- g2.waitOpen(context.Background()) }()
		synctest.Wait()
		g2.SetPaused(false)
		if !<-woke {
			t.Error("waitOpen returned false after resume")
		}
		g2.Close()
	})
}

func TestStreamGatePeerAllowAndRevokeUnlisted(t *testing.T) {
	t.Parallel()

	var (
		gate    StreamGate
		allowB  atomic.Bool
		allowC  atomic.Bool
		ipB     = netip.MustParseAddr("100.64.0.2")
		ipC     = netip.MustParseAddr("100.64.0.3")
		ipUnlst = netip.MustParseAddr("100.64.0.4")
	)
	allowB.Store(true)
	allowC.Store(true)
	gate.setPeerAllow(func(ip netip.Addr) bool {
		return (ip == ipB && allowB.Load()) || (ip == ipC && allowC.Load())
	})

	// Unlisted peer is rejected immediately at TrackPeer admission.
	rejA, rejB := net.Pipe()
	defer rejB.Close()
	if _, ok := gate.TrackPeer(rejA, ipUnlst); ok {
		t.Fatal("TrackPeer admitted unlisted peer IP")
	}
	if _, err := rejB.Write([]byte("x")); err == nil {
		t.Error("rejected TrackPeer conn was not closed")
	}

	keptA, keptB := net.Pipe()
	removedA, removedB := net.Pipe()
	localA, localB := net.Pipe()
	defer keptB.Close()
	defer removedB.Close()
	defer localB.Close()

	untrackKept, ok := gate.TrackPeer(keptA, ipB)
	if !ok {
		t.Fatal("TrackPeer(kept) failed")
	}
	defer untrackKept()
	defer keptA.Close()

	untrackRemoved, ok := gate.TrackPeer(removedA, netip.MustParseAddr("::ffff:100.64.0.3"))
	if !ok {
		t.Fatal("TrackPeer(removed) failed")
	}
	defer untrackRemoved()

	untrackLocal, ok := gate.Track(localA)
	if !ok {
		t.Fatal("Track(local) failed")
	}
	defer untrackLocal()
	defer localA.Close()

	allowC.Store(false)
	gate.revokeUnlisted()

	if _, err := removedB.Write([]byte("x")); err == nil {
		t.Error("removed peer stream stayed open after revokeUnlisted")
	}
	for name, pair := range map[string][2]net.Conn{"kept": {keptA, keptB}, "local": {localA, localB}} {
		done := make(chan error, 1)
		go func(c net.Conn) {
			var b [1]byte
			_, err := c.Read(b[:])
			done <- err
		}(pair[0])
		if _, err := pair[1].Write([]byte("x")); err != nil {
			t.Errorf("%s stream write failed: %v", name, err)
		}
		if err := <-done; err != nil {
			t.Errorf("%s stream read failed: %v", name, err)
		}
	}
}
