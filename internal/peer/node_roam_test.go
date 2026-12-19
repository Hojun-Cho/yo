package peer

import (
	"net/netip"
	"os"
	"slices"
	"sync"
	"testing"

	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func TestNodeDynamicSelfIPDisappearAndReturn(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	selfIP := netip.MustParseAddr("100.64.0.1")
	peersText := "mac 100.64.0.1:0\nbox 100.64.0.2:9419\n"
	if err := os.WriteFile(PeersPath(dir), []byte(peersText), 0o600); err != nil {
		t.Fatal(err)
	}

	var mu sync.Mutex
	curIPs := []netip.Addr{selfIP}

	n, err := NewNode(Config{
		StateDir: dir,
		LocalIPs: func() ([]netip.Addr, error) {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(curIPs), nil
		},
		Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()

	if err := n.syncPeerListener(); err != nil {
		t.Fatalf("initial syncPeerListener: %v", err)
	}

	mu.Lock()
	curIPs = nil
	mu.Unlock()

	if err := n.syncPeerListener(); !IsDeferredListenErr(err) {
		t.Fatalf("syncPeerListener(self IP gone) = %v, want deferred error", err)
	}
	nm := n.Net()
	if nm.Self.Name != "mac" || nm.Self.IP != selfIP {
		t.Errorf("Self after IP loss = %+v, want mac/%s", nm.Self, selfIP)
	}
	for _, p := range nm.Peers {
		if p.Name == "mac" || p.IP == selfIP {
			t.Errorf("self leaked into Peers during roam: %+v", nm.Peers)
		}
	}

	mu.Lock()
	curIPs = []netip.Addr{selfIP}
	mu.Unlock()
	if err := n.syncPeerListener(); err != nil {
		t.Fatalf("syncPeerListener(self IP returned) = %v, want nil", err)
	}
}

func TestNodeColdBootBeforeOverlayIP(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	selfIP := netip.MustParseAddr("100.64.0.7")
	peersText := "desktop 100.64.0.7:0\nbox 100.64.0.2:9419\n"
	if err := os.WriteFile(PeersPath(dir), []byte(peersText), 0o600); err != nil {
		t.Fatal(err)
	}

	n1, err := NewNode(Config{
		StateDir: dir,
		LocalIPs: func() ([]netip.Addr, error) { return []netip.Addr{selfIP}, nil },
		Logf:     t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	if nm := n1.Net(); nm.Self.Name != "desktop" || nm.Self.IP != selfIP {
		t.Fatalf("initial Self = %+v, want desktop/%s", nm.Self, selfIP)
	}
	n1.Close()

	var mu sync.Mutex
	var curIPs []netip.Addr
	n2, err := NewNode(Config{
		StateDir: dir,
		LocalIPs: func() ([]netip.Addr, error) {
			mu.Lock()
			defer mu.Unlock()
			return slices.Clone(curIPs), nil
		},
		Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer n2.Close()

	if _, err := n2.ListenPeer(); !IsDeferredListenErr(err) {
		t.Fatalf("cold-boot ListenPeer = %v, want deferred error", err)
	}
	nm := n2.Net()
	if nm.Self.Name != "desktop" || nm.Self.IP != selfIP {
		t.Errorf("cold-boot Self = %+v, want desktop/%s", nm.Self, selfIP)
	}
	if !IsSelfQuery(nm, "desktop") {
		t.Error("cold-boot IsSelfQuery(desktop) = false, want true")
	}
	if len(nm.Peers) != 1 || nm.Peers[0].Name != "box" {
		t.Errorf("cold-boot Peers = %+v, want [box]", nm.Peers)
	}

	mu.Lock()
	curIPs = []netip.Addr{selfIP}
	mu.Unlock()
	if err := n2.syncPeerListener(); err != nil {
		t.Fatalf("syncPeerListener after overlay up = %v, want nil", err)
	}
	if nmUp := n2.Net(); nmUp.Self.Name != "desktop" || nmUp.Self.IP != selfIP || len(nmUp.Peers) != 1 || nmUp.Peers[0].Name != "box" {
		t.Errorf("Net after overlay up = %+v", nmUp)
	}
	n2.Close()

	// Removing self prunes the persisted pin so a cold-boot node does not claim it.
	if err := RemovePeer(dir, "desktop"); err != nil {
		t.Fatalf("RemovePeer(desktop): %v", err)
	}
	nPruned, err := NewNode(Config{
		StateDir: dir,
		LocalIPs: func() ([]netip.Addr, error) { return nil, nil },
		Logf:     t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer nPruned.Close()
	if nmP := nPruned.Net(); nmP.Self.Valid() {
		t.Errorf("pruned node Self.Valid() = true (%+v), want false", nmP.Self)
	}

	// An unmatched node must not hijack another peer whose name happens to match os.Hostname().
	unmatchedDir := t.TempDir()
	peerName := "unmatched-peer-xyz"
	if h := OSShortHostName(); wirepath.ValidPeerName(h) {
		peerName = h
	}
	if err := os.WriteFile(PeersPath(unmatchedDir), []byte(peerName+" 100.64.0.99:9419\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n3, err := NewNode(Config{
		StateDir: unmatchedDir,
		LocalIPs: func() ([]netip.Addr, error) { return nil, nil },
		Logf:     t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer n3.Close()
	nm3 := n3.Net()
	if nm3.Self.Valid() || len(nm3.Peers) != 1 || nm3.Peers[0].Name != peerName {
		t.Errorf("unmatched node hijacked peer: Self=%+v Peers=%+v", nm3.Self, nm3.Peers)
	}
	if IsSelfQuery(nm3, peerName) {
		t.Errorf("unmatched node IsSelfQuery(%q) = true, want false", peerName)
	}
	if lp, err := ResolveLocalPeer(nm3, peerName); err != nil || lp.IsSelf || lp.Peer.Name != peerName {
		t.Errorf("unmatched node ResolveLocalPeer(%q) = (%+v, %v), want remote peer", peerName, lp, err)
	}
}
