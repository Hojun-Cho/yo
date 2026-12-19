//go:build !windows

package fs

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net"
	"slices"
	"sync"
	"time"

	"github.com/Hojun-Cho/yo/internal/sys"
)

const (
	rpcProgMount = 100005
	rpcProgNFS   = 100003

	nfsMaxRecord      = maxFSFrameLen + 64<<10
	nfsReaddirTimeout = 25 * time.Second
	nfsMaxConnCalls   = 64
	nfsMaxPeerCalls   = 16
	nfsNobody         = 4294967294
	nfsFSID           = 0x594F4E46
	nfsNeverIndex     = ".metadata_never_index"
)

const (
	nfs3OK             = 0
	nfs3ErrPerm        = 1
	nfs3ErrNoEnt       = 2
	nfs3ErrIO          = 5
	nfs3ErrAcces       = 13
	nfs3ErrExist       = 17
	nfs3ErrXDev        = 18
	nfs3ErrNotDir      = 20
	nfs3ErrIsDir       = 21
	nfs3ErrInval       = 22
	nfs3ErrNoSpc       = 28
	nfs3ErrROFS        = 30
	nfs3ErrNameTooLong = 63
	nfs3ErrNotEmpty    = 66
	nfs3ErrStale       = 70
	nfs3ErrBadHandle   = 10001
	nfs3ErrNotSync     = 10002
	nfs3ErrBadCookie   = 10003
	nfs3ErrNotSupp     = 10004
	nfs3ErrTooSmall    = 10005
	nfs3ErrJukebox     = 10008
)

var nfsStatOfFSErr = [16]uint32{
	fsErrPerm:        nfs3ErrAcces,
	fsErrNoEnt:       nfs3ErrNoEnt,
	fsErrIO:          nfs3ErrIO,
	fsErrExist:       nfs3ErrExist,
	fsErrNotDir:      nfs3ErrNotDir,
	fsErrIsDir:       nfs3ErrIsDir,
	fsErrInval:       nfs3ErrInval,
	fsErrNoSpc:       nfs3ErrNoSpc,
	fsErrROFS:        nfs3ErrROFS,
	fsErrNameTooLong: nfs3ErrNameTooLong,
	fsErrNotEmpty:    nfs3ErrNotEmpty,
	fsErrStale:       nfs3ErrStale,
	fsErrNotSup:      nfs3ErrNotSupp,
}

const (
	nf3Reg = 1
	nf3Dir = 2
	nf3Lnk = 5

	access3Read    = 0x01
	access3Lookup  = 0x02
	access3Modify  = 0x04
	access3Extend  = 0x08
	access3Delete  = 0x10
	access3Execute = 0x20
	access3All     = 0x3f
)

type xdr []byte

func (x xdr) u32(v uint32) xdr { return binary.BigEndian.AppendUint32(x, v) }
func (x xdr) u64(v uint64) xdr { return binary.BigEndian.AppendUint64(x, v) }
func (x xdr) b(v bool) xdr {
	if v {
		return x.u32(1)
	}
	return x.u32(0)
}
func (x xdr) fixed(b []byte) xdr {
	x = append(x, b...)
	for i := len(b) % 4; i != 0 && i < 4; i++ {
		x = append(x, 0)
	}
	return x
}
func (x xdr) opaque(b []byte) xdr            { return x.u32(uint32(len(b))).fixed(b) }
func (x xdr) fh(boot [8]byte, id uint64) xdr { return x.u32(16).fixed(boot[:]).u64(id) }
func (x xdr) str(s string) xdr               { return x.opaque([]byte(s)) }
func nfsTimeSec(sec int64) uint32 {
	if sec < 0 {
		return 0
	}
	if sec > math.MaxUint32 {
		return math.MaxUint32
	}
	return uint32(sec)
}

func nfsTimeMatch(cur, guard fsTime) bool {
	return nfsTimeSec(cur.sec) == nfsTimeSec(guard.sec) && cur.nsec == guard.nsec
}

func (x xdr) time(t fsTime) xdr { return x.u32(nfsTimeSec(t.sec)).u32(t.nsec) }

type xdrDec struct {
	b   []byte
	err error
}

func (d *xdrDec) take(n int) []byte {
	if d.err != nil {
		return nil
	}
	padded := (n + 3) &^ 3
	if n < 0 || len(d.b) < padded {
		d.err = errFSShort
		return nil
	}
	v := d.b[:n]
	d.b = d.b[padded:]
	return v
}

func (d *xdrDec) u32() uint32 {
	if b := d.take(4); len(b) == 4 {
		return binary.BigEndian.Uint32(b)
	}
	return 0
}

func (d *xdrDec) u64() uint64 {
	if b := d.take(8); len(b) == 8 {
		return binary.BigEndian.Uint64(b)
	}
	return 0
}

func (d *xdrDec) opaque(limit int) []byte {
	n := int(d.u32())
	if d.err == nil && n > limit {
		d.err = errFSShort
		return nil
	}
	return d.take(n)
}

var errNFSBadXDR = errors.New("invalid NFS XDR")

func (d *xdrDec) str() string { return string(d.opaque(maxFSPath)) }
func (d *xdrDec) time() fsTime {
	sec := d.u32()
	nsec := d.u32()
	if d.err == nil && nsec >= 1_000_000_000 {
		d.err = errNFSBadXDR
		return fsTime{}
	}
	return fsTime{sec: int64(sec), nsec: nsec}
}

type nfsAttr struct {
	ftype, mode, nlink, uid, gid uint32
	size, used, fileid           uint64
	atime, mtime, ctime          fsTime
}

func (x xdr) fattr(a nfsAttr) xdr {
	return x.u32(a.ftype).u32(a.mode).u32(a.nlink).u32(a.uid).u32(a.gid).
		u64(a.size).u64(a.used).u32(0).u32(0).u64(nfsFSID).u64(a.fileid).
		time(a.atime).time(a.mtime).time(a.ctime)
}

func (x xdr) postAttr(a nfsAttr) xdr { return x.b(true).fattr(a) }

func (x xdr) optPostAttr(a *nfsAttr) xdr {
	if a == nil {
		return x.b(false)
	}
	return x.postAttr(*a)
}

func (x xdr) wcc(after *nfsAttr) xdr {
	return x.b(false).optPostAttr(after)
}

func readRPCRecord(br *bufio.Reader) ([]byte, error) {
	var rec []byte
	emptyFrags := 0
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			return nil, err
		}
		h := binary.BigEndian.Uint32(hdr[:])
		fragLen := h & 0x7fffffff
		if fragLen > uint32(nfsMaxRecord-len(rec)) {
			return nil, fmt.Errorf("rpc record exceeds %d bytes", nfsMaxRecord)
		}
		n := int(fragLen)
		if rec == nil && h&0x80000000 != 0 {
			rec = make([]byte, n)
			if _, err := io.ReadFull(br, rec); err != nil {
				return nil, err
			}
			return rec, nil
		}
		if n == 0 && h&0x80000000 == 0 {
			emptyFrags++
			if emptyFrags > 16 {
				return nil, errors.New("too many empty rpc fragments")
			}
			continue
		}
		start := len(rec)
		rec = slices.Grow(rec, n)
		rec = rec[:start+n]
		if _, err := io.ReadFull(br, rec[start:]); err != nil {
			return nil, err
		}
		if h&0x80000000 != 0 {
			return rec, nil
		}
	}
}

func (s *nfsServer) serveConn(c net.Conn) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.conns, c)
		s.mu.Unlock()
		_ = c.Close()
	}()
	var wmu sync.Mutex
	var inFlight int
	writeDL := sys.IODeadline{Set: c.SetWriteDeadline, Timeout: fsIOTimeout}
	var wg sync.WaitGroup
	defer wg.Wait()
	sem := make(chan struct{}, nfsMaxConnCalls)
	br := bufio.NewReaderSize(c, 16<<10)
	var zeroPad [3]byte
	for {
		rec, err := readRPCRecord(br)
		if err != nil {
			return
		}
		sem <- struct{}{}
		wmu.Lock()
		inFlight++
		wmu.Unlock()
		wg.Add(1)
		go func(rec []byte) {
			defer wg.Done()
			defer func() { <-sem }()
			hdr, tail := s.handleRPCParts(rec)
			closing := s.shuttingDown()
			wmu.Lock()
			inFlight--
			var werr error
			if hdr != nil && !closing {
				padLen := (4 - len(tail)%4) & 3
				totalLen := len(hdr) - 4 + len(tail) + padLen
				binary.BigEndian.PutUint32(hdr[:4], 0x80000000|uint32(totalLen))
				_ = writeDL.Arm()
				if len(tail) == 0 {
					_, werr = c.Write(hdr)
				} else {
					var bufs net.Buffers
					if padLen > 0 {
						bufs = net.Buffers{hdr, tail, zeroPad[:padLen]}
					} else {
						bufs = net.Buffers{hdr, tail}
					}
					_, werr = bufs.WriteTo(c)
				}
			}
			if werr == nil && inFlight == 0 {
				writeDL.Clear()
			}
			wmu.Unlock()
			if werr != nil || closing {
				_ = c.Close()
			}
		}(rec)
	}
}

type nfsCall struct {
	d    *xdrDec
	uid  uint32
	xid  uint32
	tail []byte
}

func (c *nfsCall) replyBuf(capHint int) xdr {
	return make(xdr, 4, 36+capHint).u32(c.xid).u32(1).u32(0).u32(0).u32(0).u32(0).u32(nfs3OK)
}

type nfsProc struct {
	fn        func(*nfsServer, context.Context, *nfsCall) (xdr, uint32)
	failWords int
	timeout   time.Duration
}

var nfsProcs = [...]nfsProc{
	0:  {fn: (*nfsServer).nfsNull},
	1:  {fn: (*nfsServer).nfsGetattr, timeout: fsMetaTimeout},
	2:  {fn: (*nfsServer).nfsSetattr, failWords: 2, timeout: fsIOTimeout},
	3:  {fn: (*nfsServer).nfsLookup, failWords: 1, timeout: fsMetaTimeout},
	4:  {fn: (*nfsServer).nfsAccess, failWords: 1, timeout: fsMetaTimeout},
	5:  {fn: (*nfsServer).nfsReadlink, failWords: 1, timeout: fsMetaTimeout},
	6:  {fn: (*nfsServer).nfsRead, failWords: 1, timeout: fsIOTimeout},
	7:  {fn: (*nfsServer).nfsWrite, failWords: 2, timeout: fsIOTimeout},
	8:  {fn: (*nfsServer).nfsCreate, failWords: 2, timeout: fsIOTimeout},
	9:  {fn: (*nfsServer).nfsMkdir, failWords: 2, timeout: fsIOTimeout},
	10: {fn: (*nfsServer).nfsSymlink, failWords: 2, timeout: fsIOTimeout},
	11: {fn: (*nfsServer).nfsPerm, failWords: 2},
	12: {fn: (*nfsServer).nfsRemove, failWords: 2, timeout: fsIOTimeout},
	13: {fn: (*nfsServer).nfsRmdir, failWords: 2, timeout: fsIOTimeout},
	14: {fn: (*nfsServer).nfsRename, failWords: 4, timeout: fsIOTimeout},
	15: {fn: (*nfsServer).nfsPerm, failWords: 3},
	16: {fn: (*nfsServer).nfsReaddir, failWords: 1, timeout: nfsReaddirTimeout},
	17: {fn: (*nfsServer).nfsReaddirplus, failWords: 1, timeout: nfsReaddirTimeout},
	18: {fn: (*nfsServer).nfsFsstat, failWords: 1, timeout: fsMetaTimeout},
	19: {fn: (*nfsServer).nfsFsinfo, failWords: 1},
	20: {fn: (*nfsServer).nfsPathconf, failWords: 1},
	21: {fn: (*nfsServer).nfsCommit, failWords: 2, timeout: fsIOTimeout},
}

func rpcReplyHeader(xid uint32, acceptStat uint32) xdr {
	return make(xdr, 4, 128).u32(xid).u32(1).u32(0).u32(0).u32(0).u32(acceptStat)
}

func (s *nfsServer) shuttingDown() bool {
	return s.ctx.Err() != nil || s.ft.isClosed()
}

func (s *nfsServer) handleRPCParts(rec []byte) ([]byte, []byte) {
	if s.shuttingDown() {
		return nil, nil
	}
	d := &xdrDec{b: rec}
	xid := d.u32()
	if d.u32() != 0 {
		return nil, nil
	}
	rpcvers := d.u32()
	prog := d.u32()
	vers := d.u32()
	proc := d.u32()
	flavor := d.u32()
	cred := d.opaque(400)
	_ = d.u32()
	_ = d.opaque(400)
	if d.err != nil {
		return nil, nil
	}
	if rpcvers != 2 {
		return make(xdr, 4, 32).u32(xid).u32(1).u32(1).u32(0).u32(2).u32(2), nil
	}
	call := &nfsCall{d: d, uid: s.opUID}
	authSysOK := false
	if flavor == 1 {
		cd := &xdrDec{b: cred}
		_ = cd.u32()
		_ = cd.opaque(255)
		uid := cd.u32()
		if cd.err == nil {
			call.uid = uid
			authSysOK = true
		}
	}
	switch prog {
	case rpcProgMount:
		if vers != 3 {
			return rpcReplyHeader(xid, 2).u32(3).u32(3), nil
		}
		body, ok := s.mountProc(proc, call)
		if !ok {
			return rpcReplyHeader(xid, 3), nil
		}
		if d.err != nil {
			return rpcReplyHeader(xid, 4), nil
		}
		return append(rpcReplyHeader(xid, 0), body...), nil
	case rpcProgNFS:
		if vers != 3 {
			return rpcReplyHeader(xid, 2).u32(3).u32(3), nil
		}
		if proc >= uint32(len(nfsProcs)) {
			return rpcReplyHeader(xid, 3), nil
		}
		p := nfsProcs[proc]
		if proc != 0 && ((s.restrictTCP && !authSysOK) || (authSysOK && call.uid != s.opUID && call.uid != 0)) {
			out := rpcReplyHeader(xid, 0).u32(nfs3ErrAcces)
			for range p.failWords {
				out = out.u32(0)
			}
			return out, nil
		}
		ctx := s.ctx
		if p.timeout > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, p.timeout)
			defer cancel()
			if peerName := s.peekFHPeer(d.b); peerName != "" {
				releasePeer, st := s.acquirePeerSlot(ctx, peerName)
				if st != nfs3OK {
					out := rpcReplyHeader(xid, 0).u32(st)
					for range p.failWords {
						out = out.u32(0)
					}
					return out, nil
				}
				defer releasePeer()
			}
		}
		call.xid = xid
		body, st := p.fn(s, ctx, call)
		if d.err != nil {
			if errors.Is(d.err, errNFSBadXDR) {
				if st == nfs3OK {
					st = nfs3ErrInval
				}
			} else {
				return rpcReplyHeader(xid, 4), nil
			}
		}
		if st == nfs3OK {
			return body, call.tail
		}
		out := rpcReplyHeader(xid, 0).u32(st)
		if len(body) > 0 {
			return append(out, body...), nil
		}
		for range p.failWords {
			out = out.u32(0)
		}
		return out, nil
	default:
		return rpcReplyHeader(xid, 1), nil
	}
}

func (s *nfsServer) mountProc(proc uint32, c *nfsCall) (xdr, bool) {
	switch proc {
	case 0, 4:
		return xdr{}, true
	case 1:
		_ = c.d.str()
		return xdr{}.u32(0).fh(s.boot, 1).u32(1).u32(1), true
	case 2:
		return xdr{}.b(false), true
	case 3:
		_ = c.d.str()
		return xdr{}, true
	case 5:
		return xdr{}.b(true).str("/").b(false).b(false), true
	}
	return nil, false
}

func (d *xdrDec) optBool() bool {
	switch d.u32() {
	case 0:
		return false
	case 1:
		return true
	default:
		if d.err == nil {
			d.err = errNFSBadXDR
		}
		return false
	}
}

func (d *xdrDec) sattr() fsSetAttrReq {
	var sa fsSetAttrReq
	if d.optBool() {
		sa.mask |= fsSetMode
		sa.mode = d.u32() & 0o7777
	}
	if d.optBool() {
		_ = d.u32()
	}
	if d.optBool() {
		_ = d.u32()
	}
	if d.optBool() {
		sa.mask |= fsSetSize
		sa.size = d.u64()
	}
	var nowT fsTime
	var hasNow bool
	for _, set := range []struct {
		bit uint8
		t   *fsTime
	}{{fsSetAtime, &sa.atime}, {fsSetMtime, &sa.mtime}} {
		switch d.u32() {
		case 0:
		case 1:
			if !hasNow {
				now := time.Now()
				nowT = fsTime{sec: now.Unix(), nsec: uint32(now.Nanosecond())}
				hasNow = true
			}
			sa.mask |= set.bit
			*set.t = nowT
		case 2:
			sa.mask |= set.bit
			*set.t = d.time()
		default:
			if d.err == nil {
				d.err = errNFSBadXDR
			}
		}
	}
	return sa
}
