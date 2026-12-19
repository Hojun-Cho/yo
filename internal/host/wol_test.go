package host_test

import (
	"errors"
	"net/netip"
	"os"
	"testing"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
)

func TestOpWoLRPCValidationAndPause(t *testing.T) {
	t.Parallel()

	stateDir := t.TempDir()
	peersText := "relay 100.64.0.10:9419\ndesktop 192.168.1.11:9419 AA-BB-CC-DD-EE-FF\nphone 100.64.0.99:0\n"
	if err := os.WriteFile(peer.PeersPath(stateDir), []byte(peersText), 0o600); err != nil {
		t.Fatal(err)
	}
	var gate peer.StreamGate
	t.Cleanup(gate.Close)
	node, err := peer.NewNode(peer.Config{
		StateDir:   stateDir,
		ListenAddr: "100.64.0.1:9419",
		SelfName:   "mac",
		Gate:       &gate,
		LocalIPs:   func() ([]netip.Addr, error) { return nil, nil },
		Logf:       t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Close)

	srv := newTestHostServer(t, node, &gate)
	rt := &peer.Router{Node: node}
	srv.RegisterHandlers(rt)
	servePeer := func(w *peer.Responder, r *peer.Request) {
		rt.Serve(peer.Peer{Name: "mac"}, w, r)
	}

	for _, meta := range [][]byte{
		nil,
		peer.AppendMetaSlice(nil, nil),
		peer.AppendMetaSlice(nil, []string{"not-a-mac", "ff:ff:ff:ff:ff:ff"}),
		peer.AppendMeta(peer.AppendMetaSlice(nil, []string{"aa:bb:cc:dd:ee:ff"}), "192.168.1.50"),
	} {
		if _, err := rpctest.Do(servePeer, peer.OpWoL, 0, meta, nil); err == nil {
			t.Errorf("OpWoL(%x) succeeded, want StatusBadRequest", meta)
		} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
			t.Errorf("OpWoL(%x) err = %v, want StatusBadRequest", meta, err)
		}
	}
	serveLocal := rpctest.LocalHandler(rt)
	for _, target := range []string{"self", "mac", "phone", "ff:ff:ff:ff:ff:ff"} {
		if _, err := rpctest.Do(serveLocal, peer.OpWoL, peer.FlagTarget, peer.AppendMeta(nil, target), nil); err == nil {
			t.Errorf("local OpWoL(%q) succeeded, want StatusBadRequest", target)
		} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
			t.Errorf("local OpWoL(%q) err = %v, want StatusBadRequest", target, err)
		}
	}

	gate.SetPaused(true)
	if _, err := rpctest.Do(serveLocal, peer.OpWoL, peer.FlagTarget, peer.AppendMeta(nil, "desktop"), nil); err == nil {
		t.Error("local OpWoL while paused succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusUnavailable {
		t.Errorf("local OpWoL while paused err = %v, want StatusUnavailable", err)
	}
}
