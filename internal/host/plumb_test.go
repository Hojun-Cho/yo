package host_test

import (
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/host"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
)

func newTestHostServer(t *testing.T, node *peer.Node, gate *peer.StreamGate) *host.Server {
	t.Helper()
	ft := fs.NewTree(node, gate, t.Logf)
	t.Cleanup(ft.Close)
	return host.NewServer(host.Config{
		Node: node,
		Gate: gate,
		FS:   ft,
	})
}

func TestPlumbValidationAndRemote(t *testing.T) {
	t.Parallel()

	var (
		mu       sync.Mutex
		gotFlags uint8
		gotFrom  string
		gotBody  string
	)
	remoteSrv := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		if r.Op != peer.OpOpen {
			w.Error(peer.StatusNotFound, "unexpected op")
			return
		}
		var from string
		_ = peer.ReadMetaExact(r.Meta, &from)
		mu.Lock()
		gotFlags = r.Flags
		gotFrom = from
		gotBody = string(r.Body)
		mu.Unlock()
		w.OK(0, nil, nil)
	})
	t.Cleanup(remoteSrv.Close)

	var gate peer.StreamGate
	t.Cleanup(gate.Close)
	node := rpctest.NewNodeWithGate(t, "mac", "100.64.0.1:9419", "box "+remoteSrv.Addr+"\n", remoteSrv.Dial, &gate)
	srv := newTestHostServer(t, node, &gate)

	rt := &peer.Router{Node: node}
	srv.RegisterHandlers(rt)
	serveLocal := rpctest.LocalHandler(rt)
	servePeer := func(w *peer.Responder, r *peer.Request) {
		rt.Serve(peer.Peer{Name: "box"}, w, r)
	}

	if _, err := rpctest.Do(serveLocal, peer.OpOpen, peer.FlagTarget, peer.AppendMeta(nil, "box"), []byte("/n/other:report.pdf")); err == nil {
		t.Error("mismatched relative plumb succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
		t.Errorf("mismatched relative plumb err = %v, want StatusBadRequest", err)
	}
	for _, tc := range []struct {
		flags uint8
		meta  []byte
	}{
		{0, nil},
		{peer.FlagTarget, peer.AppendMeta(nil, "box")},
	} {
		for _, bad := range []string{"/tmp/../n/box/doc.pdf", "/System/../System/Volumes/Data/n/box/doc.pdf", "/n"} {
			if _, err := rpctest.Do(serveLocal, peer.OpOpen, tc.flags, tc.meta, []byte(bad)); err == nil {
				t.Errorf("local OpOpen(%q, %q) succeeded, want StatusBadRequest", string(tc.meta), bad)
			} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
				t.Errorf("local OpOpen(%q, %q) err = %v, want StatusBadRequest", string(tc.meta), bad, err)
			}
		}
	}

	if _, err := rpctest.Do(serveLocal, peer.OpOpen, peer.FlagReveal|peer.FlagTarget, peer.AppendMeta(nil, "box"), []byte("https://example.com/doc")); err != nil {
		t.Fatalf("local OpOpen remote URL: %v", err)
	}
	mu.Lock()
	if gotFlags != peer.FlagReveal || gotFrom != "mac" || gotBody != "https://example.com/doc" {
		t.Errorf("remote OpOpen got (flags=%d, from=%q, body=%q), want (FlagReveal, mac, https://example.com/doc)", gotFlags, gotFrom, gotBody)
	}
	mu.Unlock()

	localFile := filepath.Join(t.TempDir(), "main.go")
	if err := os.WriteFile(localFile, []byte("package main\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := rpctest.Do(serveLocal, peer.OpOpen, peer.FlagTarget, peer.AppendMeta(nil, "box"), []byte(localFile)); err != nil {
		t.Fatalf("local OpOpen local path: %v", err)
	}
	mu.Lock()
	if gotFlags != 0 || !strings.HasPrefix(gotBody, "/n/mac/") || !strings.HasSuffix(gotBody, "/main.go") {
		t.Errorf("remote local plumb got (flags=%d, body=%q), want (0, /n/mac/.../main.go)", gotFlags, gotBody)
	}
	mu.Unlock()

	if _, err := rpctest.Do(servePeer, peer.OpOpen, 0, nil, []byte("/n/mac/")); err == nil {
		t.Error("unexported root plumb succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusForbidden {
		t.Errorf("unexported root plumb err = %v, want StatusForbidden", err)
	}

	if _, err := rpctest.Do(servePeer, peer.OpOpen, 0, nil, []byte("/n/box/proj/main.go")); err == nil {
		t.Error("unmounted OpOpen succeeded, want StatusInternal")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusInternal {
		t.Errorf("unmounted OpOpen err = %v, want StatusInternal", err)
	}

	// Outbound-only/-l daemon (!nm.Self.Valid()) can still proxy OpOpen to remote peers.
	stateDir := t.TempDir()
	if err := os.WriteFile(peer.PeersPath(stateDir), []byte("box "+remoteSrv.Addr+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var outGate peer.StreamGate
	t.Cleanup(outGate.Close)
	outNode, err := peer.NewNode(peer.Config{
		StateDir:   stateDir,
		ListenAddr: "127.0.0.1:0",
		Gate:       &outGate,
		LocalIPs:   func() ([]netip.Addr, error) { return nil, nil },
		Dial:       remoteSrv.Dial,
		Logf:       t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(outNode.Close)
	if outNode.Net().Self.Valid() {
		t.Fatalf("expected !Self.Valid(), got %+v", outNode.Net().Self)
	}
	outSrv := newTestHostServer(t, outNode, &outGate)
	outRT := &peer.Router{Node: outNode}
	outSrv.RegisterHandlers(outRT)
	if _, err := rpctest.Do(rpctest.LocalHandler(outRT), peer.OpOpen, peer.FlagTarget, peer.AppendMeta(nil, "box"), []byte("https://example.com/outbound")); err != nil {
		t.Fatalf("outbound-only OpOpen remote URL: %v", err)
	}
}
