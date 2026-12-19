package host_test

import (
	"bytes"
	"errors"
	"sync"
	"testing"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/proto"
)

func TestSnarfRemoteAndValidation(t *testing.T) {
	t.Parallel()

	var (
		remoteMu   sync.Mutex
		remoteText = []byte("from-box")
	)
	remoteSrv := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		if r.Op != peer.OpSnarf {
			w.Error(peer.StatusNotFound, "unexpected op")
			return
		}
		remoteMu.Lock()
		defer remoteMu.Unlock()
		if len(r.Meta) > 0 {
			w.Error(peer.StatusBadRequest, "invalid meta")
			return
		}
		if r.Flags&peer.FlagWrite != 0 {
			if len(r.Body) > proto.MaxSnarfBytes {
				w.Error(peer.StatusTooLarge, "clipboard data too large")
				return
			}
			if err := proto.ValidateSnarf(r.Body); err != nil {
				w.Error(peer.StatusBadRequest, err.Error())
				return
			}
			remoteText = bytes.Clone(r.Body)
			w.OK(0, nil, nil)
			return
		}
		w.OK(0, nil, bytes.Clone(remoteText))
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

	rep, err := rpctest.Do(serveLocal, peer.OpSnarf, peer.FlagTarget, peer.AppendMeta(nil, "box"), nil)
	if err != nil || string(rep.Body) != "from-box" {
		t.Fatalf("remote read = (%q, %v), want %q", rep.Body, err, "from-box")
	}
	if _, err := rpctest.Do(serveLocal, peer.OpSnarf, peer.FlagWrite|peer.FlagTarget, peer.AppendMeta(nil, "box"), []byte("to-box")); err != nil {
		t.Fatalf("remote write: %v", err)
	}
	rep, err = rpctest.Do(serveLocal, peer.OpSnarf, peer.FlagTarget, peer.AppendMeta(nil, "box"), nil)
	if err != nil || string(rep.Body) != "to-box" {
		t.Fatalf("remote read after write = (%q, %v), want %q", rep.Body, err, "to-box")
	}

	big := bytes.Repeat([]byte("a"), proto.MaxSnarfBytes+1)

	for _, tc := range []struct {
		name   string
		serve  func(*peer.Responder, *peer.Request)
		op     peer.Op
		flags  uint8
		meta   []byte
		body   []byte
		status peer.Status
	}{
		{"peer_empty_write", servePeer, peer.OpSnarf, peer.FlagWrite, nil, nil, peer.StatusBadRequest},
		{"local_empty_write", serveLocal, peer.OpSnarf, peer.FlagWrite, nil, nil, peer.StatusBadRequest},
		{"peer_oversize", servePeer, peer.OpSnarf, peer.FlagWrite, nil, big, peer.StatusTooLarge},
		{"local_oversize", serveLocal, peer.OpSnarf, peer.FlagWrite | peer.FlagTarget, peer.AppendMeta(nil, "box"), big, peer.StatusTooLarge},
		{"peer_nul", servePeer, peer.OpSnarf, peer.FlagWrite, nil, []byte("a\x00b"), peer.StatusBadRequest},
		{"local_bad_utf8", serveLocal, peer.OpSnarf, peer.FlagWrite, nil, []byte{0xff}, peer.StatusBadRequest},
		{"peer_unexpected_meta", servePeer, peer.OpSnarf, 0, peer.AppendMeta(nil, "image/png"), nil, peer.StatusBadRequest},
		{"local_extra_meta", serveLocal, peer.OpSnarf, peer.FlagTarget, peer.AppendMeta(peer.AppendMeta(nil, "box"), "image/png"), nil, peer.StatusBadRequest},
		{"peer_read_body", servePeer, peer.OpSnarf, 0, nil, []byte("x"), peer.StatusBadRequest},
		{"peer_bad_flag", servePeer, peer.OpSnarf, peer.FlagTarget, nil, nil, peer.StatusBadRequest},
		{"local_bad_flag", serveLocal, peer.OpSnarf, 0x40, nil, nil, peer.StatusBadRequest},
	} {
		if _, err := rpctest.Do(tc.serve, tc.op, tc.flags, tc.meta, tc.body); err == nil {
			t.Errorf("%s: succeeded, want status %v", tc.name, tc.status)
		} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != tc.status {
			t.Errorf("%s: err = %v, want status %v", tc.name, err, tc.status)
		}
	}
}
