package peer

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Hojun-Cho/yo/internal/sys"
)

const (
	HeadSize     = 10
	MaxMetaBytes = 16 << 10
	MaxBodyBytes = 2 << 20

	maxErrorBytes            = 16 << 10
	defaultReadHeaderTimeout = 10 * time.Second
	defaultWriteTimeout      = 30 * time.Second
	writeChunkSize           = 64 << 10
	localRPCTimeout          = 65 * time.Second
)

type Op uint8

const (
	OpFS       Op = 1
	OpCP       Op = 2
	OpWoL      Op = 3
	OpOpen     Op = 5
	OpCPUList  Op = 6
	OpCPUKill  Op = 7
	OpCPU      Op = 8
	OpNetDial  Op = 9
	OpSnarf    Op = 10
	OpPeerSync Op = 11
)

type Status uint8

const (
	StatusOK          Status = 0
	StatusBadRequest  Status = 1
	StatusForbidden   Status = 2
	StatusNotFound    Status = 3
	StatusConflict    Status = 4
	StatusTooLarge    Status = 5
	StatusTooMany     Status = 6
	StatusInternal    Status = 7
	StatusBadGateway  Status = 8
	StatusUnavailable Status = 9
)

func (s Status) Permanent() bool {
	return s >= StatusBadRequest && s <= StatusTooLarge
}

var statusNames = [...]string{
	StatusOK:          "ok",
	StatusBadRequest:  "bad request",
	StatusForbidden:   "forbidden",
	StatusNotFound:    "not found",
	StatusConflict:    "conflict",
	StatusTooLarge:    "payload too large",
	StatusTooMany:     "too many requests",
	StatusInternal:    "internal error",
	StatusBadGateway:  "bad gateway",
	StatusUnavailable: "service unavailable",
}

func (s Status) String() string {
	if int(s) < len(statusNames) {
		return statusNames[s]
	}
	return fmt.Sprintf("status %d", s)
}

const (
	FlagStream     uint8 = 1 << 0
	FlagReveal     uint8 = 1 << 1
	FlagResume     uint8 = 1 << 2
	FlagWrite      uint8 = 1 << 3
	flagStreamSelf uint8 = 1 << 6
	FlagTarget     uint8 = 1 << 7
)

func encodeHead(dst *[HeadSize]byte, code, flags uint8, metaLen uint16, bodyLen uint32) {
	dst[0] = 'Y'
	dst[1] = '3'
	dst[2] = code
	dst[3] = flags
	binary.BigEndian.PutUint16(dst[4:6], metaLen)
	binary.BigEndian.PutUint32(dst[6:10], bodyLen)
}

func decodeHead(b [HeadSize]byte) (code, flags uint8, metaLen uint16, bodyLen uint32, ok bool) {
	if b[0] != 'Y' || b[1] != '3' {
		return 0, 0, 0, 0, false
	}
	return b[2], b[3], binary.BigEndian.Uint16(b[4:6]), binary.BigEndian.Uint32(b[6:10]), true
}

func AppendMeta(dst []byte, s string) []byte {
	if len(s) > 0xffff {
		panic(fmt.Sprintf("peer: meta string %d exceeds 65535", len(s)))
	}
	dst = binary.BigEndian.AppendUint16(dst, uint16(len(s)))
	return append(dst, s...)
}

func ReadMeta(b []byte) (string, []byte, bool) {
	if len(b) < 2 {
		return "", nil, false
	}
	n := int(binary.BigEndian.Uint16(b[:2]))
	if len(b)-2 < n {
		return "", nil, false
	}
	return string(b[2 : 2+n]), b[2+n:], true
}

func ReadMetaExact(b []byte, dst ...*string) bool {
	rest := b
	for _, p := range dst {
		s, next, ok := ReadMeta(rest)
		if !ok {
			return false
		}
		*p = s
		rest = next
	}
	return len(rest) == 0
}

func AppendMetaSlice(dst []byte, ss []string) []byte {
	if len(ss) > 0xffff {
		panic(fmt.Sprintf("peer: meta slice %d exceeds 65535", len(ss)))
	}
	dst = binary.BigEndian.AppendUint16(dst, uint16(len(ss)))
	for _, s := range ss {
		dst = AppendMeta(dst, s)
	}
	return dst
}

func ReadMetaSlice(b []byte) ([]string, []byte, bool) {
	if len(b) < 2 {
		return nil, nil, false
	}
	count := int(binary.BigEndian.Uint16(b[:2]))
	rest := b[2:]
	if count == 0 {
		return nil, rest, true
	}
	if count > len(rest)/2 {
		return nil, nil, false
	}
	out := make([]string, count)
	for i := range count {
		var ok bool
		out[i], rest, ok = ReadMeta(rest)
		if !ok {
			return nil, nil, false
		}
	}
	return out, rest, true
}

type Request struct {
	Op         Op
	Flags      uint8
	Meta       []byte
	Body       []byte
	RemoteAddr string
	Target     string
	ctx        context.Context
}

func (r *Request) Context() context.Context { return r.ctx }

type Reply struct {
	Flags uint8
	Meta  []byte
	Body  []byte
}

type RPCError struct {
	Status Status
	Msg    string
}

func (e *RPCError) Error() string {
	if e.Msg != "" {
		return e.Msg
	}
	return e.Status.String()
}

func (e *RPCError) Permanent() bool { return e.Status.Permanent() }

func proxyErrStatus(err error) Status {
	if re, ok := errors.AsType[*RPCError](err); ok && re.Permanent() {
		return re.Status
	}
	return StatusBadGateway
}

type HandlerFunc func(caller Peer, w *Responder, r *Request)

type RouteMode uint8

const (
	RouteLocal  RouteMode = 1 << iota // accepted on local Unix/npipe listener
	RoutePeer                         // accepted on TCP peer listener
	RouteTarget                       // local accepts FlagTarget (first meta string popped into r.Target)
	RouteProxy                        // local FlagTarget resolving to a remote peer auto-proxies with same Op
	RouteResume                       // local accepts FlagResume and waits on Gate when paused
	RouteUnary                        // accepts requests without FlagStream even when FlagStream is allowed
	RouteBoth   = RouteLocal | RoutePeer
	RouteAuto   = RouteLocal | RoutePeer | RouteTarget | RouteProxy
)

func validateFlags(w *Responder, r *Request, acceptFlags uint8, requireStream bool) bool {
	if r.Flags&^acceptFlags != 0 {
		w.Error(StatusBadRequest, "unsupported flags")
		return false
	}
	if requireStream && r.Flags&FlagStream == 0 {
		w.Error(StatusBadRequest, "stream flag required")
		return false
	}
	return true
}

type route struct {
	h     HandlerFunc
	mode  RouteMode
	flags uint8
}

// Router dispatches local and peer RPC ops and proxies targeted requests.
type Router struct {
	Node *Node
	tab  [256]route
}

func (rt *Router) Handle(op Op, mode RouteMode, flags uint8, h HandlerFunc) {
	rt.tab[op] = route{h: h, mode: mode, flags: flags}
}

func (rt *Router) gate() *StreamGate {
	if rt.Node != nil {
		return rt.Node.gate
	}
	return nil
}

func (rt *Router) Serve(caller Peer, w *Responder, r *Request) {
	route := rt.tab[r.Op]
	if route.h == nil {
		w.Error(StatusBadRequest, "unsupported op")
		return
	}
	var acceptFlags uint8
	if caller.Local {
		if route.mode&RouteLocal == 0 {
			w.Error(StatusBadRequest, "unsupported op")
			return
		}
		acceptFlags = route.flags
		if route.mode&RouteTarget != 0 {
			acceptFlags |= FlagTarget
		}
		if route.mode&RouteResume != 0 {
			acceptFlags |= FlagResume
		}
	} else {
		if route.mode&RoutePeer == 0 {
			w.Error(StatusBadRequest, "unsupported op")
			return
		}
		acceptFlags = route.flags
	}
	if !validateFlags(w, r, acceptFlags, acceptFlags&FlagStream != 0 && route.mode&RouteUnary == 0) {
		return
	}
	gate := rt.gate()
	if caller.Local && route.mode&RouteResume != 0 && gate != nil && gate.Paused() {
		if r.Flags&FlagResume == 0 || !w.waitGate(gate) {
			w.Error(StatusUnavailable, "node is paused")
			return
		}
	}
	if caller.Local && r.Flags&FlagTarget != 0 {
		target, rest, ok := ReadMeta(r.Meta)
		if !ok {
			w.Error(StatusBadRequest, "malformed target meta")
			return
		}
		r.Flags &^= FlagTarget
		r.Meta = rest
		r.Target = strings.TrimSpace(target)
		if route.mode&RouteProxy != 0 && rt.Node != nil {
			lp, err := ResolveLocalPeer(rt.Node.Net(), r.Target)
			if err != nil {
				w.Error(StatusBadRequest, err.Error())
				return
			}
			w.selfName = lp.SelfHost
			if !lp.IsSelf {
				fwdFlags := r.Flags & route.flags
				if r.Flags&FlagStream != 0 {
					ProxyPeerStream(w, r, rt.Node.DialPeer, gate, lp.Peer.Addr, r.Op, fwdFlags, r.Meta, r.Body, cmp.Or(lp.Peer.Name, r.Target))
				} else {
					ProxyCall(w, r, rt.Node.DialPeer, lp.Peer.Addr, r.Op, fwdFlags, r.Meta, r.Body, defaultStreamOpenTimeout)
				}
				return
			}
			r.Target = lp.SelfHost
			if caller.Name == "" {
				caller.Name = lp.SelfHost
			}
		}
	} else if caller.Local && rt.Node != nil {
		w.selfName = rt.Node.SelfName()
		if caller.Name == "" {
			caller.Name = w.selfName
		}
	}
	route.h(caller, w, r)
}

type responderState uint8

const (
	responderOpen responderState = iota
	responderWritten
	responderHijacked
)

// Responder writes a single RPC reply or hijacks the connection for a stream.
type Responder struct {
	conn     net.Conn
	ctx      context.Context
	reqFlags uint8
	selfName string
	state    responderState
}

func (w *Responder) OK(flags uint8, meta, body []byte) {
	if w.state != responderOpen {
		return
	}
	w.state = responderWritten
	if len(meta) > MaxMetaBytes || len(body) > MaxBodyBytes {
		_ = writeWireMsg(w.conn, w.ctx, uint8(StatusInternal), 0, nil, []byte("reply exceeds wire limit"), defaultWriteTimeout)
		return
	}
	_ = writeWireMsg(w.conn, w.ctx, uint8(StatusOK), flags&^FlagStream, meta, body, defaultWriteTimeout)
}

func (w *Responder) Error(status Status, msg string) {
	if w.state != responderOpen {
		return
	}
	w.state = responderWritten
	if len(msg) > maxErrorBytes {
		msg = msg[:maxErrorBytes]
	}
	_ = writeWireMsg(w.conn, w.ctx, uint8(status), 0, nil, []byte(msg), defaultWriteTimeout)
}

func (w *Responder) waitGate(gate *StreamGate) bool {
	if !gate.Paused() {
		return !gate.Closed()
	}
	_ = w.conn.SetReadDeadline(time.Time{})
	waitCtx, cancel := context.WithCancel(w.ctx)
	defer cancel()
	watchDone := make(chan struct{})
	go func() {
		defer close(watchDone)
		var b [1]byte
		_, _ = w.conn.Read(b[:])
		cancel()
	}()
	open := gate.waitOpen(waitCtx)
	_ = w.conn.SetReadDeadline(time.Now())
	<-watchDone
	_ = w.conn.SetReadDeadline(time.Time{})
	return open
}

func (w *Responder) AcceptStream(meta []byte) (net.Conn, error) {
	if w.state != responderOpen {
		return nil, errors.New("yo response already written")
	}
	if w.reqFlags&FlagStream == 0 {
		w.Error(StatusBadRequest, "stream flag required")
		return nil, errors.New("yo stream flag required")
	}
	replyFlags := FlagStream
	if w.selfName != "" {
		replyFlags |= flagStreamSelf
		prefixed := make([]byte, 0, 2+len(w.selfName)+len(meta))
		prefixed = AppendMeta(prefixed, w.selfName)
		meta = append(prefixed, meta...)
	}
	if len(meta) > MaxMetaBytes {
		w.Error(StatusInternal, "stream meta exceeds limit")
		return nil, errors.New("yo stream meta exceeds limit")
	}
	if w.ctx.Err() != nil {
		w.state = responderWritten
		_ = w.conn.Close()
		return nil, w.ctx.Err()
	}
	if err := writeWireMsg(w.conn, w.ctx, uint8(StatusOK), replyFlags, meta, nil, defaultReadHeaderTimeout); err != nil {
		w.state = responderWritten
		_ = w.conn.Close()
		return nil, err
	}
	w.state = responderHijacked
	_ = w.conn.SetDeadline(time.Time{})
	return w.conn, nil
}

func writeWireMsg(conn net.Conn, ctx context.Context, code, flags uint8, meta, body []byte, timeout time.Duration) error {
	if ctx.Err() != nil {
		return ctx.Err()
	}
	dw := sys.DeadlineWriter{
		W: conn,
		IODeadline: sys.IODeadline{
			Set:     conn.SetWriteDeadline,
			Timeout: timeout,
			Ctx:     ctx,
		},
		MaxChunk: writeChunkSize,
	}
	defer dw.Clear()

	const maxCoalesce = 1024
	var stack [maxCoalesce]byte
	if total := HeadSize + len(meta) + len(body); total <= maxCoalesce {
		buf := stack[:total]
		encodeHead((*[HeadSize]byte)(buf[:HeadSize]), code, flags, uint16(len(meta)), uint32(len(body)))
		copy(buf[HeadSize:], meta)
		copy(buf[HeadSize+len(meta):], body)
		_, err := dw.Write(buf)
		return err
	}
	encodeHead((*[HeadSize]byte)(stack[:HeadSize]), code, flags, uint16(len(meta)), uint32(len(body)))
	if _, err := dw.Write(stack[:HeadSize]); err != nil {
		return err
	}
	if len(meta) > 0 {
		if _, err := dw.Write(meta); err != nil {
			return err
		}
	}
	if len(body) > 0 {
		if _, err := dw.Write(body); err != nil {
			return err
		}
	}
	return nil
}

func readFullDeadline(conn net.Conn, ctx context.Context, buf []byte, timeout time.Duration) error {
	if len(buf) == 0 {
		return nil
	}
	dl := sys.IODeadline{
		Set:     conn.SetReadDeadline,
		Timeout: timeout,
		Ctx:     ctx,
	}
	if err := dl.Arm(); err != nil {
		return err
	}
	_, err := io.ReadFull(conn, buf)
	return err
}

func readPayloadDeadline(conn net.Conn, ctx context.Context, total int, timeout time.Duration) ([]byte, error) {
	if total == 0 {
		return nil, nil
	}
	dl := sys.IODeadline{
		Set:     conn.SetReadDeadline,
		Timeout: timeout,
		Ctx:     ctx,
	}
	buf := make([]byte, 0, min(total, writeChunkSize))
	for len(buf) < total {
		want := min(total-len(buf), writeChunkSize)
		old := len(buf)
		buf = slices.Grow(buf, want)[:old+want]
		if err := dl.Arm(); err != nil {
			return nil, err
		}
		if _, err := io.ReadFull(conn, buf[old:]); err != nil {
			return nil, err
		}
	}
	return buf, nil
}

func readMetaBody(conn net.Conn, ctx context.Context, metaLen uint16, bodyLen uint32, timeout time.Duration) (meta, body []byte, err error) {
	buf, err := readPayloadDeadline(conn, ctx, int(metaLen)+int(bodyLen), timeout)
	if err != nil {
		return nil, nil, err
	}
	if metaLen > 0 {
		meta = buf[:metaLen:metaLen]
	}
	if bodyLen > 0 {
		body = buf[metaLen:]
	}
	return meta, body, nil
}

// ServeConn reads one framed RPC request from conn and dispatches it to h.
func ServeConn(ctx context.Context, conn net.Conn, h func(*Responder, *Request), readHeaderTimeout time.Duration) {
	if readHeaderTimeout <= 0 {
		readHeaderTimeout = defaultReadHeaderTimeout
	}
	resp := Responder{
		conn: conn,
		ctx:  ctx,
	}
	defer func() {
		if resp.state != responderHijacked {
			_ = conn.Close()
		}
	}()
	if ctx.Err() != nil {
		return
	}

	var hdr [HeadSize]byte
	if err := readFullDeadline(conn, ctx, hdr[:], readHeaderTimeout); err != nil {
		return
	}
	code, flags, metaLen, bodyLen, ok := decodeHead(hdr)
	if !ok {
		return
	}
	if int(metaLen) > MaxMetaBytes {
		_ = writeWireMsg(conn, ctx, uint8(StatusTooLarge), 0, nil, []byte("request meta exceeds limit"), defaultReadHeaderTimeout)
		return
	}
	if bodyLen > MaxBodyBytes {
		_ = writeWireMsg(conn, ctx, uint8(StatusTooLarge), 0, nil, []byte("request body exceeds limit"), defaultReadHeaderTimeout)
		return
	}

	meta, body, err := readMetaBody(conn, ctx, metaLen, bodyLen, readHeaderTimeout)
	if err != nil {
		return
	}
	_ = conn.SetReadDeadline(time.Time{})

	var remoteAddr string
	if ra := conn.RemoteAddr(); ra != nil {
		remoteAddr = ra.String()
	}
	req := Request{
		Op:         Op(code),
		Flags:      flags,
		Meta:       meta,
		Body:       body,
		RemoteAddr: remoteAddr,
		ctx:        ctx,
	}
	resp.reqFlags = flags
	h(&resp, &req)
	if resp.state == responderOpen {
		resp.OK(0, nil, nil)
	}
}

func isTransientAcceptErr(err error) bool {
	if isTransientAcceptSyscall(err) {
		return true
	}
	var ne net.Error
	return errors.As(err, &ne) && ne.Timeout()
}

const maxServeConns = 4096

// AcceptConn accepts the next connection, retrying transient errors with
// bounded backoff. It returns (nil, nil) once done is closed or ln is closed.
func AcceptConn(done <-chan struct{}, ln net.Listener) (net.Conn, error) {
	var backoff time.Duration
	for {
		conn, err := ln.Accept()
		if err == nil {
			return conn, nil
		}
		select {
		case <-done:
			return nil, nil
		default:
		}
		if errors.Is(err, net.ErrClosed) {
			return nil, nil
		}
		if !isTransientAcceptErr(err) {
			return nil, err
		}
		if backoff == 0 {
			backoff = 5 * time.Millisecond
		} else {
			backoff = min(backoff*2, 200*time.Millisecond)
		}
		t := time.NewTimer(backoff)
		select {
		case <-done:
			t.Stop()
			return nil, nil
		case <-t.C:
		}
	}
}

func ServeListener(ctx context.Context, ln net.Listener, h func(*Responder, *Request), readHeaderTimeout time.Duration) error {
	srvCtx, cancel := context.WithCancel(ctx)
	var (
		activeMu sync.Mutex
		active   = make(map[net.Conn]struct{})
		wg       sync.WaitGroup
		sem      = make(chan struct{}, maxServeConns)
	)
	closeActive := func() {
		_ = ln.Close()
		activeMu.Lock()
		conns := make([]net.Conn, 0, len(active))
		for c := range active {
			conns = append(conns, c)
		}
		activeMu.Unlock()
		for _, c := range conns {
			_ = c.Close()
		}
	}
	stopClose := context.AfterFunc(srvCtx, closeActive)
	defer func() {
		stopClose()
		cancel()
		closeActive()
		wg.Wait()
	}()

	for {
		conn, err := AcceptConn(srvCtx.Done(), ln)
		if conn == nil {
			return err
		}
		select {
		case sem <- struct{}{}:
		default:
			_ = conn.Close()
			continue
		}
		activeMu.Lock()
		if srvCtx.Err() != nil {
			activeMu.Unlock()
			<-sem
			_ = conn.Close()
			return nil
		}
		active[conn] = struct{}{}
		activeMu.Unlock()

		wg.Add(1)
		go func(c net.Conn) {
			defer wg.Done()
			defer func() { <-sem }()
			defer func() {
				activeMu.Lock()
				delete(active, c)
				activeMu.Unlock()
			}()
			ServeConn(srvCtx, c, h, readHeaderTimeout)
		}(conn)
	}
}

type wireReplyHead struct {
	status  Status
	flags   uint8
	metaLen uint16
	bodyLen uint32
}

type dialedCall struct {
	conn       net.Conn
	head       wireReplyHead
	stopCancel func() bool
	timeout    time.Duration
}

func (d *dialedCall) finishCancel(ctx context.Context, cause error) error {
	if d.stopCancel != nil {
		d.stopCancel()
	}
	if cerr := ctx.Err(); cerr != nil {
		return cerr
	}
	if errors.Is(cause, os.ErrDeadlineExceeded) {
		if dl, ok := ctx.Deadline(); ok && !time.Now().Before(dl) {
			return context.DeadlineExceeded
		}
	}
	return cause
}

func (d *dialedCall) fail(ctx context.Context, cause error) error {
	err := d.finishCancel(ctx, cause)
	_ = d.conn.Close()
	return err
}

func dialAndReadReplyHead(
	ctx context.Context,
	dialFn func(context.Context, string, string) (net.Conn, error),
	network, addr string,
	op Op, flags uint8, meta, body []byte,
	timeout time.Duration,
) (dialedCall, error) {
	if len(meta) > MaxMetaBytes {
		return dialedCall{}, fmt.Errorf("yo meta %d exceeds %d", len(meta), MaxMetaBytes)
	}
	if len(body) > MaxBodyBytes {
		return dialedCall{}, fmt.Errorf("yo body %d exceeds %d", len(body), MaxBodyBytes)
	}
	if err := ctx.Err(); err != nil {
		return dialedCall{}, err
	}
	if timeout <= 0 {
		timeout = defaultWriteTimeout
	}
	dialCtx, dialCancel := context.WithTimeout(ctx, timeout)
	defer dialCancel()
	if dialFn == nil {
		d := net.Dialer{Timeout: timeout}
		dialFn = d.DialContext
	}
	conn, err := dialFn(dialCtx, network, addr)
	if err != nil {
		return dialedCall{}, err
	}
	dc := dialedCall{conn: conn, timeout: timeout}
	if ctx.Done() != nil {
		dc.stopCancel = context.AfterFunc(ctx, func() {
			_ = conn.Close()
		})
	}
	if err := writeWireMsg(conn, ctx, uint8(op), flags, meta, body, timeout); err != nil {
		return dialedCall{}, dc.fail(ctx, err)
	}
	var raw [HeadSize]byte
	if err := readFullDeadline(conn, ctx, raw[:], timeout); err != nil {
		return dialedCall{}, dc.fail(ctx, err)
	}
	code, rflags, metaLen, bodyLen, ok := decodeHead(raw)
	if !ok || int(metaLen) > MaxMetaBytes {
		return dialedCall{}, dc.fail(ctx, errors.New("yo invalid reply header"))
	}
	dc.head = wireReplyHead{
		status:  Status(code),
		flags:   rflags,
		metaLen: metaLen,
		bodyLen: bodyLen,
	}
	return dc, nil
}

// Call dials network/addr, sends one RPC request, and returns its reply.
func Call(
	ctx context.Context,
	dialFn func(context.Context, string, string) (net.Conn, error),
	network, addr string,
	op Op, flags uint8, meta, body []byte,
	timeout time.Duration,
) (Reply, error) {
	if flags&FlagStream != 0 {
		return Reply{}, errors.New("yo Call does not accept FlagStream")
	}
	dc, err := dialAndReadReplyHead(ctx, dialFn, network, addr, op, flags, meta, body, timeout)
	if err != nil {
		return Reply{}, err
	}
	defer dc.conn.Close()
	if dc.head.status != StatusOK {
		return Reply{}, dc.finishCancel(ctx, &RPCError{Status: dc.head.status, Msg: readReplyErrorMsg(dc, ctx)})
	}
	if dc.head.bodyLen > MaxBodyBytes {
		return Reply{}, dc.finishCancel(ctx, fmt.Errorf("yo reply body %d exceeds %d", dc.head.bodyLen, MaxBodyBytes))
	}
	rmeta, rbody, err := readMetaBody(dc.conn, ctx, dc.head.metaLen, dc.head.bodyLen, dc.timeout)
	if err != nil {
		return Reply{}, dc.finishCancel(ctx, err)
	}
	if err := dc.finishCancel(ctx, nil); err != nil {
		return Reply{}, err
	}
	return Reply{Flags: dc.head.flags, Meta: rmeta, Body: rbody}, nil
}

func readReplyErrorMsg(dc dialedCall, ctx context.Context) string {
	dl := sys.IODeadline{Set: dc.conn.SetReadDeadline, Timeout: dc.timeout, Ctx: ctx}
	if dl.Arm() != nil {
		return ""
	}
	if dc.head.metaLen > 0 {
		if _, err := io.CopyN(io.Discard, dc.conn, int64(dc.head.metaLen)); err != nil {
			return ""
		}
	}
	if dc.head.bodyLen == 0 {
		return ""
	}
	buf := make([]byte, int(min(dc.head.bodyLen, uint32(maxErrorBytes))))
	if k, _ := io.ReadFull(dc.conn, buf); k > 0 {
		return strings.TrimSpace(string(buf[:k]))
	}
	return ""
}

func ProxyCall(
	w *Responder,
	r *Request,
	dialPeer func(context.Context, string, string) (net.Conn, error),
	addr string,
	op Op,
	flags uint8,
	meta, body []byte,
	timeout time.Duration,
) {
	if timeout <= 0 {
		timeout = defaultWriteTimeout
	}
	ctx, cancel := context.WithTimeout(r.Context(), timeout)
	rep, err := Call(ctx, dialPeer, "tcp", addr, op, flags, meta, body, timeout)
	cancel()
	if err != nil {
		w.Error(proxyErrStatus(err), err.Error())
		return
	}
	w.OK(rep.Flags, rep.Meta, rep.Body)
}

// OpenStream dials network/addr, negotiates a stream handoff, and returns the raw conn.
func OpenStream(
	ctx context.Context,
	dialFn func(context.Context, string, string) (net.Conn, error),
	network, addr string,
	op Op, flags uint8, meta, body []byte,
	timeout time.Duration,
) (net.Conn, StreamHead, error) {
	dc, err := dialAndReadReplyHead(ctx, dialFn, network, addr, op, flags|FlagStream, meta, body, timeout)
	if err != nil {
		return nil, StreamHead{}, err
	}
	if dc.head.status != StatusOK {
		return nil, StreamHead{}, dc.fail(ctx, &RPCError{Status: dc.head.status, Msg: readReplyErrorMsg(dc, ctx)})
	}
	if dc.head.flags&FlagStream == 0 || dc.head.bodyLen != 0 {
		return nil, StreamHead{}, dc.fail(ctx, errors.New("yo server rejected stream handoff"))
	}
	var rmeta []byte
	if dc.head.metaLen > 0 {
		rmeta = make([]byte, dc.head.metaLen)
		if err := readFullDeadline(dc.conn, ctx, rmeta, dc.timeout); err != nil {
			return nil, StreamHead{}, dc.fail(ctx, err)
		}
	}
	if err := dc.finishCancel(ctx, nil); err != nil {
		_ = dc.conn.Close()
		return nil, StreamHead{}, err
	}
	_ = dc.conn.SetDeadline(time.Time{})
	var selfName string
	if dc.head.flags&flagStreamSelf != 0 {
		var ok bool
		selfName, rmeta, ok = ReadMeta(rmeta)
		if !ok {
			_ = dc.conn.Close()
			return nil, StreamHead{}, errors.New("yo server sent malformed stream self meta")
		}
	}
	peerName, peerOS, extra := unpackStreamMeta(rmeta)
	return dc.conn, StreamHead{
		Peer:   peerName,
		PeerOS: peerOS,
		Self:   selfName,
		Extra:  extra,
	}, nil
}

type LocalDialError struct {
	Socket string
	Err    error
}

func (e *LocalDialError) Error() string { return e.Err.Error() }
func (e *LocalDialError) Unwrap() error { return e.Err }

// LocalClient sends RPCs and stream handoffs to the local daemon socket.
type LocalClient struct {
	Socket string
	Dial   func(ctx context.Context, network, addr string) (net.Conn, error)
}

func NewLocalClient(socketPath string) *LocalClient {
	return &LocalClient{Socket: socketPath}
}

func (c *LocalClient) socketPath() string {
	return cmp.Or(c.Socket, sys.DefaultSocketPath())
}

func (c *LocalClient) dialConn(ctx context.Context, _, sock string) (net.Conn, error) {
	var (
		conn net.Conn
		err  error
	)
	if c.Dial != nil {
		conn, err = c.Dial(ctx, "localapi", sock)
	} else {
		conn, err = dialLocalSocket(ctx, sock)
	}
	if err != nil {
		return nil, &LocalDialError{Socket: sock, Err: err}
	}
	return conn, nil
}

func prependTargetMeta(target string, meta []byte) ([]byte, error) {
	if len(target) > MaxMetaBytes || 2+len(target)+len(meta) > MaxMetaBytes {
		return nil, fmt.Errorf("yo meta %d exceeds %d", 2+len(target)+len(meta), MaxMetaBytes)
	}
	out := make([]byte, 0, 2+len(target)+len(meta))
	out = AppendMeta(out, target)
	return append(out, meta...), nil
}

func (c *LocalClient) Call(ctx context.Context, op Op, flags uint8, meta, body []byte) (Reply, error) {
	return Call(ctx, c.dialConn, "localapi", c.socketPath(), op, flags, meta, body, localRPCTimeout)
}

func (c *LocalClient) CallTarget(ctx context.Context, target string, op Op, flags uint8, meta, body []byte) (Reply, error) {
	if target != "" {
		var err error
		meta, err = prependTargetMeta(target, meta)
		if err != nil {
			return Reply{}, err
		}
		flags |= FlagTarget
	}
	return c.Call(ctx, op, flags, meta, body)
}

func (c *LocalClient) OpenStream(ctx context.Context, op Op, flags uint8, meta, body []byte) (net.Conn, StreamHead, error) {
	return OpenStream(ctx, c.dialConn, "localapi", c.socketPath(), op, flags, meta, body, localRPCTimeout)
}

func (c *LocalClient) OpenTargetStream(ctx context.Context, target string, op Op, flags uint8, meta, body []byte) (net.Conn, StreamHead, error) {
	if target != "" {
		var err error
		meta, err = prependTargetMeta(target, meta)
		if err != nil {
			return nil, StreamHead{}, err
		}
		flags |= FlagTarget
	}
	return c.OpenStream(ctx, op, flags, meta, body)
}
