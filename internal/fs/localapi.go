package fs

import (
	"cmp"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"path"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
)

const (
	localCPGet  byte = 1
	localCPPut  byte = 2
	localCPHome byte = 3

	localCPFlagInto uint8 = 1 << 0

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
		n := maxStreamStatusBytes
		for n > 0 && !utf8.RuneStart(msg[n]) {
			n--
		}
		msg = msg[:n]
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
	r   io.Reader
	buf []byte
	err error
}

func newLocalStreamReader(r io.Reader) *localStreamReader { return &localStreamReader{r: r} }

func (sr *localStreamReader) Read(p []byte) (int, error) {
	if sr.err != nil {
		return 0, sr.err
	}
	for len(sr.buf) == 0 {
		op, _, payload, err := readFSFrame(sr.r)
		if err != nil {
			if errors.Is(err, io.EOF) {
				err = io.ErrUnexpectedEOF
			}
			sr.err = err
			return 0, err
		}
		switch op {
		case localCPData:
			sr.buf = payload
		case localCPDone:
			sr.err = io.EOF
			return 0, io.EOF
		case localCPError:
			st, msg, derr := decodeLocalCPStatus(op, payload)
			if derr != nil {
				sr.err = derr
				return 0, derr
			}
			sr.err = &peer.RPCError{Status: st, Msg: msg}
			return 0, sr.err
		default:
			sr.err = fmt.Errorf("unexpected local cp stream op %d", op)
			return 0, sr.err
		}
	}
	n := copy(p, sr.buf)
	sr.buf = sr.buf[n:]
	return n, nil
}

type localCPOp struct {
	stream bool
	h      func(*Tree, *peer.Responder, *peer.Request, uint8, []byte)
}

var localCPOps = [...]localCPOp{
	localCPGet:  {stream: true, h: (*Tree).serveLocalCPGet},
	localCPPut:  {stream: true, h: (*Tree).serveLocalCPPut},
	localCPHome: {h: (*Tree).serveLocalCPHome},
}

func (ft *Tree) serveLocalCP(_ peer.Peer, w *peer.Responder, r *peer.Request) {
	if len(r.Meta) < 2 {
		w.Error(peer.StatusBadRequest, "malformed cp header")
		return
	}
	subOp, cpFlags, meta := r.Meta[0], r.Meta[1], r.Meta[2:]
	if int(subOp) >= len(localCPOps) || localCPOps[subOp].h == nil {
		w.Error(peer.StatusBadRequest, "unsupported cp op")
		return
	}
	op := localCPOps[subOp]
	isStream := r.Flags&peer.FlagStream != 0
	if op.stream != isStream {
		if op.stream {
			w.Error(peer.StatusBadRequest, "stream flag required")
		} else {
			w.Error(peer.StatusBadRequest, "unexpected stream flag")
		}
		return
	}
	if !op.stream && len(r.Body) != 0 {
		w.Error(peer.StatusBadRequest, "unexpected body")
		return
	}
	op.h(ft, w, r, cpFlags, meta)
}

func (ft *Tree) serveLocalCPHome(w *peer.Responder, r *peer.Request, cpFlags uint8, meta []byte) {
	if cpFlags != 0 {
		w.Error(peer.StatusBadRequest, "unsupported cp flags")
		return
	}
	var peerName string
	if !peer.ReadMetaExact(meta, &peerName) {
		w.Error(peer.StatusBadRequest, "malformed home meta")
		return
	}
	peerName = strings.TrimSpace(peerName)
	if peerName == "" {
		w.Error(peer.StatusBadRequest, "missing peer")
		return
	}
	home, err := ft.peerHome(r.Context(), peerName)
	if err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}
	if home == "" {
		w.Error(peer.StatusNotFound, "home directory unavailable")
		return
	}
	w.OK(0, nil, []byte(home))
}

func (ft *Tree) acceptTrackedStream(w *peer.Responder, extra []byte) (net.Conn, func(), bool) {
	var head []byte
	if len(extra) > 0 {
		head = peer.PackStreamMeta("", "", extra)
	}
	hc, err := w.AcceptStream(head)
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

func joinRemotePath(dir, name string) string {
	switch dir {
	case "", ".":
		return name
	case "/":
		return "/" + name
	default:
		return strings.TrimSuffix(dir, "/") + "/" + name
	}
}

func validBaseName(name string) bool {
	return name != "" && name != "." && name != ".." && !strings.ContainsAny(name, "/\\\x00")
}

func (ft *Tree) serveLocalCPGet(w *peer.Responder, r *peer.Request, cpFlags uint8, meta []byte) {
	if cpFlags != 0 || len(r.Body) != 0 {
		w.Error(peer.StatusBadRequest, "unsupported cp flags or body")
		return
	}
	var peerName, p string
	if !peer.ReadMetaExact(meta, &peerName, &p) {
		w.Error(peer.StatusBadRequest, "malformed get meta")
		return
	}
	peerName = strings.TrimSpace(peerName)
	p = cmp.Or(p, ".")
	if peerName == "" {
		w.Error(peer.StatusBadRequest, "missing peer")
		return
	}
	if err := checkFSPaths(p); err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}

	ctx := r.Context()
	data, eof, attr, err := ft.read(ctx, peerName, p, 0, maxFSIOLen)
	if err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}

	var modeBuf [4]byte
	binary.BigEndian.PutUint32(modeBuf[:], attr.mode)
	hc, release, ok := ft.acceptTrackedStream(w, modeBuf[:])
	if !ok {
		return
	}
	defer release()

	sw := newLocalStreamWriter(hc)
	off := uint64(0)
	for {
		if len(data) > 0 {
			if _, werr := sw.Write(data); werr != nil {
				return
			}
			off += uint64(len(data))
		}
		if eof {
			break
		}
		data, eof, _, err = ft.read(ctx, peerName, p, off, maxFSIOLen)
		if err != nil {
			if !errors.Is(err, net.ErrClosed) && !sys.IsPeerGoneErr(err) {
				ft.logf("yo cp get %s:%s: %v", peerName, p, err)
			}
			_ = writeLocalCPStatus(hc, fsRPCStatus(err), err.Error())
			return
		}
	}
	if err := sw.flush(); err != nil {
		return
	}
	_ = writeLocalCPStatus(hc, peer.StatusOK, "")
}

func (ft *Tree) resolveCPPutDest(ctx context.Context, peerName, p, srcBase string, intoDir bool, reqMode uint32) (dst string, mode uint32, existingReg bool, err error) {
	mode = reqMode & 0o777
	if mode == 0 {
		mode = 0o644
	}
	resolved, st, exists, serr := ft.fsRealpath(ctx, peerName, p)
	if serr != nil {
		return "", 0, false, serr
	}
	if intoDir {
		if srcBase == "" {
			return "", 0, false, fsErrf(fsErrIsDir, "%s: is a directory", p)
		}
		if !exists {
			return "", 0, false, fsErrf(fsErrNoEnt, "%s: no such file or directory", p)
		}
		if st.Type != fsTypeDir {
			return "", 0, false, fsErrf(fsErrNotDir, "%s: not a directory", p)
		}
		dst = joinRemotePath(resolved, srcBase)
	} else {
		switch {
		case exists && st.Type == fsTypeDir:
			if srcBase == "" {
				return "", 0, false, fsErrf(fsErrIsDir, "%s: is a directory", p)
			}
			dst = joinRemotePath(resolved, srcBase)
		case exists && st.Type == fsTypeReg:
			return resolved, st.mode & 0o777, true, nil
		default:
			return resolved, mode, false, nil
		}
	}
	if err := checkFSPaths(dst); err != nil {
		return "", 0, false, err
	}
	resolvedDst, dstSt, dstExists, dserr := ft.fsRealpath(ctx, peerName, dst)
	if dserr != nil {
		return "", 0, false, dserr
	}
	if dstExists {
		if dstSt.Type == fsTypeDir {
			return "", 0, false, fsErrf(fsErrIsDir, "%s: is a directory", dst)
		}
		if dstSt.Type == fsTypeReg {
			return resolvedDst, dstSt.mode & 0o777, true, nil
		}
	}
	return resolvedDst, mode, false, nil
}

func (ft *Tree) serveLocalCPPut(w *peer.Responder, r *peer.Request, cpFlags uint8, meta []byte) {
	if cpFlags&^localCPFlagInto != 0 {
		w.Error(peer.StatusBadRequest, "unsupported cp flags")
		return
	}
	var peerName, p, srcBase string
	if !peer.ReadMetaExact(meta, &peerName, &p, &srcBase) {
		w.Error(peer.StatusBadRequest, "malformed put meta")
		return
	}
	peerName = strings.TrimSpace(peerName)
	p = cmp.Or(p, ".")
	if peerName == "" {
		w.Error(peer.StatusBadRequest, "missing peer")
		return
	}
	if srcBase != "" && !validBaseName(srcBase) {
		w.Error(peer.StatusBadRequest, "invalid source filename")
		return
	}
	if err := checkFSPaths(p); err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}
	var reqMode uint32 = 0o644
	switch len(r.Body) {
	case 0:
	case 4:
		reqMode = binary.BigEndian.Uint32(r.Body)
	default:
		w.Error(peer.StatusBadRequest, "malformed put mode")
		return
	}

	ctx := r.Context()
	dst, finalMode, existingReg, err := ft.resolveCPPutDest(ctx, peerName, p, srcBase, cpFlags&localCPFlagInto != 0, reqMode)
	if err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}
	dstDir := path.Dir(dst)
	tmp := joinRemotePath(dstDir, ".yo-cp-"+sys.RandHex()[:16])
	if err := checkFSPaths(tmp); err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}
	createMode, createFlags := uint32(0o600), fsCreateExcl
	if !existingReg {
		createMode, createFlags = finalMode, fsCreateExcl|fsCreateUmask
	}
	if _, err := ft.fsCreate(ctx, peerName, tmp, createMode, createFlags); err != nil {
		w.Error(fsRPCStatus(err), err.Error())
		return
	}
	canonPeer := ft.canonicalPeer(peerName)
	defer ft.invalidateDir(canonPeer, dstDir)
	committed := false
	defer func() {
		if !committed {
			cctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			_ = ft.fsRemove(cctx, peerName, tmp, fsRemoveFile)
			cancel()
		}
	}()

	hc, release, ok := ft.acceptTrackedStream(w, nil)
	if !ok {
		return
	}
	defer release()

	sr := newLocalStreamReader(hc)
	buf := make([]byte, maxFSIOLen)
	var off uint64
	for {
		n, rerr := io.ReadFull(sr, buf)
		if n > 0 {
			written := 0
			for written < n {
				wn, _, _, werr := ft.fsWrite(ctx, peerName, tmp, off, buf[written:n], false)
				if werr != nil {
					_ = writeLocalCPStatus(hc, fsRPCStatus(werr), werr.Error())
					return
				}
				if wn == 0 {
					_ = writeLocalCPStatus(hc, peer.StatusBadGateway, io.ErrShortWrite.Error())
					return
				}
				written += int(wn)
				off += uint64(wn)
			}
		}
		if rerr != nil {
			if errors.Is(rerr, io.EOF) || errors.Is(rerr, io.ErrUnexpectedEOF) {
				if errors.Is(sr.err, io.EOF) {
					break
				}
			}
			_ = writeLocalCPStatus(hc, peer.StatusBadRequest, "read file: "+rerr.Error())
			return
		}
	}

	if existingReg && finalMode != 0o600 {
		if _, err := ft.fsSetAttr(ctx, peerName, tmp, fsSetAttrReq{mask: fsSetMode, mode: finalMode}); err != nil {
			_ = writeLocalCPStatus(hc, fsRPCStatus(err), err.Error())
			return
		}
	}
	if err := ft.fsRename(ctx, peerName, tmp, dst); err != nil {
		_ = writeLocalCPStatus(hc, fsRPCStatus(err), err.Error())
		return
	}
	committed = true
	_ = writeLocalCPStatus(hc, peer.StatusOK, "")
}
