package peer

import (
	"context"
	"errors"
	"io"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func TestWireRawHeadEdgeCases(t *testing.T) {
	t.Parallel()

	t.Run("oversized_request_headers", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name    string
			metaLen uint16
			bodyLen uint32
		}{
			{"oversized_meta", MaxMetaBytes + 1, 0},
			{"oversized_body", 0, MaxBodyBytes + 1},
		} {
			c1, c2 := net.Pipe()
			done := make(chan struct{})
			go func() {
				defer close(done)
				ServeConn(context.Background(), c2, func(w *Responder, _ *Request) {
					t.Errorf("%s: handler invoked for oversized request", tc.name)
				}, 5*time.Second)
			}()
			var hdr [HeadSize]byte
			encodeHead(&hdr, uint8(OpWoL), 0, tc.metaLen, tc.bodyLen)
			_, _ = c1.Write(hdr[:])
			var rhdr [HeadSize]byte
			if _, err := io.ReadFull(c1, rhdr[:]); err != nil {
				_ = c1.Close()
				<-done
				t.Errorf("%s: read reply head: %v", tc.name, err)
				continue
			}
			code, _, _, _, ok := decodeHead(rhdr)
			if !ok || Status(code) != StatusTooLarge {
				t.Errorf("%s: reply = (%d, ok=%v), want StatusTooLarge", tc.name, code, ok)
			}
			_ = c1.Close()
			<-done
		}
	})

	t.Run("accept_stream_canceled_ctx_writes_no_reply", func(t *testing.T) {
		t.Parallel()
		c1, c2 := net.Pipe()
		ctx, cancel := context.WithCancel(context.Background())
		inHandler := make(chan struct{})
		proceed := make(chan struct{})
		var acceptErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			ServeConn(ctx, c2, func(w *Responder, _ *Request) {
				close(inHandler)
				<-proceed
				_, acceptErr = w.AcceptStream(nil)
			}, 5*time.Second)
		}()

		var hdr [HeadSize]byte
		encodeHead(&hdr, uint8(OpCPU), FlagStream, 0, 0)
		_, _ = c1.Write(hdr[:])
		<-inHandler
		cancel()
		close(proceed)

		reply, _ := io.ReadAll(c1)
		_ = c1.Close()
		<-done
		if !errors.Is(acceptErr, context.Canceled) {
			t.Errorf("AcceptStream err = %v, want context.Canceled", acceptErr)
		}
		if len(reply) != 0 {
			t.Errorf("ServeConn wrote %d bytes after canceled AcceptStream, want 0", len(reply))
		}
	})

	t.Run("open_stream_truncated_error_meta", func(t *testing.T) {
		t.Parallel()
		c1, c2 := net.Pipe()
		go func() {
			defer c2.Close()
			var req [HeadSize]byte
			_, _ = io.ReadFull(c2, req[:])
			var hdr [HeadSize]byte
			encodeHead(&hdr, uint8(StatusInternal), 0, 4, 5)
			_, _ = c2.Write(hdr[:])
			_, _ = c2.Write([]byte("ab"))
		}()
		_, _, err := OpenStream(context.Background(), func(context.Context, string, string) (net.Conn, error) {
			return c1, nil
		}, "pipe", "test", OpCPU, 0, nil, nil, 5*time.Second)
		re, ok := errors.AsType[*RPCError](err)
		if !ok || re.Status != StatusInternal || re.Msg != "" {
			t.Errorf("OpenStream truncated meta err = %#v, want StatusInternal with empty msg", err)
		}
	})
}

type fatalAfterOneListener struct {
	conn     net.Conn
	accepted chan struct{}
	err      error
	step     atomic.Int32
}

func (l *fatalAfterOneListener) Accept() (net.Conn, error) {
	if l.step.Add(1) == 1 {
		return l.conn, nil
	}
	<-l.accepted
	return nil, l.err
}

func (l *fatalAfterOneListener) Close() error { return nil }
func (l *fatalAfterOneListener) Addr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1), Port: 1}
}

func TestServeListenerFatalAcceptCancelsHandlers(t *testing.T) {
	t.Parallel()

	c1, c2 := net.Pipe()
	defer c1.Close()
	wantErr := errors.New("listener broken")
	ln := &fatalAfterOneListener{
		conn:     c2,
		accepted: make(chan struct{}),
		err:      wantErr,
	}

	handlerCtxCanceled := make(chan struct{})
	srvErr := make(chan error, 1)
	go func() {
		srvErr <- ServeListener(context.Background(), ln, func(w *Responder, r *Request) {
			close(ln.accepted)
			<-r.Context().Done()
			close(handlerCtxCanceled)
		}, 5*time.Second)
	}()

	var hdr [HeadSize]byte
	encodeHead(&hdr, uint8(OpWoL), 0, 0, 0)
	_, _ = c1.Write(hdr[:])

	<-handlerCtxCanceled
	if err := <-srvErr; !errors.Is(err, wantErr) {
		t.Errorf("ServeListener err = %v, want %v", err, wantErr)
	}
}

func TestResponderWaitGate(t *testing.T) {
	t.Parallel()

	t.Run("survives_past_read_header_timeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var gate StreamGate
			defer gate.Close()
			gate.SetPaused(true)

			c1, s1 := net.Pipe()
			defer c1.Close()
			inWait := make(chan struct{})
			srvDone := make(chan struct{})
			go func() {
				defer close(srvDone)
				ServeConn(context.Background(), s1, func(w *Responder, _ *Request) {
					close(inWait)
					if !w.waitGate(&gate) {
						w.Error(StatusUnavailable, "node is paused")
						return
					}
					hc, err := w.AcceptStream(nil)
					if err != nil {
						return
					}
					defer hc.Close()
					_, _ = hc.Write([]byte("resumed"))
				}, 100*time.Millisecond)
			}()

			var hdr [HeadSize]byte
			encodeHead(&hdr, uint8(OpCPU), FlagStream|FlagResume, 0, 0)
			if _, err := c1.Write(hdr[:]); err != nil {
				t.Fatalf("write head: %v", err)
			}
			<-inWait
			synctest.Wait()

			time.Sleep(300 * time.Millisecond)
			synctest.Wait()

			gate.SetPaused(false)
			var repHdr [HeadSize]byte
			if _, err := io.ReadFull(c1, repHdr[:]); err != nil {
				t.Fatalf("read reply head: %v", err)
			}
			code, flags, _, _, ok := decodeHead(repHdr)
			if !ok || Status(code) != StatusOK || flags&FlagStream == 0 {
				t.Fatalf("reply head = (code=%d flags=%#x ok=%v), want StatusOK|FlagStream", code, flags, ok)
			}
			body, err := io.ReadAll(c1)
			if err != nil || string(body) != "resumed" {
				t.Errorf("stream body = (%q, %v), want (\"resumed\", nil)", body, err)
			}
			<-srvDone
		})
	})
}
