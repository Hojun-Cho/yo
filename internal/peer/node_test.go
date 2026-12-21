package peer_test

import (
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func TestNodePeersReload(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	n, err := peer.NewNode(peer.Config{
		StateDir:   dir,
		ListenAddr: "127.0.0.1:0",
		LocalIPs:   func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil },
		Logf:       t.Logf,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer n.Close()

	if nm := n.Net(); len(nm.Peers) != 0 {
		t.Errorf("empty dir peers = %+v", nm.Peers)
	}

	p := peer.PeersPath(dir)
	if err := os.WriteFile(p, []byte("mac 10.0.0.1\nbox 10.0.0.2\ndesktop 10.0.0.3:9420\n"), 0o600); err != nil {
		t.Fatalf("write peers: %v", err)
	}
	if nm := n.Net(); len(nm.Peers) != 0 {
		t.Errorf("Net() reloaded implicitly before sync: %+v", nm.Peers)
	}
	n.OnRouteChange()
	if n.SelfName() != "mac" {
		t.Errorf("SelfName = %q, want mac", n.SelfName())
	}
	nm := n.Net()
	if len(nm.Peers) != 2 || nm.Peers[0].Name != "box" || nm.Peers[1].Addr != "10.0.0.3:9420" {
		t.Errorf("Net().Peers = %+v", nm.Peers)
	}

	if err := os.WriteFile(p, []byte("mac\t10.0.0.1\nbox\t10.0.0.9:9419\ndesktop\t10.0.0.3:9420\n"), 0o600); err != nil {
		t.Fatalf("atomic rewrite peers: %v", err)
	}
	n.OnRouteChange()
	if nm := n.Net(); len(nm.Peers) != 2 || nm.Peers[0].Addr != "10.0.0.9:9419" {
		t.Errorf("atomic rewrite Peers = %+v, want box at 10.0.0.9:9419", nm.Peers)
	}

	if err := os.WriteFile(p, []byte("bad line with too many tokens\n"), 0o600); err != nil {
		t.Fatalf("write bad peers: %v", err)
	}
	n.OnRouteChange()
	if nm := n.Net(); len(nm.Peers) != 2 {
		t.Errorf("invalid file should keep last valid peers, got %+v", nm.Peers)
	}

	if err := os.Remove(p); err != nil {
		t.Fatalf("remove peers: %v", err)
	}
	n.OnRouteChange()
	if nm := n.Net(); len(nm.Peers) != 0 {
		t.Errorf("after delete Peers = %+v", nm.Peers)
	}
}

func TestNodeOSCache(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	p := peer.PeersPath(dir)
	if err := os.WriteFile(p, []byte("mac 10.0.0.1\nbox 10.0.0.2\ndesktop 10.0.0.3:9420\n"), 0o600); err != nil {
		t.Fatalf("write peers: %v", err)
	}
	n, err := peer.NewNode(peer.Config{
		StateDir:   dir,
		ListenAddr: "127.0.0.1:0",
		LocalIPs:   func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("10.0.0.1")}, nil },
		Logf:       t.Logf,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer n.Close()

	if osName, ok := n.PeerOS("self"); !ok || osName != runtime.GOOS {
		t.Errorf("PeerOS(self) = (%q, %v)", osName, ok)
	}
	n.RecordPeerOS("box", "Linux")
	n.RecordPeerOS("desktop", " WINDOWS ")
	if osName, ok := n.PeerOS("box"); !ok || osName != "linux" {
		t.Errorf("PeerOS(box) = (%q, %v)", osName, ok)
	}
	if nm := n.Net(); len(nm.Peers) != 2 || nm.Peers[0].OS != "linux" || nm.Peers[1].OS != "windows" {
		t.Errorf("Net().Peers = %+v", nm.Peers)
	}

	if err := os.WriteFile(p, []byte("box 10.0.0.2\n"), 0o600); err != nil {
		t.Fatalf("rewrite peers: %v", err)
	}
	n.OnRouteChange()
	if _, ok := n.PeerOS("desktop"); ok {
		t.Error("removed peer OS was not pruned")
	}

	if err := os.Remove(p); err != nil {
		t.Fatalf("remove peers: %v", err)
	}
	n.OnRouteChange()
	if _, ok := n.PeerOS("box"); ok {
		t.Error("deleted peers file did not clear OS cache")
	}
}

func TestNodePeerCallerAndConcurrentServe(t *testing.T) {
	t.Parallel()

	n := rpctest.NewNode(t, "mac", "127.0.0.1:0", "box 127.0.0.1:9419\n", nil)
	n.RecordPeerOS("box", "linux")
	rt := &peer.Router{}
	rt.Handle(peer.OpOpen, peer.RoutePeer, peer.FlagReveal, func(caller peer.Peer, w *peer.Responder, _ *peer.Request) {
		if !caller.Valid() {
			w.Error(peer.StatusForbidden, "invalid caller")
			return
		}
		w.OK(0, nil, []byte(caller.Name+":"+caller.OS))
	})

	addr, err := n.ListenPeer()
	if err != nil {
		t.Fatalf("ListenPeer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	srvErr := make(chan error, 1)
	go func() {
		srvErr <- n.Serve(ctx, nil, rt.Serve, func() { close(ready) })
	}()
	<-ready

	dupLn := rpctest.NewPipeListener()
	if err := n.Serve(ctx, dupLn, rt.Serve, nil); err == nil {
		t.Error("concurrent Serve succeeded, want error")
	}
	if _, err := dupLn.Accept(); !errors.Is(err, net.ErrClosed) {
		t.Errorf("rejected dupLn.Accept() = %v, want net.ErrClosed", err)
	}

	rep, err := peer.Call(ctx, n.DialPeer, "tcp", addr, peer.OpOpen, 0, nil, nil, 5*time.Second)
	if err != nil || string(rep.Body) != "box:linux" {
		t.Errorf("peer OpOpen = (%q, %v), want box:linux", rep.Body, err)
	}
	if _, err := n.DialPeer(ctx, "tcp", "not-an-ip"); err == nil {
		t.Error("DialPeer accepted invalid address")
	}

	cancel()
	if err := <-srvErr; err != nil {
		t.Errorf("Serve err = %v", err)
	}
}

func TestNodeCloseWithActiveStream(t *testing.T) {
	t.Parallel()

	n := rpctest.NewNode(t, "mac", "127.0.0.1:0", "box 127.0.0.1:9419\n", nil)
	started := make(chan struct{})
	rt := &peer.Router{}
	rt.Handle(peer.OpNetDial, peer.RoutePeer, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, r *peer.Request) {
		conn, err := w.AcceptStream(nil)
		if err != nil {
			return
		}
		defer conn.Close()
		close(started)
		<-r.Context().Done()
	})
	addr, err := n.ListenPeer()
	if err != nil {
		t.Fatalf("ListenPeer: %v", err)
	}
	localLn := rpctest.NewPipeListener()
	ready := make(chan struct{})
	srvErr := make(chan error, 1)
	go func() {
		srvErr <- n.Serve(context.Background(), localLn, rt.Serve, func() { close(ready) })
	}()
	<-ready

	conn, _, err := peer.OpenStream(context.Background(), nil, "tcp", addr, peer.OpNetDial, 0, nil, nil, 5*time.Second)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	defer conn.Close()
	<-started

	n.Close()
	if err := <-srvErr; err != nil {
		t.Errorf("Serve after Close = %v", err)
	}
}

func TestNodePeerAllowlist(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	n, err := peer.NewNode(peer.Config{
		StateDir:   dir,
		ListenAddr: "127.0.0.1:0",
		LocalIPs:   func() ([]netip.Addr, error) { return nil, nil },
		Logf:       t.Logf,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer n.Close()

	var allowCalls atomic.Bool
	rt := &peer.Router{}
	rt.Handle(peer.OpWoL, peer.RoutePeer, 0, func(caller peer.Peer, w *peer.Responder, _ *peer.Request) {
		if !allowCalls.Load() {
			t.Errorf("unlisted IP invoked handler as %q", caller.Name)
		}
		w.OK(0, nil, []byte(caller.Name))
	})

	addr, err := n.ListenPeer()
	if err != nil {
		t.Fatalf("ListenPeer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	srvErr := make(chan error, 1)
	go func() {
		srvErr <- n.Serve(ctx, nil, rt.Serve, func() { close(ready) })
	}()
	<-ready

	if _, err := peer.Call(ctx, n.DialPeer, "tcp", addr, peer.OpWoL, 0, nil, nil, 5*time.Second); err == nil {
		t.Fatal("Call from unlisted IP succeeded, want rejection")
	}

	peersPath := peer.PeersPath(dir)
	if err := os.WriteFile(peersPath, []byte("box 127.0.0.1:9419\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	allowCalls.Store(true)
	n.OnRouteChange()
	rep, err := peer.Call(ctx, n.DialPeer, "tcp", addr, peer.OpWoL, 0, nil, nil, 5*time.Second)
	if err != nil || string(rep.Body) != "box" {
		t.Fatalf("Call after add = (%q, %v), want box", rep.Body, err)
	}

	allowCalls.Store(false)
	if err := os.Remove(peersPath); err != nil {
		t.Fatal(err)
	}
	n.OnRouteChange()
	if _, err := peer.Call(ctx, n.DialPeer, "tcp", addr, peer.OpWoL, 0, nil, nil, 5*time.Second); err == nil {
		t.Fatal("Call after peer removal succeeded, want rejection")
	}

	cancel()
	if err := <-srvErr; err != nil {
		t.Errorf("Serve err = %v", err)
	}
}

func TestNodeSelfFromPeers(t *testing.T) {
	t.Parallel()

	localIP := netip.MustParseAddr("100.64.0.1")
	peersText := "mac 100.64.0.1:9419\nbox 100.64.0.2:9419\n"

	dir := t.TempDir()
	if err := os.WriteFile(peer.PeersPath(dir), []byte(peersText), 0o600); err != nil {
		t.Fatal(err)
	}
	staticIPs := func(ips ...netip.Addr) func() ([]netip.Addr, error) {
		return func() ([]netip.Addr, error) { return ips, nil }
	}
	n, err := peer.NewNode(peer.Config{
		StateDir: dir,
		LocalIPs: staticIPs(localIP),
		Logf:     t.Logf,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer n.Close()

	if got := n.SelfName(); got != "mac" {
		t.Errorf("SelfName = %q, want mac", got)
	}
	nm := n.Net()
	if nm.Self.Name != "mac" || nm.Self.IP != localIP {
		t.Errorf("Net().Self = %+v", nm.Self)
	}
	if len(nm.Peers) != 1 || nm.Peers[0].Name != "box" {
		t.Errorf("Net().Peers = %+v, want [box]", nm.Peers)
	}
	if osName, ok := n.PeerOS("mac"); !ok || osName != runtime.GOOS {
		t.Errorf("PeerOS(mac) = (%q, %v)", osName, ok)
	}

	missDir := t.TempDir()
	if err := os.WriteFile(peer.PeersPath(missDir), []byte("box 100.64.0.2:9419\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	missNode, err := peer.NewNode(peer.Config{
		StateDir: missDir,
		LocalIPs: staticIPs(localIP),
		Logf:     t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer missNode.Close()
	if _, err := missNode.ListenPeer(); err == nil {
		t.Error("ListenPeer with no matching self entry succeeded, want error")
	}

	dupDir := t.TempDir()
	if err := os.WriteFile(peer.PeersPath(dupDir), []byte("mac 100.64.0.1\nmac2 100.64.0.9\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	dupNode, err := peer.NewNode(peer.Config{
		StateDir: dupDir,
		LocalIPs: staticIPs(localIP, netip.MustParseAddr("100.64.0.9")),
		Logf:     t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer dupNode.Close()
	if _, err := dupNode.ListenPeer(); err == nil || !strings.Contains(err.Error(), "mac") || !strings.Contains(err.Error(), "mac2") {
		t.Errorf("ListenPeer with duplicate self = %v, want error naming mac and mac2", err)
	}

	outDir := t.TempDir()
	if err := os.WriteFile(peer.PeersPath(outDir), []byte("mac 100.64.0.1:0\nbox 100.64.0.2:9419\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	outNode, err := peer.NewNode(peer.Config{
		StateDir: outDir,
		LocalIPs: staticIPs(localIP),
		Logf:     t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer outNode.Close()
	if addr, err := outNode.ListenPeer(); err != nil || addr != "" {
		t.Fatalf("ListenPeer(:0) = (%q, %v), want (\"\", nil)", addr, err)
	}
	rt := &peer.Router{Node: outNode}
	rt.Handle(peer.OpWoL, peer.RouteLocal, 0, func(caller peer.Peer, w *peer.Responder, _ *peer.Request) {
		w.OK(0, nil, []byte(caller.Name))
	})
	localLn := rpctest.NewPipeListener()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	srvErr := make(chan error, 1)
	go func() {
		srvErr <- outNode.Serve(ctx, localLn, rt.Serve, func() { close(ready) })
	}()
	<-ready
	rep, err := (&peer.LocalClient{Dial: localLn.Dial}).Call(ctx, peer.OpWoL, 0, nil, nil)
	if err != nil || string(rep.Body) != "mac" {
		t.Errorf("OpWoL(:0) = (%q, %v), want mac", rep.Body, err)
	}
	cancel()
	if err := <-srvErr; err != nil {
		t.Errorf("Serve(:0) err = %v", err)
	}
}

func TestNodeDeferredListenAndSyncPeerListener(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(peer.PeersPath(dir), []byte("box 100.64.0.2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := peer.NewNode(peer.Config{
		StateDir: dir,
		LocalIPs: func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil },
		Logf:     t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()

	if _, err := n.ListenPeer(); !peer.IsDeferredListenErr(err) {
		t.Fatalf("ListenPeer(unmatched) = %v, want deferred ErrNoSelfMatch", err)
	}

	rt := &peer.Router{Node: n}
	rt.Handle(peer.OpWoL, peer.RouteBoth, 0, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
		w.OK(0, nil, []byte("pong"))
	})
	localLn := rpctest.NewPipeListener()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	srvErr := make(chan error, 1)
	go func() {
		srvErr <- n.Serve(ctx, localLn, rt.Serve, func() { close(ready) })
	}()
	<-ready

	if rep, err := (&peer.LocalClient{Dial: localLn.Dial}).Call(ctx, peer.OpWoL, 0, nil, nil); err != nil || string(rep.Body) != "pong" {
		t.Fatalf("OpWoL while peer deferred = (%q, %v)", rep.Body, err)
	}

	dir2 := t.TempDir()
	if err := os.WriteFile(peer.PeersPath(dir2), []byte("box 100.64.0.2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n2, err := peer.NewNode(peer.Config{
		StateDir: dir2,
		LocalIPs: func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("100.64.0.1")}, nil },
		Logf:     t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer n2.Close()

	localLn2 := rpctest.NewPipeListener()
	ready2 := make(chan struct{})
	srvErr2 := make(chan error, 1)
	go func() {
		srvErr2 <- n2.Serve(ctx, localLn2, rt.Serve, func() { close(ready2) })
	}()
	<-ready2
	if got := n2.ListenAddr(); got != "" {
		t.Fatalf("deferred ListenAddr = %q, want empty", got)
	}

	if err := os.WriteFile(peer.PeersPath(dir2), []byte("mac 100.64.0.1:0\nbox 100.64.0.2\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n2.OnRouteChange()
	if nm := n2.Net(); nm.Self.Name != "mac" {
		t.Errorf("Self.Name after sync = %q, want mac", nm.Self.Name)
	}

	cancel()
	if err := <-srvErr; err != nil {
		t.Errorf("Serve(deferred) err = %v", err)
	}
	if err := <-srvErr2; err != nil {
		t.Errorf("Serve(synced) err = %v", err)
	}
}

func TestNodeConcurrentSyncPeerListener(t *testing.T) {
	t.Parallel()
	n := rpctest.NewNode(t, "mac", "127.0.0.1:0", "box 127.0.0.1:9419\n", nil)

	start := make(chan struct{})
	var wg sync.WaitGroup
	addrs := make(chan string, 8)
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			n.OnRouteChange()
			addrs <- n.ListenAddr()
		}()
	}
	close(start)
	wg.Wait()
	close(addrs)
	wantAddr := n.ListenAddr()
	if wantAddr == "" {
		t.Fatal("ListenAddr empty after concurrent OnRouteChange")
	}
	for a := range addrs {
		if a != wantAddr {
			t.Errorf("concurrent OnRouteChange produced different ListenAddr %q, want %q", a, wantAddr)
		}
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	localLn := rpctest.NewPipeListener()
	ready := make(chan struct{})
	srvErr := make(chan error, 1)
	go func() {
		srvErr <- n.Serve(ctx, localLn, (&peer.Router{}).Serve, func() { close(ready) })
	}()
	<-ready
	n.OnRouteChange()
	if got := n.ListenAddr(); got != wantAddr {
		t.Errorf("ListenAddr changed while serving: %q, want %q", got, wantAddr)
	}

	cancel()
	if err := <-srvErr; err != nil {
		t.Errorf("Serve err = %v", err)
	}
}

func TestNodeLocalPeerSyncReloadsSnapshot(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		listenAddr string
	}{
		{"default", ""},
		{"explicit_listen", "127.0.0.1:0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := t.TempDir()
			if err := os.WriteFile(peer.PeersPath(dir), []byte("box 100.64.0.2\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			n, err := peer.NewNode(peer.Config{
				StateDir:   dir,
				ListenAddr: tc.listenAddr,
				LocalIPs:   func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("100.64.0.1")}, nil },
				Logf:       t.Logf,
			})
			if err != nil {
				t.Fatal(err)
			}
			defer n.Close()

			rt := &peer.Router{Node: n}
			rt.Handle(peer.OpPeerSync, peer.RouteLocal, 0, n.ServePeerSync(nil))

			localLn := rpctest.NewPipeListener()
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			ready := make(chan struct{})
			srvErr := make(chan error, 1)
			go func() {
				srvErr <- n.Serve(ctx, localLn, rt.Serve, func() { close(ready) })
			}()
			<-ready
			if _, ok := n.PeerOS("mac"); ok {
				t.Fatal("PeerOS(mac) true before peer add")
			}

			if err := os.WriteFile(peer.PeersPath(dir), []byte("mac 100.64.0.1:0\nbox 100.64.0.2\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := (&peer.LocalClient{Dial: localLn.Dial}).Call(ctx, peer.OpPeerSync, 0, nil, nil); err != nil {
				t.Fatalf("OpPeerSync: %v", err)
			}
			if gotOS, ok := n.PeerOS("mac"); !ok || gotOS != runtime.GOOS {
				t.Errorf("PeerOS(mac) after OpPeerSync = (%q, %v), want (%q, true)", gotOS, ok, runtime.GOOS)
			}

			if err := os.WriteFile(peer.PeersPath(dir), []byte("bad line with too many tokens\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, err := (&peer.LocalClient{Dial: localLn.Dial}).Call(ctx, peer.OpPeerSync, 0, nil, nil); err == nil {
				t.Error("OpPeerSync with invalid peers succeeded, want StatusBadRequest")
			} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
				t.Errorf("OpPeerSync invalid peers err = %v, want StatusBadRequest", err)
			}

			cancel()
			if err := <-srvErr; err != nil {
				t.Errorf("Serve err = %v", err)
			}
		})
	}
}

func TestNodeServeTeardownAndSync(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(peer.PeersPath(dir), []byte("mac 127.0.0.1:0\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	inLocalIPs := make(chan struct{}, 1)
	releaseLocalIPs := make(chan struct{})
	var blockSync atomic.Bool
	n, err := peer.NewNode(peer.Config{
		StateDir:   dir,
		ListenAddr: "127.0.0.1:0",
		LocalIPs: func() ([]netip.Addr, error) {
			if blockSync.Load() {
				select {
				case inLocalIPs <- struct{}{}:
				default:
				}
				<-releaseLocalIPs
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
		Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()

	localLn := rpctest.NewPipeListener()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	srvErr := make(chan error, 1)
	go func() {
		srvErr <- n.Serve(ctx, localLn, (&peer.Router{}).Serve, func() { close(ready) })
	}()
	<-ready

	blockSync.Store(true)
	syncDone := make(chan struct{}, 1)
	go func() {
		n.OnRouteChange()
		syncDone <- struct{}{}
	}()
	<-inLocalIPs

	cancel()
	close(releaseLocalIPs)
	if err := <-srvErr; err != nil {
		t.Errorf("Serve err = %v", err)
	}
	<-syncDone
	if got := n.ListenAddr(); got != "127.0.0.1:0" {
		t.Errorf("ListenAddr after Serve teardown = %q, want reset cfgListen", got)
	}
}

func TestNodeSelfNameAvoidsRemotePeerCollision(t *testing.T) {
	t.Parallel()
	osHost := peer.OSShortHostName()
	if !wirepath.ValidPeerName(osHost) {
		t.Skip("OS short hostname is not a valid peer name")
	}
	dir := t.TempDir()
	if err := os.WriteFile(peer.PeersPath(dir), []byte(osHost+" 100.64.0.99:9419\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	n, err := peer.NewNode(peer.Config{
		StateDir: dir,
		LocalIPs: func() ([]netip.Addr, error) { return nil, nil },
		Logf:     t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()
	if got := n.SelfName(); got == osHost {
		t.Errorf("SelfName() = %q, collided with remote peer", got)
	}
}

func TestNodeRevokesRemovedPeers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	peersPath := peer.PeersPath(dir)
	initial := "mac 100.64.0.1:9419\nbox 100.64.0.2:9419\n"
	if err := os.WriteFile(peersPath, []byte(initial), 0o600); err != nil {
		t.Fatal(err)
	}
	var gate peer.StreamGate
	n, err := peer.NewNode(peer.Config{
		StateDir:   dir,
		ListenAddr: "127.0.0.1:0",
		Gate:       &gate,
		LocalIPs:   func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("100.64.0.1")}, nil },
		Logf:       t.Logf,
	})
	if err != nil {
		t.Fatalf("NewNode: %v", err)
	}
	defer n.Close()
	defer gate.Close()

	c1, c2 := net.Pipe()
	defer c2.Close()
	untrack, ok := gate.TrackPeer(c1, netip.MustParseAddr("100.64.0.2"))
	if !ok {
		t.Fatal("TrackPeer failed")
	}
	defer untrack()

	fiBefore, err := os.Stat(peersPath)
	if err != nil {
		t.Fatal(err)
	}
	// Same-length, same-mtime edit replacing box's IP.
	replaced := "mac 100.64.0.1:9419\nbox 100.64.0.3:9419\n"
	if len(replaced) != len(initial) {
		t.Fatalf("test setup length mismatch: %d vs %d", len(replaced), len(initial))
	}
	if err := os.WriteFile(peersPath, []byte(replaced), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(peersPath, fiBefore.ModTime(), fiBefore.ModTime()); err != nil {
		t.Fatal(err)
	}

	rt := &peer.Router{Node: n}
	rt.Handle(peer.OpPeerSync, peer.RouteLocal, 0, n.ServePeerSync(nil))
	if _, err := rpctest.Do(rpctest.LocalHandler(rt), peer.OpPeerSync, 0, nil, nil); err != nil {
		t.Fatalf("ServePeerSync: %v", err)
	}
	if _, err := c2.Write([]byte("x")); err == nil {
		t.Error("old peer IP stream remained open after ServePeerSync")
	}
	p, ok, err := peer.MatchPeer(n.Net(), "box")
	if err != nil || !ok || p.IP != netip.MustParseAddr("100.64.0.3") {
		t.Errorf("box after same-mtime sync = (%+v, ok=%v, err=%v), want 100.64.0.3", p, ok, err)
	}
}

func TestNodeWildcardListenUpdatesLocalIPOnReload(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	peersPath := peer.PeersPath(dir)
	if err := os.WriteFile(peersPath, []byte("mac 127.0.0.1:9419\nbox 100.64.0.2:9419\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var hasIP atomic.Bool
	n, err := peer.NewNode(peer.Config{
		StateDir:   dir,
		ListenAddr: ":0",
		LocalIPs: func() ([]netip.Addr, error) {
			if hasIP.Load() {
				return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
			}
			return nil, nil
		},
		Logf: t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	defer n.Close()

	// Start listener before self IP appears, then bring 127.0.0.1 up and verify DialPeer binds it.
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer ln.Close()
	remoteAddr := make(chan string, 1)
	go func() {
		c, aerr := ln.Accept()
		if aerr == nil {
			remoteAddr <- c.RemoteAddr().String()
			_ = c.Close()
		}
	}()

	hasIP.Store(true)
	n.OnRouteChange()
	c, err := n.DialPeer(context.Background(), "tcp", ln.Addr().String())
	if err != nil {
		t.Fatalf("DialPeer after wildcard reload: %v", err)
	}
	_ = c.Close()
	if got, _, _ := net.SplitHostPort(<-remoteAddr); got != "127.0.0.1" {
		t.Errorf("DialPeer source IP = %q, want 127.0.0.1", got)
	}
}
