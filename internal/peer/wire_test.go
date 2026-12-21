package peer_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/sys"
)

func TestMetaCodecs(t *testing.T) {
	t.Parallel()

	var b []byte
	b = peer.AppendMeta(b, "alpha")
	b = peer.AppendMeta(b, "")
	b = peer.AppendMeta(b, "beta")
	var a, mid, c string
	if !peer.ReadMetaExact(b, &a, &mid, &c) || a != "alpha" || mid != "" || c != "beta" {
		t.Errorf("ReadMetaExact = (%q, %q, %q)", a, mid, c)
	}
	if peer.ReadMetaExact(append(bytes.Clone(b), 'x'), &a, &mid, &c) {
		t.Error("ReadMetaExact accepted trailing byte")
	}
	if _, _, ok := peer.ReadMeta([]byte{0, 5, 'a'}); ok {
		t.Error("ReadMeta accepted truncated string")
	}

	rawSlice := peer.AppendMetaSlice(nil, []string{"one", "", "three"})
	got, rest, ok := peer.ReadMetaSlice(rawSlice)
	if !ok || len(rest) != 0 || len(got) != 3 || got[0] != "one" || got[1] != "" || got[2] != "three" {
		t.Errorf("ReadMetaSlice = (%v, rem=%d, ok=%v)", got, len(rest), ok)
	}
	if _, _, ok := peer.ReadMetaSlice([]byte{0xff, 0xff, 0, 0}); ok {
		t.Error("ReadMetaSlice accepted impossible count")
	}
}

func TestRouter(t *testing.T) {
	t.Parallel()

	rt := &peer.Router{}
	rt.Handle(peer.OpWoL, peer.RouteBoth, 0, func(caller peer.Peer, w *peer.Responder, r *peer.Request) {
		if caller.Local {
			w.OK(peer.FlagWrite, r.Meta, r.Body)
			return
		}
		w.OK(0, r.Meta, []byte(caller.Name))
	})
	rt.Handle(peer.OpOpen, peer.RoutePeer, peer.FlagReveal, func(caller peer.Peer, w *peer.Responder, _ *peer.Request) {
		w.OK(0, nil, []byte(caller.Name))
	})
	rt.Handle(peer.OpPeerSync, peer.RouteLocal, 0, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
		w.OK(0, nil, []byte("synced"))
	})

	serveLocal := rpctest.LocalHandler(rt)
	rep, err := rpctest.Do(serveLocal, peer.OpWoL, 0, []byte("m"), []byte("b"))
	if err != nil {
		t.Fatalf("Do local OpWoL: %v", err)
	}
	if rep.Flags != peer.FlagWrite || string(rep.Meta) != "m" || string(rep.Body) != "b" {
		t.Errorf("local reply = %+v", rep)
	}

	servePeer := func(w *peer.Responder, r *peer.Request) {
		rt.Serve(peer.Peer{Name: "box"}, w, r)
	}
	rep, err = rpctest.Do(servePeer, peer.OpOpen, peer.FlagReveal, nil, nil)
	if err != nil || string(rep.Body) != "box" {
		t.Errorf("peer OpOpen = (%q, %v), want box", rep.Body, err)
	}

	// Direction gating: RoutePeer op rejected locally; RouteLocal op rejected from peer.
	if _, err := rpctest.Do(serveLocal, peer.OpOpen, 0, nil, nil); err == nil {
		t.Fatal("local RoutePeer-only op succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest || !re.Permanent() {
		t.Errorf("local RoutePeer-only op err = %v, want StatusBadRequest", err)
	}
	if _, err := rpctest.Do(servePeer, peer.OpPeerSync, 0, nil, nil); err == nil {
		t.Fatal("peer RouteLocal-only op succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest || !re.Permanent() {
		t.Errorf("peer RouteLocal-only op err = %v, want StatusBadRequest", err)
	}

	// Unknown op and unknown flags.
	if _, err := rpctest.Do(serveLocal, peer.OpSnarf, 0, nil, nil); err == nil {
		t.Fatal("unknown op succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest || !re.Permanent() {
		t.Errorf("unknown op err = %v, want StatusBadRequest", err)
	}
	if _, err := rpctest.Do(serveLocal, peer.OpWoL, 0x40, nil, nil); err == nil {
		t.Fatal("unknown local flag succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest || !re.Permanent() {
		t.Errorf("unknown local flag err = %v, want StatusBadRequest", err)
	}
	if _, err := rpctest.Do(servePeer, peer.OpOpen, peer.FlagTarget, nil, nil); err == nil {
		t.Fatal("peer FlagTarget succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest || !re.Permanent() {
		t.Errorf("peer FlagTarget err = %v, want StatusBadRequest", err)
	}
}

func TestRouterAutoProxyAndTarget(t *testing.T) {
	t.Parallel()

	// Remote peer server handling OpCPUKill.
	remoteRT := &peer.Router{}
	remoteRT.Handle(peer.OpCPUKill, peer.RouteAuto, 0, func(caller peer.Peer, w *peer.Responder, r *peer.Request) {
		var name string
		if !peer.ReadMetaExact(r.Meta, &name) {
			w.Error(peer.StatusBadRequest, "bad meta")
			return
		}
		w.OK(0, nil, []byte("remote:"+caller.Name+":"+name))
	})
	remoteRT.Handle(peer.OpCPU, peer.RouteAuto, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
		if hc, err := w.AcceptStream(peer.PackStreamMeta("", "linux", []byte("hi"))); err == nil {
			_ = hc.Close()
		}
	})
	remoteNode := rpctest.NewNode(t, "box", "127.0.0.1:0", "mac 127.0.0.1:9419\n", nil)
	remoteAddr, err := remoteNode.ListenPeer()
	if err != nil {
		t.Fatalf("remote ListenPeer: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	remoteReady := make(chan struct{})
	remoteErr := make(chan error, 1)
	go func() {
		remoteErr <- remoteNode.Serve(ctx, nil, remoteRT.Serve, func() { close(remoteReady) })
	}()
	<-remoteReady

	// Local node with RouteAuto: proxies to box and runs locally for self.
	localNode := rpctest.NewNode(t, "mac", "127.0.0.1:0", "box "+remoteAddr+"\n", nil)
	localRT := &peer.Router{Node: localNode}
	localRT.Handle(peer.OpCPUKill, peer.RouteAuto, 0, func(caller peer.Peer, w *peer.Responder, r *peer.Request) {
		var name string
		if !peer.ReadMetaExact(r.Meta, &name) {
			w.Error(peer.StatusBadRequest, "bad meta")
			return
		}
		w.OK(0, nil, []byte("local:"+r.Target+":"+name))
	})
	localRT.Handle(peer.OpCPU, peer.RouteAuto, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
		if hc, err := w.AcceptStream(peer.PackStreamMeta("mac", "darwin", nil)); err == nil {
			_ = hc.Close()
		}
	})
	localLn := rpctest.NewPipeListener()
	localReady := make(chan struct{})
	localErr := make(chan error, 1)
	go func() {
		localErr <- localNode.Serve(ctx, localLn, localRT.Serve, func() { close(localReady) })
	}()
	<-localReady

	lc := &peer.LocalClient{Dial: localLn.Dial}
	rep, err := lc.CallTarget(ctx, "box", peer.OpCPUKill, 0, peer.AppendMeta(nil, "s1"), nil)
	if err != nil || string(rep.Body) != "remote:mac:s1" {
		t.Errorf("CallTarget(box) = (%q, %v), want remote:mac:s1", rep.Body, err)
	}
	rep, err = lc.CallTarget(ctx, "self", peer.OpCPUKill, 0, peer.AppendMeta(nil, "s3"), nil)
	if err != nil || string(rep.Body) != "local:mac:s3" {
		t.Errorf("CallTarget(self) = (%q, %v), want local:mac:s3", rep.Body, err)
	}
	sc, head, err := lc.OpenTargetStream(ctx, "box", peer.OpCPU, 0, nil, nil)
	if err != nil {
		t.Fatalf("OpenTargetStream(box): %v", err)
	}
	_ = sc.Close()
	if head.Peer != "box" || head.PeerOS != "linux" || head.Self != "mac" || string(head.Extra) != "hi" {
		t.Errorf("OpenTargetStream(box) head = %+v, want Peer=box PeerOS=linux Self=mac Extra=hi", head)
	}

	cancel()
	if err := <-localErr; err != nil {
		t.Errorf("local Serve: %v", err)
	}
	if err := <-remoteErr; err != nil {
		t.Errorf("remote Serve: %v", err)
	}
}

func TestCallAndServeConn(t *testing.T) {
	t.Parallel()

	t.Run("large_body_and_empty_default_ok", func(t *testing.T) {
		t.Parallel()
		big := bytes.Repeat([]byte("A"), 200<<10)
		h := func(w *peer.Responder, r *peer.Request) {
			switch r.Op {
			case peer.OpOpen:
				w.OK(0, r.Meta, r.Body)
			case peer.OpWoL:
			case peer.OpSnarf:
				w.Error(peer.StatusForbidden, "denied")
			}
		}
		rep, err := rpctest.Do(h, peer.OpOpen, 0, []byte("meta"), big)
		if err != nil {
			t.Fatalf("large Call: %v", err)
		}
		if !bytes.Equal(rep.Body, big) || string(rep.Meta) != "meta" {
			t.Errorf("large reply mismatch: meta=%q len(body)=%d", rep.Meta, len(rep.Body))
		}

		rep, err = rpctest.Do(h, peer.OpWoL, 0, nil, nil)
		if err != nil || len(rep.Body) != 0 {
			t.Errorf("default OK reply = (%+v, %v)", rep, err)
		}

		_, err = rpctest.Do(h, peer.OpSnarf, 0, nil, nil)
		re, ok := errors.AsType[*peer.RPCError](err)
		if !ok || re.Status != peer.StatusForbidden || re.Error() != "denied" {
			t.Errorf("error reply = %v, want StatusForbidden(denied)", err)
		}
	})

	t.Run("bad_magic_closes", func(t *testing.T) {
		t.Parallel()
		c1, c2 := net.Pipe()
		defer c1.Close()
		done := make(chan struct{})
		go func() {
			defer close(done)
			peer.ServeConn(context.Background(), c2, func(w *peer.Responder, _ *peer.Request) {
				w.OK(0, nil, nil)
			}, time.Second)
		}()

		var req [peer.HeadSize]byte
		req[0], req[1], req[2] = 'Y', '1', uint8(peer.OpWoL)
		if _, err := c1.Write(req[:]); err != nil {
			t.Fatalf("write header: %v", err)
		}
		if n, err := io.Copy(io.Discard, c1); n != 0 || err != nil {
			t.Errorf("reply to bad magic = (%d bytes, %v), want closed conn", n, err)
		}
		<-done
	})

	t.Run("validation_limits", func(t *testing.T) {
		t.Parallel()
		if _, err := rpctest.Do(func(*peer.Responder, *peer.Request) {}, peer.OpWoL, peer.FlagStream, nil, nil); err == nil {
			t.Error("Call accepted FlagStream")
		}
		if _, err := peer.Call(context.Background(), nil, "tcp", "127.0.0.1:1", peer.OpWoL, 0, make([]byte, peer.MaxMetaBytes+1), nil, time.Second); err == nil {
			t.Error("Call accepted oversized meta")
		}
		if _, err := peer.Call(context.Background(), nil, "tcp", "127.0.0.1:1", peer.OpWoL, 0, nil, make([]byte, peer.MaxBodyBytes+1), time.Second); err == nil {
			t.Error("Call accepted oversized body")
		}
		if _, err := (&peer.LocalClient{}).CallTarget(context.Background(), strings.Repeat("a", 70000), peer.OpWoL, 0, nil, nil); err == nil {
			t.Error("CallTarget accepted >65535 target")
		}
	})

	t.Run("canceled_context_unblocks_call", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		blocked := make(chan struct{})
		done := make(chan error, 1)
		c1, c2 := net.Pipe()
		srvCtx, srvCancel := context.WithCancel(context.Background())
		defer srvCancel()
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			peer.ServeConn(srvCtx, c2, func(_ *peer.Responder, r *peer.Request) {
				close(blocked)
				<-r.Context().Done()
			}, 5*time.Second)
		}()
		go func() {
			_, err := peer.Call(ctx, func(context.Context, string, string) (net.Conn, error) {
				return c1, nil
			}, "pipe", "test", peer.OpWoL, 0, nil, nil, 5*time.Second)
			done <- err
		}()
		<-blocked
		cancel()
		err := <-done
		srvCancel()
		<-srvDone
		if !errors.Is(err, context.Canceled) {
			t.Errorf("canceled Call err = %v, want context.Canceled", err)
		}
	})
}

func TestStreamHandoffAndErrors(t *testing.T) {
	t.Parallel()

	t.Run("stream_round_trip", func(t *testing.T) {
		t.Parallel()
		h := func(w *peer.Responder, r *peer.Request) {
			hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", []byte("extra-bytes")))
			if err != nil {
				return
			}
			defer hc.Close()
			_, _ = io.Copy(hc, hc)
		}
		conn, head, done, err := rpctest.OpenStream(context.Background(), h, peer.OpCPU, 0, []byte("reqmeta"), nil)
		if err != nil {
			t.Fatalf("OpenStream: %v", err)
		}
		if head.Peer != "box" || head.PeerOS != "linux" || string(head.Extra) != "extra-bytes" {
			t.Errorf("stream attrs: peer=%q os=%q extra=%q",
				head.Peer, head.PeerOS, head.Extra)
		}
		if _, err := conn.Write([]byte("hello stream")); err != nil {
			t.Fatalf("write: %v", err)
		}
		sys.CloseWrite(conn)
		got, err := io.ReadAll(conn)
		if err != nil || string(got) != "hello stream" {
			t.Errorf("stream echo = (%q, %v)", got, err)
		}
		_ = conn.Close()
		<-done
	})

	t.Run("stream_error_and_non_stream_reject", func(t *testing.T) {
		t.Parallel()
		_, _, _, err := rpctest.OpenStream(context.Background(), func(w *peer.Responder, _ *peer.Request) {
			w.Error(peer.StatusNotFound, "no such stream")
		}, peer.OpCPU, 0, nil, nil)
		re, ok := errors.AsType[*peer.RPCError](err)
		if !ok || re.Status != peer.StatusNotFound || re.Error() != "no such stream" {
			t.Errorf("OpenStream error = %v, want StatusNotFound", err)
		}

		_, err = rpctest.Do(func(w *peer.Responder, _ *peer.Request) {
			if _, aerr := w.AcceptStream(nil); aerr == nil {
				t.Error("AcceptStream succeeded without FlagStream")
			}
		}, peer.OpWoL, 0, nil, nil)
		if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
			t.Errorf("non-stream AcceptStream err = %v, want StatusBadRequest", err)
		}
	})

	t.Run("open_stream_enforces_custom_dial_timeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			_, _, err := peer.OpenStream(context.Background(), func(ctx context.Context, _, _ string) (net.Conn, error) {
				<-ctx.Done()
				return nil, ctx.Err()
			}, "tcp", "127.0.0.1:9419", peer.OpCPU, 0, nil, nil, 500*time.Millisecond)
			if !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("OpenStream custom dial timeout err = %v, want DeadlineExceeded", err)
			}
		})
	})
}

func TestRouterRequiresFlagStream(t *testing.T) {
	t.Parallel()

	rt := &peer.Router{}
	rt.Handle(peer.OpCP, peer.RouteLocal, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
		w.OK(0, nil, []byte("called"))
	})
	rt.Handle(peer.OpFS, peer.RoutePeer, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
		w.OK(0, nil, []byte("called"))
	})
	rt.Handle(peer.OpNetDial, peer.RouteLocal|peer.RouteUnary, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, r *peer.Request) {
		if r.Flags&peer.FlagStream != 0 {
			if hc, err := w.AcceptStream(nil); err == nil {
				_ = hc.Close()
			}
			return
		}
		w.OK(0, nil, []byte("unary"))
	})

	serveLocal := rpctest.LocalHandler(rt)
	servePeer := func(w *peer.Responder, r *peer.Request) {
		rt.Serve(peer.Peer{Name: "box"}, w, r)
	}

	for _, tc := range []struct {
		name  string
		serve func(*peer.Responder, *peer.Request)
		op    peer.Op
		flags uint8
	}{
		{"local_missing_stream", serveLocal, peer.OpCP, 0},
		{"peer_missing_stream", servePeer, peer.OpFS, 0},
		{"route_unary_bad_flag", serveLocal, peer.OpNetDial, peer.FlagWrite},
	} {
		if _, err := rpctest.Do(tc.serve, tc.op, tc.flags, nil, nil); err == nil {
			t.Errorf("%s: succeeded, want StatusBadRequest", tc.name)
		} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
			t.Errorf("%s: err = %v, want StatusBadRequest", tc.name, err)
		}
	}

	if rep, err := rpctest.Do(serveLocal, peer.OpNetDial, 0, nil, nil); err != nil || string(rep.Body) != "unary" {
		t.Errorf("RouteUnary unary call = (%q, %v), want (\"unary\", nil)", rep.Body, err)
	}
	if hc, _, done, err := rpctest.OpenStream(context.Background(), serveLocal, peer.OpNetDial, 0, nil, nil); err != nil {
		t.Errorf("RouteUnary stream call err = %v", err)
	} else {
		_ = hc.Close()
		<-done
	}
}

func TestLocalClientParentDirCheck(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		return
	}
	base, err := os.MkdirTemp("", "yp")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(base) })

	realDir := filepath.Join(base, "real")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	sockPath := filepath.Join(realDir, "yo.sock")
	ln, err := peer.ListenLocal(sockPath)
	if err != nil {
		t.Fatalf("ListenLocal: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = peer.ServeListener(ctx, ln, func(w *peer.Responder, _ *peer.Request) {
			w.OK(0, nil, []byte("pong"))
		}, time.Second)
	}()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		<-srvDone
	})

	rep, err := peer.NewLocalClient(sockPath).Call(ctx, peer.OpWoL, 0, nil, nil)
	if err != nil || string(rep.Body) != "pong" {
		t.Fatalf("Call(realDir) = (%q, %v), want (\"pong\", nil)", rep.Body, err)
	}

	linkDir := filepath.Join(base, "link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if _, err := peer.NewLocalClient(filepath.Join(linkDir, "yo.sock")).Call(ctx, peer.OpWoL, 0, nil, nil); err == nil {
		t.Error("Call(symlink parent dir) succeeded, want error")
	}
}
