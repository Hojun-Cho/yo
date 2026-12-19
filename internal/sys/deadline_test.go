package sys_test

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Hojun-Cho/yo/internal/sys"
)

func TestIODeadlineThrottle(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var calls []time.Time
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()

		d := sys.IODeadline{
			Set: func(dl time.Time) error {
				calls = append(calls, dl)
				return nil
			},
			Timeout: 4 * time.Second,
			Ctx:     ctx,
		}
		t0 := time.Now()
		_ = d.Arm()
		if len(calls) != 1 || !calls[0].Equal(t0.Add(4*time.Second)) {
			t.Fatalf("first Arm calls = %v, want [%v]", calls, t0.Add(4*time.Second))
		}

		time.Sleep(2 * time.Second)
		_ = d.Arm()
		if len(calls) != 2 || !calls[1].Equal(t0.Add(5*time.Second)) {
			t.Fatalf("clamped Arm calls = %v, want second = %v", calls, t0.Add(5*time.Second))
		}

		time.Sleep(time.Second)
		_ = d.Arm()
		if len(calls) != 2 {
			t.Fatalf("equal clamped deadline re-armed: %d calls", len(calls))
		}

		d.Clear()
		if len(calls) != 3 || !calls[2].IsZero() {
			t.Fatalf("Clear calls = %v, want zero time", calls)
		}
		d.Clear()
		if len(calls) != 3 {
			t.Fatalf("second Clear called Set again: %d", len(calls))
		}
	})
}

func TestIODeadlineCtxOnly(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var sets int
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()

		d := sys.IODeadline{
			Set: func(dl time.Time) error {
				sets++
				return nil
			},
			Ctx: ctx,
		}
		_ = d.Arm()
		_ = d.Arm()
		if sets != 1 {
			t.Fatalf("ctx-only Arm set %d times, want 1", sets)
		}
		d.Clear()
		if sets != 2 {
			t.Fatalf("Clear set %d times, want 2", sets)
		}

		var errCalls int
		failErr := errors.New("set failed")
		bad := sys.IODeadline{
			Set: func(time.Time) error {
				errCalls++
				return failErr
			},
			Timeout: time.Second,
		}
		if err := bad.Arm(); !errors.Is(err, failErr) {
			t.Fatalf("Arm error = %v, want %v", err, failErr)
		}
		bad.Clear()
		if errCalls != 1 {
			t.Fatalf("Clear after failed Arm called Set: %d", errCalls)
		}
		if err := bad.Arm(); !errors.Is(err, failErr) || errCalls != 2 {
			t.Fatalf("retry Arm = (%v, calls=%d), want (%v, 2)", err, errCalls, failErr)
		}
	})
}

type failAfterWriter struct {
	buf      bytes.Buffer
	chunks   []int
	failAt   int
	shortAt  int
	writeErr error
}

func (w *failAfterWriter) Write(p []byte) (int, error) {
	w.chunks = append(w.chunks, len(p))
	if w.shortAt > 0 && len(w.chunks) == w.shortAt {
		return 0, nil
	}
	if w.failAt > 0 && len(w.chunks) == w.failAt {
		n := len(p) / 2
		w.buf.Write(p[:n])
		return n, w.writeErr
	}
	return w.buf.Write(p)
}

func TestDeadlineWriterChunking(t *testing.T) {
	t.Parallel()
	t.Run("chunks", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			dst := &failAfterWriter{}
			var sets int
			w := sys.DeadlineWriter{
				W: dst,
				IODeadline: sys.IODeadline{
					Set:     func(time.Time) error { sets++; return nil },
					Timeout: time.Second,
				},
				MaxChunk: 4,
			}
			n, err := w.Write([]byte("abcdefghij"))
			if err != nil || n != 10 {
				t.Fatalf("Write = (%d, %v), want (10, nil)", n, err)
			}
			if dst.buf.String() != "abcdefghij" {
				t.Fatalf("buf = %q, want abcdefghij", dst.buf.String())
			}
			if len(dst.chunks) != 3 || dst.chunks[0] != 4 || dst.chunks[1] != 4 || dst.chunks[2] != 2 {
				t.Fatalf("chunks = %v, want [4 4 2]", dst.chunks)
			}
			if sets != 1 {
				t.Fatalf("sets = %d, want 1", sets)
			}
		})
	})

	t.Run("write_error", func(t *testing.T) {
		t.Parallel()
		sentinel := errors.New("boom")
		dst := &failAfterWriter{failAt: 2, writeErr: sentinel}
		var lastDL time.Time
		w := sys.DeadlineWriter{
			W: dst,
			IODeadline: sys.IODeadline{
				Set:     func(dl time.Time) error { lastDL = dl; return nil },
				Timeout: time.Second,
			},
			MaxChunk: 4,
		}
		n, err := w.Write([]byte("abcdefghij"))
		if !errors.Is(err, sentinel) || n != 6 {
			t.Fatalf("Write = (%d, %v), want (6, %v)", n, err, sentinel)
		}
		if !lastDL.IsZero() {
			t.Fatalf("deadline not cleared on write error: %v", lastDL)
		}
	})

	t.Run("short_write", func(t *testing.T) {
		t.Parallel()
		dst := &failAfterWriter{shortAt: 2}
		w := sys.DeadlineWriter{W: dst, MaxChunk: 4}
		n, err := w.Write([]byte("abcdefgh"))
		if !errors.Is(err, io.ErrShortWrite) || n != 4 {
			t.Fatalf("Write = (%d, %v), want (4, ErrShortWrite)", n, err)
		}
	})
}

func TestIODeadlineTightenStalledAndProgressing(t *testing.T) {
	t.Parallel()

	t.Run("stalled_write_fails_at_tightened_deadline", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			c1, c2 := net.Pipe()
			defer c1.Close()
			defer c2.Close()

			dw := sys.DeadlineWriter{
				W:          c1,
				IODeadline: sys.IODeadline{Set: c1.SetWriteDeadline, Timeout: 60 * time.Second},
			}
			errCh := make(chan error, 1)
			go func() {
				_, err := dw.Write([]byte("blocked"))
				errCh <- err
			}()
			synctest.Wait()

			dw.Tighten(8 * time.Second)
			time.Sleep(9 * time.Second)
			synctest.Wait()

			select {
			case err := <-errCh:
				if err == nil {
					t.Fatal("stalled Write succeeded after Tighten(8s), want timeout")
				}
			default:
				t.Fatal("stalled Write did not time out within tightened 8s deadline")
			}
		})
	})

	t.Run("progressing_write_rearms_full_timeout_after_tighten", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			c1, c2 := net.Pipe()
			defer c1.Close()
			defer c2.Close()

			readDone := make(chan struct{})
			go func() {
				defer close(readDone)
				var buf [64]byte
				for {
					if _, err := c2.Read(buf[:]); err != nil {
						return
					}
				}
			}()

			dw := sys.DeadlineWriter{
				W:          c1,
				IODeadline: sys.IODeadline{Set: c1.SetWriteDeadline, Timeout: 60 * time.Second},
			}
			if _, err := dw.Write([]byte("first")); err != nil {
				t.Fatalf("first Write: %v", err)
			}
			dw.Tighten(8 * time.Second)

			for i := range 5 {
				time.Sleep(3 * time.Second)
				if _, err := dw.Write([]byte("chunk")); err != nil {
					t.Fatalf("progressing Write %d failed after Tighten: %v", i, err)
				}
			}
			_ = c1.Close()
			<-readDone
		})
	})
}
