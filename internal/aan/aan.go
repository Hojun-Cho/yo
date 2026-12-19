package aan

import (
	"bufio"
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"

	"github.com/Hojun-Cho/yo/internal/sys"
)

const (
	HdrSize           = 14
	MaxPayload        = 64 << 10
	MaxWindow         = 2 << 20
	MaxOutPackets     = 16384
	DefaultAckTimeout = 6 * time.Second
)

const (
	kindData uint8 = 0
	kindAck  uint8 = 1
	kindPing uint8 = 2
	kindCtrl uint8 = 3

	kindMask     uint8 = 0x03
	flagReserved uint8 = 0xfc
)

type FrameAction uint8

const (
	FrameContinue FrameAction = iota
	FrameStop
	FrameReject
)

type DetachReason uint8

const (
	DetachDrop DetachReason = iota
	DetachTakeover
)

// Config configures an aan Endpoint's buffering, timeouts, and lifecycle callbacks.
type Config struct {
	DropUnattached bool
	AckTimeout     time.Duration
	OnControl      func(typ byte, payload []byte)
	OnDetach       func(DetachReason)
	OnFinalAcked   func()
}

// SeqLT and SeqGT compare 32-bit sequence numbers in modular arithmetic;
// valid while the unacknowledged window stays below 2^31 frames.
func SeqLT(a, b uint32) bool { return int32(a-b) < 0 }
func SeqGT(a, b uint32) bool { return int32(a-b) > 0 }
func seqGE(a, b uint32) bool { return int32(a-b) >= 0 }

type wireHeader struct {
	flags uint8
	typ   byte
	nb    uint32
	msg   uint32
	ack   uint32
}

func encodeHeader(dst *[HdrSize]byte, h wireHeader) {
	dst[0] = h.flags
	dst[1] = h.typ
	binary.BigEndian.PutUint32(dst[2:6], h.nb)
	binary.BigEndian.PutUint32(dst[6:10], h.msg)
	binary.BigEndian.PutUint32(dst[10:14], h.ack)
}

func decodeHeader(hdr [HdrSize]byte) (wireHeader, error) {
	flags := hdr[0]
	if flags&flagReserved != 0 {
		return wireHeader{}, fmt.Errorf("aan: reserved flags %#x", flags)
	}
	kind := flags & kindMask
	h := wireHeader{
		flags: flags,
		typ:   hdr[1],
		nb:    binary.BigEndian.Uint32(hdr[2:6]),
		msg:   binary.BigEndian.Uint32(hdr[6:10]),
		ack:   binary.BigEndian.Uint32(hdr[10:14]),
	}
	switch kind {
	case kindAck, kindPing:
		if h.typ != 0 || h.nb != 0 || h.msg != 0 {
			return wireHeader{}, errors.New("aan: non-zero control header fields")
		}
		return h, nil
	case kindCtrl:
		if h.msg != 0 {
			return wireHeader{}, errors.New("aan: non-zero ctrl msg")
		}
	}
	if h.nb > MaxPayload {
		return wireHeader{}, fmt.Errorf("aan: packet %d exceeds %d", h.nb, MaxPayload)
	}
	return h, nil
}

func writeWireFrame(w io.Writer, h wireHeader, payload []byte, scratch *[]byte) error {
	h.nb = uint32(len(payload))
	var hdr [HdrSize]byte
	encodeHeader(&hdr, h)
	if len(payload) == 0 {
		_, err := w.Write(hdr[:])
		return err
	}
	total := HdrSize + len(payload)
	var buf []byte
	if scratch != nil {
		if cap(*scratch) < total {
			*scratch = make([]byte, max(total, 4<<10))
		}
		buf = (*scratch)[:total]
	} else {
		buf = make([]byte, total)
	}
	copy(buf, hdr[:])
	copy(buf[HdrSize:], payload)
	_, err := w.Write(buf)
	return err
}

func WriteReplayFrame(w io.Writer, msg uint32, typ byte, payload []byte) error {
	if len(payload) > MaxPayload {
		return fmt.Errorf("aan: replay payload %d exceeds %d", len(payload), MaxPayload)
	}
	return writeWireFrame(w, wireHeader{flags: kindData, typ: typ, msg: msg}, payload, nil)
}

type packet struct {
	msg  uint32
	typ  byte
	data []byte
}

type ring struct {
	buf   []packet
	head  int
	len   int
	bytes int
}

func (r *ring) at(i int) *packet { return &r.buf[(r.head+i)%len(r.buf)] }

func (r *ring) resize(newCap int) {
	next := make([]packet, newCap)
	if r.len > 0 {
		n := copy(next, r.buf[r.head:])
		if n < r.len {
			copy(next[n:], r.buf[:r.len-n])
		}
	}
	r.buf = next
	r.head = 0
}

func (r *ring) push(v packet) {
	if r.len == len(r.buf) {
		r.resize(max(64, len(r.buf)*2))
	}
	r.buf[(r.head+r.len)%len(r.buf)] = v
	r.len++
	r.bytes += HdrSize + len(v.data)
}

func (r *ring) pop() packet {
	idx := r.head
	v := r.buf[idx]
	r.buf[idx] = packet{}
	r.head++
	if r.head == len(r.buf) {
		r.head = 0
	}
	r.len--
	if r.len == 0 {
		r.head = 0
		if len(r.buf) > 64 {
			r.buf = nil
		}
	} else if len(r.buf) > 64 && r.len*4 <= len(r.buf) {
		r.resize(max(64, r.len*2))
	}
	r.bytes -= HdrSize + len(v.data)
	return v
}

func (r *ring) clear() {
	clear(r.buf)
	r.buf = nil
	r.head = 0
	r.len = 0
	r.bytes = 0
}

var errDraining = errors.New("aan: draining")

type epLife uint8

const (
	epDetached epLife = iota
	epAttaching
	epReplaying
	epAttached
	epStopping
	epClosed
)

var legalLife = [6][6]bool{
	epDetached:  {epAttaching: true, epClosed: true},
	epAttaching: {epDetached: true, epReplaying: true, epAttached: true, epClosed: true},
	epReplaying: {epDetached: true, epAttached: true, epClosed: true},
	epAttached:  {epStopping: true, epDetached: true, epClosed: true},
	epStopping:  {epDetached: true, epClosed: true},
	epClosed:    {},
}

func (ep *Endpoint) setLifeLocked(next epLife) {
	if ep.life == next {
		return
	}
	if !legalLife[ep.life][next] {
		panic(fmt.Sprintf("aan: illegal life transition %d -> %d", ep.life, next))
	}
	ep.life = next
}

type finalState uint8

const (
	finalNone finalState = iota
	finalPending
	finalAcked
)

type readMode uint8

const (
	readIdle readMode = iota
	readMidFrame
	readPingWait
)

type txFlags uint8

const (
	txAck txFlags = 1 << iota
	txPing
	txFinalAck
)

// Endpoint is one side of a reliable, reattachable framed byte stream.
type Endpoint struct {
	cfg      Config
	attachMu sync.Mutex

	mu     sync.Mutex
	txCond *sync.Cond
	rxCond *sync.Cond

	life        epLife
	readState   readMode
	ctrlPending bool
	finalState  finalState
	tx          txFlags

	outMsg      uint32
	minAck      uint32
	writeCursor uint32
	recvMsg     uint32
	ackMsg      uint32
	lastSentAck uint32
	finalMsg    uint32

	out  ring
	ctrl ring
	in   ring

	readDL   time.Time
	ackSince time.Time

	conn       net.Conn
	connGen    uint64
	activeDone chan struct{}
}

// New returns an Endpoint initialized with cfg.
func New(cfg Config) *Endpoint {
	if cfg.AckTimeout <= 0 {
		cfg.AckTimeout = DefaultAckTimeout
	}
	ep := &Endpoint{cfg: cfg}
	ep.txCond = sync.NewCond(&ep.mu)
	ep.rxCond = sync.NewCond(&ep.mu)
	return ep
}

func (ep *Endpoint) baseMsgLocked() uint32 {
	if ep.out.len > 0 {
		return ep.out.at(0).msg
	}
	return ep.outMsg
}

func (ep *Endpoint) validAckLocked(acked uint32) bool {
	return seqGE(acked, ep.minAck) && seqGE(ep.outMsg, acked)
}

func (ep *Endpoint) clampMinAckLocked() {
	// Advance minAck before outMsg-minAck reaches the 2^31 half-space limit
	// so modular SeqLT/SeqGT comparisons never wrap into false positives.
	if ep.outMsg-ep.minAck > 1<<30 {
		ep.minAck = ep.baseMsgLocked()
	}
}

func (ep *Endpoint) trimOutLocked(maxBytes, maxPkts int) {
	for ep.out.len > 0 && (ep.out.bytes > maxBytes || ep.out.len > maxPkts) {
		if ep.finalState == finalPending && ep.out.at(0).msg == ep.finalMsg {
			break
		}
		ep.out.pop()
	}
}

func (ep *Endpoint) resetConnStateLocked() {
	ep.readDL = time.Time{}
	ep.ackSince = time.Time{}
	ep.readState = readIdle
	ep.ctrlPending = false
	ep.tx = 0
}

func (ep *Endpoint) detachCurrentLocked() (net.Conn, func(DetachReason)) {
	prev := ep.conn
	if prev == nil {
		return nil, nil
	}
	ep.conn = nil
	ep.ctrl.clear()
	ep.resetConnStateLocked()
	if ep.life != epClosed {
		ep.setLifeLocked(epDetached)
	}
	ep.connGen++
	ep.txCond.Broadcast()
	ep.rxCond.Broadcast()
	return prev, ep.cfg.OnDetach
}

func finishDetach(prev net.Conn, onDetach func(DetachReason), reason DetachReason) {
	if prev != nil {
		_ = prev.Close()
	}
	if onDetach != nil {
		onDetach(reason)
	}
}

func (ep *Endpoint) detachConn(c net.Conn, gen uint64) {
	ep.mu.Lock()
	var prev net.Conn
	var onDetach func(DetachReason)
	if ep.connGen == gen {
		prev, onDetach = ep.detachCurrentLocked()
	}
	ep.mu.Unlock()
	if prev == nil {
		prev = c
	}
	finishDetach(prev, onDetach, DetachDrop)
}

func halfTimeout(d time.Duration) time.Duration { return max(d/2, 10*time.Millisecond) }

func (ep *Endpoint) desiredReadDeadlineLocked() time.Time {
	if ep.ackSince.IsZero() {
		return time.Time{}
	}
	return ep.ackSince.Add(halfTimeout(ep.cfg.AckTimeout))
}

func (ep *Endpoint) armAckLocked(now time.Time) {
	if ep.out.len == 0 && !ep.ctrlPending {
		ep.ackSince = time.Time{}
	} else if ep.ackSince.IsZero() {
		ep.ackSince = now
	}
	ep.syncReadDeadlineLocked()
}

func (ep *Endpoint) resetAckLocked(now time.Time) {
	ep.ackSince = time.Time{}
	ep.armAckLocked(now)
}

func (ep *Endpoint) syncReadDeadlineLocked() {
	if ep.life != epAttached || ep.readState != readIdle {
		return
	}
	want := ep.desiredReadDeadlineLocked()
	if want.IsZero() {
		if !ep.readDL.IsZero() {
			ep.readDL = time.Time{}
			_ = ep.conn.SetReadDeadline(time.Time{})
		}
		return
	}
	if ep.readDL.IsZero() || want.Before(ep.readDL) {
		ep.readDL = want
		_ = ep.conn.SetReadDeadline(want)
	}
}

func (ep *Endpoint) handleReadTimeout(gen uint64) bool {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	if ep.connGen != gen || ep.life != epAttached {
		return false
	}
	now := time.Now()
	if ep.readDL.IsZero() || now.Before(ep.readDL) {
		return true
	}
	if ep.readState != readIdle {
		return false
	}
	want := ep.desiredReadDeadlineLocked()
	if want.IsZero() {
		ep.readDL = time.Time{}
		_ = ep.conn.SetReadDeadline(time.Time{})
		return true
	}
	if now.Before(want) {
		ep.readDL = want
		_ = ep.conn.SetReadDeadline(want)
		return true
	}
	ep.readState = readPingWait
	ep.tx |= txPing
	ep.readDL = now.Add(halfTimeout(ep.cfg.AckTimeout))
	_ = ep.conn.SetReadDeadline(ep.readDL)
	ep.txCond.Broadcast()
	return true
}

func (ep *Endpoint) Probe() {
	ep.mu.Lock()
	if ep.life == epAttached {
		ep.tx |= txPing
		want := time.Now().Add(halfTimeout(ep.cfg.AckTimeout))
		if ep.readState == readIdle || (ep.readState == readPingWait && (ep.readDL.IsZero() || want.Before(ep.readDL))) {
			ep.readState = readPingWait
			ep.readDL = want
			_ = ep.conn.SetReadDeadline(ep.readDL)
		}
		ep.txCond.Broadcast()
	}
	ep.mu.Unlock()
}

func (ep *Endpoint) CurrentRecvMsg() uint32 {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	return ep.ackMsg
}

func (ep *Endpoint) SetRecvAndAckMsg(v uint32) {
	ep.mu.Lock()
	ep.recvMsg = v
	ep.ackMsg = v
	ep.lastSentAck = v
	ep.in.clear()
	ep.mu.Unlock()
}

func (ep *Endpoint) HasConn() bool {
	ep.mu.Lock()
	ok := ep.life == epAttached || ep.life == epReplaying
	ep.mu.Unlock()
	return ok
}

func (ep *Endpoint) pruneAckedLocked(acked uint32) func() {
	if SeqGT(acked, ep.minAck) {
		ep.minAck = acked
	}
	pruned := false
	for ep.out.len > 0 && SeqLT(ep.out.at(0).msg, acked) {
		ep.out.pop()
		pruned = true
	}
	if pruned {
		ep.txCond.Broadcast()
	}
	if ep.finalState == finalPending && SeqGT(acked, ep.finalMsg) {
		ep.finalState = finalAcked
		ep.txCond.Broadcast()
		return ep.cfg.OnFinalAcked
	}
	return nil
}

type sendMode uint8

const (
	sendBlock sendMode = iota
	sendFinal
)

func (ep *Endpoint) enqueueFrame(typ byte, payload []byte, mode sendMode) (uint32, error) {
	if len(payload) > MaxPayload {
		return 0, fmt.Errorf("aan: frame %d exceeds %d", len(payload), MaxPayload)
	}
	data := bytes.Clone(payload)
	needBytes := HdrSize + len(data)

	ep.mu.Lock()
	defer ep.mu.Unlock()
	for {
		if ep.life == epClosed || ep.finalState != finalNone {
			return 0, net.ErrClosed
		}
		if mode == sendFinal {
			break
		}
		if ep.cfg.DropUnattached && ep.life == epDetached {
			ep.trimOutLocked(MaxWindow-needBytes, MaxOutPackets-1)
			break
		}
		if ep.out.bytes < MaxWindow && ep.out.len < MaxOutPackets {
			break
		}
		ep.txCond.Wait()
	}
	msg := ep.outMsg
	ep.outMsg++
	ep.out.push(packet{msg: msg, typ: typ, data: data})
	ep.clampMinAckLocked()
	if mode == sendFinal {
		ep.finalState = finalPending
		ep.finalMsg = msg
	}
	ep.armAckLocked(time.Now())
	ep.txCond.Broadcast()
	return msg, nil
}

func (ep *Endpoint) SendFrame(typ byte, payload []byte) (uint32, error) {
	return ep.enqueueFrame(typ, payload, sendBlock)
}

func (ep *Endpoint) SendControl(typ byte, payload []byte) (bool, error) {
	if len(payload) > MaxPayload {
		return false, fmt.Errorf("aan: frame %d exceeds %d", len(payload), MaxPayload)
	}
	data := bytes.Clone(payload)
	needBytes := HdrSize + len(data)

	ep.mu.Lock()
	defer ep.mu.Unlock()
	if ep.life == epClosed || ep.finalState != finalNone {
		return false, net.ErrClosed
	}
	if ep.life == epDetached || ep.life == epStopping {
		return false, nil
	}
	if ep.ctrl.bytes+needBytes > MaxWindow || ep.ctrl.len >= MaxOutPackets {
		return false, nil
	}
	ep.ctrl.push(packet{typ: typ, data: data})
	ep.ctrlPending = true
	ep.armAckLocked(time.Now())
	ep.txCond.Broadcast()
	return true, nil
}

func (ep *Endpoint) SendFinal(typ byte, payload []byte) (uint32, error) {
	return ep.enqueueFrame(typ, payload, sendFinal)
}

func (ep *Endpoint) DropDetachedOutRing() {
	ep.mu.Lock()
	defer ep.mu.Unlock()
	if !ep.cfg.DropUnattached || ep.life != epDetached || ep.out.len == 0 {
		return
	}
	ep.trimOutLocked(0, 0)
	ep.clampMinAckLocked()
}

func (ep *Endpoint) Close() {
	ep.mu.Lock()
	if ep.life == epClosed {
		ep.mu.Unlock()
		return
	}
	prev, onDetach := ep.detachCurrentLocked()
	ep.setLifeLocked(epClosed)
	ep.in.clear()
	ep.out.clear()
	ep.ctrl.clear()
	ep.txCond.Broadcast()
	ep.rxCond.Broadcast()
	ep.mu.Unlock()
	finishDetach(prev, onDetach, DetachDrop)
}

func (ep *Endpoint) enterAttachingLocked() bool {
	prev, onDetach := ep.detachCurrentLocked()
	closed := ep.life == epClosed
	if !closed {
		ep.setLifeLocked(epAttaching)
		ep.txCond.Broadcast()
		ep.rxCond.Broadcast()
	}
	ep.mu.Unlock()
	finishDetach(prev, onDetach, DetachTakeover)
	ep.mu.Lock()
	for ep.activeDone != nil {
		done := ep.activeDone
		ep.mu.Unlock()
		<-done
		ep.mu.Lock()
	}
	return !closed && ep.life == epAttaching
}

func (ep *Endpoint) abortAttaching() {
	var onDetach func(DetachReason)
	ep.mu.Lock()
	if ep.life == epAttaching {
		ep.setLifeLocked(epDetached)
		ep.ctrl.clear()
		ep.resetConnStateLocked()
		onDetach = ep.cfg.OnDetach
		ep.txCond.Broadcast()
		ep.rxCond.Broadcast()
	}
	ep.mu.Unlock()
	if onDetach != nil {
		onDetach(DetachDrop)
	}
}

func (ep *Endpoint) installConnLocked(c net.Conn, replaying bool) (uint64, chan struct{}) {
	ep.conn = c
	ep.resetConnStateLocked()
	ep.ctrlPending = ep.ctrl.len > 0
	if replaying {
		ep.setLifeLocked(epReplaying)
	} else {
		ep.setLifeLocked(epAttached)
	}
	done := make(chan struct{})
	ep.activeDone = done
	ep.connGen++
	gen := ep.connGen
	ep.lastSentAck = ep.ackMsg
	ep.writeCursor = ep.baseMsgLocked()
	ep.armAckLocked(time.Now())
	ep.txCond.Broadcast()
	ep.rxCond.Broadcast()
	return gen, done
}

func (ep *Endpoint) finishAttach(c net.Conn, setup func(), replay func() error, onFrame func(typ byte, payload []byte) FrameAction) error {
	ep.mu.Lock()
	if ep.life != epAttaching {
		ep.mu.Unlock()
		ep.attachMu.Unlock()
		return net.ErrClosed
	}
	if setup != nil {
		setup()
	}
	gen, done := ep.installConnLocked(c, replay != nil)
	ep.mu.Unlock()
	ep.attachMu.Unlock()
	return ep.serveAttached(c, gen, done, replay, onFrame)
}

func (ep *Endpoint) ServeResume(
	c net.Conn,
	remoteAcked uint32,
	check func() error,
	handshake func(acked, baseMsg uint32) (net.Conn, error),
	onFrame func(typ byte, payload []byte) FrameAction,
) error {
	ep.attachMu.Lock()
	if check != nil {
		if err := check(); err != nil {
			ep.attachMu.Unlock()
			return err
		}
	}
	ep.mu.Lock()
	if ep.life == epClosed {
		ep.mu.Unlock()
		ep.attachMu.Unlock()
		return net.ErrClosed
	}
	if !ep.validAckLocked(remoteAcked) {
		err := fmt.Errorf("aan: invalid handshake ack %d (out %d)", remoteAcked, ep.outMsg)
		ep.mu.Unlock()
		ep.attachMu.Unlock()
		return err
	}
	if !ep.enterAttachingLocked() {
		ep.mu.Unlock()
		ep.attachMu.Unlock()
		return net.ErrClosed
	}
	if !ep.validAckLocked(remoteAcked) {
		err := fmt.Errorf("aan: invalid handshake ack %d (out %d)", remoteAcked, ep.outMsg)
		ep.mu.Unlock()
		ep.abortAttaching()
		ep.attachMu.Unlock()
		return err
	}
	ep.in.clear()
	ep.recvMsg = ep.ackMsg
	onFinalAcked := ep.pruneAckedLocked(remoteAcked)
	acked := ep.ackMsg
	baseMsg := ep.baseMsgLocked()
	ep.txCond.Broadcast()
	ep.rxCond.Broadcast()
	ep.mu.Unlock()

	if onFinalAcked != nil {
		onFinalAcked()
		ep.mu.Lock()
		stillAttaching := ep.life == epAttaching
		ep.mu.Unlock()
		if !stillAttaching {
			ep.attachMu.Unlock()
			return net.ErrClosed
		}
	}
	if handshake != nil {
		var err error
		c, err = handshake(acked, baseMsg)
		if err != nil {
			ep.abortAttaching()
			ep.attachMu.Unlock()
			return err
		}
		if c == nil {
			ep.abortAttaching()
			ep.attachMu.Unlock()
			panic("aan: nil conn")
		}
	}
	return ep.finishAttach(c, nil, nil, onFrame)
}

func (ep *Endpoint) ServeFresh(
	c net.Conn,
	handshake func(baseMsg uint32) (conn net.Conn, startMsg uint32, replay func() error, err error),
	onFrame func(typ byte, payload []byte) FrameAction,
) error {
	ep.attachMu.Lock()
	ep.mu.Lock()
	if !ep.enterAttachingLocked() {
		ep.mu.Unlock()
		ep.attachMu.Unlock()
		return net.ErrClosed
	}
	baseMsg := ep.baseMsgLocked()
	ep.mu.Unlock()

	var (
		startMsg = baseMsg
		replay   func() error
		err      error
	)
	if handshake != nil {
		c, startMsg, replay, err = handshake(baseMsg)
		if err != nil {
			ep.abortAttaching()
			ep.attachMu.Unlock()
			return err
		}
		if c == nil {
			ep.abortAttaching()
			ep.attachMu.Unlock()
			panic("aan: nil conn")
		}
	}
	return ep.finishAttach(c, func() {
		ep.recvMsg = 0
		ep.ackMsg = 0
		ep.lastSentAck = 0
		ep.in.clear()
		if seqGE(ep.outMsg, startMsg) && ep.outMsg-startMsg <= 1<<30 {
			ep.minAck = startMsg
		} else {
			ep.minAck = ep.baseMsgLocked()
		}
	}, replay, onFrame)
}

func (ep *Endpoint) serveAttached(
	c net.Conn,
	gen uint64,
	done chan struct{},
	replay func() error,
	onFrame func(typ byte, payload []byte) FrameAction,
) error {
	var writerDone, consumerDone chan struct{}
	defer func() {
		ep.detachConn(c, gen)
		if writerDone != nil {
			<-writerDone
		}
		if consumerDone != nil {
			<-consumerDone
		}
		ep.mu.Lock()
		if ep.activeDone == done {
			ep.activeDone = nil
		}
		close(done)
		ep.txCond.Broadcast()
		ep.rxCond.Broadcast()
		ep.mu.Unlock()
	}()

	if replay != nil {
		if err := replay(); err != nil {
			return err
		}
		ep.mu.Lock()
		if ep.connGen != gen || ep.life != epReplaying {
			ep.mu.Unlock()
			return net.ErrClosed
		}
		ep.setLifeLocked(epAttached)
		ep.resetAckLocked(time.Now())
		ep.txCond.Broadcast()
		ep.rxCond.Broadcast()
		ep.mu.Unlock()
	}

	writerDone = make(chan struct{})
	go func() {
		defer close(writerDone)
		ep.writeLoop(c, gen)
	}()
	consumerDone = make(chan struct{})
	go func() {
		defer close(consumerDone)
		ep.consumeLoop(c, gen, onFrame)
	}()
	return ep.readLoop(c, gen)
}

func (ep *Endpoint) writeLoop(c net.Conn, gen uint64) {
	dw := sys.DeadlineWriter{
		W:          c,
		IODeadline: sys.IODeadline{Set: c.SetWriteDeadline, Timeout: ep.cfg.AckTimeout},
		MaxChunk:   HdrSize + MaxPayload,
	}
	var scratch []byte
	var dlArmed bool
	for {
		ep.mu.Lock()
		for ep.connGen == gen && ep.life == epAttached && ep.ctrl.len == 0 && !SeqLT(ep.writeCursor, ep.outMsg) && ep.tx == 0 {
			if dlArmed {
				ep.mu.Unlock()
				dw.Clear()
				dlArmed = false
				ep.mu.Lock()
				continue
			}
			if cap(scratch) > 4<<10 {
				scratch = nil
			}
			ep.txCond.Wait()
		}
		if ep.connGen != gen || (ep.life != epAttached && (ep.life != epStopping || ep.tx&txFinalAck == 0)) {
			ep.mu.Unlock()
			return
		}

		var (
			hdr      wireHeader
			payload  []byte
			finalAck bool
		)
		switch {
		case ep.tx&txFinalAck != 0:
			hdr.flags = kindAck
			ep.tx &^= txFinalAck
			finalAck = true
		case ep.tx&txPing != 0:
			hdr.flags = kindPing
			ep.tx &^= txPing
		case ep.ctrl.len > 0:
			pkt := ep.ctrl.pop()
			hdr = wireHeader{flags: kindCtrl, typ: pkt.typ}
			payload = pkt.data
			ep.ctrlPending = true
			ep.armAckLocked(time.Now())
		case SeqLT(ep.writeCursor, ep.outMsg):
			var pkt packet
			var found bool
			if ep.out.len > 0 {
				firstMsg := ep.out.at(0).msg
				if SeqLT(ep.writeCursor, firstMsg) {
					ep.writeCursor = firstMsg
				}
				if idx := ep.writeCursor - firstMsg; idx < uint32(ep.out.len) {
					pkt = *ep.out.at(int(idx))
					found = true
				}
			}
			if !found {
				ep.writeCursor = ep.outMsg
				ep.mu.Unlock()
				continue
			}
			ep.writeCursor = pkt.msg + 1
			hdr = wireHeader{flags: kindData, typ: pkt.typ, msg: pkt.msg}
			payload = pkt.data
		default:
			hdr.flags = kindAck
		}
		hdr.ack = ep.ackMsg
		ep.lastSentAck = hdr.ack
		ep.tx &^= txAck
		ep.mu.Unlock()

		if finalAck {
			// Half-close write after the final ACK so in-flight ACKs are delivered
			// before FIN instead of being wiped by RST when trailing peer frames arrive.
			if writeWireFrame(&dw, hdr, nil, &scratch) != nil || !sys.CloseWrite(c) {
				ep.detachConn(c, gen)
				return
			}
			ep.mu.Lock()
			if ep.connGen == gen && ep.life == epStopping {
				ep.readDL = time.Now().Add(halfTimeout(ep.cfg.AckTimeout))
				_ = c.SetReadDeadline(ep.readDL)
			}
			ep.mu.Unlock()
			return
		}
		dlArmed = true
		if err := writeWireFrame(&dw, hdr, payload, &scratch); err != nil {
			ep.detachConn(c, gen)
			return
		}
	}
}

func (ep *Endpoint) consumeLoop(c net.Conn, gen uint64, onFrame func(typ byte, payload []byte) FrameAction) {
	for {
		ep.mu.Lock()
		for ep.life != epClosed && ep.life != epAttaching && ep.connGen == gen && ep.in.len == 0 {
			ep.rxCond.Wait()
		}
		if ep.life == epClosed || ep.life == epAttaching || (ep.connGen != gen && ep.in.len == 0) {
			ep.mu.Unlock()
			return
		}
		pkt := ep.in.pop()
		ep.mu.Unlock()

		act := onFrame(pkt.typ, pkt.data)

		ep.mu.Lock()
		if ep.life == epClosed {
			ep.mu.Unlock()
			return
		}
		if act == FrameReject {
			ep.in.clear()
			ep.recvMsg = ep.ackMsg
			var prev net.Conn
			var onDetach func(DetachReason)
			if ep.connGen == gen {
				prev, onDetach = ep.detachCurrentLocked()
			}
			ep.mu.Unlock()
			if prev == nil {
				prev = c
			}
			finishDetach(prev, onDetach, DetachDrop)
			return
		}
		nextAck := ep.recvMsg
		if ep.in.len > 0 {
			nextAck = ep.in.at(0).msg
		}
		if SeqGT(nextAck, ep.ackMsg) {
			ep.ackMsg = nextAck
		}
		if act == FrameStop {
			if ep.connGen == gen && ep.life == epAttached {
				ep.setLifeLocked(epStopping)
				// Extend any pre-existing read deadline so readLoop does not abort
				// the connection before writeLoop sends txFinalAck and half-closes.
				ep.readDL = time.Now().Add(ep.cfg.AckTimeout)
				_ = ep.conn.SetReadDeadline(ep.readDL)
				ep.tx |= txFinalAck
				ep.txCond.Broadcast()
			}
			ep.mu.Unlock()
			return
		}
		if ep.connGen == gen && ep.life == epAttached && SeqGT(ep.ackMsg, ep.lastSentAck) && !SeqLT(ep.writeCursor, ep.outMsg) && (ep.in.len == 0 || ep.ackMsg-ep.lastSentAck >= 16) {
			ep.tx |= txAck
			ep.txCond.Broadcast()
		}
		ep.mu.Unlock()
	}
}

func (ep *Endpoint) readLoop(c net.Conn, gen uint64) error {
	br := bufio.NewReaderSize(c, 64<<10)
	drainPeerEOF := func() error {
		var discard [4096]byte
		for {
			if _, err := br.Read(discard[:]); err != nil {
				return err
			}
		}
	}
	armMidFrame := func() bool {
		ep.mu.Lock()
		defer ep.mu.Unlock()
		if ep.connGen != gen {
			return false
		}
		if ep.life == epStopping {
			return true
		}
		if ep.life == epAttached {
			ep.readState = readMidFrame
			ep.readDL = time.Now().Add(ep.cfg.AckTimeout)
			_ = ep.conn.SetReadDeadline(ep.readDL)
		}
		return false
	}
	var hdr [HdrSize]byte
	hdrOff := 0
	for {
		n, err := br.Read(hdr[hdrOff:])
		hdrOff += n
		if err != nil {
			if errors.Is(err, os.ErrDeadlineExceeded) && hdrOff == 0 && ep.handleReadTimeout(gen) {
				continue
			}
			return err
		}
		if hdrOff < HdrSize {
			if armMidFrame() {
				return drainPeerEOF()
			}
			continue
		}
		hdrOff = 0

		h, derr := decodeHeader(hdr)
		if derr != nil {
			return derr
		}
		var data []byte
		if h.nb > 0 {
			data = make([]byte, h.nb)
			for off := 0; off < len(data); {
				if br.Buffered() == 0 && armMidFrame() {
					return drainPeerEOF()
				}
				n, rerr := br.Read(data[off:])
				off += n
				if rerr != nil {
					return rerr
				}
			}
		}
		if err := ep.handleIncomingFrame(gen, h, data); err != nil {
			if errors.Is(err, errDraining) {
				return drainPeerEOF()
			}
			return err
		}
	}
}

func (ep *Endpoint) handleIncomingFrame(gen uint64, h wireHeader, data []byte) error {
	var onFinalAcked func()
	defer func() {
		if onFinalAcked != nil {
			onFinalAcked()
		}
	}()

	ep.mu.Lock()
	if ep.connGen != gen {
		ep.mu.Unlock()
		return net.ErrClosed
	}
	if ep.life == epStopping {
		ep.mu.Unlock()
		return errDraining
	}
	if ep.life != epAttached {
		ep.mu.Unlock()
		return net.ErrClosed
	}
	if !ep.validAckLocked(h.ack) {
		ep.mu.Unlock()
		return fmt.Errorf("aan: invalid ack %d (out %d)", h.ack, ep.outMsg)
	}
	onFinalAcked = ep.pruneAckedLocked(h.ack)
	ep.readState = readIdle
	ep.ctrlPending = ep.ctrl.len > 0
	ep.tx &^= txPing
	ep.resetAckLocked(time.Now())

	switch h.flags & kindMask {
	case kindAck:
		ep.mu.Unlock()
		return nil
	case kindPing:
		ep.tx |= txAck
		ep.txCond.Broadcast()
		ep.mu.Unlock()
		return nil
	case kindCtrl:
		ep.mu.Unlock()
		if onFinalAcked != nil {
			onFinalAcked()
			onFinalAcked = nil
		}
		if ep.cfg.OnControl != nil {
			ep.cfg.OnControl(h.typ, data)
		}
		return nil
	}
	if SeqLT(h.msg, ep.recvMsg) {
		ep.tx |= txAck
		ep.txCond.Broadcast()
		ep.mu.Unlock()
		return nil
	}
	if SeqGT(h.msg, ep.recvMsg) {
		ep.mu.Unlock()
		return fmt.Errorf("aan: sequence gap: got %d, want %d", h.msg, ep.recvMsg)
	}

	if ep.in.bytes+HdrSize+len(data) > MaxWindow*2 || ep.in.len >= MaxOutPackets*2 {
		ep.mu.Unlock()
		return errors.New("aan: receive window exceeded")
	}
	ep.in.push(packet{msg: h.msg, typ: h.typ, data: data})
	ep.recvMsg = h.msg + 1
	ep.rxCond.Broadcast()
	ep.mu.Unlock()
	return nil
}
