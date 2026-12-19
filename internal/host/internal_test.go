package host

import (
	"bytes"
	"context"
	"errors"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
)

func TestResolvePlumbPath(t *testing.T) {
	t.Parallel()
	mountRoot := t.TempDir()
	nm := peer.Net{Self: peer.Peer{Name: "mac", IP: netip.MustParseAddr("100.64.0.1")}}

	got, err := resolvePlumbPath("/n/box/proj/main.go", nm, mountRoot)
	want := filepath.Join(mountRoot, "box", "proj", "main.go")
	if err != nil || got != want {
		t.Errorf("resolvePlumbPath(mounted) = (%q, %v), want (%q, nil)", got, err, want)
	}

	if _, err := resolvePlumbPath("/n/box/proj/main.go", nm, ""); err == nil || hostErrRPCStatus(err) != peer.StatusInternal {
		t.Errorf("resolvePlumbPath(unmounted) err = %v, want internal mount error", err)
	}
	wantBoxRoot := filepath.Join(mountRoot, "box")
	for _, rootPath := range []string{"/n/box", "/n/box/"} {
		if got, err := resolvePlumbPath(rootPath, nm, mountRoot); err != nil || got != wantBoxRoot {
			t.Errorf("resolvePlumbPath(%q) = (%q, %v), want (%q, nil)", rootPath, got, err, wantBoxRoot)
		}
	}
	if _, err := resolvePlumbPath("/n/mac/", nm, mountRoot); err == nil || hostErrRPCStatus(err) != peer.StatusForbidden {
		t.Errorf("resolvePlumbPath(/n/mac/) err = %v, want StatusForbidden", err)
	}
	if runtime.GOOS != "windows" {
		localDir := t.TempDir()
		for _, alias := range []string{"mac", "100.64.0.1"} {
			selfGot, err := resolvePlumbPath("/n/"+alias+localDir, nm, mountRoot)
			if err != nil || selfGot != localDir {
				t.Errorf("resolvePlumbPath(self %s) = (%q, %v), want (%q, nil)", alias, selfGot, err, localDir)
			}
		}
	}

	if rw := rewriteInboundPlumb("/n/laptop/proj/a.go", "laptop", "mac"); rw != "/n/mac/proj/a.go" {
		t.Errorf("rewriteInboundPlumb = %q, want /n/mac/proj/a.go", rw)
	}
	if rw := rewriteInboundPlumb("/n/other/proj/a.go", "laptop", "mac"); rw != "/n/other/proj/a.go" {
		t.Errorf("rewriteInboundPlumb(other) = %q, want unchanged", rw)
	}
	if got, err := plumbTargetForPeer("https://example.com\n", "mac"); err != nil || got != "https://example.com" {
		t.Errorf("plumbTargetForPeer(url) = (%q, %v)", got, err)
	}
}

func TestWakeResultCodec(t *testing.T) {
	t.Parallel()

	want := WakeResult{
		MACs:   []string{"00:11:22:33:44:55"},
		Relays: []string{"self", "relay1"},
		Errors: []string{"relay2: timeout"},
	}
	raw := encodeWakeResult(want)
	got, err := DecodeWakeResult(raw)
	if err != nil {
		t.Fatalf("DecodeWakeResult: %v", err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("DecodeWakeResult = %+v, want %+v", got, want)
	}
	if _, err := DecodeWakeResult(append(raw, 0)); err == nil {
		t.Error("DecodeWakeResult accepted trailing byte")
	}
	if _, err := DecodeWakeResult([]byte{0xff}); err == nil {
		t.Error("DecodeWakeResult accepted truncated input")
	}
}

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

func TestPlanWakeAndRelay(t *testing.T) {
	t.Parallel()

	var (
		relayMu   sync.Mutex
		relayMACs []string
	)
	relaySrv := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		if r.Op != peer.OpWoL {
			w.Error(peer.StatusNotFound, "unexpected op")
			return
		}
		macs, rest, ok := peer.ReadMetaSlice(r.Meta)
		if !ok || len(rest) != 0 {
			w.Error(peer.StatusBadRequest, "bad meta")
			return
		}
		relayMu.Lock()
		relayMACs = append([]string(nil), macs...)
		relayMu.Unlock()
		w.OK(0, nil, append([]byte{1}, peer.AppendMetaSlice(nil, nil)...))
	})
	t.Cleanup(relaySrv.Close)

	routes := map[string]string{"100.64.0.10:9419": relaySrv.Addr}
	dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
		target, ok := routes[addr]
		if !ok {
			return nil, errors.New("unexpected dial to " + addr)
		}
		var d net.Dialer
		return d.DialContext(ctx, network, target)
	}
	stateDir := t.TempDir()
	peersText := "relay 100.64.0.10:9419\ndesktop 192.168.1.11:9419 AA-BB-CC-DD-EE-FF\nphone 100.64.0.99:0\n"
	if err := os.WriteFile(peer.PeersPath(stateDir), []byte(peersText), 0o600); err != nil {
		t.Fatal(err)
	}
	node, err := peer.NewNode(peer.Config{
		StateDir:   stateDir,
		ListenAddr: "100.64.0.1:9419",
		SelfName:   "mac",
		LocalIPs:   func() ([]netip.Addr, error) { return nil, nil },
		Dial:       dial,
		Logf:       t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Close)

	nm := node.Net()
	macs, cands, err := planWake(nm, "desktop", []string{"02:00:00:00:00:01"})
	if err != nil {
		t.Fatalf("planWake(desktop): %v", err)
	}
	if !slices.Equal(macs, []string{"aa:bb:cc:dd:ee:ff"}) {
		t.Errorf("MACs = %v, want [aa:bb:cc:dd:ee:ff]", macs)
	}
	if len(cands) != 1 || cands[0].Name != "relay" {
		t.Errorf("candidates = %+v, want [relay]", cands)
	}

	relays, wolErrs := relayWoL(context.Background(), node.DialPeer, cands, macs)
	if !slices.Equal(relays, []string{"relay"}) || len(wolErrs) != 0 {
		t.Errorf("relayWoL = (%v, %v), want ([relay], nil)", relays, wolErrs)
	}
	relayMu.Lock()
	if !slices.Equal(relayMACs, []string{"aa:bb:cc:dd:ee:ff"}) {
		t.Errorf("relay received %v, want [aa:bb:cc:dd:ee:ff]", relayMACs)
	}
	relayMu.Unlock()

	for _, target := range []string{"self", "mac", "phone", "02:00:00:00:00:01", "00:00:00:00:00:00", "ff:ff:ff:ff:ff:ff", "01:00:5e:00:00:01"} {
		if _, _, err := planWake(nm, target, []string{"02:00:00:00:00:01"}); err == nil {
			t.Errorf("planWake(%q) succeeded, want error", target)
		}
	}
	if _, _, err := planWake(nm, "ghost", nil); err == nil || !bytes.Contains([]byte(err.Error()), []byte("not found")) {
		t.Errorf("planWake(ghost) = %v, want not found error", err)
	}
}
