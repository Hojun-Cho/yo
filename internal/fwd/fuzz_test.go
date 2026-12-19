package fwd_test

import (
	"context"
	"io"
	"testing"

	"github.com/Hojun-Cho/yo/internal/fwd"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
)

func FuzzParseFwdSpec(f *testing.F) {
	for _, s := range []string{
		"8080",
		"8080:9090",
		"127.0.0.1:8080:127.0.0.1:9090",
		"[::1]:8080:9090",
		"unix:/tmp/a.sock:8080",
		"unix:/tmp/a.sock:unix:/tmp/b.sock",
		`unix:/tmp/a.sock:npipe:\\.\pipe\docker_engine`,
		"8080:bad",
		"unix:rel.sock:80",
	} {
		f.Add(s)
	}
	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	f.Fuzz(func(t *testing.T, spec string) {
		_ = fwd.RunClients(canceled, "", "peer", []string{spec}, io.Discard)
	})
}

func FuzzOpNetDial(f *testing.F) {
	f.Add(uint8(0), peer.FlagStream, peer.AppendMeta(nil, "127.0.0.1:8080"))
	f.Add(uint8(0), peer.FlagStream, peer.AppendMeta(nil, "unix:/tmp/a.sock"))
	f.Add(uint8(0), peer.FlagStream, peer.AppendMeta(nil, `npipe:\\.\pipe\docker_engine`))
	f.Add(uint8(0), uint8(0), peer.AppendMeta(nil, "bad"))
	f.Add(uint8(1), peer.FlagStream|peer.FlagTarget, peer.AppendMeta(peer.AppendMeta(nil, "self"), "127.0.0.1:80"))
	f.Add(uint8(1), peer.FlagStream|peer.FlagTarget, []byte{0xff, 0xff})

	gate := &peer.StreamGate{}
	gate.SetPaused(true)
	node := rpctest.NewNodeWithGate(f, "self", "", "", nil, gate)
	srv := fwd.NewServer(gate)
	rt := &peer.Router{Node: node}
	srv.RegisterHandlers(rt)
	f.Cleanup(gate.Close)

	serveLocal := rpctest.LocalHandler(rt)
	servePeer := func(w *peer.Responder, r *peer.Request) {
		rt.Serve(peer.Peer{Name: "fuzz"}, w, r)
	}

	f.Fuzz(func(t *testing.T, which, flags uint8, meta []byte) {
		if len(meta) > 1024 {
			return
		}
		h := serveLocal
		if which&1 == 0 {
			h = servePeer
		}
		op := peer.OpNetDial
		if flags&peer.FlagStream != 0 {
			c, _, done, err := rpctest.OpenStream(context.Background(), h, op, flags&^peer.FlagStream, meta, nil)
			if err == nil {
				_ = c.Close()
				<-done
				t.Fatalf("paused op %#x unexpectedly opened stream", op)
			}
			return
		}
		if _, err := rpctest.Do(h, op, flags, meta, nil); err == nil {
			t.Fatalf("non-stream op %#x unexpectedly succeeded", op)
		}
	})
}
