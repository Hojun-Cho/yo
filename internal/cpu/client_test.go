package cpu

import (
	"bytes"
	"context"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/Hojun-Cho/yo/internal/aan"
	"github.com/Hojun-Cho/yo/internal/peer"
)

type watchWriter struct {
	mu      sync.Mutex
	buf     bytes.Buffer
	substr  string
	onMatch func()
}

func newWatchWriter(substr string, onMatch func()) *watchWriter {
	return &watchWriter{substr: substr, onMatch: onMatch}
}

func (w *watchWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	_, _ = w.buf.Write(p)
	matched := w.onMatch != nil && (w.substr == "" || strings.Contains(w.buf.String(), w.substr))
	w.mu.Unlock()
	if matched {
		w.onMatch()
	}
	return len(p), nil
}

func (w *watchWriter) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.buf.String()
}

func TestRunClientAnonIOExitReconnectAndClose(t *testing.T) {
	t.Parallel()

	t.Run("io_and_exit_code", func(t *testing.T) {
		t.Parallel()
		var gotStdin bytes.Buffer
		var sawEOF atomic.Bool
		sockPath := startLocalCPUStream(t, func(w *peer.Responder, _ *peer.Request) {
			hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", mustEncodeHSResp(t, cpuHandshakeResp{InstID: "anon-1"})))
			if err != nil {
				return
			}
			defer hc.Close()

			ep := aan.New(aan.Config{})
			defer ep.Close()
			go func() {
				_, _ = ep.SendFrame(cpuFrameStdout, []byte("out-data"))
				_, _ = ep.SendFrame(cpuFrameStderr, []byte("err-data"))
			}()
			_ = ep.ServeResume(hc, 0, nil, nil, func(typ byte, payload []byte) aan.FrameAction {
				if typ == cpuFrameStdin {
					if len(payload) == 0 {
						sawEOF.Store(true)
						_, _ = ep.SendFrame(cpuFrameExit, encodeExit(42))
						return aan.FrameContinue
					}
					gotStdin.Write(payload)
				}
				return aan.FrameContinue
			})
		})

		var stdout, stderr bytes.Buffer
		res, err := RunClient(context.Background(), ClientOptions{
			SocketPath: sockPath,
			Peer:       "box",
			Cmd:        []string{"cat"},
			Stdin:      strings.NewReader("hello-stdin"),
			Stdout:     &stdout,
			Stderr:     &stderr,
		})
		if err != nil || res.ExitCode != 42 || res.Detached {
			t.Fatalf("RunClient = (%+v, %v), want (exit 42, detached=false, nil)", res, err)
		}
		if stdout.String() != "out-data" || stderr.String() != "err-data" {
			t.Errorf("stdout=%q stderr=%q", stdout.String(), stderr.String())
		}
		if gotStdin.String() != "hello-stdin" || !sawEOF.Load() {
			t.Errorf("stdin=%q sawEOF=%v", gotStdin.String(), sawEOF.Load())
		}
	})

	t.Run("named_reconnect_resume", func(t *testing.T) {
		t.Parallel()
		ep := aan.New(aan.Config{DropUnattached: true})
		defer ep.Close()

		gotPart1 := make(chan struct{})
		var resumed atomic.Bool
		sockPath := startLocalCPUStream(t, func(w *peer.Responder, r *peer.Request) {
			hs, err := decodeHandshakeReq(r.Body)
			if err != nil {
				w.Error(peer.StatusBadRequest, err.Error())
				return
			}
			if !resumed.Swap(true) {
				_ = ep.ServeFresh(nil, func(uint32) (net.Conn, uint32, func() error, error) {
					hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", mustEncodeHSResp(t, cpuHandshakeResp{InstID: "inst-reconn"})))
					if err != nil {
						return nil, 0, nil, err
					}
					go func() {
						_, _ = ep.SendFrame(cpuFrameStdout, []byte("part1-"))
						<-gotPart1
						_ = hc.Close()
					}()
					return hc, 0, nil, nil
				}, func(byte, []byte) aan.FrameAction { return aan.FrameContinue })
				return
			}
			_ = ep.ServeResume(nil, hs.Acked, nil, func(acked, baseMsg uint32) (net.Conn, error) {
				hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", mustEncodeHSResp(t, cpuHandshakeResp{
					Resumed: true,
					Acked:   acked,
					BaseMsg: baseMsg,
					InstID:  "inst-reconn",
				})))
				if err != nil {
					return nil, err
				}
				go func() {
					_, _ = ep.SendFrame(cpuFrameStdout, []byte("part2"))
					_, _ = ep.SendFrame(cpuFrameExit, encodeExit(0))
				}()
				return hc, nil
			}, func(byte, []byte) aan.FrameAction { return aan.FrameContinue })
		})

		w := newWatchWriter("part1-", sync.OnceFunc(func() { close(gotPart1) }))
		res, err := RunClient(context.Background(), ClientOptions{
			SocketPath: sockPath,
			Peer:       "box",
			Session:    "reconn",
			Stdin:      bytes.NewReader(nil),
			Stdout:     w,
			Stderr:     io.Discard,
		})
		if err != nil || res.ExitCode != 0 || res.Detached {
			t.Fatalf("reconnect RunClient = (%+v, %v), want (exit 0, detached=false, nil)", res, err)
		}
		if w.String() != "part1-part2" {
			t.Errorf("reconnected output = %q, want part1-part2", w.String())
		}
	})

	t.Run("anon_disconnect_does_not_reconnect", func(t *testing.T) {
		t.Parallel()
		var dialed atomic.Bool
		sockPath := startLocalCPUStream(t, func(w *peer.Responder, _ *peer.Request) {
			if dialed.Swap(true) {
				t.Error("anonymous session unexpectedly reconnected")
			}
			if hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", mustEncodeHSResp(t, cpuHandshakeResp{InstID: "anon-drop"}))); err == nil {
				_ = hc.Close()
			}
		})

		res, err := RunClient(context.Background(), ClientOptions{
			SocketPath: sockPath,
			Peer:       "box",
			Stdin:      bytes.NewReader(nil),
			Stdout:     io.Discard,
			Stderr:     io.Discard,
		})
		if err == nil || res.ExitCode != 1 || res.Detached {
			t.Fatalf("anon drop RunClient = (%+v, %v), want (exit 1, detached=false, err)", res, err)
		}
	})

	t.Run("anon_cancel_closes_conn", func(t *testing.T) {
		t.Parallel()
		ready := make(chan struct{})
		connClosed := make(chan struct{})
		sockPath := startLocalCPUStream(t, func(w *peer.Responder, _ *peer.Request) {
			hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", mustEncodeHSResp(t, cpuHandshakeResp{InstID: "anon-close"})))
			if err != nil {
				return
			}
			defer hc.Close()
			ep := aan.New(aan.Config{})
			defer ep.Close()
			go func() {
				_, _ = ep.SendFrame(cpuFrameStdout, []byte("ready"))
			}()
			_ = ep.ServeResume(hc, 0, nil, nil, func(byte, []byte) aan.FrameAction { return aan.FrameContinue })
			close(connClosed)
		})

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		out := newWatchWriter("ready", sync.OnceFunc(func() { close(ready) }))
		go func() {
			<-ready
			cancel()
		}()
		res, err := RunClient(ctx, ClientOptions{
			SocketPath: sockPath,
			Peer:       "box",
			Stdin:      bytes.NewReader(nil),
			Stdout:     out,
			Stderr:     io.Discard,
		})
		if err == nil || res.ExitCode != 130 || res.Detached {
			t.Fatalf("anon cancel RunClient = (%+v, %v), want (exit 130, detached=false, err)", res, err)
		}
		<-connClosed
	})
}

func TestRunClientNamedCancelDetach(t *testing.T) {
	t.Parallel()
	ready := make(chan struct{})
	sockPath := startLocalCPUStream(t, func(w *peer.Responder, _ *peer.Request) {
		hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", mustEncodeHSResp(t, cpuHandshakeResp{PTY: true, InstID: "inst-det"})))
		if err != nil {
			return
		}
		defer hc.Close()
		ep := aan.New(aan.Config{})
		defer ep.Close()
		go func() {
			_, _ = ep.SendFrame(cpuFrameStdout, []byte("ready"))
		}()
		_ = ep.ServeResume(hc, 0, nil, nil, func(byte, []byte) aan.FrameAction { return aan.FrameContinue })
	})
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	out := newWatchWriter("", sync.OnceFunc(func() { close(ready) }))
	go func() {
		<-ready
		cancel()
	}()
	res, err := RunClient(ctx, ClientOptions{
		SocketPath: sockPath,
		Peer:       "box",
		Session:    "det",
		Stdin:      bytes.NewReader(nil),
		Stdout:     out,
		Stderr:     io.Discard,
	})
	if err != nil || res.ExitCode != 130 || !res.Detached {
		t.Fatalf("cancel detach RunClient = (%+v, %v), want (exit 130, detached=true, nil)", res, err)
	}
}

func TestRunClientReconnectAndSessionLost(t *testing.T) {
	t.Parallel()
	var dialed atomic.Bool
	var mu sync.Mutex
	var reconnectHS cpuHandshake
	var reconnectErr error
	sockPath := startLocalCPUStream(t, func(w *peer.Responder, r *peer.Request) {
		if !dialed.Swap(true) {
			if hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", mustEncodeHSResp(t, cpuHandshakeResp{InstID: "inst-lost"}))); err == nil {
				_ = hc.Close()
			}
			return
		}
		mu.Lock()
		reconnectHS, reconnectErr = decodeHandshakeReq(r.Body)
		mu.Unlock()
		w.Error(peer.StatusNotFound, "session killed")
	})

	res, err := RunClient(context.Background(), ClientOptions{
		SocketPath: sockPath,
		Peer:       "box",
		Session:    "lost-test",
		Cmd:        []string{"echo", "secret-spawn-arg"},
		Stdin:      bytes.NewReader(nil),
		Stdout:     io.Discard,
		Stderr:     io.Discard,
	})
	if err == nil || res.ExitCode != 1 {
		t.Fatalf("RunClient(session lost) = (%+v, %v), want (exit 1, err)", res, err)
	}
	if res.Detached {
		t.Error("detached = true on hsErrNotFound, want false")
	}
	mu.Lock()
	hs, decErr := reconnectHS, reconnectErr
	mu.Unlock()
	if decErr != nil {
		t.Fatalf("decode reconnect handshake: %v", decErr)
	}
	if len(hs.Cmd) != 0 {
		t.Errorf("reconnect handshake leaked Cmd = %v, want empty", hs.Cmd)
	}
}

type brokenPipeWriter struct{}

func (brokenPipeWriter) Write([]byte) (int, error) { return 0, syscall.EPIPE }

func TestRunClientBrokenPipeExitCode(t *testing.T) {
	t.Parallel()
	sockPath := startLocalCPUStream(t, func(w *peer.Responder, _ *peer.Request) {
		ep := aan.New(aan.Config{})
		defer ep.Close()
		var hc net.Conn
		defer func() {
			if hc != nil {
				_ = hc.Close()
			}
		}()
		go func() {
			_, _ = ep.SendFrame(cpuFrameStdout, []byte("data"))
		}()
		_ = ep.ServeFresh(nil, func(uint32) (net.Conn, uint32, func() error, error) {
			var err error
			hc, err = w.AcceptStream(peer.PackStreamMeta("box", "linux", mustEncodeHSResp(t, cpuHandshakeResp{InstID: "inst-epipe"})))
			if err != nil {
				return nil, 0, nil, err
			}
			return hc, 0, nil, nil
		}, func(byte, []byte) aan.FrameAction { return aan.FrameContinue })
	})

	res, err := RunClient(context.Background(), ClientOptions{
		SocketPath: sockPath,
		Peer:       "box",
		Cmd:        []string{"seq", "100"},
		Stdin:      bytes.NewReader(nil),
		Stdout:     brokenPipeWriter{},
		Stderr:     io.Discard,
	})
	if err == nil || res.ExitCode != 141 {
		t.Fatalf("RunClient(EPIPE) = (%+v, %v), want (exit 141, non-nil err)", res, err)
	}
}
