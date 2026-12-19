package fs

import (
	"cmp"
	"compress/flate"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
)

const (
	localCPGet      byte = 1
	localCPPut      byte = 2
	localCPSend     byte = 3
	localCPManifest byte = 4

	localCPFlagRecursive uint8 = 1 << 0
	localCPFlagInto      uint8 = 1 << 1
	localCPFlagSkip      uint8 = 1 << 2
	localCPFlagRaw       uint8 = 1 << 3

	localCPData  byte = 1
	localCPDone  byte = 2
	localCPError byte = 3

	localCPChunkSize     = 64 << 10
	maxStreamStatusBytes = 16 << 10
)

func appendCPMeta(subOp byte, flags uint8, parts ...string) ([]byte, error) {
	total := 2
	for _, s := range parts {
		if len(s) > peer.MaxMetaBytes {
			return nil, proto.BadInputf("cp argument exceeds %d bytes", peer.MaxMetaBytes)
		}
		total += 2 + len(s)
	}
	if total > peer.MaxMetaBytes {
		return nil, proto.BadInputf("cp metadata exceeds %d bytes", peer.MaxMetaBytes)
	}
	meta := make([]byte, 2, total)
	meta[0] = subOp
	meta[1] = flags
	for _, s := range parts {
		meta = peer.AppendMeta(meta, s)
	}
	return meta, nil
}

type localStreamWriter struct {
	w      io.Writer
	buf    []byte
	n      int
	closed bool
}

func newLocalStreamWriter(w io.Writer) *localStreamWriter { return &localStreamWriter{w: w} }

func (sw *localStreamWriter) flush() error {
	if sw.n == 0 {
		return nil
	}
	err := writeFSFrame(sw.w, localCPData, 0, sw.buf[:sw.n])
	sw.n = 0
	return err
}

func (sw *localStreamWriter) Write(p []byte) (int, error) {
	if sw.closed {
		return 0, io.ErrClosedPipe
	}
	if sw.buf == nil {
		sw.buf = make([]byte, localCPChunkSize)
	}
	written := 0
	for len(p) > 0 {
		k := copy(sw.buf[sw.n:], p)
		sw.n += k
		written += k
		p = p[k:]
		if sw.n == localCPChunkSize {
			if err := sw.flush(); err != nil {
				return written, err
			}
		}
	}
	return written, nil
}

func (sw *localStreamWriter) Close() error {
	if sw.closed {
		return nil
	}
	sw.closed = true
	err := sw.flush()
	sw.buf = nil
	if err != nil {
		return err
	}
	return writeFSFrame(sw.w, localCPDone, 0, nil)
}

func writeLocalCPStatus(w io.Writer, st peer.Status, msg string) error {
	if st == peer.StatusOK {
		return writeFSFrame(w, localCPDone, 0, nil)
	}
	if len(msg) > maxStreamStatusBytes {
		msg = msg[:maxStreamStatusBytes]
	}
	return writeFSFrame(w, localCPError, 0, newFSMsg().u8(uint8(st)).str(msg))
}

func decodeLocalCPStatus(op byte, payload []byte) (peer.Status, string, error) {
	switch op {
	case localCPDone:
		return peer.StatusOK, "", nil
	case localCPError:
		d := fsDec{b: payload}
		st := peer.Status(d.u8())
		msg := d.str()
		if d.err != nil || len(d.b) != 0 {
			return 0, "", errors.New("malformed local cp status frame")
		}
		return st, msg, nil
	default:
		return 0, "", fmt.Errorf("unexpected local cp status op %d", op)
	}
}

func readLocalCPStatus(r io.Reader) (peer.Status, string, error) {
	op, _, payload, err := readFSFrame(r)
	if err != nil {
		return 0, "", err
	}
	return decodeLocalCPStatus(op, payload)
}

type localStreamReader struct {
	r      io.Reader
	buf    []byte
	eof    bool
	rpcErr *peer.RPCError
}

func newLocalStreamReader(r io.Reader) *localStreamReader { return &localStreamReader{r: r} }

func (sr *localStreamReader) Read(p []byte) (int, error) {
	if sr.eof {
		if sr.rpcErr != nil {
			return 0, sr.rpcErr
		}
		return 0, io.EOF
	}
	for len(sr.buf) == 0 {
		op, _, payload, err := readFSFrame(sr.r)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return 0, io.ErrUnexpectedEOF
			}
			return 0, err
		}
		switch op {
		case localCPData:
			sr.buf = payload
		case localCPDone:
			sr.eof = true
			return 0, io.EOF
		case localCPError:
			st, msg, derr := decodeLocalCPStatus(op, payload)
			sr.eof = true
			if derr != nil {
				return 0, derr
			}
			sr.rpcErr = &peer.RPCError{Status: st, Msg: msg}
			return 0, sr.rpcErr
		default:
			return 0, fmt.Errorf("unexpected local cp stream op %d", op)
		}
	}
	n := copy(p, sr.buf)
	sr.buf = sr.buf[n:]
	return n, nil
}

func parsePeerPathMeta(meta []byte, defaultPath string) (peerName, p string, ok bool) {
	if len(meta) == 0 {
		return "", "", false
	}
	var rest []byte
	peerName, rest, ok = peer.ReadMeta(meta)
	if !ok {
		return "", "", false
	}
	if len(rest) > 0 {
		p, rest, ok = peer.ReadMeta(rest)
		if !ok || len(rest) != 0 {
			return "", "", false
		}
	}
	peerName = strings.TrimSpace(peerName)
	if peerName == "" {
		return "", "", false
	}
	return peerName, cmp.Or(p, defaultPath), true
}

func (ft *Tree) serveLocalCP(_ peer.Peer, w *peer.Responder, r *peer.Request) {
	if len(r.Meta) < 2 {
		w.Error(peer.StatusBadRequest, "malformed cp header")
		return
	}
	subOp, cpFlags, meta := r.Meta[0], r.Meta[1], r.Meta[2:]
	switch subOp {
	case localCPGet:
		ft.serveLocalCPGet(w, r, cpFlags, meta)
	case localCPPut:
		ft.serveLocalCPPut(w, r, cpFlags, meta)
	case localCPSend:
		ft.serveLocalCPSend(w, r, cpFlags, meta)
	case localCPManifest:
		ft.serveLocalCPManifest(w, r, cpFlags, meta)
	default:
		w.Error(peer.StatusBadRequest, "unsupported cp op")
	}
}

func (ft *Tree) serveLocalCPManifest(w *peer.Responder, r *peer.Request, cpFlags uint8, meta []byte) {
	if cpFlags&^(localCPFlagRecursive|localCPFlagInto) != 0 {
		w.Error(peer.StatusBadRequest, "unsupported cp flags")
		return
	}
	var peerName, p, rootName string
	if !peer.ReadMetaExact(meta, &peerName, &p, &rootName) {
		w.Error(peer.StatusBadRequest, "malformed manifest meta")
		return
	}
	peerName = strings.TrimSpace(peerName)
	if peerName == "" {
		w.Error(peer.StatusBadRequest, "missing peer")
		return
	}
	p = cmp.Or(p, ".")
	var flags uint8
	if cpFlags&localCPFlagRecursive != 0 {
		flags |= manifestRecursive
	}
	if cpFlags&localCPFlagInto != 0 {
		flags |= manifestInto
	}
	raw, trunc, err := ft.manifest(r.Context(), peerName, p, rootName, flags)
	if err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}
	var replyFlags uint8
	if trunc {
		replyFlags |= manifestRespTruncated
	}
	hc, release, ok := ft.acceptTrackedStream(w)
	if !ok {
		return
	}
	defer release()
	_ = writeFSFrame(hc, localCPData, 0, append(newFSMsg().u8(replyFlags), raw...))
}

func (ft *Tree) acceptTrackedStream(w *peer.Responder) (net.Conn, func(), bool) {
	hc, err := w.AcceptStream(nil)
	if err != nil {
		return nil, nil, false
	}
	untrack, ok := ft.gate.Track(hc)
	if !ok {
		return nil, nil, false
	}
	return hc, func() {
		untrack()
		_ = hc.Close()
	}, true
}

func validateLocalManifestBody(w *peer.Responder, body []byte) bool {
	if len(body) > maxCPManifestBytes {
		w.Error(peer.StatusTooLarge, "cp manifest exceeds limit")
		return false
	}
	if len(body) > 0 {
		if err := validateTarSkipManifest(body); err != nil {
			w.Error(peer.StatusBadRequest, err.Error())
			return false
		}
	}
	return true
}

func (ft *Tree) serveLocalCPGet(w *peer.Responder, r *peer.Request, cpFlags uint8, meta []byte) {
	if cpFlags&^localCPFlagRecursive != 0 {
		w.Error(peer.StatusBadRequest, "unsupported cp flags")
		return
	}
	peerName, p, ok := parsePeerPathMeta(meta, ".")
	if !ok {
		w.Error(peer.StatusBadRequest, "missing peer")
		return
	}
	if err := checkFSPaths(p); err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}
	if !validateLocalManifestBody(w, r.Body) {
		return
	}
	var flags uint8
	if cpFlags&localCPFlagRecursive != 0 {
		flags |= tarFlagMode
	}
	if len(r.Body) > 0 {
		flags |= tarFlagHaveManifest
	}
	req := newFSMsg().str(p).u8(flags)
	if len(r.Body) > 0 {
		req = append(req, r.Body...)
	}
	bulk, err := ft.openBulk(r.Context(), peerName, fsOpTarGet, req)
	if err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}
	defer bulk.Close()
	hc, release, ok := ft.acceptTrackedStream(w)
	if !ok {
		return
	}
	defer release()

	fr := flate.NewReader(bulk)
	sw := newLocalStreamWriter(hc)
	copyBuf := make([]byte, tarCopyBufSize)
	_, err = io.CopyBuffer(sw, fr, copyBuf)
	if cerr := fr.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = sw.flush()
	}
	if err != nil {
		if !errors.Is(err, net.ErrClosed) && !sys.IsPeerGoneErr(err) {
			ft.logf("yo cp get %s:%s: %v", peerName, p, err)
		}
		_ = writeLocalCPStatus(hc, fsRPCStatus(err), err.Error())
		return
	}
	_ = writeLocalCPStatus(hc, peer.StatusOK, "")
}

func (ft *Tree) serveLocalCPPut(w *peer.Responder, r *peer.Request, cpFlags uint8, meta []byte) {
	if cpFlags&^(localCPFlagInto|localCPFlagSkip|localCPFlagRaw) != 0 {
		w.Error(peer.StatusBadRequest, "unsupported cp flags")
		return
	}
	peerName, p, ok := parsePeerPathMeta(meta, ".")
	if !ok {
		w.Error(peer.StatusBadRequest, "missing peer")
		return
	}
	if err := checkFSPaths(p); err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}
	var flags uint8
	if cpFlags&localCPFlagInto != 0 {
		flags |= tarFlagMode
	}
	if cpFlags&localCPFlagSkip != 0 {
		flags |= tarFlagSkipUnchanged
	}
	if cpFlags&localCPFlagRaw != 0 {
		if cpFlags&(localCPFlagInto|localCPFlagSkip) != 0 {
			w.Error(peer.StatusBadRequest, "raw put cannot combine directory or skip flags")
			return
		}
		flags |= tarFlagRawFile
	}
	bulk, err := ft.openBulk(r.Context(), peerName, fsOpTarPut, newFSMsg().str(p).u8(flags))
	if err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}
	defer bulk.Close()
	defer ft.flushCaches(false)
	hc, release, ok := ft.acceptTrackedStream(w)
	if !ok {
		return
	}
	defer release()

	tp := startTarPut(bulk.conn, bulk.br, bulk, true, func() { _ = hc.SetReadDeadline(time.Now()) })
	body := &readErrTracker{r: newLocalStreamReader(hc)}
	copyBuf := make([]byte, tarCopyBufSize)
	_, cerr := io.CopyBuffer(tp, body, copyBuf)
	if body.err != nil {
		if err2 := tp.close(r.Context(), body.err); err2 != nil {
			if _, isFS := errors.AsType[*fsError](err2); isFS || errors.Is(body.err, os.ErrDeadlineExceeded) {
				_ = writeLocalCPStatus(hc, fsRPCStatus(err2), err2.Error())
				return
			}
		}
		_ = writeLocalCPStatus(hc, peer.StatusBadRequest, "read archive: "+body.err.Error())
		return
	}
	if err2 := tp.close(r.Context(), cerr); err2 != nil {
		_ = writeLocalCPStatus(hc, fsRPCStatus(err2), err2.Error())
		return
	}
	_ = writeLocalCPStatus(hc, peer.StatusOK, "")
}

func (ft *Tree) serveLocalCPSend(w *peer.Responder, r *peer.Request, cpFlags uint8, meta []byte) {
	if cpFlags&^(localCPFlagRecursive|localCPFlagInto|localCPFlagSkip) != 0 {
		w.Error(peer.StatusBadRequest, "unsupported cp flags")
		return
	}
	var srcPeer, srcPath, dstPeer, dstPath string
	if !peer.ReadMetaExact(meta, &srcPeer, &srcPath, &dstPeer, &dstPath) {
		w.Error(peer.StatusBadRequest, "malformed send meta")
		return
	}
	srcPeer = strings.TrimSpace(srcPeer)
	dstPeer = strings.TrimSpace(dstPeer)
	if srcPeer == "" || dstPeer == "" {
		w.Error(peer.StatusBadRequest, "missing peer")
		return
	}
	srcPath = cmp.Or(srcPath, ".")
	dstPath = cmp.Or(dstPath, ".")
	if err := checkFSPaths(srcPath, dstPath); err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}
	if !validateLocalManifestBody(w, r.Body) {
		return
	}

	var srcFlags, dstFlags uint8
	if cpFlags&localCPFlagRecursive != 0 {
		srcFlags |= tarFlagMode
	}
	if cpFlags&localCPFlagInto != 0 {
		dstFlags |= tarFlagMode
	}
	if cpFlags&localCPFlagSkip != 0 {
		dstFlags |= tarFlagSkipUnchanged
	}
	if len(r.Body) > 0 {
		srcFlags |= tarFlagHaveManifest
	}

	getReq := newFSMsg().str(srcPath).u8(srcFlags)
	if len(r.Body) > 0 {
		getReq = append(getReq, r.Body...)
	}
	srcBulk, err := ft.openBulk(r.Context(), srcPeer, fsOpTarGet, getReq)
	if err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}
	defer srcBulk.Close()

	dstBulk, err := ft.openBulk(r.Context(), dstPeer, fsOpTarPut, newFSMsg().str(dstPath).u8(dstFlags))
	if err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}
	defer dstBulk.Close()
	defer ft.flushCaches(false)

	hc, release, ok := ft.acceptTrackedStream(w)
	if !ok {
		return
	}
	defer release()

	tp := startTarPut(dstBulk.conn, dstBulk.br, dstBulk, false, func() { _ = srcBulk.conn.Close() })
	_, copyErr := io.CopyBuffer(tp, srcBulk, make([]byte, tarCopyBufSize))
	if err2 := tp.close(r.Context(), copyErr); err2 != nil {
		_ = writeLocalCPStatus(hc, fsRPCStatus(err2), err2.Error())
		return
	}
	_ = writeLocalCPStatus(hc, peer.StatusOK, "")
}

type readErrTracker struct {
	r   io.Reader
	err error
}

func (t *readErrTracker) Read(p []byte) (int, error) {
	n, err := t.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		t.err = err
	}
	return n, err
}
