package peer_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/sys"
)

func TestSpliceHalfClose(t *testing.T) {
	t.Parallel()

	a1, a2 := rpctest.HalfClosePipe()
	b1, b2 := rpctest.HalfClosePipe()
	spliced := make(chan struct{})
	go func() {
		defer close(spliced)
		peer.SpliceHalfClose(a2, b1)
	}()

	gotB := make(chan []byte, 1)
	go func() {
		data, _ := io.ReadAll(b2)
		gotB <- data
	}()
	_, _ = a1.Write([]byte("ping-forward"))
	sys.CloseWrite(a1)
	if got := <-gotB; string(got) != "ping-forward" {
		t.Errorf("forward splice = %q, want ping-forward", got)
	}

	_, _ = b2.Write([]byte("pong-back"))
	sys.CloseWrite(b2)
	back, err := io.ReadAll(a1)
	if err != nil || string(back) != "pong-back" {
		t.Errorf("reverse splice = (%q, %v), want pong-back", back, err)
	}
	_ = a1.Close()
	_ = b2.Close()
	<-spliced
}

func TestSpliceHalfCloseBoundedDrain(t *testing.T) {
	t.Parallel()

	t.Run("closewrite_to_pipe", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			a1, a2 := rpctest.HalfClosePipe()
			b1, b2 := net.Pipe()
			defer a1.Close()
			defer b2.Close()

			done := make(chan struct{})
			go func() {
				defer close(done)
				peer.SpliceHalfClose(a2, b1)
			}()

			sys.CloseWrite(a1)
			synctest.Wait()

			writerDone := make(chan struct{})
			go func() {
				defer close(writerDone)
				for range 3 {
					time.Sleep(time.Second)
					_, _ = b2.Write([]byte("x"))
				}
			}()
			buf := make([]byte, 3)
			if _, err := io.ReadFull(a1, buf); err != nil {
				t.Fatalf("active reverse drain failed: %v", err)
			}
			<-writerDone
			synctest.Wait()
			select {
			case <-done:
				t.Fatal("SpliceHalfClose exited before idle drain deadline")
			default:
			}

			time.Sleep(2 * time.Second)
			synctest.Wait()
			select {
			case <-done:
			default:
				t.Fatal("SpliceHalfClose hung past idle drain deadline")
			}
		})
	})

	t.Run("pipe_close_to_closewrite", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			a1, a2 := rpctest.HalfClosePipe()
			b1, b2 := net.Pipe()
			defer a1.Close()

			done := make(chan struct{})
			go func() {
				defer close(done)
				peer.SpliceHalfClose(a2, b1)
			}()

			_ = b2.Close()
			var eofBuf [1]byte
			if n, err := a1.Read(eofBuf[:]); n != 0 || !errors.Is(err, io.EOF) {
				t.Fatalf("a1.Read after b2.Close = (%d, %v), want (0, EOF)", n, err)
			}
			synctest.Wait()
			select {
			case <-done:
				t.Fatal("SpliceHalfClose exited before idle drain deadline")
			default:
			}

			time.Sleep(2 * time.Second)
			synctest.Wait()
			select {
			case <-done:
			default:
				t.Fatal("SpliceHalfClose hung when pipe closed toward CloseWrite peer")
			}
		})
	})
}

type errReadConn struct {
	net.Conn
	err error
}

func (c errReadConn) Read([]byte) (int, error) { return 0, c.err }

func TestSpliceHalfCloseErrorReturnsImmediately(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		a1, a2 := net.Pipe()
		b1, b2 := net.Pipe()
		defer a1.Close()
		defer b2.Close()

		done := make(chan struct{})
		go func() {
			defer close(done)
			peer.SpliceHalfClose(errReadConn{Conn: a2, err: errors.New("reset")}, b1)
		}()

		synctest.Wait()
		select {
		case <-done:
		default:
			t.Fatal("SpliceHalfClose stalled on read error instead of unblocking immediately")
		}
	})
}

func TestProxyCall(t *testing.T) {
	t.Parallel()

	upstream := rpctest.NewPipeListener()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- peer.ServeListener(ctx, upstream, func(w *peer.Responder, r *peer.Request) {
			if string(r.Body) == "bad" {
				w.Error(peer.StatusNotFound, "missing")
				return
			}
			w.OK(peer.FlagWrite, []byte("um"), bytes.ToUpper(r.Body))
		}, 5*time.Second)
	}()
	defer func() {
		cancel()
		<-srvDone
	}()

	proxyH := func(w *peer.Responder, r *peer.Request) {
		peer.ProxyCall(w, r, upstream.Dial, "box:9419", peer.OpWoL, 0, nil, r.Body, 5*time.Second)
	}
	rep, err := rpctest.Do(proxyH, peer.OpWoL, 0, nil, []byte("hello"))
	if err != nil || string(rep.Body) != "HELLO" || rep.Flags != peer.FlagWrite {
		t.Errorf("ProxyCall = (%+v, %v)", rep, err)
	}
	_, err = rpctest.Do(proxyH, peer.OpWoL, 0, nil, []byte("bad"))
	if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusNotFound {
		t.Errorf("ProxyCall permanent error = %v, want StatusNotFound", err)
	}
}

func TestProxyPeerStream(t *testing.T) {
	t.Parallel()

	upstream := rpctest.NewPipeListener()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- peer.ServeListener(ctx, upstream, func(w *peer.Responder, r *peer.Request) {
			switch r.Op {
			case peer.OpCPU:
				conn, err := w.AcceptStream(peer.PackStreamMeta("spoof", "linux", []byte("cpu-hs")))
				if err != nil {
					return
				}
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			case peer.OpNetDial:
				conn, err := w.AcceptStream(nil)
				if err != nil {
					return
				}
				_ = conn.Close()
			}
		}, 5*time.Second)
	}()
	defer func() {
		cancel()
		<-srvDone
	}()

	var gate peer.StreamGate
	streamProxy := func(w *peer.Responder, r *peer.Request) {
		peer.ProxyPeerStream(w, r, upstream.Dial, &gate, "box:9419", peer.OpCPU, 0, nil, nil, "box")
	}
	conn, head, done, err := rpctest.OpenStream(context.Background(), streamProxy, peer.OpCPU, 0, nil, nil)
	if err != nil {
		t.Fatalf("ProxyPeerStream: %v", err)
	}
	if head.Peer != "box" || head.PeerOS != "linux" || string(head.Extra) != "cpu-hs" {
		t.Errorf("proxied stream meta mismatch: %q %q extra=%q", head.Peer, head.PeerOS, head.Extra)
	}
	_, _ = conn.Write([]byte("proxy-data"))
	sys.CloseWrite(conn)
	got, _ := io.ReadAll(conn)
	_ = conn.Close()
	<-done
	if string(got) != "proxy-data" {
		t.Errorf("proxied echo = %q", got)
	}

	noOSProxy := func(w *peer.Responder, r *peer.Request) {
		peer.ProxyPeerStream(w, r, upstream.Dial, &gate, "box:9419", peer.OpNetDial, 0, nil, nil, "box")
	}
	noOSConn, noOSHead, noOSDone, err := rpctest.OpenStream(context.Background(), noOSProxy, peer.OpNetDial, 0, nil, nil)
	if err != nil {
		t.Fatalf("ProxyPeerStream(no OS): %v", err)
	}
	if noOSHead.Peer != "box" || noOSHead.PeerOS != "" {
		t.Errorf("ProxyPeerStream(no OS) meta = (%q, %q), want (box, \"\")", noOSHead.Peer, noOSHead.PeerOS)
	}
	_ = noOSConn.Close()
	<-noOSDone

	gate.SetPaused(true)
	var dialHits atomic.Int32
	pausedProxy := func(w *peer.Responder, r *peer.Request) {
		peer.ProxyPeerStream(w, r, func(ctx context.Context, netw, addr string) (net.Conn, error) {
			dialHits.Add(1)
			return upstream.Dial(ctx, netw, addr)
		}, &gate, "box:9419", peer.OpCPU, 0, nil, nil, "box")
	}
	_, _, _, err = rpctest.OpenStream(context.Background(), pausedProxy, peer.OpCPU, 0, nil, nil)
	if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusUnavailable {
		t.Errorf("paused ProxyPeerStream err = %v, want StatusUnavailable", err)
	}
	if dialHits.Load() != 0 {
		t.Errorf("paused ProxyPeerStream dialed upstream %d times, want 0", dialHits.Load())
	}

	gate.SetPaused(false)
	if _, err := rpctest.Do(pausedProxy, peer.OpCPU, 0, nil, nil); err == nil {
		t.Fatal("non-stream ProxyPeerStream succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
		t.Errorf("non-stream ProxyPeerStream err = %v, want StatusBadRequest", err)
	}
	if dialHits.Load() != 0 {
		t.Errorf("non-stream ProxyPeerStream dialed upstream %d times, want 0", dialHits.Load())
	}
}

func TestProxyPeerStreamMidDialPause(t *testing.T) {
	t.Parallel()

	var gate peer.StreamGate
	dialing := make(chan struct{})
	release := make(chan struct{})
	proxyH := func(w *peer.Responder, r *peer.Request) {
		peer.ProxyPeerStream(w, r, func(ctx context.Context, _, _ string) (net.Conn, error) {
			close(dialing)
			<-ctx.Done()
			<-release
			return nil, ctx.Err()
		}, &gate, "box:9419", peer.OpCPU, 0, nil, nil, "box")
	}

	errCh := make(chan error, 1)
	go func() {
		_, _, _, err := rpctest.OpenStream(context.Background(), proxyH, peer.OpCPU, 0, nil, nil)
		errCh <- err
	}()
	<-dialing
	gate.SetPaused(true)
	gate.SetPaused(false)
	close(release)

	err := <-errCh
	if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusUnavailable {
		t.Errorf("mid-dial pause+resume err = %v, want StatusUnavailable", err)
	}
}
