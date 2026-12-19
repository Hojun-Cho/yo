package aan_test

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Hojun-Cho/yo/internal/aan"
)

const (
	wireKindData uint8 = 0
	wireKindAck  uint8 = 1
	wireKindPing uint8 = 2
	wireKindCtrl uint8 = 3
	wireKindMask uint8 = 0x03

	typData   byte = 1
	typSignal byte = 5
	typExit   byte = 6
)

type wireFrame struct {
	flags uint8
	typ   byte
	msg   uint32
	ack   uint32
	data  []byte
}

func encodeWireFrame(f wireFrame) []byte {
	buf := make([]byte, aan.HdrSize+len(f.data))
	buf[0] = f.flags
	buf[1] = f.typ
	binary.BigEndian.PutUint32(buf[2:6], uint32(len(f.data)))
	binary.BigEndian.PutUint32(buf[6:10], f.msg)
	binary.BigEndian.PutUint32(buf[10:14], f.ack)
	copy(buf[aan.HdrSize:], f.data)
	return buf
}

func readWireFrame(r io.Reader) (wireFrame, error) {
	var hdr [aan.HdrSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return wireFrame{}, err
	}
	nb := binary.BigEndian.Uint32(hdr[2:6])
	var data []byte
	if nb > 0 {
		data = make([]byte, nb)
		if _, err := io.ReadFull(r, data); err != nil {
			return wireFrame{}, err
		}
	}
	return wireFrame{
		flags: hdr[0],
		typ:   hdr[1],
		msg:   binary.BigEndian.Uint32(hdr[6:10]),
		ack:   binary.BigEndian.Uint32(hdr[10:14]),
		data:  data,
	}, nil
}

func noopFrame(byte, []byte) aan.FrameAction { return aan.FrameContinue }

func attachPipe(ep *aan.Endpoint, onFrame func(byte, []byte) aan.FrameAction) (net.Conn, <-chan error) {
	c, s := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- ep.ServeResume(s, 0, nil, nil, onFrame) }()
	synctest.Wait()
	return c, done
}

func TestSeqWraparound(t *testing.T) {
	t.Parallel()

	const start = uint32(0xffff_fffe)
	ep := aan.New(aan.Config{})
	defer ep.Close()
	ep.SetRecvAndAckMsg(start)

	var wire bytes.Buffer
	want := []string{"f0", "f1", "f2", "f3"}
	seq := start
	for _, s := range want {
		if err := aan.WriteReplayFrame(&wire, seq, typData, []byte(s)); err != nil {
			t.Fatalf("WriteReplayFrame(%#x): %v", seq, err)
		}
		seq++
	}

	c, s := net.Pipe()
	var got []string
	done := make(chan error, 1)
	go func() {
		done <- ep.ServeResume(s, 0, nil, nil, func(_ byte, p []byte) aan.FrameAction {
			got = append(got, string(p))
			if len(got) == len(want) {
				return aan.FrameStop
			}
			return aan.FrameContinue
		})
	}()
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		_, _ = c.Write(wire.Bytes())
		_, _ = io.Copy(io.Discard, c)
	}()
	<-done
	_ = c.Close()
	<-writerDone

	if !slices.Equal(got, want) {
		t.Fatalf("wraparound frames = %v, want %v", got, want)
	}
	if ep.CurrentRecvMsg() != 2 {
		t.Fatalf("CurrentRecvMsg = %#x, want 2", ep.CurrentRecvMsg())
	}
}

func TestRoundTripReconnectAndOnDetach(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var detaches atomic.Int32
		srv := aan.New(aan.Config{OnDetach: func(aan.DetachReason) { detaches.Add(1) }})
		cli := aan.New(aan.Config{})
		defer srv.Close()
		defer cli.Close()

		var got []string
		var gotMu sync.Mutex
		collect := func(_ byte, p []byte) aan.FrameAction {
			gotMu.Lock()
			got = append(got, string(p))
			gotMu.Unlock()
			return aan.FrameContinue
		}

		c1, s1 := net.Pipe()
		srvDone := make(chan error, 1)
		cliDone := make(chan error, 1)
		go func() { srvDone <- srv.ServeResume(s1, 0, nil, nil, noopFrame) }()
		go func() { cliDone <- cli.ServeResume(c1, 0, nil, nil, collect) }()
		synctest.Wait()

		if _, err := srv.SendFrame(typData, []byte("one")); err != nil {
			t.Fatalf("SendFrame one: %v", err)
		}
		synctest.Wait()

		_ = c1.Close()
		_ = s1.Close()
		<-srvDone
		<-cliDone
		if detaches.Load() != 1 {
			t.Errorf("OnDetach after first drop = %d, want 1", detaches.Load())
		}

		if _, err := srv.SendFrame(typData, []byte("two")); err != nil {
			t.Fatalf("SendFrame two: %v", err)
		}
		if _, err := srv.SendFrame(typData, []byte("three")); err != nil {
			t.Fatalf("SendFrame three: %v", err)
		}

		cliAcked := cli.CurrentRecvMsg()
		c2, s2 := net.Pipe()
		srvAckedCh := make(chan uint32, 1)
		go func() {
			srvDone <- srv.ServeResume(nil, cliAcked, nil, func(acked, _ uint32) (net.Conn, error) {
				srvAckedCh <- acked
				return s2, nil
			}, noopFrame)
		}()
		srvAcked := <-srvAckedCh
		go func() { cliDone <- cli.ServeResume(c2, srvAcked, nil, nil, collect) }()
		synctest.Wait()

		gotMu.Lock()
		want := []string{"one", "two", "three"}
		if !slices.Equal(got, want) {
			t.Errorf("received = %v, want %v", got, want)
		}
		gotMu.Unlock()

		srv.Close()
		cli.Close()
		<-srvDone
		<-cliDone
	})
}

func TestFreshAttachTakeoverAndAbort(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var detaches atomic.Int32
		srv := aan.New(aan.Config{OnDetach: func(reason aan.DetachReason) {
			if reason == aan.DetachDrop {
				detaches.Add(1)
			}
		}})
		defer srv.Close()

		c1, s1 := net.Pipe()
		done1 := make(chan error, 1)
		go func() { done1 <- srv.ServeFresh(s1, nil, noopFrame) }()
		synctest.Wait()
		if !srv.HasConn() {
			t.Fatal("expected HasConn() while serving")
		}

		if _, err := srv.SendFrame(typData, []byte("hello")); err != nil {
			t.Fatalf("SendFrame: %v", err)
		}
		f, err := readWireFrame(c1)
		if err != nil || string(f.data) != "hello" || f.msg != 0 {
			t.Fatalf("read first frame = (%+v, %v)", f, err)
		}
		if _, err := c1.Write(encodeWireFrame(wireFrame{flags: wireKindAck, ack: 1})); err != nil {
			t.Fatalf("write ack: %v", err)
		}
		synctest.Wait()

		c2, s2 := net.Pipe()
		defer c2.Close()
		defer s2.Close()
		var gotBase uint32
		errAbort := errors.New("handshake aborted")
		if err := srv.ServeFresh(nil, func(baseMsg uint32) (net.Conn, uint32, func() error, error) {
			gotBase = baseMsg
			return nil, baseMsg, nil, errAbort
		}, noopFrame); !errors.Is(err, errAbort) {
			t.Errorf("aborted ServeFresh err = %v, want %v", err, errAbort)
		}
		if gotBase != 1 {
			t.Errorf("ServeFresh baseMsg = %d, want 1", gotBase)
		}
		<-done1
		_ = c1.Close()
		if srv.HasConn() || detaches.Load() != 1 {
			t.Errorf("after aborted attach: HasConn=%v detaches=%d, want false/1", srv.HasConn(), detaches.Load())
		}

		c3, s3 := net.Pipe()
		done3 := make(chan error, 1)
		startMsgCh := make(chan uint32, 1)
		go func() {
			done3 <- srv.ServeFresh(nil, func(baseMsg uint32) (net.Conn, uint32, func() error, error) {
				startMsg := baseMsg - 1
				startMsgCh <- startMsg
				return s3, startMsg, func() error {
					return aan.WriteReplayFrame(s3, startMsg, typData, []byte("replay"))
				}, nil
			}, noopFrame)
		}()
		startMsg := <-startMsgCh
		f, err = readWireFrame(c3)
		if err != nil || string(f.data) != "replay" || f.msg != startMsg {
			t.Fatalf("read replay frame = (%+v, %v)", f, err)
		}

		if _, err := c3.Write(encodeWireFrame(wireFrame{flags: wireKindAck, ack: startMsg})); err != nil {
			t.Fatalf("write startMsg ack: %v", err)
		}
		if _, err := srv.SendFrame(typData, []byte("after")); err != nil {
			t.Fatalf("SendFrame after: %v", err)
		}
		f, err = readWireFrame(c3)
		if err != nil || string(f.data) != "after" || f.msg != 1 {
			t.Fatalf("read after frame = (%+v, %v)", f, err)
		}

		srv.Close()
		_ = c3.Close()
		<-done3
		c4, s4 := net.Pipe()
		defer c4.Close()
		defer s4.Close()
		if err := srv.ServeFresh(s4, nil, noopFrame); !errors.Is(err, net.ErrClosed) {
			t.Errorf("ServeFresh on closed = %v, want net.ErrClosed", err)
		}
	})
}

func TestServeResumeConcurrentClose(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ep := aan.New(aan.Config{})
		entered := make(chan struct{}, 1)
		release := make(chan struct{})
		c, serveDone := attachPipe(ep, func(byte, []byte) aan.FrameAction {
			entered <- struct{}{}
			<-release
			return aan.FrameContinue
		})
		_, _ = c.Write(encodeWireFrame(wireFrame{flags: wireKindData, typ: typData, msg: 0, data: []byte("hold")}))
		<-entered

		c2, s2 := net.Pipe()
		defer c2.Close()
		defer s2.Close()
		resumeErr := make(chan error, 1)
		go func() { resumeErr <- ep.ServeResume(s2, 0, nil, nil, noopFrame) }()
		synctest.Wait()

		ep.Close()
		close(release)
		_ = c.Close()
		<-serveDone
		if err := <-resumeErr; !errors.Is(err, net.ErrClosed) {
			t.Errorf("concurrent ServeResume on Close = %v, want net.ErrClosed", err)
		}
		if err := ep.ServeFresh(s2, nil, noopFrame); !errors.Is(err, net.ErrClosed) {
			t.Errorf("ServeFresh on closed = %v, want net.ErrClosed", err)
		}
	})
}

func TestOnControlBypassesBlockedConsumer(t *testing.T) {
	t.Parallel()

	t.Run("bypasses_blocked_consumer", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var ctrl atomic.Int32
			ep := aan.New(aan.Config{
				OnControl: func(typ byte, _ []byte) {
					if typ == typSignal {
						ctrl.Add(1)
					}
				},
			})
			defer ep.Close()
			block := make(chan struct{})
			entered := make(chan struct{}, 1)
			var got []string
			c, done := attachPipe(ep, func(_ byte, p []byte) aan.FrameAction {
				got = append(got, string(p))
				entered <- struct{}{}
				<-block
				return aan.FrameContinue
			})

			_, _ = c.Write(encodeWireFrame(wireFrame{flags: wireKindData, typ: typData, msg: 0, data: []byte("m0")}))
			<-entered
			_, _ = c.Write(encodeWireFrame(wireFrame{flags: wireKindCtrl, typ: typSignal, msg: 0, data: []byte("INT")}))
			synctest.Wait()
			if ctrl.Load() != 1 {
				t.Fatalf("ctrl while consumer blocked = %d, want 1", ctrl.Load())
			}

			close(block)
			ackF, err := readWireFrame(c)
			if err != nil || ackF.flags&wireKindMask != wireKindAck || ackF.ack != 1 {
				t.Fatalf("ack after unblock = (%+v, %v), want kindAck ack=1", ackF, err)
			}
			if !slices.Equal(got, []string{"m0"}) {
				t.Errorf("got = %v, want [m0]", got)
			}
			ep.Close()
			_ = c.Close()
			<-done
		})
	})

	t.Run("ctrl_does_not_alter_data_sequence", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctrlStarted := make(chan struct{}, 1)
			ctrlRelease := make(chan struct{})
			ep := aan.New(aan.Config{
				OnControl: func(typ byte, _ []byte) {
					if typ == typSignal {
						ctrlStarted <- struct{}{}
						<-ctrlRelease
					}
				},
			})
			defer ep.Close()

			var got []string
			onFrame := func(_ byte, p []byte) aan.FrameAction {
				got = append(got, string(p))
				return aan.FrameContinue
			}
			c1, done1 := attachPipe(ep, onFrame)

			_, _ = c1.Write(encodeWireFrame(wireFrame{flags: wireKindCtrl, typ: typSignal, msg: 0, data: []byte("INT")}))
			<-ctrlStarted
			_ = c1.Close()
			close(ctrlRelease)
			<-done1

			c2, done2 := attachPipe(ep, onFrame)
			_, _ = c2.Write(encodeWireFrame(wireFrame{flags: wireKindData, typ: typData, msg: 0, data: []byte("after-ctrl")}))
			ackF, err := readWireFrame(c2)
			if err != nil || ackF.flags&wireKindMask != wireKindAck || ackF.ack != 1 {
				t.Fatalf("ack after reconnect = (%+v, %v), want kindAck ack=1", ackF, err)
			}
			if !slices.Equal(got, []string{"after-ctrl"}) {
				t.Errorf("got = %v, want [after-ctrl]", got)
			}
			ep.Close()
			_ = c2.Close()
			<-done2
		})
	})
}

func TestFrameStopOrderedFinalAckWithConcurrentTX(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ep := aan.New(aan.Config{})
		defer ep.Close()

		for i := range 5 {
			if _, err := ep.SendFrame(typData, []byte{byte('a' + i)}); err != nil {
				t.Fatalf("SendFrame %d: %v", i, err)
			}
		}

		c, s := net.Pipe()
		done := make(chan error, 1)
		go func() {
			done <- ep.ServeResume(s, 0, nil, nil, func(typ byte, _ []byte) aan.FrameAction {
				if typ == typExit {
					return aan.FrameStop
				}
				return aan.FrameContinue
			})
		}()

		f0, err := readWireFrame(c)
		if err != nil {
			t.Fatalf("read first tx: %v", err)
		}
		lastAck := f0.ack
		go func() {
			_, _ = c.Write(encodeWireFrame(wireFrame{flags: wireKindData, typ: typExit, msg: 0, data: []byte{0, 0, 0, 0}}))
		}()

		var sawFinalAck bool
		for {
			f, rerr := readWireFrame(c)
			if rerr != nil {
				break
			}
			if aan.SeqLT(f.ack, lastAck) {
				t.Errorf("out-of-order wire ack: got %d after %d", f.ack, lastAck)
			}
			lastAck = f.ack
			if f.flags&wireKindMask == wireKindAck && f.ack == 1 {
				sawFinalAck = true
			}
		}
		if !sawFinalAck {
			t.Error("never received final kindAck(ack=1) on FrameStop")
		}
		_ = c.Close()
		<-done
	})
}

func TestSendFinalBypassAndOnFinalAcked(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		finalAcked := make(chan struct{}, 1)
		ep := aan.New(aan.Config{
			OnFinalAcked: func() { finalAcked <- struct{}{} },
		})
		defer ep.Close()

		chunk := bytes.Repeat([]byte("z"), aan.MaxPayload)
		for range aan.MaxWindow / aan.MaxPayload {
			if _, err := ep.SendFrame(typData, chunk); err != nil {
				t.Fatalf("SendFrame fill: %v", err)
			}
		}
		if _, err := ep.SendFinal(typExit, []byte{0, 0, 0, 7}); err != nil {
			t.Fatalf("SendFinal: %v", err)
		}

		c, s := net.Pipe()
		done := make(chan error, 1)
		go func() { done <- ep.ServeResume(s, 0, nil, nil, noopFrame) }()

		var lastMsg uint32
		for {
			f, err := readWireFrame(c)
			if err != nil {
				t.Fatalf("readWireFrame: %v", err)
			}
			lastMsg = f.msg
			if f.typ == typExit {
				break
			}
		}

		_, _ = c.Write(encodeWireFrame(wireFrame{flags: wireKindAck, ack: lastMsg}))
		synctest.Wait()
		select {
		case <-finalAcked:
			t.Fatal("OnFinalAcked fired before finalMsg was ACKed")
		default:
		}

		_, _ = c.Write(encodeWireFrame(wireFrame{flags: wireKindAck, ack: lastMsg + 1}))
		<-finalAcked

		ep.Close()
		_ = c.Close()
		<-done
	})

	t.Run("acked_during_resume_closes_cleanly", func(t *testing.T) {
		t.Parallel()
		var ep *aan.Endpoint
		var calls atomic.Int32
		ep = aan.New(aan.Config{
			OnFinalAcked: func() {
				calls.Add(1)
				ep.Close()
			},
		})
		defer ep.Close()
		if _, err := ep.SendFinal(typExit, []byte{0, 0, 0, 0}); err != nil {
			t.Fatalf("SendFinal: %v", err)
		}
		c, s := net.Pipe()
		defer c.Close()
		defer s.Close()
		if err := ep.ServeResume(s, 1, nil, nil, noopFrame); !errors.Is(err, net.ErrClosed) {
			t.Fatalf("ServeResume(1) = %v, want net.ErrClosed", err)
		}
		if calls.Load() != 1 || ep.HasConn() {
			t.Errorf("calls=%d hasConn=%v, want (1, false)", calls.Load(), ep.HasConn())
		}
	})
}

func TestDropUnattachedAndDropDetachedOutRing(t *testing.T) {
	t.Parallel()
	ep := aan.New(aan.Config{DropUnattached: true})
	defer ep.Close()

	chunk := bytes.Repeat([]byte("a"), 32<<10)
	for range 100 {
		if _, err := ep.SendFrame(typData, chunk); err != nil {
			t.Fatalf("SendFrame detached: %v", err)
		}
	}
	if _, err := ep.SendFinal(typExit, []byte{0, 0, 0, 0}); err != nil {
		t.Fatalf("SendFinal: %v", err)
	}
	ep.DropDetachedOutRing()

	c, s := net.Pipe()
	done := make(chan error, 1)
	go func() { done <- ep.ServeFresh(s, nil, noopFrame) }()

	f, err := readWireFrame(c)
	if err != nil {
		t.Fatalf("readWireFrame: %v", err)
	}
	if f.typ != typExit {
		t.Errorf("first frame after DropDetachedOutRing = typ %d, want %d", f.typ, typExit)
	}
	ep.Close()
	_ = c.Close()
	<-done
}

func TestProbeTimeoutsIdleAndRoam(t *testing.T) {
	t.Parallel()

	t.Run("active_probe_disconnects_silent_peer", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const ackTimeout = 400 * time.Millisecond
			ep := aan.New(aan.Config{AckTimeout: ackTimeout})
			defer ep.Close()

			c, done := attachPipe(ep, noopFrame)
			defer c.Close()

			_, _ = ep.SendFrame(typData, []byte("pingme"))
			f, err := readWireFrame(c)
			if err != nil || string(f.data) != "pingme" {
				t.Fatalf("read data = (%+v, %v)", f, err)
			}

			start := time.Now()
			pf, err := readWireFrame(c)
			if err != nil || pf.flags&wireKindMask != wireKindPing {
				t.Fatalf("expected kindPing, got (%+v, %v)", pf, err)
			}
			if d := time.Since(start); d == 0 || d >= ackTimeout {
				t.Errorf("ping arrived after %v, want (0, %v)", d, ackTimeout)
			}

			if err := <-done; err == nil {
				t.Error("expected timeout error from silent peer")
			}
			if d := time.Since(start); d < ackTimeout {
				t.Errorf("silent peer dropped after %v, want >= %v", d, ackTimeout)
			}
		})
	})

	t.Run("roam_probe_triggers_immediate_ping_and_timeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const ackTimeout = 600 * time.Millisecond
			ep := aan.New(aan.Config{AckTimeout: ackTimeout})
			defer ep.Close()
			ep.Probe()

			c, done := attachPipe(ep, noopFrame)
			defer c.Close()

			ep.Probe()
			pf, err := readWireFrame(c)
			if err != nil || pf.flags&wireKindMask != wireKindPing {
				t.Fatalf("Probe() frame = (%+v, %v), want kindPing", pf, err)
			}
			t0 := time.Now()
			if err := <-done; err == nil {
				t.Error("expected roam Probe timeout error")
			}
			if d := time.Since(t0); d > ackTimeout {
				t.Errorf("roam Probe took %v, want <= %v", d, ackTimeout)
			}
		})
	})

	t.Run("active_probe_clears_without_ping_when_drained", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const ackTimeout = 400 * time.Millisecond
			ep := aan.New(aan.Config{AckTimeout: ackTimeout})
			defer ep.Close()

			c, done := attachPipe(ep, noopFrame)
			defer c.Close()

			_, _ = ep.SendFrame(typData, []byte("ackme"))
			f, err := readWireFrame(c)
			if err != nil || string(f.data) != "ackme" {
				t.Fatalf("read data = (%+v, %v)", f, err)
			}
			_, _ = c.Write(encodeWireFrame(wireFrame{flags: wireKindAck, ack: 1}))
			synctest.Wait()

			gotFrame := make(chan wireFrame, 1)
			go func() {
				if pf, rerr := readWireFrame(c); rerr == nil {
					gotFrame <- pf
				}
			}()
			time.Sleep(2 * ackTimeout)
			synctest.Wait()
			select {
			case pf := <-gotFrame:
				t.Fatalf("unexpected frame after drain: %+v", pf)
			case err := <-done:
				t.Fatalf("unexpected disconnect after drain: %v", err)
			default:
			}
			ep.Close()
			_ = c.Close()
			<-done
		})
	})
}

func TestWireValidationErrorsAndControlResponses(t *testing.T) {
	t.Parallel()

	t.Run("max_payload_tx_and_rx", func(t *testing.T) {
		t.Parallel()
		ep := aan.New(aan.Config{})
		defer ep.Close()
		if _, err := ep.SendFrame(typData, make([]byte, aan.MaxPayload+1)); err == nil {
			t.Error("SendFrame accepted payload exceeding MaxPayload")
		}
		c, s := net.Pipe()
		defer c.Close()
		done := make(chan error, 1)
		go func() { done <- ep.ServeResume(s, 0, nil, nil, noopFrame) }()
		b := make([]byte, aan.HdrSize)
		binary.BigEndian.PutUint32(b[2:6], aan.MaxPayload+1)
		_, _ = c.Write(b)
		if err := <-done; err == nil {
			t.Error("ServeResume accepted RX payload exceeding MaxPayload")
		}
	})

	t.Run("bad_headers_and_seq_gap_and_invalid_ack", func(t *testing.T) {
		t.Parallel()
		for _, tc := range []struct {
			name  string
			frame []byte
		}{
			{"reserved_flags", encodeWireFrame(wireFrame{flags: 0x04, typ: typData})},
			{"ctrl_nonzero_msg", encodeWireFrame(wireFrame{flags: wireKindCtrl, typ: typSignal, msg: 1})},
			{"ack_nonzero_typ", encodeWireFrame(wireFrame{flags: wireKindAck, typ: 1})},
			{"ping_nonzero_msg", encodeWireFrame(wireFrame{flags: wireKindPing, msg: 1})},
			{"seq_gap", encodeWireFrame(wireFrame{flags: wireKindData, typ: typData, msg: 2, data: []byte("a")})},
			{"future_ack", encodeWireFrame(wireFrame{flags: wireKindAck, ack: 5})},
		} {
			ep := aan.New(aan.Config{})
			c, s := net.Pipe()
			done := make(chan error, 1)
			go func() { done <- ep.ServeResume(s, 0, nil, nil, noopFrame) }()
			_, _ = c.Write(tc.frame)
			err := <-done
			_ = c.Close()
			ep.Close()
			if err == nil {
				t.Errorf("%s: ServeResume succeeded, want error", tc.name)
			}
		}
	})

	t.Run("duplicate_dropped_and_ping_replied_with_ack", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ep := aan.New(aan.Config{})
			defer ep.Close()
			var count atomic.Int32
			c, done := attachPipe(ep, func(_ byte, _ []byte) aan.FrameAction {
				count.Add(1)
				return aan.FrameContinue
			})
			defer c.Close()

			_, _ = c.Write(encodeWireFrame(wireFrame{flags: wireKindData, typ: typData, msg: 0, data: []byte("hi")}))
			f, err := readWireFrame(c)
			if err != nil || f.flags&wireKindMask != wireKindAck || f.ack != 1 {
				t.Fatalf("first ack = (%+v, %v), want kindAck ack=1", f, err)
			}
			_, _ = c.Write(encodeWireFrame(wireFrame{flags: wireKindData, typ: typData, msg: 0, data: []byte("hi")}))
			f, err = readWireFrame(c)
			if err != nil || f.flags&wireKindMask != wireKindAck || f.ack != 1 {
				t.Fatalf("duplicate reply = (%+v, %v), want kindAck ack=1", f, err)
			}
			if count.Load() != 1 {
				t.Errorf("onFrame called %d times for duplicate, want 1", count.Load())
			}

			_, _ = c.Write(encodeWireFrame(wireFrame{flags: wireKindPing, ack: 0}))
			f, err = readWireFrame(c)
			if err != nil || f.flags&wireKindMask != wireKindAck || f.ack != 1 {
				t.Fatalf("ping reply = (%+v, %v), want kindAck ack=1", f, err)
			}

			ep.Close()
			<-done
		})
	})
}

func TestCloseUnblocksSendFrame(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ep := aan.New(aan.Config{})
		chunk := bytes.Repeat([]byte("b"), aan.MaxPayload)
		for range aan.MaxWindow / aan.MaxPayload {
			if _, err := ep.SendFrame(typData, chunk); err != nil {
				t.Fatalf("fill SendFrame: %v", err)
			}
		}
		errCh := make(chan error, 1)
		go func() {
			_, err := ep.SendFrame(typData, []byte("blocked"))
			errCh <- err
		}()
		synctest.Wait()

		ep.Close()
		ep.Close()
		if ep.HasConn() {
			t.Errorf("post-Close HasConn = true, want false")
		}
		if err := <-errCh; !errors.Is(err, net.ErrClosed) {
			t.Errorf("blocked SendFrame err = %v, want net.ErrClosed", err)
		}
		if _, err := ep.SendFrame(typData, []byte("after")); !errors.Is(err, net.ErrClosed) {
			t.Errorf("post-Close SendFrame err = %v, want net.ErrClosed", err)
		}
	})
}

func TestReceiveWindowOverflow(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		ep := aan.New(aan.Config{})
		defer ep.Close()
		block := make(chan struct{})
		c, done := attachPipe(ep, func(byte, []byte) aan.FrameAction {
			<-block
			return aan.FrameContinue
		})
		defer c.Close()

		chunk := bytes.Repeat([]byte("w"), aan.MaxPayload)
		for i := range uint32(aan.MaxWindow/aan.MaxPayload)*2 + 4 {
			if _, err := c.Write(encodeWireFrame(wireFrame{flags: wireKindData, typ: typData, msg: i, data: chunk})); err != nil {
				break
			}
		}
		close(block)
		if err := <-done; err == nil {
			t.Error("expected receive window overflow error")
		}
	})
}

func TestSendControl(t *testing.T) {
	t.Parallel()

	t.Run("bypasses_full_window_and_jumps_ahead_of_data", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ctrlCh := make(chan string, 1)
			block := make(chan struct{})
			srv := aan.New(aan.Config{
				OnControl: func(typ byte, payload []byte) {
					if typ == typSignal {
						ctrlCh <- string(payload)
					}
				},
			})
			cli := aan.New(aan.Config{})
			defer srv.Close()
			defer cli.Close()

			c1, c2 := net.Pipe()
			defer c1.Close()
			defer c2.Close()

			var gotData atomic.Int32
			srvDone := make(chan error, 1)
			cliDone := make(chan error, 1)
			go func() {
				srvDone <- srv.ServeResume(c1, 0, nil, nil, func(_ byte, _ []byte) aan.FrameAction {
					if gotData.Add(1) == 1 {
						<-block
					}
					return aan.FrameContinue
				})
			}()
			go func() { cliDone <- cli.ServeResume(c2, 0, nil, nil, noopFrame) }()
			synctest.Wait()

			chunk := bytes.Repeat([]byte("d"), aan.MaxPayload)
			const nData = aan.MaxWindow / aan.MaxPayload
			for range nData {
				if _, err := cli.SendFrame(typData, chunk); err != nil {
					t.Fatalf("SendFrame: %v", err)
				}
			}
			synctest.Wait()

			if ok, err := cli.SendControl(typSignal, []byte("INT")); err != nil || !ok {
				t.Fatalf("SendControl on full window = (ok=%v, err=%v), want (true, nil)", ok, err)
			}
			if got := <-ctrlCh; got != "INT" {
				t.Fatalf("OnControl payload = %q, want %q", got, "INT")
			}

			close(block)
			synctest.Wait()
			if int(gotData.Load()) != nData {
				t.Errorf("got %d data frames after unblock, want %d", gotData.Load(), nData)
			}
			cli.Close()
			srv.Close()
			<-srvDone
			<-cliDone
		})
	})

	t.Run("detached_and_attaching_lifecycle", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ep := aan.New(aan.Config{})
			defer ep.Close()

			if ok, err := ep.SendControl(typSignal, []byte("early")); ok || err != nil {
				t.Errorf("SendControl before attach = (ok=%v, err=%v), want (false, nil)", ok, err)
			}

			c1, done1 := attachPipe(ep, noopFrame)
			if _, err := ep.SendFrame(typData, []byte("m0")); err != nil {
				t.Fatalf("SendFrame(m0): %v", err)
			}
			synctest.Wait()
			if ok, err := ep.SendControl(typSignal, []byte("stale")); !ok || err != nil {
				t.Fatalf("SendControl attached = (ok=%v, err=%v), want (true, nil)", ok, err)
			}
			_ = c1.Close()
			<-done1

			if ok, err := ep.SendControl(typSignal, []byte("detached")); ok || err != nil {
				t.Errorf("SendControl detached = (ok=%v, err=%v), want (false, nil)", ok, err)
			}

			cAbort, sAbort := net.Pipe()
			defer cAbort.Close()
			defer sAbort.Close()
			hsErr := errors.New("abort")
			if err := ep.ServeFresh(nil, func(uint32) (net.Conn, uint32, func() error, error) {
				if ok, err := ep.SendControl(typSignal, []byte("aborted")); !ok || err != nil {
					t.Errorf("SendControl during aborted attach = (ok=%v, err=%v), want (true, nil)", ok, err)
				}
				return nil, 0, nil, hsErr
			}, noopFrame); !errors.Is(err, hsErr) {
				t.Fatalf("ServeFresh(abort) = %v, want %v", err, hsErr)
			}

			cOK, sOK := net.Pipe()
			done2 := make(chan error, 1)
			go func() {
				done2 <- ep.ServeFresh(nil, func(base uint32) (net.Conn, uint32, func() error, error) {
					if ok, err := ep.SendControl(typSignal, []byte("live")); !ok || err != nil {
						t.Errorf("SendControl during attach = (ok=%v, err=%v), want (true, nil)", ok, err)
					}
					return sOK, base, nil, nil
				}, noopFrame)
			}()
			f, err := readWireFrame(cOK)
			if err != nil {
				t.Fatalf("readWireFrame: %v", err)
			}
			if f.flags&wireKindMask != wireKindCtrl || f.typ != typSignal || string(f.data) != "live" {
				t.Fatalf("first frame = (flags=%#x typ=%d data=%q), want kindCtrl live", f.flags, f.typ, f.data)
			}
			ep.Close()
			_ = cOK.Close()
			<-done2
		})
	})

	t.Run("full_window_and_after_final_sealed", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ep := aan.New(aan.Config{})
			defer ep.Close()

			c, done := attachPipe(ep, noopFrame)
			chunk := bytes.Repeat([]byte("c"), aan.MaxPayload)
			var rejected bool
			for range (aan.MaxWindow*2)/aan.MaxPayload + 4 {
				ok, err := ep.SendControl(typSignal, chunk)
				if err != nil {
					t.Fatalf("SendControl: %v", err)
				}
				if !ok {
					rejected = true
					break
				}
			}
			if !rejected {
				t.Fatal("SendControl never returned ok=false on full control window")
			}
			if _, err := ep.SendFinal(typData, []byte("end")); err != nil {
				t.Fatalf("SendFinal: %v", err)
			}
			if _, err := ep.SendFrame(typData, []byte("late")); !errors.Is(err, net.ErrClosed) {
				t.Errorf("SendFrame after SendFinal = %v, want net.ErrClosed", err)
			}
			if _, err := ep.SendControl(typSignal, []byte("late")); !errors.Is(err, net.ErrClosed) {
				t.Errorf("SendControl after SendFinal = %v, want net.ErrClosed", err)
			}
			ep.Close()
			_ = c.Close()
			<-done
		})
	})
}

func TestMidFrameDeadline(t *testing.T) {
	t.Parallel()

	t.Run("partial_header_times_out", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ep := aan.New(aan.Config{})
			defer ep.Close()

			c, done := attachPipe(ep, noopFrame)
			defer c.Close()

			start := time.Now()
			ackBytes := encodeWireFrame(wireFrame{flags: wireKindAck, ack: 0})
			if _, err := c.Write(ackBytes[:7]); err != nil {
				t.Fatalf("write partial header: %v", err)
			}
			synctest.Wait()

			if err := <-done; err == nil {
				t.Fatal("expected mid-frame timeout error")
			}
			if d := time.Since(start); d < aan.DefaultAckTimeout {
				t.Errorf("mid-frame timed out after %v, want >= %v", d, aan.DefaultAckTimeout)
			}
		})
	})

	t.Run("slow_progressing_payload_succeeds_past_ack_timeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			const ackTimeout = 400 * time.Millisecond
			ep := aan.New(aan.Config{AckTimeout: ackTimeout})
			defer ep.Close()

			gotCh := make(chan []byte, 1)
			c, done := attachPipe(ep, func(typ byte, payload []byte) aan.FrameAction {
				if typ == typData {
					gotCh <- bytes.Clone(payload)
				}
				return aan.FrameContinue
			})
			defer c.Close()

			want := bytes.Repeat([]byte("abcd"), 1024)
			raw := encodeWireFrame(wireFrame{flags: wireKindData, typ: typData, msg: 0, ack: 0, data: want})
			if _, err := c.Write(raw[:aan.HdrSize]); err != nil {
				t.Fatalf("write header: %v", err)
			}
			synctest.Wait()

			body := raw[aan.HdrSize:]
			chunk := len(body) / 4
			for i := range 4 {
				time.Sleep(3 * ackTimeout / 4)
				start := i * chunk
				end := start + chunk
				if i == 3 {
					end = len(body)
				}
				if _, err := c.Write(body[start:end]); err != nil {
					t.Fatalf("write chunk %d: %v", i, err)
				}
				synctest.Wait()
			}

			got := <-gotCh
			if !bytes.Equal(got, want) {
				t.Fatalf("delivered payload len=%d, want len=%d", len(got), len(want))
			}
			if !ep.HasConn() {
				t.Fatal("endpoint dropped live connection during progressing slow payload")
			}
			ep.Close()
			<-done
		})
	})
}

func TestEndpointEdges(t *testing.T) {
	t.Parallel()

	t.Run("frame_reject_rewinds_and_detaches", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var detaches atomic.Int32
			ep := aan.New(aan.Config{OnDetach: func(aan.DetachReason) { detaches.Add(1) }})
			defer ep.Close()

			var calls atomic.Int32
			c, done := attachPipe(ep, func(_ byte, _ []byte) aan.FrameAction {
				if calls.Add(1) == 2 {
					return aan.FrameReject
				}
				return aan.FrameContinue
			})
			defer c.Close()

			_, _ = c.Write(encodeWireFrame(wireFrame{flags: wireKindData, typ: typData, msg: 0, data: []byte("ok")}))
			f, err := readWireFrame(c)
			if err != nil || f.flags&wireKindMask != wireKindAck || f.ack != 1 {
				t.Fatalf("first ack = (%+v, %v), want ack=1", f, err)
			}
			_, _ = c.Write(encodeWireFrame(wireFrame{flags: wireKindData, typ: typData, msg: 1, data: []byte("rej")}))
			<-done
			if got := ep.CurrentRecvMsg(); got != 1 {
				t.Errorf("CurrentRecvMsg after FrameReject = %d, want 1", got)
			}
			if got := detaches.Load(); got != 1 {
				t.Errorf("OnDetach count = %d, want 1", got)
			}
		})
	})

	t.Run("serve_resume_check_rejects_without_kicking_active_conn", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			var detaches atomic.Int32
			ep := aan.New(aan.Config{OnDetach: func(aan.DetachReason) { detaches.Add(1) }})
			defer ep.Close()

			c1, done1 := attachPipe(ep, noopFrame)
			defer c1.Close()

			c2, s2 := net.Pipe()
			defer c2.Close()
			defer s2.Close()
			wantErr := errors.New("busy")
			if err := ep.ServeResume(s2, 0, func() error { return wantErr }, nil, noopFrame); !errors.Is(err, wantErr) {
				t.Fatalf("ServeResume(check err) = %v, want %v", err, wantErr)
			}
			if !ep.HasConn() || detaches.Load() != 0 {
				t.Errorf("HasConn=%v detaches=%d, want active conn untouched", ep.HasConn(), detaches.Load())
			}
			ep.Close()
			<-done1
		})
	})

	t.Run("ctrl_queued_across_incoming_frame_arms_liveness_timeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ep := aan.New(aan.Config{AckTimeout: 200 * time.Millisecond})
			defer ep.Close()

			c, done := attachPipe(ep, noopFrame)
			defer c.Close()

			if ok, err := ep.SendControl(typSignal, []byte("c1")); !ok || err != nil {
				t.Fatalf("SendControl(c1) = (%v, %v)", ok, err)
			}
			synctest.Wait()
			if ok, err := ep.SendControl(typSignal, []byte("c2")); !ok || err != nil {
				t.Fatalf("SendControl(c2) = (%v, %v)", ok, err)
			}
			if _, err := c.Write(encodeWireFrame(wireFrame{flags: wireKindAck})); err != nil {
				t.Fatalf("write ack: %v", err)
			}
			synctest.Wait()

			for _, want := range []string{"c1", "c2"} {
				f, err := readWireFrame(c)
				if err != nil || f.flags&wireKindMask != wireKindCtrl || string(f.data) != want {
					t.Fatalf("read ctrl %q = (%+v, %v)", want, f, err)
				}
			}

			pingCh := make(chan wireFrame, 1)
			go func() {
				if f, err := readWireFrame(c); err == nil {
					pingCh <- f
				}
			}()

			time.Sleep(150 * time.Millisecond)
			synctest.Wait()
			select {
			case f := <-pingCh:
				if f.flags&wireKindMask != wireKindPing {
					t.Fatalf("probe frame flags = %#x, want kindPing", f.flags)
				}
			default:
				t.Fatal("missing liveness ping after queued control frame")
			}

			time.Sleep(150 * time.Millisecond)
			synctest.Wait()
			select {
			case <-done:
			default:
				t.Fatal("endpoint did not detach after unanswered control liveness probe")
			}
		})
	})

	t.Run("repeated_ctrl_frames_do_not_starve_liveness_timeout", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ep := aan.New(aan.Config{AckTimeout: 200 * time.Millisecond})
			defer ep.Close()

			c, done := attachPipe(ep, noopFrame)
			defer c.Close()

			pingCh := make(chan struct{}, 1)
			go func() {
				for {
					f, err := readWireFrame(c)
					if err != nil {
						return
					}
					if f.flags&wireKindMask == wireKindPing {
						select {
						case pingCh <- struct{}{}:
						default:
						}
					}
				}
			}()

			for range 6 {
				if ok, err := ep.SendControl(typSignal, []byte("WINCH")); !ok || err != nil {
					t.Fatalf("SendControl = (%v, %v)", ok, err)
				}
				time.Sleep(50 * time.Millisecond)
				synctest.Wait()
				select {
				case <-done:
					goto detached
				default:
				}
			}
			t.Fatal("repeated control frames starved liveness timeout")
		detached:
			select {
			case <-pingCh:
			default:
				t.Error("expected liveness ping before detach")
			}
		})
	})

	t.Run("zero_ack_timeout_defaults_and_max_payload_single_write", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ep := aan.New(aan.Config{})
			defer ep.Close()

			c, s := net.Pipe()
			defer c.Close()
			var writeSizes []int
			var wsMu sync.Mutex
			rec := &recordWriteConn{Conn: s, onWrite: func(n int) {
				wsMu.Lock()
				writeSizes = append(writeSizes, n)
				wsMu.Unlock()
			}}
			done := make(chan error, 1)
			go func() { done <- ep.ServeResume(rec, 0, nil, nil, noopFrame) }()
			synctest.Wait()

			big := bytes.Repeat([]byte("M"), aan.MaxPayload)
			if _, err := ep.SendFrame(typData, big); err != nil {
				t.Fatalf("SendFrame(MaxPayload): %v", err)
			}
			f, err := readWireFrame(c)
			if err != nil || !bytes.Equal(f.data, big) {
				t.Fatalf("read MaxPayload frame = (len=%d, %v)", len(f.data), err)
			}
			wsMu.Lock()
			if len(writeSizes) != 1 || writeSizes[0] != aan.HdrSize+aan.MaxPayload {
				t.Errorf("MaxPayload write sizes = %v, want [%d]", writeSizes, aan.HdrSize+aan.MaxPayload)
			}
			wsMu.Unlock()

			start := time.Now()
			pf, err := readWireFrame(c)
			if err != nil || pf.flags&wireKindMask != wireKindPing {
				t.Fatalf("expected default-timeout ping, got (%+v, %v)", pf, err)
			}
			if err := <-done; err == nil {
				t.Error("expected default AckTimeout disconnect from silent peer")
			}
			if d := time.Since(start); d < aan.DefaultAckTimeout {
				t.Errorf("default AckTimeout dropped after %v, want >= %v", d, aan.DefaultAckTimeout)
			}
		})
	})
}

type recordWriteConn struct {
	net.Conn
	onWrite func(int)
}

func (c *recordWriteConn) Write(p []byte) (int, error) {
	c.onWrite(len(p))
	return c.Conn.Write(p)
}

func TestFrameStopHalfCloseDeliversFinalAckWithTrailingPeerData(t *testing.T) {
	t.Parallel()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer ln.Close()

	for i := range 20 {
		acked := make(chan struct{}, 1)
		var srvEP *aan.Endpoint
		srvEP = aan.New(aan.Config{
			AckTimeout: 2 * time.Second,
			OnFinalAcked: func() {
				acked <- struct{}{}
				srvEP.Close()
			},
		})
		cliEP := aan.New(aan.Config{AckTimeout: 2 * time.Second})

		srvDone := make(chan error, 1)
		go func() {
			sc, aerr := ln.Accept()
			if aerr != nil {
				srvDone <- aerr
				return
			}
			defer sc.Close()
			// Queue an immediate stdin-EOF-style ack back alongside the final frame.
			_, _ = srvEP.SendFinal(typExit, []byte{0, 0, 0, 0})
			srvDone <- srvEP.ServeResume(sc, 0, nil, nil, noopFrame)
		}()

		cc, derr := net.Dial("tcp", ln.Addr().String())
		if derr != nil {
			t.Fatalf("iter %d Dial: %v", i, derr)
		}
		// Send an initial frame from client so server emits a trailing kindAck
		// concurrently with typExit, reproducing the non-PTY stdin-EOF close race.
		_, _ = cliEP.SendFrame(typData, nil)
		cliDone := make(chan error, 1)
		go func() {
			cliDone <- cliEP.ServeResume(cc, 0, nil, nil, func(typ byte, _ []byte) aan.FrameAction {
				if typ == typExit {
					return aan.FrameStop
				}
				return aan.FrameContinue
			})
		}()

		select {
		case <-acked:
		case <-time.After(3 * time.Second):
			t.Fatalf("iter %d: OnFinalAcked did not fire on FrameStop over TCP", i)
		}
		<-cliDone
		<-srvDone
		_ = cc.Close()
		srvEP.Close()
		cliEP.Close()
	}
}
