package cpu_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"

	"github.com/Hojun-Cho/yo/internal/aan"
	"github.com/Hojun-Cho/yo/internal/cpu"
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

func TestClientValidation(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name string
		opts cpu.ClientOptions
	}{
		{"bad_session_name", cpu.ClientOptions{Session: "bad/name"}},
		{"space_session_name", cpu.ClientOptions{Session: "   "}},
	} {
		res, err := cpu.RunClient(context.Background(), tc.opts)
		if err == nil || res.ExitCode != 2 {
			t.Errorf("%s: RunClient = (%+v, %v), want (exit 2, error)", tc.name, res, err)
		}
	}
}

func TestRunClientAnonIOExitReconnectAndClose(t *testing.T) {
	t.Parallel()

	t.Run("io_and_exit_code", func(t *testing.T) {
		t.Parallel()
		var gotStdin bytes.Buffer
		var sawEOF atomic.Bool
		sockPath := startLocalCPUStream(t, func(w *peer.Responder, _ *peer.Request) {
			hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", encodeTestHandshakeResp(0, 0, 0, "anon-1")))
			if err != nil {
				return
			}
			defer hc.Close()

			ep := aan.New(aan.Config{})
			defer ep.Close()
			go func() {
				_, _ = ep.SendFrame(testFrameStdout, []byte("out-data"))
				_, _ = ep.SendFrame(testFrameStderr, []byte("err-data"))
			}()
			_ = ep.ServeResume(hc, 0, nil, nil, func(typ byte, payload []byte) aan.FrameAction {
				if typ == testFrameStdin {
					if len(payload) == 0 {
						sawEOF.Store(true)
						_, _ = ep.SendFrame(testFrameExit, []byte{0, 0, 0, 42})
						return aan.FrameContinue
					}
					gotStdin.Write(payload)
				}
				return aan.FrameContinue
			})
		})

		var stdout, stderr bytes.Buffer
		res, err := cpu.RunClient(context.Background(), cpu.ClientOptions{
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
		var dialN atomic.Int32
		sockPath := startLocalCPUStream(t, func(w *peer.Responder, r *peer.Request) {
			n := dialN.Add(1)
			if n == 1 {
				_ = ep.ServeFresh(nil, func(uint32) (net.Conn, uint32, func() error, error) {
					hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", encodeTestHandshakeResp(0, 0, 0, "inst-reconn")))
					if err != nil {
						return nil, 0, nil, err
					}
					go func() {
						_, _ = ep.SendFrame(testFrameStdout, []byte("part1-"))
						<-gotPart1
						_ = hc.Close()
					}()
					return hc, 0, nil, nil
				}, func(byte, []byte) aan.FrameAction { return aan.FrameContinue })
				return
			}
			clientAcked := binary.BigEndian.Uint32(r.Body[6:10])
			_ = ep.ServeResume(nil, clientAcked, nil, func(acked, baseMsg uint32) (net.Conn, error) {
				hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", encodeTestHandshakeResp(testRespResumed, acked, baseMsg, "inst-reconn")))
				if err != nil {
					return nil, err
				}
				go func() {
					_, _ = ep.SendFrame(testFrameStdout, []byte("part2"))
					_, _ = ep.SendFrame(testFrameExit, []byte{0, 0, 0, 0})
				}()
				return hc, nil
			}, func(byte, []byte) aan.FrameAction { return aan.FrameContinue })
		})

		w := newWatchWriter("part1-", sync.OnceFunc(func() { close(gotPart1) }))
		res, err := cpu.RunClient(context.Background(), cpu.ClientOptions{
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
		if dialN.Load() < 2 {
			t.Errorf("dial count = %d, want >= 2", dialN.Load())
		}
		if w.String() != "part1-part2" {
			t.Errorf("reconnected output = %q, want part1-part2", w.String())
		}
	})

	t.Run("anon_disconnect_does_not_reconnect", func(t *testing.T) {
		t.Parallel()
		var dialN atomic.Int32
		sockPath := startLocalCPUStream(t, func(w *peer.Responder, _ *peer.Request) {
			dialN.Add(1)
			if hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", encodeTestHandshakeResp(0, 0, 0, "anon-drop"))); err == nil {
				_ = hc.Close()
			}
		})

		res, err := cpu.RunClient(context.Background(), cpu.ClientOptions{
			SocketPath: sockPath,
			Peer:       "box",
			Stdin:      bytes.NewReader(nil),
			Stdout:     io.Discard,
			Stderr:     io.Discard,
		})
		if err == nil || res.ExitCode != 1 || res.Detached {
			t.Fatalf("anon drop RunClient = (%+v, %v), want (exit 1, detached=false, err)", res, err)
		}
		if dialN.Load() != 1 {
			t.Errorf("anon dial count = %d, want 1", dialN.Load())
		}
	})

	t.Run("anon_cancel_closes_conn", func(t *testing.T) {
		t.Parallel()
		ready := make(chan struct{})
		connClosed := make(chan struct{})
		sockPath := startLocalCPUStream(t, func(w *peer.Responder, _ *peer.Request) {
			hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", encodeTestHandshakeResp(0, 0, 0, "anon-close")))
			if err != nil {
				return
			}
			defer hc.Close()
			ep := aan.New(aan.Config{})
			defer ep.Close()
			go func() {
				_, _ = ep.SendFrame(testFrameStdout, []byte("ready"))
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
		res, err := cpu.RunClient(ctx, cpu.ClientOptions{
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

	t.Run("stdin_eio_half_closes", func(t *testing.T) {
		t.Parallel()
		var sawEOF atomic.Bool
		sockPath := startLocalCPUStream(t, func(w *peer.Responder, _ *peer.Request) {
			hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", encodeTestHandshakeResp(0, 0, 0, "anon-eio")))
			if err != nil {
				return
			}
			defer hc.Close()
			ep := aan.New(aan.Config{})
			defer ep.Close()
			_ = ep.ServeResume(hc, 0, nil, nil, func(typ byte, payload []byte) aan.FrameAction {
				if typ == testFrameStdin && len(payload) == 0 {
					sawEOF.Store(true)
					_, _ = ep.SendFrame(testFrameExit, []byte{0, 0, 0, 0})
				}
				return aan.FrameContinue
			})
		})

		inR, inW := io.Pipe()
		_ = inW.CloseWithError(syscall.EIO)
		res, err := cpu.RunClient(context.Background(), cpu.ClientOptions{
			SocketPath: sockPath,
			Peer:       "box",
			Cmd:        []string{"cat"},
			Stdin:      inR,
			Stdout:     io.Discard,
			Stderr:     io.Discard,
		})
		if err != nil || res.ExitCode != 0 || res.Detached {
			t.Fatalf("RunClient(stdin EIO) = (%+v, %v), want (exit 0, detached=false, nil)", res, err)
		}
		if !sawEOF.Load() {
			t.Error("stdin EIO did not half-close remote stdin")
		}
	})
}

func TestRunClientNamedCancelDetach(t *testing.T) {
	t.Parallel()
	ready := make(chan struct{})
	sockPath := startLocalCPUStream(t, func(w *peer.Responder, _ *peer.Request) {
		hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", encodeTestHandshakeResp(testRespPTY, 0, 0, "inst-det")))
		if err != nil {
			return
		}
		defer hc.Close()
		ep := aan.New(aan.Config{})
		defer ep.Close()
		go func() {
			_, _ = ep.SendFrame(testFrameStdout, []byte("ready"))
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
	res, err := cpu.RunClient(ctx, cpu.ClientOptions{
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
	var dialN atomic.Int32
	var mu sync.Mutex
	var reconnectBody []byte
	sockPath := startLocalCPUStream(t, func(w *peer.Responder, r *peer.Request) {
		n := dialN.Add(1)
		if n == 1 {
			if hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", encodeTestHandshakeResp(0, 0, 0, "inst-lost"))); err == nil {
				_ = hc.Close()
			}
			return
		}
		mu.Lock()
		reconnectBody = bytes.Clone(r.Body)
		mu.Unlock()
		w.Error(peer.StatusNotFound, "session killed")
	})

	res, err := cpu.RunClient(context.Background(), cpu.ClientOptions{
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
	body := reconnectBody
	mu.Unlock()
	if bytes.Contains(body, []byte("secret-spawn-arg")) {
		t.Errorf("reconnect C3 handshake leaked spawn-only fields: %q", body)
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
			_, _ = ep.SendFrame(testFrameStdout, []byte("data"))
		}()
		_ = ep.ServeFresh(nil, func(uint32) (net.Conn, uint32, func() error, error) {
			var err error
			hc, err = w.AcceptStream(peer.PackStreamMeta("box", "linux", encodeTestHandshakeResp(0, 0, 0, "inst-epipe")))
			if err != nil {
				return nil, 0, nil, err
			}
			return hc, 0, nil, nil
		}, func(byte, []byte) aan.FrameAction { return aan.FrameContinue })
	})

	res, err := cpu.RunClient(context.Background(), cpu.ClientOptions{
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

func TestRunClientUnblocksDeadlineStdinOnExit(t *testing.T) {
	t.Parallel()
	sockPath := startLocalCPUStream(t, func(w *peer.Responder, _ *peer.Request) {
		hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", encodeTestHandshakeResp(0, 0, 0, "anon-dl")))
		if err != nil {
			return
		}
		defer hc.Close()
		ep := aan.New(aan.Config{})
		defer ep.Close()
		go func() {
			_, _ = ep.SendFrame(testFrameStdout, []byte("ok"))
			_, _ = ep.SendFrame(testFrameExit, []byte{0, 0, 0, 0})
		}()
		_ = ep.ServeResume(hc, 0, nil, nil, func(byte, []byte) aan.FrameAction { return aan.FrameContinue })
	})

	inR, inW := net.Pipe()
	defer inR.Close()
	defer inW.Close()

	var stdout bytes.Buffer
	res, err := cpu.RunClient(context.Background(), cpu.ClientOptions{
		SocketPath: sockPath,
		Peer:       "box",
		Cmd:        []string{"echo", "ok"},
		Stdin:      inR,
		Stdout:     &stdout,
		Stderr:     io.Discard,
	})
	if err != nil || res.ExitCode != 0 || stdout.String() != "ok" {
		t.Fatalf("RunClient = (%+v, %v, stdout=%q), want (exit 0, nil, ok)", res, err, stdout.String())
	}

	writeErr := make(chan error, 1)
	go func() {
		_, werr := inW.Write([]byte("post-exit"))
		writeErr <- werr
	}()
	var got [9]byte
	if _, err := io.ReadFull(inR, got[:]); err != nil || string(got[:]) != "post-exit" {
		t.Errorf("inR after RunClient exit = (%q, %v), want (\"post-exit\", nil) (no leaked stdin reader)", got[:], err)
	}
	if err := <-writeErr; err != nil {
		t.Fatal(err)
	}
}
