package peer

import (
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type inMemAddr struct{}

func (inMemAddr) Network() string { return "pipe" }
func (inMemAddr) String() string  { return "pipe" }

type inMemListener struct {
	ch        chan net.Conn
	closed    chan struct{}
	closeOnce sync.Once
}

func newInMemListener() *inMemListener {
	return &inMemListener{
		ch:     make(chan net.Conn, 8),
		closed: make(chan struct{}),
	}
}

func (l *inMemListener) Dial(ctx context.Context, _, _ string) (net.Conn, error) {
	c1, c2 := net.Pipe()
	select {
	case l.ch <- c2:
		return c1, nil
	case <-l.closed:
		_ = c1.Close()
		_ = c2.Close()
		return nil, net.ErrClosed
	case <-ctx.Done():
		_ = c1.Close()
		_ = c2.Close()
		return nil, ctx.Err()
	}
}

func (l *inMemListener) Accept() (net.Conn, error) {
	select {
	case c := <-l.ch:
		return c, nil
	case <-l.closed:
		return nil, net.ErrClosed
	}
}

func (l *inMemListener) Close() error {
	l.closeOnce.Do(func() {
		close(l.closed)
		for {
			select {
			case c := <-l.ch:
				_ = c.Close()
			default:
				return
			}
		}
	})
	return nil
}

func (l *inMemListener) Addr() net.Addr { return inMemAddr{} }

func TestHeadCodec(t *testing.T) {
	t.Parallel()

	var hdr [HeadSize]byte
	encodeHead(&hdr, uint8(OpWoL), FlagStream|FlagWrite, 123, 456789)
	code, flags, metaLen, bodyLen, ok := decodeHead(hdr)
	if !ok || code != uint8(OpWoL) || flags != FlagStream|FlagWrite || metaLen != 123 || bodyLen != 456789 {
		t.Fatalf("decodeHead = (%d, %x, %d, %d, %v)", code, flags, metaLen, bodyLen, ok)
	}

	badMagic := hdr
	badMagic[0] = 'X'
	if _, _, _, _, ok := decodeHead(badMagic); ok {
		t.Error("decodeHead accepted bad magic")
	}
	tooBigMeta := hdr
	binary.BigEndian.PutUint16(tooBigMeta[4:6], MaxMetaBytes+1)
	if _, _, metaLen, _, ok := decodeHead(tooBigMeta); !ok || metaLen != MaxMetaBytes+1 {
		t.Errorf("decodeHead(oversized meta) = (metaLen=%d, ok=%v), want (%d, true)", metaLen, ok, MaxMetaBytes+1)
	}
}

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

	t.Run("cancels_on_client_eof_and_resumes_on_unpause", func(t *testing.T) {
		t.Parallel()
		var gate StreamGate
		t.Cleanup(gate.Close)
		gate.SetPaused(true)

		c1, s1 := net.Pipe()
		inWait := make(chan struct{})
		waitRes := make(chan bool, 1)
		done1 := make(chan struct{})
		go func() {
			defer close(done1)
			ServeConn(context.Background(), s1, func(w *Responder, _ *Request) {
				close(inWait)
				waitRes <- w.waitGate(&gate)
			}, 5*time.Second)
		}()
		var hdr [HeadSize]byte
		encodeHead(&hdr, uint8(OpCPU), FlagStream|FlagResume, 0, 0)
		_, _ = c1.Write(hdr[:])
		<-inWait
		_ = c1.Close()
		if got := <-waitRes; got {
			t.Errorf("waitGate on client EOF = true, want false")
		}
		<-done1

		ln := newInMemListener()
		ctx, cancel := context.WithCancel(context.Background())
		srvDone := make(chan error, 1)
		inWait2 := make(chan struct{})
		go func() {
			srvDone <- ServeListener(ctx, ln, func(w *Responder, _ *Request) {
				close(inWait2)
				if !w.waitGate(&gate) {
					w.Error(StatusUnavailable, "node is paused")
					return
				}
				hc, err := w.AcceptStream(nil)
				if err != nil {
					return
				}
				defer hc.Close()
				_, _ = hc.Write([]byte("ok"))
			}, 5*time.Second)
		}()

		openDone := make(chan struct{})
		var streamErr error
		var gotBody []byte
		go func() {
			defer close(openDone)
			hc, _, err := OpenStream(ctx, ln.Dial, "pipe", "test", OpCPU, FlagResume, nil, nil, 5*time.Second)
			if err != nil {
				streamErr = err
				return
			}
			defer hc.Close()
			gotBody, streamErr = io.ReadAll(hc)
		}()
		<-inWait2
		gate.SetPaused(false)
		<-openDone
		if streamErr != nil || string(gotBody) != "ok" {
			t.Errorf("waitGate unpause stream = (%q, %v), want (\"ok\", nil)", gotBody, streamErr)
		}
		cancel()
		<-srvDone
	})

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
