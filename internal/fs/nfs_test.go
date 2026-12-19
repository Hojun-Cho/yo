//go:build !windows

package fs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func realTempDir(t testing.TB) string {
	t.Helper()
	dir := t.TempDir()
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		t.Fatalf("EvalSymlinks(%q): %v", dir, err)
	}
	return realDir
}

const (
	nfsProcNull        uint32 = 0
	nfsProcGetattr     uint32 = 1
	nfsProcSetattr     uint32 = 2
	nfsProcLookup      uint32 = 3
	nfsProcAccess      uint32 = 4
	nfsProcReadlink    uint32 = 5
	nfsProcRead        uint32 = 6
	nfsProcWrite       uint32 = 7
	nfsProcCreate      uint32 = 8
	nfsProcMkdir       uint32 = 9
	nfsProcSymlink     uint32 = 10
	nfsProcMknod       uint32 = 11
	nfsProcRemove      uint32 = 12
	nfsProcRmdir       uint32 = 13
	nfsProcRename      uint32 = 14
	nfsProcLink        uint32 = 15
	nfsProcReaddir     uint32 = 16
	nfsProcReaddirplus uint32 = 17
	nfsProcFsstat      uint32 = 18
	nfsProcFsinfo      uint32 = 19
	nfsProcPathconf    uint32 = 20
	nfsProcCommit      uint32 = 21
)

func sattr3Empty() xdr {
	return xdr{}.u32(0).u32(0).u32(0).u32(0).u32(0).u32(0)
}

func sattr3Mode(mode uint32) xdr {
	return xdr{}.u32(1).u32(mode).u32(0).u32(0).u32(0).u32(0).u32(0)
}

func sattr3Size(size uint64) xdr {
	return xdr{}.u32(0).u32(0).u32(0).u32(1).u64(size).u32(0).u32(0)
}

type nfsCountingConn struct {
	net.Conn
	onReq func(byte)
	buf   []byte
}

func (c *nfsCountingConn) CloseWrite() error {
	if cw, ok := c.Conn.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite()
	}
	return c.Conn.Close()
}

func (c *nfsCountingConn) Read(p []byte) (int, error) {
	n, err := c.Conn.Read(p)
	if n > 0 && c.onReq != nil {
		c.buf = append(c.buf, p[:n]...)
		for len(c.buf) >= fsHdrLen {
			bodyLen := int(binary.BigEndian.Uint32(c.buf[:4]))
			if len(c.buf) < fsHdrLen+bodyLen {
				break
			}
			c.onReq(c.buf[4])
			c.buf = c.buf[fsHdrLen+bodyLen:]
		}
	}
	return n, err
}

func nfsWirePath(t testing.TB, p string) string {
	t.Helper()
	wp, ok := wirepath.OSPathToWire(p)
	if !ok {
		t.Fatalf("OSPathToWire(%q) = false", p)
	}
	return wp
}

func encodeFSFrame(op byte, tag uint32, payload []byte) []byte {
	var buf bytes.Buffer
	_ = writeFSFrame(&buf, op, tag, payload)
	return buf.Bytes()
}

func newNFSTestTree(t testing.TB, selfAddr, peersText string, dial func(context.Context, string, string) (net.Conn, error)) (*Tree, *peer.StreamGate, func()) {
	t.Helper()
	node := rpctest.NewNode(t, "self", selfAddr, peersText, dial)
	gate := &peer.StreamGate{}
	ft := NewTree(node, gate, t.Logf)
	return ft, gate, func() {
		gate.Close()
		ft.Close()
	}
}

func startNFSPipeServer(ctx context.Context, h func(*peer.Responder, *peer.Request)) (*rpctest.PipeListener, func()) {
	pl := rpctest.NewPipeListener()
	srvCtx, srvCancel := context.WithCancel(ctx)
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = peer.ServeListener(srvCtx, pl, h, 10*time.Second)
	}()
	return pl, func() {
		srvCancel()
		_ = pl.Close()
		<-srvDone
	}
}

func startNFSTreePeerHandler(ctx context.Context, wrap func(n int32, hc net.Conn) net.Conn) (func(*peer.Responder, *peer.Request), func()) {
	gate := &peer.StreamGate{}
	ft := NewTree(nil, gate, func(string, ...any) {})
	rt := &peer.Router{}
	ft.RegisterHandlers(rt)
	if wrap == nil {
		return func(w *peer.Responder, r *peer.Request) {
				rt.Serve(peer.Peer{Name: "self"}, w, r)
			}, func() {
				gate.Close()
				ft.Close()
			}
	}
	pl, stopPipe := startNFSPipeServer(ctx, func(w *peer.Responder, r *peer.Request) {
		rt.Serve(peer.Peer{Name: "self"}, w, r)
	})
	var streams atomic.Int32
	proxyRT := &peer.Router{}
	proxyRT.Handle(peer.OpFS, peer.RoutePeer, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, r *peer.Request) {
		realConn, _, err := peer.OpenStream(r.Context(), pl.Dial, "tcp", "pipe", peer.OpFS, 0, nil, nil, 5*time.Second)
		if err != nil {
			w.Error(peer.StatusBadGateway, err.Error())
			return
		}
		defer realConn.Close()
		hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
		if err != nil {
			return
		}
		defer hc.Close()
		n := streams.Add(1)
		peer.SpliceHalfClose(wrap(n, hc), realConn)
	})
	return func(w *peer.Responder, r *peer.Request) {
			proxyRT.Serve(peer.Peer{Name: "self"}, w, r)
		}, func() {
			gate.Close()
			ft.Close()
			stopPipe()
		}
}

func startNFSPipePeerServer(ctx context.Context, wrap func(dials int32, hc net.Conn) net.Conn) (*rpctest.PipeListener, func()) {
	srvCtx, srvCancel := context.WithCancel(ctx)
	h, stopPeer := startNFSTreePeerHandler(srvCtx, wrap)
	pl, stop := startNFSPipeServer(srvCtx, h)
	return pl, func() {
		srvCancel()
		stop()
		stopPeer()
	}
}

func startNFSPeerTree(t *testing.T, extra ...func(op byte)) (*Tree, *peer.StreamGate, *peer.Router) {
	t.Helper()
	var wrap func(int32, net.Conn) net.Conn
	if len(extra) > 0 && extra[0] != nil {
		fn := extra[0]
		wrap = func(_ int32, hc net.Conn) net.Conn {
			return &nfsCountingConn{Conn: hc, onReq: fn}
		}
	}
	h, stopPeer := startNFSTreePeerHandler(context.Background(), wrap)
	peerSrv := rpctest.NewServer(h)
	t.Cleanup(func() {
		peerSrv.Close()
		stopPeer()
	})
	ft, gate, cleanup := newNFSTestTree(t, "100.64.0.10:9419", "box "+peerSrv.Addr+"\n", peerSrv.Dial)
	t.Cleanup(cleanup)
	rt := &peer.Router{}
	ft.RegisterHandlers(rt)
	return ft, gate, rt
}

type xdrReader struct {
	t *testing.T
	b []byte
}

func (r *xdrReader) take(n int) []byte {
	r.t.Helper()
	if n < 0 || len(r.b) < n {
		r.t.Fatalf("truncated XDR reply: need %d bytes, have %d", n, len(r.b))
	}
	out := r.b[:n]
	r.b = r.b[n:]
	return out
}

func (r *xdrReader) u32() uint32 {
	r.t.Helper()
	return binary.BigEndian.Uint32(r.take(4))
}

func (r *xdrReader) u64() uint64 {
	r.t.Helper()
	return binary.BigEndian.Uint64(r.take(8))
}

func (r *xdrReader) opaque() []byte {
	r.t.Helper()
	n := int(r.u32())
	pad := (4 - n%4) & 3
	raw := r.take(n + pad)
	return raw[:n]
}

func (r *xdrReader) str() string {
	r.t.Helper()
	return string(r.opaque())
}

func (r *xdrReader) skipPostOpAttr() {
	r.t.Helper()
	if r.u32() == 1 {
		r.take(84)
	}
}

func (r *xdrReader) fattrSize() uint64 {
	r.t.Helper()
	return binary.BigEndian.Uint64(r.take(84)[20:28])
}

func (r *xdrReader) fattrFileID() uint64 {
	r.t.Helper()
	return binary.BigEndian.Uint64(r.take(84)[52:60])
}

type nfsTestClient struct {
	t    *testing.T
	conn net.Conn
	br   *bufio.Reader
	mu   sync.Mutex
	xid  uint32
}

func startNFSClient(t *testing.T, ft *Tree, peers []string) (*nfsServer, *nfsTestClient) {
	t.Helper()
	srv, _, cli := startNFSClientWithDial(t, ft, peers)
	return srv, cli
}

func startNFSClientWithDial(t *testing.T, ft *Tree, peers []string) (*nfsServer, func() *nfsTestClient, *nfsTestClient) {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen NFS TCP: %v", err)
	}
	srv := newNFSServer(ft, func() []string {
		return slices.Clone(peers)
	}, ln, false, "")
	srv.Start()
	t.Cleanup(srv.Close)

	dial := func() *nfsTestClient {
		t.Helper()
		c, err := net.DialTimeout("tcp4", ln.Addr().String(), 5*time.Second)
		if err != nil {
			t.Fatalf("dial NFS TCP server: %v", err)
		}
		t.Cleanup(func() { _ = c.Close() })
		return &nfsTestClient{t: t, conn: c, br: bufio.NewReader(c)}
	}
	return srv, dial, dial()
}

func startPipeNFSClient(t *testing.T, ft *Tree, peers []string) (*nfsServer, *nfsTestClient, func()) {
	t.Helper()
	srv, _, cli, stop := startPipeNFSServer(t, ft, peers, false, "")
	return srv, cli, stop
}

func startPipeNFSServer(t *testing.T, ft *Tree, peers []string, restrictTCP bool, stateDir string) (*nfsServer, *rpctest.PipeListener, *nfsTestClient, func()) {
	t.Helper()
	pl := rpctest.NewPipeListener()
	srv := newNFSServer(ft, func() []string { return slices.Clone(peers) }, pl, restrictTCP, stateDir)
	srv.Start()
	c, err := pl.Dial(context.Background(), "pipe", "")
	if err != nil {
		srv.Close()
		t.Fatalf("dial NFS pipe: %v", err)
	}
	return srv, pl, &nfsTestClient{t: t, conn: c, br: bufio.NewReader(c)}, func() {
		_ = c.Close()
		srv.Close()
	}
}

func (c *nfsTestClient) lookupTempDir(boxFH []byte, dir string) []byte {
	c.t.Helper()
	realDir, err := filepath.EvalSymlinks(dir)
	if err != nil {
		c.t.Fatalf("EvalSymlinks(%q): %v", dir, err)
	}
	fh := boxFH
	for seg := range strings.SplitSeq(strings.TrimPrefix(filepath.ToSlash(realDir), "/"), "/") {
		if seg == "" {
			continue
		}
		st, next := c.lookup(fh, seg)
		if st != nfs3OK {
			c.t.Fatalf("LOOKUP(%q) in %q = %d, want NFS3_OK", seg, realDir, st)
		}
		fh = next
	}
	return fh
}

func (c *nfsTestClient) callRaw(prog, vers, proc uint32, args xdr) ([]byte, error) {
	return c.callCredRaw(prog, vers, proc, 1, authSysCred(uint32(os.Getuid())), args)
}

func (c *nfsTestClient) call(prog, vers, proc uint32, args xdr) *xdrReader {
	c.t.Helper()
	body, err := c.callRaw(prog, vers, proc, args)
	if err != nil {
		c.t.Fatal(err)
	}
	return &xdrReader{t: c.t, b: body}
}

func (c *nfsTestClient) mountRoot() []byte {
	c.t.Helper()
	r := c.call(rpcProgMount, 3, 1, xdr{}.str("/"))
	if st := r.u32(); st != 0 {
		c.t.Fatalf("MOUNT MNT status = %d", st)
	}
	return slices.Clone(r.opaque())
}

func (c *nfsTestClient) lookup(dirFH []byte, name string) (uint32, []byte) {
	c.t.Helper()
	r := c.call(rpcProgNFS, 3, nfsProcLookup, xdr{}.opaque(dirFH).str(name))
	st := r.u32()
	if st != nfs3OK {
		return st, nil
	}
	return st, slices.Clone(r.opaque())
}

func (c *nfsTestClient) getattr(fh []byte) uint32 {
	c.t.Helper()
	return c.call(rpcProgNFS, 3, nfsProcGetattr, xdr{}.opaque(fh)).u32()
}

func (c *nfsTestClient) getattrSize(fh []byte) (uint32, uint64) {
	c.t.Helper()
	r := c.call(rpcProgNFS, 3, nfsProcGetattr, xdr{}.opaque(fh))
	st := r.u32()
	if st != nfs3OK {
		return st, 0
	}
	return st, r.fattrSize()
}

func (c *nfsTestClient) read(fh []byte, off uint64, count uint32) (uint32, []byte) {
	c.t.Helper()
	r := c.call(rpcProgNFS, 3, nfsProcRead, xdr{}.opaque(fh).u64(off).u32(count))
	st := r.u32()
	if st != nfs3OK {
		return st, nil
	}
	r.skipPostOpAttr()
	_ = r.u32()
	_ = r.u32()
	return st, slices.Clone(r.opaque())
}

func (c *nfsTestClient) readdirNames(dirFH []byte) (uint32, []string) {
	st, names, _ := c.readdirPages(dirFH, 65536)
	return st, names
}

func (c *nfsTestClient) readdirPages(dirFH []byte, count uint32) (uint32, []string, int) {
	c.t.Helper()
	var names []string
	var cookie uint64
	var verf [8]byte
	pages := 0
	for {
		args := xdr{}.opaque(dirFH).u64(cookie)
		args = append(args, verf[:]...)
		args = args.u32(count)
		r := c.call(rpcProgNFS, 3, nfsProcReaddir, args)
		st := r.u32()
		if st != nfs3OK {
			return st, nil, pages
		}
		r.skipPostOpAttr()
		copy(verf[:], r.take(8))
		pages++
		for r.u32() == 1 {
			_ = r.u64()
			names = append(names, r.str())
			cookie = r.u64()
		}
		eof := r.u32() == 1
		if eof {
			return nfs3OK, names, pages
		}
	}
}

func regAttrMsg(size uint64) fsMsg {
	return newFSMsg().attr(fsAttr{Type: fsTypeReg, mode: 0o644, nlink: 1, ownerClass: fsOwnerSelf, Size: size, used: size})
}

func fsDirPageMsg(names []string, limit int, handle uint32) fsMsg {
	if limit <= 0 || limit > maxFSFrameLen {
		limit = maxFSFrameLen
	}
	m := newFSMsg().u32(0)
	var cnt uint32
	for _, name := range names {
		need := 2 + len(name) + fsAttrLen + 16
		if len(m)+need > maxFSFrameLen || (cnt > 0 && len(m)+need > limit) {
			break
		}
		m = m.str(name).attr(fsAttr{Type: fsTypeReg, mode: 0o644, nlink: 1, ownerClass: fsOwnerSelf, Size: 1, used: 1})
		cnt++
	}
	binary.BigEndian.PutUint32(m[0:4], cnt)
	return m.u32(handle)
}

func TestDualMetaDataLanesNoHOL(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "f.bin"), bytes.Repeat([]byte("z"), 4096), 0o644); err != nil {
		t.Fatal(err)
	}

	readEntered := make(chan struct{})
	releaseRead := make(chan struct{})
	var blockOnce sync.Once
	var streamCount atomic.Int32
	peerH, stopPeer := startNFSTreePeerHandler(context.Background(), func(n int32, hc net.Conn) net.Conn {
		streamCount.Store(n)
		return &nfsCountingConn{
			Conn: hc,
			onReq: func(op byte) {
				if op == fsOpRead {
					blockOnce.Do(func() {
						close(readEntered)
						<-releaseRead
					})
				}
			},
		}
	})
	peerSrv := rpctest.NewServer(peerH)
	t.Cleanup(func() {
		peerSrv.Close()
		stopPeer()
	})

	ft, _, cleanup := newNFSTestTree(t, "", "box "+peerSrv.Addr+"\n", peerSrv.Dial)
	t.Cleanup(cleanup)

	_, dialNFS, cli1 := startNFSClientWithDial(t, ft, []string{"box"})
	cli2 := dialNFS()

	rootFH := cli1.mountRoot()
	_, boxFH := cli1.lookup(rootFH, "box")
	dirFH := cli1.lookupTempDir(boxFH, root)
	st, fFH := cli1.lookup(dirFH, "f.bin")
	if st != nfs3OK {
		t.Fatalf("lookup(f.bin) = %d", st)
	}

	readRes := make(chan uint32, 1)
	go func() {
		rst, _ := cli1.read(fFH, 0, 4096)
		readRes <- rst
	}()
	<-readEntered

	if gst, sz := cli2.getattrSize(fFH); gst != nfs3OK || sz != 4096 {
		close(releaseRead)
		t.Fatalf("GETATTR while READ blocked = (st=%d size=%d), want (0, 4096)", gst, sz)
	}
	close(releaseRead)
	if rst := <-readRes; rst != nfs3OK {
		t.Fatalf("blocked READ = %d, want NFS3_OK", rst)
	}
	if got := streamCount.Load(); got != 2 {
		t.Fatalf("opened streams for meta+data = %d, want 2 separate lanes", got)
	}
}

func TestTreeIdempotentRetryOnStalledConn(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "ok.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var dials atomic.Int32
		var armed atomic.Bool
		stall := make(chan struct{})
		pl, stopSrv := startNFSPipePeerServer(context.Background(), func(n int32, hc net.Conn) net.Conn {
			dials.Store(n)
			if n != 1 {
				return hc
			}
			return &nfsCountingConn{
				Conn: hc,
				onReq: func(byte) {
					if armed.CompareAndSwap(true, false) {
						<-stall
					}
				},
			}
		})
		defer stopSrv()
		defer close(stall)

		ft, _, cleanup := newNFSTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
		defer cleanup()
		_, cli, stopNFS := startPipeNFSClient(t, ft, []string{"box"})
		defer stopNFS()

		rootFH := cli.mountRoot()
		_, boxFH := cli.lookup(rootFH, "box")
		dirFH := cli.lookupTempDir(boxFH, root)
		st, okFH := cli.lookup(dirFH, "ok.txt")
		if st != nfs3OK {
			t.Fatalf("first lookup = %d", st)
		}
		armed.Store(true)
		if gst, sz := cli.getattrSize(okFH); gst != nfs3OK || sz != 5 {
			t.Fatalf("second stat across blackholed conn = (%d, %d), want (0, 5)", gst, sz)
		}
		if got := dials.Load(); got != 2 {
			t.Fatalf("dials = %d, want 2", got)
		}
	})
}

func TestTreeOnRouteChangeTightensConn(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "ok.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var dials atomic.Int32
		req2Seen := make(chan struct{})
		stall := make(chan struct{})
		pl, stopSrv := startNFSPipePeerServer(context.Background(), func(n int32, hc net.Conn) net.Conn {
			dials.Store(n)
			var readReqs atomic.Int32
			return &nfsCountingConn{
				Conn: hc,
				onReq: func(op byte) {
					if op == fsOpRead && n <= 2 && readReqs.Add(1) == 2 {
						close(req2Seen)
						<-stall
					}
				},
			}
		})
		defer stopSrv()
		defer close(stall)

		ft, _, cleanup := newNFSTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
		defer cleanup()
		_, cli, stopNFS := startPipeNFSClient(t, ft, []string{"box"})
		defer stopNFS()

		rootFH := cli.mountRoot()
		_, boxFH := cli.lookup(rootFH, "box")
		dirFH := cli.lookupTempDir(boxFH, root)
		_, okFH := cli.lookup(dirFH, "ok.txt")

		if st, data := cli.read(okFH, 0, 64); st != nfs3OK || string(data) != "hello" {
			t.Fatalf("first READ = (%d, %q)", st, data)
		}
		dialsBefore := dials.Load()
		start := time.Now()
		done := make(chan uint32, 1)
		go func() {
			st, _ := cli.read(okFH, 0, 64)
			done <- st
		}()
		<-req2Seen
		ft.OnRouteChange()
		if st := <-done; st != nfs3OK {
			t.Fatalf("READ after OnRouteChange = %d, want NFS3_OK", st)
		}
		if elapsed := time.Since(start); elapsed >= 6*time.Second {
			t.Fatalf("OnRouteChange waited %v, want tightened ~4s redial", elapsed)
		}
		if got := dials.Load(); got != dialsBefore+1 {
			t.Fatalf("dials = %d, want %d", got, dialsBefore+1)
		}
	})
}

func TestWriteFsyncSetAttrRetryOnDrop(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		call func(*nfsTestClient, []byte) uint32
	}{
		{"write", func(cli *nfsTestClient, fh []byte) uint32 {
			return cli.call(rpcProgNFS, 3, nfsProcWrite, xdr{}.opaque(fh).u64(0).u32(5).u32(0).opaque([]byte("world"))).u32()
		}},
		{"commit", func(cli *nfsTestClient, fh []byte) uint32 {
			return cli.call(rpcProgNFS, 3, nfsProcCommit, xdr{}.opaque(fh).u64(0).u32(0)).u32()
		}},
		{"setattr", func(cli *nfsTestClient, fh []byte) uint32 {
			return cli.call(rpcProgNFS, 3, nfsProcSetattr, append(xdr{}.opaque(fh), sattr3Size(3)...).u32(0)).u32()
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			dir := realTempDir(t)
			if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("hello"), 0o644); err != nil {
				t.Fatal(err)
			}
			realH, stopReal := startNFSTreePeerHandler(context.Background(), nil)
			defer stopReal()
			realPl, stopRealPl := startNFSPipeServer(context.Background(), realH)
			defer stopRealPl()

			var dropOnce atomic.Bool
			var dials atomic.Int32
			pl, stopSrv := startNFSPipeServer(context.Background(), func(w *peer.Responder, r *peer.Request) {
				dials.Add(1)
				if !dropOnce.Load() {
					realH(w, r)
					return
				}
				hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
				if err != nil {
					return
				}
				defer hc.Close()
				br := bufio.NewReader(hc)
				op, tag, pl, err := readFSFrame(br)
				if err != nil {
					return
				}
				if op == fsOpWrite || op == fsOpFsync || op == fsOpSetAttr {
					dropOnce.Store(false)
					return
				}
				rc, _, err := peer.OpenStream(r.Context(), realPl.Dial, "tcp", "pipe", peer.OpFS, 0, nil, nil, 5*time.Second)
				if err != nil {
					return
				}
				defer rc.Close()
				_ = writeFSFrame(rc, op, tag, pl)
				rop, rtag, rpl, _ := readFSFrame(bufio.NewReader(rc))
				_ = writeFSFrame(hc, rop, rtag, rpl)
			})
			defer stopSrv()

			ft, _, cleanup := newNFSTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
			defer cleanup()
			_, cli, stopNFS := startPipeNFSClient(t, ft, []string{"box"})
			defer stopNFS()

			rootFH := cli.mountRoot()
			_, boxFH := cli.lookup(rootFH, "box")
			dirFH := cli.lookupTempDir(boxFH, dir)
			_, fFH := cli.lookup(dirFH, "f.txt")

			// Flush pooled connections so the mutation dials fresh, then drop its first attempt.
			ft.OnMemoryPressure()
			dropOnce.Store(true)
			before := dials.Load()
			if st := tc.call(cli, fFH); st != nfs3OK {
				t.Fatalf("%s after drop = %d, want NFS3_OK", tc.name, st)
			}
			if got := dials.Load() - before; got != 2 {
				t.Errorf("%s dials = %d, want 2", tc.name, got)
			}
		})
	}
}

func TestEvictOnPipelinedTimeout(t *testing.T) {
	t.Parallel()
	dir := realTempDir(t)
	if err := os.WriteFile(filepath.Join(dir, "a.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		realH, stopReal := startNFSTreePeerHandler(context.Background(), nil)
		defer stopReal()
		var dials atomic.Int32
		req1Seen := make(chan struct{})
		pl, stopSrv := startNFSPipeServer(context.Background(), func(w *peer.Responder, r *peer.Request) {
			if dials.Add(1) == 2 {
				hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
				if err != nil {
					return
				}
				defer hc.Close()
				br := bufio.NewReader(hc)
				op1, tag1, _, err := readFSFrame(br)
				if err != nil {
					return
				}
				close(req1Seen)
				if _, _, _, err := readFSFrame(br); err != nil {
					return
				}
				select {
				case <-time.After(time.Second):
				case <-r.Context().Done():
					return
				}
				_ = writeFSFrame(hc, op1, tag1, regAttrMsg(2))
				<-r.Context().Done()
				return
			}
			realH(w, r)
		})
		defer stopSrv()

		ft, _, cleanup := newNFSTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
		defer cleanup()
		_, nfsPl, cli1, stopNFS := startPipeNFSServer(t, ft, []string{"box"}, false, "")
		defer stopNFS()
		c2, err := nfsPl.Dial(context.Background(), "pipe", "")
		if err != nil {
			t.Fatal(err)
		}
		defer c2.Close()
		cli2 := &nfsTestClient{t: t, conn: c2, br: bufio.NewReader(c2)}

		rootFH := cli1.mountRoot()
		_, boxFH := cli1.lookup(rootFH, "box")
		dirFH := cli1.lookupTempDir(boxFH, dir)
		_, aFH := cli1.lookup(dirFH, "a.txt")
		ft.OnMemoryPressure()
		synctest.Wait()

		st1Ch := make(chan uint32, 1)
		go func() {
			st1Ch <- cli1.getattr(aFH)
		}()
		<-req1Seen
		st2, sz2 := cli2.getattrSize(aFH)
		if st1 := <-st1Ch; st1 != nfs3OK {
			t.Fatalf("req1 GETATTR = %d, want NFS3_OK", st1)
		}
		if st2 != nfs3OK || sz2 != 2 {
			t.Fatalf("req2 after pipelined reply + blackhole = (%d, %d), want (0, 2)", st2, sz2)
		}
		if got := dials.Load(); got != 3 {
			t.Fatalf("dials = %d, want 3", got)
		}
	})
}

func TestSlowReadWithin30s(t *testing.T) {
	t.Parallel()
	dir := realTempDir(t)
	if err := os.WriteFile(filepath.Join(dir, "slow.txt"), []byte("slow-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var dials atomic.Int32
		pl, stopSrv := startNFSPipePeerServer(context.Background(), func(n int32, hc net.Conn) net.Conn {
			dials.Store(n)
			return &nfsCountingConn{
				Conn: hc,
				onReq: func(op byte) {
					if op == fsOpRead {
						time.Sleep(15 * time.Second)
					}
				},
			}
		})
		defer stopSrv()
		ft, _, cleanup := newNFSTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
		defer cleanup()
		_, cli, stopNFS := startPipeNFSClient(t, ft, []string{"box"})
		defer stopNFS()

		rootFH := cli.mountRoot()
		_, boxFH := cli.lookup(rootFH, "box")
		dirFH := cli.lookupTempDir(boxFH, dir)
		_, slowFH := cli.lookup(dirFH, "slow.txt")
		dialsBefore := dials.Load()

		st, data := cli.read(slowFH, 0, 64)
		if st != nfs3OK || string(data) != "slow-data" {
			t.Fatalf("slow READ = (%d, %q), want (0, slow-data)", st, data)
		}
		if got := dials.Load() - dialsBefore; got != 1 {
			t.Fatalf("data lane dials = %d, want 1", got)
		}
	})
}

func TestNFSv3MountAndReadOps(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello nfs"), 0o644); err != nil {
		t.Fatal(err)
	}
	ft, _, _ := startNFSPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})

	expR := cli.call(rpcProgMount, 3, 5, nil)
	if expR.u32() != 1 || expR.str() != "/" {
		t.Fatal("MOUNT EXPORT did not export /")
	}
	_ = cli.call(rpcProgNFS, 3, nfsProcNull, nil)

	rootFH := cli.mountRoot()
	if st := cli.call(rpcProgNFS, 3, nfsProcFsstat, xdr{}.opaque(rootFH)).u32(); st != nfs3OK {
		t.Fatalf("FSSTAT = %d", st)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcFsinfo, xdr{}.opaque(rootFH)).u32(); st != nfs3OK {
		t.Fatalf("FSINFO = %d", st)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcPathconf, xdr{}.opaque(rootFH)).u32(); st != nfs3OK {
		t.Fatalf("PATHCONF = %d", st)
	}

	st, boxFH := cli.lookup(rootFH, "box")
	if st != nfs3OK {
		t.Fatalf("lookup(box) = %d", st)
	}
	dirFH := cli.lookupTempDir(boxFH, root)
	st, fileFH := cli.lookup(dirFH, "hello.txt")
	if st != nfs3OK {
		t.Fatalf("lookup(hello.txt) = %d", st)
	}
	if st, data := cli.read(fileFH, 0, 64); st != nfs3OK || string(data) != "hello nfs" {
		t.Fatalf("READ = (%d, %q)", st, data)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcAccess, xdr{}.opaque(fileFH).u32(0x3f)).u32(); st != nfs3OK {
		t.Fatalf("ACCESS = %d", st)
	}
	if runtime.GOOS == "darwin" {
		if st, niFH := cli.lookup(boxFH, ".metadata_never_index"); st != nfs3OK || len(niFH) == 0 {
			t.Fatalf("lookup(.metadata_never_index) = %d", st)
		}
	}
}

func TestNFSv3WriteAndDirOps(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello nfs"), 0o644); err != nil {
		t.Fatal(err)
	}
	ft, _, _ := startNFSPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	st, boxFH := cli.lookup(rootFH, "box")
	if st != nfs3OK {
		t.Fatalf("lookup(box) = %d", st)
	}
	dirFH := cli.lookupTempDir(boxFH, root)

	createArgs := append(xdr{}.opaque(dirFH).str("created.txt").u32(0), sattr3Mode(0o644)...)
	cr := cli.call(rpcProgNFS, 3, nfsProcCreate, createArgs)
	if st := cr.u32(); st != nfs3OK || cr.u32() != 1 {
		t.Fatalf("CREATE failed: st=%d", st)
	}
	createdFH := slices.Clone(cr.opaque())

	wr := cli.call(rpcProgNFS, 3, nfsProcWrite, xdr{}.opaque(createdFH).u64(0).u32(9).u32(0).opaque([]byte("written!!")))
	if st := wr.u32(); st != nfs3OK {
		t.Fatalf("WRITE = %d", st)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcCommit, xdr{}.opaque(createdFH).u64(0).u32(0)).u32(); st != nfs3OK {
		t.Fatalf("COMMIT = %d", st)
	}
	sa := append(xdr{}.opaque(createdFH), sattr3Size(7)...).u32(0)
	if st := cli.call(rpcProgNFS, 3, nfsProcSetattr, sa).u32(); st != nfs3OK {
		t.Fatalf("SETATTR = %d", st)
	}
	if st, data := cli.read(createdFH, 0, 64); st != nfs3OK || string(data) != "written" {
		t.Fatalf("READ after truncate = (%d, %q), want written", st, data)
	}
	if disk, err := os.ReadFile(filepath.Join(root, "created.txt")); err != nil || string(disk) != "written" {
		t.Fatalf("disk created.txt = (%q, %v), want written", disk, err)
	}

	if os.Geteuid() != 0 {
		roCreate := append(xdr{}.opaque(dirFH).str("ro-created.txt").u32(1), sattr3Mode(0o444)...)
		rcr := cli.call(rpcProgNFS, 3, nfsProcCreate, roCreate)
		if st := rcr.u32(); st != nfs3OK || rcr.u32() != 1 {
			t.Fatalf("CREATE(0444) failed: st=%d", st)
		}
		roFH := slices.Clone(rcr.opaque())
		t.Cleanup(func() { _ = os.Chmod(filepath.Join(root, "ro-created.txt"), 0o644) })
		if st := cli.call(rpcProgNFS, 3, nfsProcWrite, xdr{}.opaque(roFH).u64(0).u32(6).u32(0).opaque([]byte("object"))).u32(); st != nfs3OK {
			t.Fatalf("WRITE to freshly created 0444 = %d, want NFS3_OK", st)
		}
		if st := cli.call(rpcProgNFS, 3, nfsProcCommit, xdr{}.opaque(roFH).u64(0).u32(0)).u32(); st != nfs3OK {
			t.Fatalf("COMMIT freshly created 0444 = %d, want NFS3_OK", st)
		}
		if disk, err := os.ReadFile(filepath.Join(root, "ro-created.txt")); err != nil || string(disk) != "object" {
			t.Fatalf("disk ro-created.txt = (%q, %v), want object", disk, err)
		}
		if fi, err := os.Stat(filepath.Join(root, "ro-created.txt")); err != nil || fi.Mode().Perm() != 0o444 {
			t.Fatalf("disk ro-created.txt mode = (%o, %v), want 0444", fi.Mode().Perm(), err)
		}
		// Intermediate COMMIT must not evict the created-write handle; a follow-up
		// WRITE succeeds while mode remains 0444, and explicit SETATTR evicts it.
		if st := cli.call(rpcProgNFS, 3, nfsProcWrite, xdr{}.opaque(roFH).u64(6).u32(4).u32(0).opaque([]byte("more"))).u32(); st != nfs3OK {
			t.Errorf("post-COMMIT WRITE to 0444 = %d, want NFS3_OK", st)
		}
		if disk, err := os.ReadFile(filepath.Join(root, "ro-created.txt")); err != nil || string(disk) != "objectmore" {
			t.Fatalf("disk ro-created.txt after 2nd WRITE = (%q, %v), want objectmore", disk, err)
		}
		if fi, err := os.Stat(filepath.Join(root, "ro-created.txt")); err != nil || fi.Mode().Perm() != 0o444 {
			t.Fatalf("disk ro-created.txt mode after 2nd WRITE = (%o, %v), want 0444", fi.Mode().Perm(), err)
		}
		setArgs := append(append(xdr{}.opaque(roFH), sattr3Mode(0o444)...), xdr{}.u32(0)...)
		if st := cli.call(rpcProgNFS, 3, nfsProcSetattr, setArgs).u32(); st != nfs3OK {
			t.Fatalf("SETATTR(0444) = %d, want NFS3_OK", st)
		}
		if st := cli.call(rpcProgNFS, 3, nfsProcWrite, xdr{}.opaque(roFH).u64(0).u32(4).u32(0).opaque([]byte("late"))).u32(); st != nfs3ErrAcces {
			t.Errorf("post-SETATTR WRITE to 0444 = %d, want NFS3ERR_ACCES (%d)", st, nfs3ErrAcces)
		}
	}

	symArgs := append(xdr{}.opaque(dirFH).str("lnk"), sattr3Empty()...).str("hello.txt")
	sr := cli.call(rpcProgNFS, 3, nfsProcSymlink, symArgs)
	if st := sr.u32(); st != nfs3OK || sr.u32() != 1 {
		t.Fatalf("SYMLINK failed: st=%d", st)
	}
	lnkFH := slices.Clone(sr.opaque())
	rl := cli.call(rpcProgNFS, 3, nfsProcReadlink, xdr{}.opaque(lnkFH))
	if st := rl.u32(); st != nfs3OK {
		t.Fatalf("READLINK = %d", st)
	}
	rl.skipPostOpAttr()
	if got := rl.str(); got != "hello.txt" {
		t.Fatalf("READLINK = %q, want hello.txt", got)
	}
	if target, err := os.Readlink(filepath.Join(root, "lnk")); err != nil || target != "hello.txt" {
		t.Fatalf("disk symlink = (%q, %v), want hello.txt", target, err)
	}

	mkArgs := append(xdr{}.opaque(dirFH).str("sub"), sattr3Mode(0o755)...)
	if st := cli.call(rpcProgNFS, 3, nfsProcMkdir, mkArgs).u32(); st != nfs3OK {
		t.Fatalf("MKDIR = %d", st)
	}
	if fi, err := os.Stat(filepath.Join(root, "sub")); err != nil || !fi.IsDir() {
		t.Fatalf("disk mkdir sub = (%v, %v)", fi, err)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcRename, xdr{}.opaque(dirFH).str("created.txt").opaque(dirFH).str("renamed.txt")).u32(); st != nfs3OK {
		t.Fatalf("RENAME = %d", st)
	}
	if disk, err := os.ReadFile(filepath.Join(root, "renamed.txt")); err != nil || string(disk) != "written" {
		t.Fatalf("disk renamed.txt = (%q, %v), want written", disk, err)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcRemove, xdr{}.opaque(dirFH).str("renamed.txt")).u32(); st != nfs3OK {
		t.Fatalf("REMOVE = %d", st)
	}
	if _, err := os.Stat(filepath.Join(root, "renamed.txt")); !os.IsNotExist(err) {
		t.Fatalf("renamed.txt still exists after REMOVE: err=%v", err)
	}
	if err := os.WriteFile(filepath.Join(root, "sub", "keep.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcRmdir, xdr{}.opaque(dirFH).str("sub")).u32(); st != nfs3ErrNotEmpty {
		t.Fatalf("RMDIR non-empty sub = %d, want NFS3ERR_NOTEMPTY (%d)", st, nfs3ErrNotEmpty)
	}
	if err := os.Remove(filepath.Join(root, "sub", "keep.txt")); err != nil {
		t.Fatal(err)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcRmdir, xdr{}.opaque(dirFH).str("sub")).u32(); st != nfs3OK {
		t.Fatalf("RMDIR = %d", st)
	}
	if _, err := os.Stat(filepath.Join(root, "sub")); !os.IsNotExist(err) {
		t.Fatalf("sub still exists after RMDIR: err=%v", err)
	}
	var zeroVerf [8]byte
	if st := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(1), zeroVerf[:]...).u32(4096)).u32(); st != nfs3ErrBadCookie {
		t.Fatalf("READDIR(cookie=1, zero verf) = %d, want NFS3ERR_BADCOOKIE (%d)", st, nfs3ErrBadCookie)
	}
}

func TestNFSPressureAndSleepFlush(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "keep.txt"), []byte("still-valid"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("item-%02d.txt", i)), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	var readdirCalls atomic.Int32
	ft, gate, _ := startNFSPeerTree(t, func(op byte) {
		if op == fsOpReadDir {
			readdirCalls.Add(1)
		}
	})
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	st, boxFH := cli.lookup(rootFH, "box")
	if st != nfs3OK {
		t.Fatalf("lookup(box) = %d", st)
	}
	dirFH := cli.lookupTempDir(boxFH, root)
	st, keepFH := cli.lookup(dirFH, "keep.txt")
	if st != nfs3OK {
		t.Fatalf("lookup(keep.txt) = %d", st)
	}

	readPage0 := func() (uint64, [8]byte) {
		var zeroVerf, verf [8]byte
		r := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(0), zeroVerf[:]...).u32(256))
		if st := r.u32(); st != nfs3OK {
			t.Fatalf("READDIR page 0 = %d, want NFS3_OK", st)
		}
		r.skipPostOpAttr()
		copy(verf[:], r.take(8))
		var cookie uint64
		for r.u32() == 1 {
			_ = r.u64()
			_ = r.str()
			cookie = r.u64()
		}
		if eof := r.u32(); eof != 0 || cookie == 0 {
			t.Fatalf("READDIR page 0 eof=%d cookie=%d, want non-EOF pagination", eof, cookie)
		}
		return cookie, verf
	}

	cookie, verf := readPage0()
	beforeRD := readdirCalls.Load()
	r := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(cookie), verf[:]...).u32(256))
	if st := r.u32(); st != nfs3OK {
		t.Fatalf("READDIR page 1 before flush = %d, want NFS3_OK", st)
	}
	if readdirCalls.Load() != beforeRD {
		t.Fatalf("pagination page 1 issued remote readdir: %d -> %d", beforeRD, readdirCalls.Load())
	}

	ft.OnMemoryPressure()

	if st := cli.getattr(keepFH); st != nfs3OK {
		t.Fatalf("GETATTR(keepFH) after OnMemoryPressure = %d, want NFS3_OK", st)
	}
	if st, data := cli.read(keepFH, 0, 64); st != nfs3OK || string(data) != "still-valid" {
		t.Fatalf("READ(keepFH) after OnMemoryPressure = (%d, %q)", st, data)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(cookie), verf[:]...).u32(256)).u32(); st != nfs3ErrBadCookie {
		t.Fatalf("READDIR page 1 after OnMemoryPressure = %d, want NFS3ERR_BADCOOKIE (%d)", st, nfs3ErrBadCookie)
	}

	cookie, verf = readPage0()
	gate.SetPaused(true)
	ft.OnPowerChange(true)
	gate.SetPaused(false)
	ft.OnPowerChange(false)

	if st := cli.getattr(keepFH); st != nfs3OK {
		t.Fatalf("GETATTR(keepFH) after sleep/wake = %d, want NFS3_OK", st)
	}
	if st, data := cli.read(keepFH, 0, 64); st != nfs3OK || string(data) != "still-valid" {
		t.Fatalf("READ(keepFH) after sleep/wake = (%d, %q)", st, data)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(cookie), verf[:]...).u32(256)).u32(); st != nfs3ErrBadCookie {
		t.Fatalf("READDIR page 1 after sleep/wake = %d, want NFS3ERR_BADCOOKIE (%d)", st, nfs3ErrBadCookie)
	}
}

func TestNFSLargeDirPagination(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	const nFiles = 120
	for i := range nFiles {
		name := fmt.Sprintf("file-%03d.txt", i)
		if err := os.WriteFile(filepath.Join(root, name), []byte("x"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ft, _, _ := startNFSPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	st, boxFH := cli.lookup(rootFH, "box")
	if st != nfs3OK {
		t.Fatalf("lookup(box) = %d", st)
	}
	dirFH := cli.lookupTempDir(boxFH, root)
	st, names, pages := cli.readdirPages(dirFH, 512)
	if st != nfs3OK || len(names) != nFiles+2 || pages < 3 {
		t.Fatalf("multi-page readdir = (%d, len=%d, pages=%d), want len=%d pages>=3", st, len(names), pages, nFiles+2)
	}
	var zeroVerf [8]byte
	if st := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(0), zeroVerf[:]...).u32(16)).u32(); st != nfs3ErrTooSmall {
		t.Fatalf("READDIR count=16 = %d, want TOOSMALL (%d)", st, nfs3ErrTooSmall)
	}
	var badVerf [8]byte
	binary.BigEndian.PutUint64(badVerf[:], 0xdeadbeef)
	if st := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(5), badVerf[:]...).u32(512)).u32(); st != nfs3ErrBadCookie {
		t.Fatalf("READDIR bad cookieverf = %d, want BAD_COOKIE (%d)", st, nfs3ErrBadCookie)
	}

	var plusNames []string
	var plusCookie uint64
	var plusVerf [8]byte
	plusPages := 0
	for {
		plusArgs := xdr{}.opaque(dirFH).u64(plusCookie)
		plusArgs = append(plusArgs, plusVerf[:]...)
		plusArgs = plusArgs.u32(1024).u32(2048)
		pr := cli.call(rpcProgNFS, 3, nfsProcReaddirplus, plusArgs)
		if st := pr.u32(); st != nfs3OK {
			t.Fatalf("READDIRPLUS page %d = %d", plusPages, st)
		}
		pr.skipPostOpAttr()
		copy(plusVerf[:], pr.take(8))
		plusPages++
		for pr.u32() == 1 {
			_ = pr.u64()
			plusNames = append(plusNames, pr.str())
			plusCookie = pr.u64()
			pr.skipPostOpAttr()
			if pr.u32() == 1 {
				_ = pr.opaque()
			}
		}
		if pr.u32() == 1 {
			break
		}
	}
	if plusPages < 2 || len(plusNames) != nFiles+2 {
		t.Fatalf("READDIRPLUS = (pages=%d, len=%d), want pages>=2 len=%d", plusPages, len(plusNames), nFiles+2)
	}
}

func TestNFSLocalCPPutInvalidation(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	ft, _, rt := startNFSPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	st, boxFH := cli.lookup(rootFH, "box")
	if st != nfs3OK {
		t.Fatalf("lookup(box) = %d", st)
	}
	dirFH := cli.lookupTempDir(boxFH, root)
	if st, _ := cli.readdirNames(dirFH); st != nfs3OK {
		t.Fatalf("warm readdir = %d", st)
	}

	localSrv := rpctest.NewServer(rpctest.LocalHandler(rt))
	defer localSrv.Close()
	lc := &peer.LocalClient{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return localSrv.Dial(ctx, "tcp", localSrv.Addr)
	}}
	fresh := filepath.Join(t.TempDir(), "fresh.txt")
	if err := os.WriteFile(fresh, []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := Push(context.Background(), lc, []string{fresh}, "box", nfsWirePath(t, filepath.Join(root, "fresh.txt")), CopyOptions{}); err != nil {
		t.Fatalf("Push(fresh.txt): %v", err)
	}
	if st, names := cli.readdirNames(dirFH); st != nfs3OK || !slices.Contains(names, "fresh.txt") {
		t.Fatalf("readdir after Push missing fresh.txt: st=%d len=%d", st, len(names))
	}
}

func TestNFSWindowsCaseFold(t *testing.T) {
	t.Parallel()
	winDir := realTempDir(t)
	if err := os.WriteFile(filepath.Join(winDir, "Alpha.txt"), []byte("win-case"), 0o644); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(winDir, "ALPHA.TXT")); err != nil {
		t.Skip("backing filesystem is case-sensitive")
	}
	if err := os.WriteFile(filepath.Join(winDir, "k.txt"), []byte("ascii-k"), 0o644); err != nil {
		t.Fatal(err)
	}
	realH, stopReal := startNFSTreePeerHandler(context.Background(), nil)
	defer stopReal()
	realPl, stopRealPl := startNFSPipeServer(context.Background(), realH)
	defer stopRealPl()

	peerSrv := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		rc, _, err := peer.OpenStream(r.Context(), realPl.Dial, "tcp", "pipe", peer.OpFS, 0, nil, nil, 5*time.Second)
		if err != nil {
			w.Error(peer.StatusBadGateway, err.Error())
			return
		}
		defer rc.Close()
		hc, err := w.AcceptStream(peer.PackStreamMeta("", "windows"))
		if err != nil {
			return
		}
		defer hc.Close()
		peer.SpliceHalfClose(hc, rc)
	})
	defer peerSrv.Close()

	ft, _, cleanup := newNFSTestTree(t, "100.64.0.10:9419", "winbox "+peerSrv.Addr+"\n", peerSrv.Dial)
	defer cleanup()
	_, cli := startNFSClient(t, ft, []string{"winbox"})
	rootFH := cli.mountRoot()

	st, winRootFH := cli.lookup(rootFH, "winbox")
	if st != nfs3OK {
		t.Fatalf("lookup(winbox) = %d", st)
	}
	winDirFH := cli.lookupTempDir(winRootFH, winDir)
	if st, winNames := cli.readdirNames(winDirFH); st != nfs3OK || !slices.Contains(winNames, "Alpha.txt") {
		t.Fatalf("winbox readdir = (%d, %v)", st, winNames)
	}
	st, winFH := cli.lookup(winDirFH, "ALPHA.TXT")
	if st != nfs3OK {
		t.Fatalf("case-folded lookup(ALPHA.TXT) = %d, want NFS3_OK", st)
	}
	if st, data := cli.read(winFH, 0, 64); st != nfs3OK || string(data) != "win-case" {
		t.Fatalf("read(ALPHA.TXT) = (%d, %q)", st, data)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcRename, xdr{}.opaque(winDirFH).str("Alpha.txt").opaque(winDirFH).str("Beta.txt")).u32(); st != nfs3OK {
		t.Fatalf("winbox RENAME = %d", st)
	}
	if st, _ := cli.lookup(winDirFH, "alpha.txt"); st != nfs3ErrNoEnt {
		t.Fatalf("lookup(alpha.txt) after rename = %d, want ENOENT", st)
	}
	if st, winNames := cli.readdirNames(winDirFH); st != nfs3OK || !slices.Contains(winNames, "Beta.txt") {
		t.Fatalf("winbox readdir after rename = (%d, %v)", st, winNames)
	}
	if st, betaFH := cli.lookup(winDirFH, "BETA.TXT"); st != nfs3OK || len(betaFH) == 0 {
		t.Fatalf("lookup(BETA.TXT) after rename = %d", st)
	}
	if st, _ := cli.lookup(winDirFH, "K.TXT"); st != nfs3OK {
		t.Errorf("lookup(K.TXT) = %d, want NFS3_OK", st)
	}
}

func TestNFSFlushInFlight(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("alpha"), 0o644); err != nil {
		t.Fatal(err)
	}
	enterRD := make(chan struct{})
	releaseRD := make(chan struct{})
	var blockOnce sync.Once
	ft, _, _ := startNFSPeerTree(t, func(op byte) {
		if op == fsOpReadDir {
			blockOnce.Do(func() {
				close(enterRD)
				<-releaseRD
			})
		}
	})
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	st, boxFH := cli.lookup(rootFH, "box")
	if st != nfs3OK {
		t.Fatalf("lookup(box) = %d", st)
	}
	dirFH := cli.lookupTempDir(boxFH, root)
	st, aFH := cli.lookup(dirFH, "a.txt")
	if st != nfs3OK {
		t.Fatalf("lookup(a.txt) = %d", st)
	}

	type rawRes struct {
		body []byte
		err  error
	}
	rdDone := make(chan rawRes, 1)
	go func() {
		var zeroVerf [8]byte
		body, err := cli.callRaw(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(0), zeroVerf[:]...).u32(65536))
		rdDone <- rawRes{body: body, err: err}
	}()
	<-enterRD
	if err := os.WriteFile(filepath.Join(root, "b.txt"), []byte("beta"), 0o644); err != nil {
		t.Fatal(err)
	}
	ft.OnMemoryPressure()
	close(releaseRD)
	rd := <-rdDone
	if rd.err != nil {
		t.Fatalf("in-flight readdir: %v", rd.err)
	}
	if rst := (&xdrReader{t: t, b: rd.body}).u32(); rst != nfs3OK {
		t.Fatalf("in-flight readdir = %d", rst)
	}

	if st := cli.getattr(aFH); st != nfs3OK {
		t.Fatalf("GETATTR(aFH) after flushCaches = %d, want NFS3_OK", st)
	}
	if st, names := cli.readdirNames(dirFH); st != nfs3OK || !slices.Contains(names, "b.txt") {
		t.Fatalf("readdir after in-flight flushCaches = (%d, %v), want b.txt", st, names)
	}
}

func TestNFSWriteAndSetattrVisibility(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "f.txt"), []byte("short"), 0o644); err != nil {
		t.Fatal(err)
	}
	ft, _, _ := startNFSPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	_, boxFH := cli.lookup(rootFH, "box")
	dirFH := cli.lookupTempDir(boxFH, root)
	if st, names := cli.readdirNames(dirFH); st != nfs3OK || !slices.Contains(names, "f.txt") {
		t.Fatalf("initial readdir = (%d, %v)", st, names)
	}
	st, fFH := cli.lookup(dirFH, "f.txt")
	if st != nfs3OK {
		t.Fatalf("lookup(f.txt) = %d", st)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcWrite, xdr{}.opaque(fFH).u64(0).u32(16).u32(2).opaque([]byte("0123456789abcdef"))).u32(); st != nfs3OK {
		t.Fatalf("WRITE = %d", st)
	}
	lr := cli.call(rpcProgNFS, 3, nfsProcLookup, xdr{}.opaque(dirFH).str("f.txt"))
	if st := lr.u32(); st != nfs3OK {
		t.Fatalf("lookup after WRITE = %d", st)
	}
	_ = lr.opaque()
	if lr.u32() != 1 {
		t.Fatal("lookup missing post-op attr")
	}
	if gotSize := lr.fattrSize(); gotSize != 16 {
		t.Fatalf("LOOKUP size after WRITE = %d, want 16", gotSize)
	}
	sa := append(xdr{}.opaque(fFH), sattr3Size(3)...).u32(0)
	if st := cli.call(rpcProgNFS, 3, nfsProcSetattr, sa).u32(); st != nfs3OK {
		t.Fatalf("SETATTR = %d", st)
	}
	var zeroVerf [8]byte
	pr := cli.call(rpcProgNFS, 3, nfsProcReaddirplus, append(xdr{}.opaque(dirFH).u64(0), zeroVerf[:]...).u32(4096).u32(65536))
	if st := pr.u32(); st != nfs3OK {
		t.Fatalf("READDIRPLUS = %d", st)
	}
	pr.skipPostOpAttr()
	pr.take(8)
	sawF := false
	for pr.u32() == 1 {
		_ = pr.u64()
		name := pr.str()
		_ = pr.u64()
		if name == "f.txt" {
			sawF = true
		}
		if pr.u32() == 1 {
			if name == "f.txt" {
				if gotSize := pr.fattrSize(); gotSize != 3 {
					t.Fatalf("READDIRPLUS f.txt stale size after SETATTR = %d, want omitted or 3", gotSize)
				}
			} else {
				pr.take(84)
			}
		}
		if pr.u32() == 1 {
			_ = pr.opaque()
		}
	}
	if !sawF {
		t.Fatal("READDIRPLUS did not return f.txt")
	}
	if st, gotSize := cli.getattrSize(fFH); st != nfs3OK || gotSize != 3 {
		t.Fatalf("GETATTR size after SETATTR = (%d, %d), want (0, 3)", st, gotSize)
	}
}

func TestNFSPausedReturnsJukebox(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	ft, gate, _ := startNFSPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	st, boxFH := cli.lookup(rootFH, "box")
	if st != nfs3OK {
		t.Fatalf("lookup(box) = %d", st)
	}
	dirFH := cli.lookupTempDir(boxFH, root)
	st, aFH := cli.lookup(dirFH, "a.txt")
	if st != nfs3OK {
		t.Fatalf("lookup(a.txt) = %d", st)
	}

	gate.SetPaused(true)
	if st, _ := cli.lookup(dirFH, "a.txt"); st != nfs3ErrJukebox {
		t.Errorf("LOOKUP while paused = %d, want JUKEBOX (%d)", st, nfs3ErrJukebox)
	}
	if st := cli.getattr(aFH); st != nfs3ErrJukebox {
		t.Errorf("GETATTR while paused = %d, want JUKEBOX (%d)", st, nfs3ErrJukebox)
	}
	if st, _ := cli.readdirNames(dirFH); st != nfs3ErrJukebox {
		t.Errorf("READDIR while paused = %d, want JUKEBOX (%d)", st, nfs3ErrJukebox)
	}
	if st, _ := cli.read(aFH, 0, 16); st != nfs3ErrJukebox {
		t.Errorf("READ while paused = %d, want JUKEBOX (%d)", st, nfs3ErrJukebox)
	}
	gate.SetPaused(false)
	if st, data := cli.read(aFH, 0, 16); st != nfs3OK || string(data) != "hello" {
		t.Fatalf("READ after resume = (%d, %q), want (0, hello)", st, data)
	}

	gate.Close()
	if body, err := cli.callRaw(rpcProgNFS, 3, nfsProcLookup, xdr{}.opaque(dirFH).str("a.txt")); err == nil {
		t.Errorf("LOOKUP after gate.Close() replied %x, want closed connection without NFS3ERR_IO", body)
	}
}

func TestNFSFastRemoveAndRenameHandles(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	for _, f := range []struct{ name, body string }{
		{"one.txt", "one"},
		{"two.txt", "two"},
		{"keep.txt", "keep"},
	} {
		if err := os.WriteFile(filepath.Join(root, f.name), []byte(f.body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ft, _, _ := startNFSPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	_, boxFH := cli.lookup(rootFH, "box")
	dirFH := cli.lookupTempDir(boxFH, root)
	_, oneFH := cli.lookup(dirFH, "one.txt")
	_, twoFH := cli.lookup(dirFH, "two.txt")
	_, keepFH := cli.lookup(dirFH, "keep.txt")

	if st := cli.call(rpcProgNFS, 3, nfsProcRename, xdr{}.opaque(dirFH).str("one.txt").opaque(dirFH).str("two.txt")).u32(); st != nfs3OK {
		t.Fatalf("RENAME one.txt -> two.txt = %d", st)
	}
	if st := cli.getattr(twoFH); st != nfs3ErrStale {
		t.Errorf("overwritten twoFH GETATTR = %d, want ESTALE (%d)", st, nfs3ErrStale)
	}
	if st, data := cli.read(oneFH, 0, 16); st != nfs3OK || string(data) != "one" {
		t.Errorf("rekeyed oneFH READ = (%d, %q), want (0, one)", st, data)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcRemove, xdr{}.opaque(dirFH).str("two.txt")).u32(); st != nfs3OK {
		t.Fatalf("REMOVE two.txt = %d", st)
	}
	if st := cli.getattr(oneFH); st != nfs3ErrStale {
		t.Errorf("removed oneFH GETATTR = %d, want ESTALE (%d)", st, nfs3ErrStale)
	}
	if st, data := cli.read(keepFH, 0, 16); st != nfs3OK || string(data) != "keep" {
		t.Errorf("sibling keepFH READ = (%d, %q), want (0, keep)", st, data)
	}
}

func TestNFSRootFileIDConsistency(t *testing.T) {
	t.Parallel()
	ft, _, _ := startNFSPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	ga := cli.call(rpcProgNFS, 3, nfsProcGetattr, xdr{}.opaque(rootFH))
	if st := ga.u32(); st != nfs3OK {
		t.Fatalf("GETATTR(rootFH) = %d", st)
	}
	if fid := ga.fattrFileID(); fid != 1 {
		t.Errorf("GETATTR(rootFH) fileid = %d, want 1", fid)
	}

	st, boxFH := cli.lookup(rootFH, "box")
	if st != nfs3OK {
		t.Fatalf("lookup(box) = %d", st)
	}
	for _, tc := range []struct {
		label string
		dirFH []byte
		name  string
	}{
		{"root/.", rootFH, "."},
		{"box/..", boxFH, ".."},
	} {
		lr := cli.call(rpcProgNFS, 3, nfsProcLookup, xdr{}.opaque(tc.dirFH).str(tc.name))
		if st := lr.u32(); st != nfs3OK {
			t.Fatalf("LOOKUP(%s) = %d", tc.label, st)
		}
		_ = lr.opaque()
		if lr.u32() != 1 {
			t.Fatalf("LOOKUP(%s) missing post-op attr", tc.label)
		}
		if fid := lr.fattrFileID(); fid != 1 {
			t.Errorf("LOOKUP(%s) fileid = %d, want 1", tc.label, fid)
		}
	}

	readEntFileIDs := func(dirFH []byte) map[string]uint64 {
		var zeroVerf [8]byte
		r := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(0), zeroVerf[:]...).u32(65536))
		if st := r.u32(); st != nfs3OK {
			t.Fatalf("READDIR = %d", st)
		}
		r.skipPostOpAttr()
		r.take(8)
		out := make(map[string]uint64)
		for r.u32() == 1 {
			fid := r.u64()
			name := r.str()
			_ = r.u64()
			out[name] = fid
		}
		return out
	}
	rootEnts := readEntFileIDs(rootFH)
	if rootEnts["."] != 1 || rootEnts[".."] != 1 {
		t.Errorf("READDIR(root) ./.. fileids = (%d, %d), want (1, 1)", rootEnts["."], rootEnts[".."])
	}
	boxEnts := readEntFileIDs(boxFH)
	if boxEnts[".."] != 1 {
		t.Errorf("READDIR(box) .. fileid = %d, want 1", boxEnts[".."])
	}
}

func TestNFSPaginationDuringWrites(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	const fileCount = 60
	for i := range fileCount {
		name := fmt.Sprintf("f%03d.txt", i)
		if err := os.WriteFile(filepath.Join(root, name), []byte("v1"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ft, _, _ := startNFSPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	_, boxFH := cli.lookup(rootFH, "box")
	dirFH := cli.lookupTempDir(boxFH, root)
	st, targetFH := cli.lookup(dirFH, "f059.txt")
	if st != nfs3OK {
		t.Fatalf("lookup(f059.txt) = %d", st)
	}

	var cookie uint64
	var verf [8]byte
	var got []string
	var sawF59 bool
	for page := 0; ; page++ {
		r := cli.call(rpcProgNFS, 3, nfsProcReaddirplus, append(xdr{}.opaque(dirFH).u64(cookie), verf[:]...).u32(512).u32(2048))
		if st := r.u32(); st != nfs3OK {
			t.Fatalf("READDIRPLUS page %d = %d, want NFS3_OK", page, st)
		}
		r.skipPostOpAttr()
		copy(verf[:], r.take(8))
		for r.u32() == 1 {
			_ = r.u64()
			name := r.str()
			cookie = r.u64()
			var hasAttr bool
			var attrSize uint64
			if r.u32() == 1 {
				hasAttr = true
				attrSize = r.fattrSize()
			}
			if r.u32() == 1 {
				_ = r.opaque()
			}
			if name != "." && name != ".." {
				got = append(got, name)
			}
			if name == "f059.txt" {
				sawF59 = true
				if page == 0 {
					t.Fatal("expected f059.txt on a later page, not page 0")
				}
				if hasAttr && attrSize != 4 {
					t.Fatalf("READDIRPLUS attached stale f059.txt size=%d after mid-pagination WRITE, want omitted or 4", attrSize)
				}
			}
		}
		eof := r.u32()
		if page == 0 {
			if eof != 0 {
				t.Fatalf("expected multi-page READDIRPLUS, got eof on page 0 (%d entries)", len(got))
			}
			if wst := cli.call(rpcProgNFS, 3, nfsProcWrite, xdr{}.opaque(targetFH).u64(0).u32(4).u32(2).opaque([]byte("v222"))).u32(); wst != nfs3OK {
				t.Fatalf("WRITE mid-pagination = %d", wst)
			}
		}
		if eof != 0 {
			break
		}
	}
	if len(got) != fileCount || !sawF59 {
		t.Fatalf("paginated READDIRPLUS got %d entries (sawF59=%v), want %d", len(got), sawF59, fileCount)
	}
}

func TestNFSPaginationDuringRemovesAndCreates(t *testing.T) {
	t.Parallel()
	for _, plus := range []bool{false, true} {
		name := "readdir"
		if plus {
			name = "readdirplus"
		}
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			root := realTempDir(t)
			const initialCount = 60
			wantOrig := make(map[string]bool, initialCount)
			for i := range initialCount {
				fn := fmt.Sprintf("f%03d.txt", i)
				wantOrig[fn] = true
				if err := os.WriteFile(filepath.Join(root, fn), []byte("x"), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			ft, _, _ := startNFSPeerTree(t)
			_, cli := startNFSClient(t, ft, []string{"box"})

			rootFH := cli.mountRoot()
			_, boxFH := cli.lookup(rootFH, "box")
			dirFH := cli.lookupTempDir(boxFH, root)

			var (
				cookie  uint64
				verf    [8]byte
				seen    = map[string]int{}
				created bool
			)
			for page := 0; ; page++ {
				var r *xdrReader
				if plus {
					r = cli.call(rpcProgNFS, 3, nfsProcReaddirplus, append(xdr{}.opaque(dirFH).u64(cookie), verf[:]...).u32(512).u32(2048))
				} else {
					r = cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(cookie), verf[:]...).u32(384))
				}
				if st := r.u32(); st != nfs3OK {
					t.Fatalf("%s page %d = %d, want NFS3_OK", name, page, st)
				}
				r.skipPostOpAttr()
				copy(verf[:], r.take(8))
				var pageNames []string
				for r.u32() == 1 {
					_ = r.u64()
					entName := r.str()
					cookie = r.u64()
					if plus {
						if r.u32() == 1 {
							_ = r.fattrSize()
						}
						if r.u32() == 1 {
							_ = r.opaque()
						}
					}
					if entName != "." && entName != ".." {
						seen[entName]++
						pageNames = append(pageNames, entName)
					}
				}
				eof := r.u32()
				for _, fn := range pageNames {
					if st := cli.call(rpcProgNFS, 3, nfsProcRemove, xdr{}.opaque(dirFH).str(fn)).u32(); st != nfs3OK {
						t.Fatalf("REMOVE(%s) = %d", fn, st)
					}
				}
				if !created {
					created = true
					args := append(xdr{}.opaque(dirFH).str("added.txt").u32(0), sattr3Mode(0o644)...)
					if st := cli.call(rpcProgNFS, 3, nfsProcCreate, args).u32(); st != nfs3OK {
						t.Fatalf("CREATE(added.txt) = %d", st)
					}
				}
				if eof != 0 {
					break
				}
			}
			for fn := range wantOrig {
				if seen[fn] != 1 {
					t.Errorf("entry %s seen %d times, want 1", fn, seen[fn])
				}
			}
			ents, err := os.ReadDir(root)
			if err != nil {
				t.Fatal(err)
			}
			for _, e := range ents {
				if wantOrig[e.Name()] {
					t.Errorf("original file %s remained undeleted after paginated unlink", e.Name())
				}
			}
		})
	}
}

func TestNFSFsstatPeerRoot(t *testing.T) {
	t.Parallel()
	var statFSCalls atomic.Int32
	ft, _, _ := startNFSPeerTree(t, func(op byte) {
		if op == fsOpStatFS {
			statFSCalls.Add(1)
		}
	})
	_, cli := startNFSClient(t, ft, []string{"box", "offline"})

	rootFH := cli.mountRoot()
	st, boxFH := cli.lookup(rootFH, "box")
	if st != nfs3OK {
		t.Fatalf("lookup(box) = %d", st)
	}
	r := cli.call(rpcProgNFS, 3, nfsProcFsstat, xdr{}.opaque(boxFH))
	if st := r.u32(); st != nfs3OK {
		t.Fatalf("FSSTAT(box) = %d", st)
	}
	r.skipPostOpAttr()
	tbytes := r.u64()
	if statFSCalls.Load() != 1 {
		t.Fatalf("FSSTAT(box) issued %d remote fsOpStatFS calls, want 1", statFSCalls.Load())
	}
	if tbytes == 0 {
		t.Fatal("FSSTAT(box) returned tbytes=0")
	}

	st, offFH := cli.lookup(rootFH, "offline")
	if st != nfs3OK {
		t.Fatalf("lookup(offline) = %d", st)
	}
	r = cli.call(rpcProgNFS, 3, nfsProcFsstat, xdr{}.opaque(offFH))
	if st := r.u32(); st != nfs3OK {
		t.Fatalf("FSSTAT(offline) = %d, want NFS3_OK fallback", st)
	}
	r.skipPostOpAttr()
	if r.u64() == 0 {
		t.Fatal("FSSTAT(offline) fallback returned tbytes=0")
	}
}

func TestNFSCrossPeerNoHOLStarvation(t *testing.T) {
	t.Parallel()
	slowDir := realTempDir(t)
	fastDir := realTempDir(t)
	if err := os.WriteFile(filepath.Join(fastDir, "ok.txt"), []byte("fast"), 0o644); err != nil {
		t.Fatal(err)
	}

	releaseSlow := make(chan struct{})
	var releaseOnce sync.Once
	unblockSlow := func() { releaseOnce.Do(func() { close(releaseSlow) }) }
	t.Cleanup(unblockSlow)
	var armed atomic.Bool
	var blocked atomic.Int32
	slowBusy := make(chan struct{})
	var busyOnce sync.Once
	realSlowH, stopRealSlow := startNFSTreePeerHandler(context.Background(), nil)
	t.Cleanup(stopRealSlow)
	realSlowPl, stopRealSlowPl := startNFSPipeServer(context.Background(), realSlowH)
	t.Cleanup(stopRealSlowPl)

	slowSrv := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		scli, _, err := peer.OpenStream(r.Context(), realSlowPl.Dial, "tcp", "pipe", peer.OpFS, 0, nil, nil, 5*time.Second)
		if err != nil {
			w.Error(peer.StatusBadGateway, err.Error())
			return
		}
		defer scli.Close()
		hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
		if err != nil {
			return
		}
		defer hc.Close()
		go func() {
			defer hc.Close()
			_, _ = io.Copy(hc, scli)
		}()
		var wmu sync.Mutex
		var wg sync.WaitGroup
		br := bufio.NewReader(hc)
		for {
			op, tag, pl, err := readFSFrame(br)
			if err != nil {
				break
			}
			frame := encodeFSFrame(op, tag, pl)
			if op == fsOpStat && armed.Load() {
				if blocked.Add(1) >= 8 {
					busyOnce.Do(func() { close(slowBusy) })
				}
				wg.Add(1)
				go func() {
					defer wg.Done()
					select {
					case <-releaseSlow:
					case <-r.Context().Done():
						return
					}
					wmu.Lock()
					_, _ = scli.Write(frame)
					wmu.Unlock()
				}()
				continue
			}
			wmu.Lock()
			_, werr := scli.Write(frame)
			wmu.Unlock()
			if werr != nil {
				break
			}
		}
		wg.Wait()
	})
	t.Cleanup(slowSrv.Close)

	fastH, stopFast := startNFSTreePeerHandler(context.Background(), nil)
	fastSrv := rpctest.NewServer(fastH)
	t.Cleanup(func() {
		fastSrv.Close()
		stopFast()
	})

	dial := func(ctx context.Context, netw, addr string) (net.Conn, error) {
		if addr == "100.64.0.11:9419" {
			return slowSrv.Dial(ctx, netw, slowSrv.Addr)
		}
		return fastSrv.Dial(ctx, netw, fastSrv.Addr)
	}
	peersCfg := "slow 100.64.0.11:9419\nfast 100.64.0.12:9419\n"
	ft, _, cleanup := newNFSTestTree(t, "100.64.0.10:9419", peersCfg, dial)
	t.Cleanup(cleanup)

	_, cli := startNFSClient(t, ft, []string{"slow", "fast"})
	rootFH := cli.mountRoot()
	st, slowRootFH := cli.lookup(rootFH, "slow")
	if st != nfs3OK {
		t.Fatalf("lookup(slow) = %d", st)
	}
	st, fastRootFH := cli.lookup(rootFH, "fast")
	if st != nfs3OK {
		t.Fatalf("lookup(fast) = %d", st)
	}
	slowFH := cli.lookupTempDir(slowRootFH, slowDir)
	fastFH := cli.lookupTempDir(fastRootFH, fastDir)
	armed.Store(true)

	writeCall := func(xid uint32, proc uint32, args xdr) {
		var req xdr
		req = req.u32(xid).u32(0).u32(2).u32(rpcProgNFS).u32(3).u32(proc)
		req = req.u32(1).opaque(authSysCred(uint32(os.Getuid()))).u32(0).opaque(nil)
		req = append(req, args...)
		var mark [4]byte
		binary.BigEndian.PutUint32(mark[:], 0x80000000|uint32(len(req)))
		if _, err := cli.conn.Write(append(mark[:], req...)); err != nil {
			t.Fatalf("write RPC xid=%d: %v", xid, err)
		}
	}
	type rpcReply struct {
		xid uint32
		st  uint32
	}
	replies := make(chan rpcReply, 64)
	go func() {
		for {
			var hdr [4]byte
			if _, err := io.ReadFull(cli.br, hdr[:]); err != nil {
				return
			}
			var rec []byte
			for {
				h := binary.BigEndian.Uint32(hdr[:])
				frag := make([]byte, h&0x7fffffff)
				if _, err := io.ReadFull(cli.br, frag); err != nil {
					return
				}
				rec = append(rec, frag...)
				if h&0x80000000 != 0 {
					break
				}
				if _, err := io.ReadFull(cli.br, hdr[:]); err != nil {
					return
				}
			}
			xid := binary.BigEndian.Uint32(rec[0:4])
			st := binary.BigEndian.Uint32(rec[24:28])
			replies <- rpcReply{xid: xid, st: st}
		}
	}()

	_ = cli.conn.SetDeadline(time.Now().Add(5 * time.Second))

	const healthyBurst = 24
	for i := range healthyBurst {
		writeCall(uint32(10+i), nfsProcLookup, xdr{}.opaque(fastFH).str("ok.txt"))
	}
	for range healthyBurst {
		if rep := <-replies; rep.st != nfs3OK {
			t.Fatalf("healthy burst LOOKUP xid=%d = %d, want NFS3_OK", rep.xid, rep.st)
		}
	}

	const slowFlood = 40
	for i := range slowFlood {
		writeCall(uint32(100+i), nfsProcLookup, xdr{}.opaque(slowFH).str(fmt.Sprintf("f%d", i)))
	}
	<-slowBusy

	const fastXID = uint32(999)
	writeCall(fastXID, nfsProcLookup, xdr{}.opaque(fastFH).str("ok.txt"))

	gotSlow := 0
	sawFast := false
	sawJukebox := false
	for !sawFast || !sawJukebox {
		rep := <-replies
		if rep.xid == fastXID {
			if rep.st != nfs3OK {
				t.Fatalf("fast peer LOOKUP = %d, want NFS3_OK", rep.st)
			}
			sawFast = true
			continue
		}
		gotSlow++
		if rep.st == nfs3ErrJukebox {
			sawJukebox = true
		}
	}
	unblockSlow()
	for gotSlow < slowFlood {
		<-replies
		gotSlow++
	}
}

func TestNFSWriteSurvivesRouteChange(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "w.txt"), []byte("old"), 0o644); err != nil {
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		var seenOnce sync.Once
		writeSeen := make(chan struct{})
		releaseWrite := make(chan struct{})
		pl, stopSrv := startNFSPipePeerServer(context.Background(), func(n int32, hc net.Conn) net.Conn {
			return &nfsCountingConn{
				Conn: hc,
				onReq: func(op byte) {
					if op == fsOpWrite && n <= 2 {
						seenOnce.Do(func() { close(writeSeen) })
						<-releaseWrite
					}
				},
			}
		})
		defer stopSrv()

		ft, _, cleanup := newNFSTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
		defer cleanup()
		_, cli, stopNFS := startPipeNFSClient(t, ft, []string{"box"})
		defer stopNFS()

		rootFH := cli.mountRoot()
		_, boxFH := cli.lookup(rootFH, "box")
		dirFH := cli.lookupTempDir(boxFH, root)
		_, fileFH := cli.lookup(dirFH, "w.txt")

		type rawRes struct {
			body []byte
			err  error
		}
		wrDone := make(chan rawRes, 1)
		go func() {
			body, err := cli.callRaw(rpcProgNFS, 3, nfsProcWrite, xdr{}.opaque(fileFH).u64(0).u32(4).u32(2).opaque([]byte("new!")))
			wrDone <- rawRes{body: body, err: err}
		}()
		<-writeSeen
		ft.OnRouteChange()
		time.Sleep(5 * time.Second)
		wr := <-wrDone
		close(releaseWrite)

		if wr.err != nil {
			t.Fatalf("WRITE across OnRouteChange: %v", wr.err)
		}
		if st := (&xdrReader{t: t, b: wr.body}).u32(); st != nfs3OK {
			t.Fatalf("WRITE across OnRouteChange = %d, want NFS3_OK", st)
		}
		if got, err := os.ReadFile(filepath.Join(root, "w.txt")); err != nil || string(got) != "new!" {
			t.Fatalf("w.txt = (%q, %v), want %q", got, err, "new!")
		}
	})
}

func TestNFSReaddirplusConcurrentMutations(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	for _, f := range []struct{ name, body string }{
		{"recreate.txt", "old"},
		{"src.txt", "moved-new"},
		{"dst.txt", "stale"},
	} {
		if err := os.WriteFile(filepath.Join(root, f.name), []byte(f.body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	enterRD := make(chan struct{})
	releaseRD := make(chan struct{})
	var blockOnce sync.Once
	realH, stopReal := startNFSTreePeerHandler(context.Background(), nil)
	t.Cleanup(stopReal)
	realPl, stopRealPl := startNFSPipeServer(context.Background(), realH)
	t.Cleanup(stopRealPl)

	peerSrv := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		scli, _, err := peer.OpenStream(r.Context(), realPl.Dial, "tcp", "pipe", peer.OpFS, 0, nil, nil, 5*time.Second)
		if err != nil {
			w.Error(peer.StatusBadGateway, err.Error())
			return
		}
		defer scli.Close()
		hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
		if err != nil {
			return
		}
		defer hc.Close()
		var wmu sync.Mutex
		var wg sync.WaitGroup
		go func() {
			defer scli.Close()
			_, _ = io.Copy(scli, hc)
		}()
		br := bufio.NewReader(scli)
		for {
			op, tag, pl, err := readFSFrame(br)
			if err != nil {
				break
			}
			frame := encodeFSFrame(op, tag, pl)
			if op == fsOpReadDir {
				blocked := false
				blockOnce.Do(func() {
					blocked = true
					close(enterRD)
					wg.Add(1)
					go func() {
						defer wg.Done()
						<-releaseRD
						wmu.Lock()
						_, _ = hc.Write(frame)
						wmu.Unlock()
					}()
				})
				if blocked {
					continue
				}
			}
			wmu.Lock()
			_, werr := hc.Write(frame)
			wmu.Unlock()
			if werr != nil {
				break
			}
		}
		wg.Wait()
	})
	t.Cleanup(peerSrv.Close)

	ft, _, cleanup := newNFSTestTree(t, "100.64.0.10:9419", "box "+peerSrv.Addr+"\n", peerSrv.Dial)
	t.Cleanup(cleanup)
	_, dialNFS, cli1 := startNFSClientWithDial(t, ft, []string{"box"})
	cli2 := dialNFS()

	rootFH := cli1.mountRoot()
	_, boxFH := cli1.lookup(rootFH, "box")
	dirFH := cli1.lookupTempDir(boxFH, root)

	type rawRes struct {
		body []byte
		err  error
	}
	resCh := make(chan rawRes, 1)
	go func() {
		var zeroVerf [8]byte
		body, err := cli1.callRaw(rpcProgNFS, 3, nfsProcReaddirplus, append(xdr{}.opaque(dirFH).u64(0), zeroVerf[:]...).u32(4096).u32(65536))
		resCh <- rawRes{body: body, err: err}
	}()
	<-enterRD

	if st := cli2.call(rpcProgNFS, 3, nfsProcRemove, xdr{}.opaque(dirFH).str("recreate.txt")).u32(); st != nfs3OK {
		t.Fatalf("REMOVE recreate.txt = %d", st)
	}
	cr := cli2.call(rpcProgNFS, 3, nfsProcCreate, append(xdr{}.opaque(dirFH).str("recreate.txt").u32(0), sattr3Mode(0o644)...))
	if st := cr.u32(); st != nfs3OK || cr.u32() != 1 {
		t.Fatalf("CREATE recreate.txt = %d", st)
	}
	if st := cli2.call(rpcProgNFS, 3, nfsProcRename, xdr{}.opaque(dirFH).str("src.txt").opaque(dirFH).str("dst.txt")).u32(); st != nfs3OK {
		t.Fatalf("RENAME src.txt -> dst.txt = %d", st)
	}
	close(releaseRD)

	raw := <-resCh
	if raw.err != nil {
		t.Fatalf("READDIRPLUS: %v", raw.err)
	}
	r := &xdrReader{t: t, b: raw.body}
	if st := r.u32(); st != nfs3OK {
		t.Fatalf("READDIRPLUS = %d", st)
	}
	attrs := make(map[string]uint64)
	r.skipPostOpAttr()
	r.take(8)
	for r.u32() == 1 {
		_ = r.u64()
		name := r.str()
		_ = r.u64()
		if r.u32() == 1 {
			attrs[name] = r.fattrSize()
		}
		if r.u32() == 1 {
			_ = r.opaque()
		}
	}
	if sz, ok := attrs["recreate.txt"]; ok {
		t.Errorf("READDIRPLUS attached stale recreate.txt attr (size=%d) across REMOVE+CREATE", sz)
	}
	if sz, ok := attrs["dst.txt"]; ok {
		t.Errorf("READDIRPLUS attached stale dst.txt attr (size=%d) across RENAME", sz)
	}
}

func TestNFSSlotTimeoutReturnsEIO(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		pl, stopSrv := startNFSPipeServer(context.Background(), func(w *peer.Responder, r *peer.Request) {
			hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
			if err != nil {
				return
			}
			defer hc.Close()
			<-release
		})
		defer stopSrv()
		defer close(release)

		ft, _, cleanup := newNFSTestTree(t, "", "slow 127.0.0.1:9419\n", pl.Dial)
		defer cleanup()

		_, cli, stopNFS := startPipeNFSClient(t, ft, []string{"slow"})
		defer stopNFS()
		rootFH := cli.mountRoot()
		_, slowFH := cli.lookup(rootFH, "slow")

		type rep struct {
			xid uint32
			st  uint32
		}
		const totalQueued = 32
		replies := make(chan rep, totalQueued+4)
		readDone := make(chan struct{})
		go func() {
			defer close(readDone)
			for {
				var hdr [4]byte
				if _, err := io.ReadFull(cli.br, hdr[:]); err != nil {
					return
				}
				n := binary.BigEndian.Uint32(hdr[:]) & 0x7fffffff
				buf := make([]byte, n)
				if _, err := io.ReadFull(cli.br, buf); err != nil {
					return
				}
				r := &xdrReader{t: t, b: buf}
				xid := r.u32()
				for range 5 {
					_ = r.u32()
				}
				replies <- rep{xid: xid, st: r.u32()}
			}
		}()
		defer func() {
			_ = cli.conn.Close()
			<-readDone
		}()

		sendLookup := func(xid uint32, name string) {
			t.Helper()
			body := xdr{}.u32(xid).u32(0).u32(2).u32(rpcProgNFS).u32(3).u32(nfsProcLookup).
				u32(1).opaque(authSysCred(uint32(os.Getuid()))).u32(0).opaque(nil)
			body = append(body, xdr{}.opaque(slowFH).str(name)...)
			var rm [4]byte
			binary.BigEndian.PutUint32(rm[:], uint32(len(body))|0x80000000)
			if _, err := cli.conn.Write(append(rm[:], body...)); err != nil {
				t.Fatalf("write call xid=%d: %v", xid, err)
			}
		}

		for i := range totalQueued {
			sendLookup(uint32(100+i), fmt.Sprintf("f%d", i))
		}
		synctest.Wait()
		sendLookup(999, "overflow")
		synctest.Wait()
		if got := <-replies; got.xid != 999 || got.st != nfs3ErrJukebox {
			t.Fatalf("overflow reply = %+v, want {xid:999 st:JUKEBOX(%d)}", got, nfs3ErrJukebox)
		}

		time.Sleep(nfsReaddirTimeout + time.Second)
		synctest.Wait()

		ioCount := 0
		for range totalQueued {
			got := <-replies
			if got.st == nfs3ErrJukebox {
				t.Errorf("xid %d returned JUKEBOX on timeout, want EIO", got.xid)
			}
			if got.st == nfs3ErrIO {
				ioCount++
			}
		}
		if ioCount != totalQueued {
			t.Fatalf("timed-out nfs3ErrIO count = %d, want %d", ioCount, totalQueued)
		}
	})
}

func TestNFSLargeDirOver65K(t *testing.T) {
	t.Parallel()

	const totalEntries = 4000
	names := make([]string, totalEntries)
	for i := range totalEntries {
		names[i] = fmt.Sprintf("f%05d", i)
	}

	pl, stopSrv := startNFSPipeServer(context.Background(), func(w *peer.Responder, r *peer.Request) {
		hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
		if err != nil {
			return
		}
		defer hc.Close()
		br := bufio.NewReader(hc)
		for {
			op, tag, _, err := readFSFrame(br)
			if err != nil {
				return
			}
			switch op {
			case fsOpReadDir:
				page := fsDirPageMsg(names, maxFSFrameLen, 0)
				if err := writeFSFrame(hc, fsOpReadDir, tag, page); err != nil {
					return
				}
			default:
				if err := writeFSFrame(hc, fsOpError, tag, fsErrorMsg(fsErrf(fsErrNotSup, "unsupported"))); err != nil {
					return
				}
			}
		}
	})
	defer stopSrv()

	ft, _, cleanup := newNFSTestTree(t, "", "big 127.0.0.1:9419\n", pl.Dial)
	defer cleanup()

	_, cli, stopNFS := startPipeNFSClient(t, ft, []string{"big"})
	defer stopNFS()
	rootFH := cli.mountRoot()
	_, bigFH := cli.lookup(rootFH, "big")

	var (
		cookie uint64
		verf   [8]byte
		got    int
	)
	for {
		args := append(xdr{}.opaque(bigFH).u64(cookie), verf[:]...).u32(4096)
		r := cli.call(rpcProgNFS, 3, nfsProcReaddir, args)
		if st := r.u32(); st != nfs3OK {
			t.Fatalf("READDIR(cookie=%d) status = %d, want nfs3OK", cookie, st)
		}
		r.skipPostOpAttr()
		copy(verf[:], r.take(8))
		for r.u32() != 0 {
			_ = r.u64()
			name := r.str()
			cookie = r.u64()
			if name != "." && name != ".." {
				got++
			}
		}
		if r.u32() != 0 {
			break
		}
	}
	if got != totalEntries {
		t.Fatalf("paginated entries = %d, want %d", got, totalEntries)
	}
}

func TestNFSRenameFileIDAndSymlink(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "orig.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	ft, _, _ := startNFSPeerTree(t)
	_, cli, stopNFS := startPipeNFSClient(t, ft, []string{"box"})
	defer stopNFS()
	rootFH := cli.mountRoot()
	_, boxFH := cli.lookup(rootFH, "box")
	dirFH := cli.lookupTempDir(boxFH, root)

	st, origFH := cli.lookup(dirFH, "orig.txt")
	if st != nfs3OK {
		t.Fatalf("LOOKUP orig.txt = %d", st)
	}
	getattrFID := func(fh []byte) uint64 {
		t.Helper()
		r := cli.call(rpcProgNFS, 3, nfsProcGetattr, xdr{}.opaque(fh))
		if gst := r.u32(); gst != nfs3OK {
			t.Fatalf("GETATTR = %d", gst)
		}
		return r.fattrFileID()
	}
	origFID := getattrFID(origFH)

	if rst := cli.call(rpcProgNFS, 3, nfsProcRename, xdr{}.opaque(dirFH).str("orig.txt").opaque(dirFH).str("moved.txt")).u32(); rst != nfs3OK {
		t.Fatalf("RENAME = %d", rst)
	}
	if afterFID := getattrFID(origFH); afterFID != origFID {
		t.Errorf("GETATTR(origFH) fileid after RENAME = %d, want %d", afterFID, origFID)
	}
	st, movedFH := cli.lookup(dirFH, "moved.txt")
	if st != nfs3OK || !bytes.Equal(movedFH, origFH) {
		t.Fatalf("LOOKUP moved.txt = (st=%d sameFH=%v), want OK and same handle", st, bytes.Equal(movedFH, origFH))
	}
	if movedFID := getattrFID(movedFH); movedFID != origFID {
		t.Errorf("GETATTR(movedFH) fileid = %d, want %d", movedFID, origFID)
	}

	var zeroVerf [8]byte
	rd := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(0), zeroVerf[:]...).u32(32768))
	if rd.u32() != nfs3OK {
		t.Fatal("READDIR failed")
	}
	rd.skipPostOpAttr()
	_ = rd.take(8)
	var rdMovedFID uint64
	for rd.u32() != 0 {
		fid := rd.u64()
		name := rd.str()
		_ = rd.u64()
		if name == "moved.txt" {
			rdMovedFID = fid
		}
	}
	if rdMovedFID != origFID {
		t.Errorf("READDIR moved.txt fileid = %d, want %d", rdMovedFID, origFID)
	}

	rdp := cli.call(rpcProgNFS, 3, nfsProcReaddirplus, append(xdr{}.opaque(dirFH).u64(0), zeroVerf[:]...).u32(32768).u32(32768))
	if rdp.u32() != nfs3OK {
		t.Fatal("READDIRPLUS failed")
	}
	rdp.skipPostOpAttr()
	_ = rdp.take(8)
	var rdpMovedFID uint64
	for rdp.u32() != 0 {
		fid := rdp.u64()
		name := rdp.str()
		_ = rdp.u64()
		rdp.skipPostOpAttr()
		if rdp.u32() != 0 {
			_ = rdp.opaque()
		}
		if name == "moved.txt" {
			rdpMovedFID = fid
		}
	}
	if rdpMovedFID != origFID {
		t.Errorf("READDIRPLUS moved.txt fileid = %d, want %d", rdpMovedFID, origFID)
	}

	symArgs := append(xdr{}.opaque(dirFH).str("abslink"), sattr3Empty()...).str("/usr/bin/env")
	sr := cli.call(rpcProgNFS, 3, nfsProcSymlink, symArgs)
	if sr.u32() != nfs3OK || sr.u32() != 1 {
		t.Fatal("SYMLINK abslink failed")
	}
	absFH := slices.Clone(sr.opaque())
	if target, err := os.Readlink(filepath.Join(root, "abslink")); err != nil || target != "/usr/bin/env" {
		t.Errorf("disk abslink = (%q, %v), want /usr/bin/env", target, err)
	}
	rl := cli.call(rpcProgNFS, 3, nfsProcReadlink, xdr{}.opaque(absFH))
	if rl.u32() != nfs3OK {
		t.Fatal("READLINK abslink failed")
	}
	rl.skipPostOpAttr()
	if got := rl.str(); got != "/n/box/usr/bin/env" {
		t.Errorf("READLINK abslink = %q, want /n/box/usr/bin/env", got)
	}

	winSymArgs := append(xdr{}.opaque(dirFH).str("winlink"), sattr3Empty()...).str("/c/ProgramData")
	wsr := cli.call(rpcProgNFS, 3, nfsProcSymlink, winSymArgs)
	if wsr.u32() != nfs3OK || wsr.u32() != 1 {
		t.Fatal("SYMLINK winlink failed")
	}
	wrl := cli.call(rpcProgNFS, 3, nfsProcReadlink, xdr{}.opaque(slices.Clone(wsr.opaque())))
	if wrl.u32() != nfs3OK {
		t.Fatal("READLINK winlink failed")
	}
	wrl.skipPostOpAttr()
	if got := wrl.str(); got != "/n/box/c/ProgramData" {
		t.Errorf("READLINK winlink = %q, want /n/box/c/ProgramData", got)
	}

	nSymArgs := append(xdr{}.opaque(dirFH).str("nlink"), sattr3Empty()...).str("/n/other/tmp")
	nsr := cli.call(rpcProgNFS, 3, nfsProcSymlink, nSymArgs)
	if nsr.u32() != nfs3OK || nsr.u32() != 1 {
		t.Fatal("SYMLINK nlink failed")
	}
	nrl := cli.call(rpcProgNFS, 3, nfsProcReadlink, xdr{}.opaque(slices.Clone(nsr.opaque())))
	if nrl.u32() != nfs3OK {
		t.Fatal("READLINK nlink failed")
	}
	nrl.skipPostOpAttr()
	if got := nrl.str(); got != "/n/other/tmp" {
		t.Errorf("READLINK nlink = %q, want /n/other/tmp", got)
	}

	for _, tc := range []struct {
		name   string
		target string
		want   string
	}{
		{"abs_dotdot", "/../../etc/hosts", "/n/box/etc/hosts"},
		{"rel_escape", "../../../../../../../../../../etc/hosts", "/n/box/etc/hosts"},
		{"rel_contained", "../hello.txt", "../hello.txt"},
	} {
		args := append(xdr{}.opaque(dirFH).str(tc.name), sattr3Empty()...).str(tc.target)
		sr := cli.call(rpcProgNFS, 3, nfsProcSymlink, args)
		if sr.u32() != nfs3OK || sr.u32() != 1 {
			t.Fatalf("SYMLINK %s failed", tc.name)
		}
		rl := cli.call(rpcProgNFS, 3, nfsProcReadlink, xdr{}.opaque(slices.Clone(sr.opaque())))
		if rl.u32() != nfs3OK {
			t.Fatalf("READLINK %s failed", tc.name)
		}
		rl.skipPostOpAttr()
		if got := rl.str(); got != tc.want {
			t.Errorf("READLINK %s (%q) = %q, want %q", tc.name, tc.target, got, tc.want)
		}
	}
}

func (c *nfsTestClient) callCredRaw(prog, vers, proc, flavor uint32, cred []byte, args xdr) ([]byte, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.xid++
	xid := c.xid

	var req xdr
	req = req.u32(xid).u32(0).u32(2).u32(prog).u32(vers).u32(proc)
	req = req.u32(flavor).opaque(cred).u32(0).opaque(nil)
	req = append(req, args...)

	var mark [4]byte
	binary.BigEndian.PutUint32(mark[:], 0x80000000|uint32(len(req)))
	_ = c.conn.SetDeadline(time.Now().Add(35 * time.Second))
	if _, err := c.conn.Write(append(mark[:], req...)); err != nil {
		return nil, fmt.Errorf("write RPC: %w", err)
	}

	var rec []byte
	for {
		var hdr [4]byte
		if _, err := io.ReadFull(c.br, hdr[:]); err != nil {
			return nil, fmt.Errorf("read RPC hdr: %w", err)
		}
		h := binary.BigEndian.Uint32(hdr[:])
		frag := make([]byte, h&0x7fffffff)
		if _, err := io.ReadFull(c.br, frag); err != nil {
			return nil, fmt.Errorf("read RPC body: %w", err)
		}
		rec = append(rec, frag...)
		if h&0x80000000 != 0 {
			break
		}
	}
	if len(rec) < 24 {
		return nil, fmt.Errorf("truncated RPC reply: %d bytes", len(rec))
	}
	if rxid := binary.BigEndian.Uint32(rec[0:4]); rxid != xid {
		return nil, fmt.Errorf("reply xid = %d, want %d", rxid, xid)
	}
	if binary.BigEndian.Uint32(rec[4:8]) != 1 || binary.BigEndian.Uint32(rec[8:12]) != 0 {
		return nil, fmt.Errorf("unexpected RPC reply header")
	}
	vlen := int(binary.BigEndian.Uint32(rec[16:20]))
	vpad := (vlen + 3) &^ 3
	if len(rec) < 24+vpad {
		return nil, fmt.Errorf("truncated RPC reply verifier")
	}
	if stat := binary.BigEndian.Uint32(rec[20+vpad : 24+vpad]); stat != 0 {
		return nil, fmt.Errorf("RPC accept_stat = %d, want 0", stat)
	}
	return rec[24+vpad:], nil
}

func authSysCred(uid uint32) []byte {
	return xdr{}.u32(0).str("localhost").u32(uid).u32(0).u32(0)
}

func TestNFSRestrictTCP(t *testing.T) {
	t.Parallel()
	ft, _, _ := startNFSPeerTree(t)

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srv := newNFSServer(ft, func() []string { return []string{"box"} }, ln, true, "")
	srv.Start()
	t.Cleanup(srv.Close)

	tcpConn, err := net.DialTimeout("tcp4", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = tcpConn.Close() })
	tcpCli := &nfsTestClient{t: t, conn: tcpConn, br: bufio.NewReader(tcpConn)}
	if _, err := tcpCli.callRaw(rpcProgNFS, 3, nfsProcNull, nil); err == nil {
		t.Fatal("non-reserved TCP port succeeded, want closed connection")
	}

	_, _, cli, stopRestrict := startPipeNFSServer(t, ft, []string{"box"}, true, "")
	t.Cleanup(stopRestrict)

	myUID := uint32(os.Getuid())
	if _, err := cli.callCredRaw(rpcProgNFS, 3, nfsProcNull, 0, nil, nil); err != nil {
		t.Fatalf("NFS NULL with AUTH_NONE = %v, want nil", err)
	}
	rootFH := cli.mountRoot()

	body, err := cli.callCredRaw(rpcProgNFS, 3, nfsProcGetattr, 0, nil, xdr{}.opaque(rootFH))
	if err != nil {
		t.Fatalf("GETATTR AUTH_NONE rpc err: %v", err)
	}
	if st := (&xdrReader{t: t, b: body}).u32(); st != nfs3ErrAcces {
		t.Errorf("GETATTR AUTH_NONE status = %d, want %d", st, nfs3ErrAcces)
	}

	body, err = cli.callCredRaw(rpcProgNFS, 3, nfsProcGetattr, 1, authSysCred(myUID+1), xdr{}.opaque(rootFH))
	if err != nil {
		t.Fatalf("GETATTR foreign uid rpc err: %v", err)
	}
	if st := (&xdrReader{t: t, b: body}).u32(); st != nfs3ErrAcces {
		t.Errorf("GETATTR foreign uid status = %d, want %d", st, nfs3ErrAcces)
	}

	for _, uid := range []uint32{myUID, 0} {
		body, err = cli.callCredRaw(rpcProgNFS, 3, nfsProcGetattr, 1, authSysCred(uid), xdr{}.opaque(rootFH))
		if err != nil {
			t.Fatalf("GETATTR uid=%d rpc err: %v", uid, err)
		}
		if st := (&xdrReader{t: t, b: body}).u32(); st != nfs3OK {
			t.Errorf("GETATTR uid=%d status = %d, want %d", uid, st, nfs3OK)
		}
	}

	_, _, uCli, stopUnix := startPipeNFSServer(t, ft, []string{"box"}, false, "")
	t.Cleanup(stopUnix)
	body, err = uCli.callCredRaw(rpcProgNFS, 3, nfsProcGetattr, 0, nil, xdr{}.opaque(rootFH))
	if err != nil {
		t.Fatalf("non-TCP GETATTR AUTH_NONE rpc err: %v", err)
	}
	if st := (&xdrReader{t: t, b: body}).u32(); st != nfs3OK {
		t.Errorf("non-TCP GETATTR AUTH_NONE status = %d, want %d", st, nfs3OK)
	}
	body, err = uCli.callCredRaw(rpcProgNFS, 3, nfsProcGetattr, 1, authSysCred(myUID+1), xdr{}.opaque(rootFH))
	if err != nil {
		t.Fatalf("non-TCP GETATTR foreign uid rpc err: %v", err)
	}
	if st := (&xdrReader{t: t, b: body}).u32(); st != nfs3ErrAcces {
		t.Errorf("non-TCP GETATTR foreign uid status = %d, want %d", st, nfs3ErrAcces)
	}
}

func TestNFSRestartStableHandles(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	for name, body := range map[string]string{
		"a.txt": "hello",
		"b.txt": "moved",
		"d.txt": "spec",
		"e.txt": "crash",
	} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ft, _, _ := startNFSPeerTree(t)
	ftCrash, _, _ := startNFSPeerTree(t)
	stateDir := t.TempDir()

	startPersisted := func(tree *Tree, dir string) (*nfsTestClient, func()) {
		_, _, cli, stop := startPipeNFSServer(t, tree, []string{"box"}, false, dir)
		return cli, stop
	}

	getattrFileID := func(cli *nfsTestClient, fh []byte) (uint32, uint64) {
		r := cli.call(rpcProgNFS, 3, nfsProcGetattr, xdr{}.opaque(fh))
		st := r.u32()
		if st != nfs3OK {
			return st, 0
		}
		return st, r.fattrFileID()
	}

	readdirplusFH := func(cli *nfsTestClient, dirFH []byte, want string) []byte {
		var zeroVerf [8]byte
		pr := cli.call(rpcProgNFS, 3, nfsProcReaddirplus, append(xdr{}.opaque(dirFH).u64(0), zeroVerf[:]...).u32(4096).u32(65536))
		if st := pr.u32(); st != nfs3OK {
			t.Fatalf("READDIRPLUS = %d", st)
		}
		pr.skipPostOpAttr()
		pr.take(8)
		for pr.u32() == 1 {
			_ = pr.u64()
			name := pr.str()
			_ = pr.u64()
			if pr.u32() == 1 {
				pr.take(84)
			}
			var fh []byte
			if pr.u32() == 1 {
				fh = pr.opaque()
			}
			if name == want {
				return fh
			}
		}
		t.Fatalf("READDIRPLUS did not return %q", want)
		return nil
	}

	cli1, close1 := startPersisted(ft, stateDir)
	rootFH := cli1.mountRoot()
	st, boxFH := cli1.lookup(rootFH, "box")
	if st != nfs3OK {
		t.Fatalf("lookup(box) = %d", st)
	}
	dirFH := cli1.lookupTempDir(boxFH, root)
	st, aFH := cli1.lookup(dirFH, "a.txt")
	if st != nfs3OK {
		t.Fatalf("lookup(a.txt) = %d", st)
	}
	st, bFH := cli1.lookup(dirFH, "b.txt")
	if st != nfs3OK {
		t.Fatalf("lookup(b.txt) = %d", st)
	}
	dFH := readdirplusFH(cli1, dirFH, "d.txt")
	st, bFIDBefore := getattrFileID(cli1, bFH)
	if st != nfs3OK {
		t.Fatalf("getattr(b.txt) = %d", st)
	}
	ren := cli1.call(rpcProgNFS, 3, nfsProcRename, xdr{}.opaque(dirFH).str("b.txt").opaque(dirFH).str("c.txt"))
	if st := ren.u32(); st != nfs3OK {
		t.Fatalf("rename(b.txt->c.txt) = %d", st)
	}
	close1()

	// Clean restart preserves lookup, renamed (with stable fileid), and READDIRPLUS handles.
	cli2, close2 := startPersisted(ftCrash, stateDir)
	t.Cleanup(close2)
	if st, data := cli2.read(aFH, 0, 64); st != nfs3OK || string(data) != "hello" {
		t.Errorf("post-restart read(aFH) = (%d, %q), want (0, hello)", st, data)
	}
	if st, data := cli2.read(bFH, 0, 64); st != nfs3OK || string(data) != "moved" {
		t.Errorf("post-restart read(renamed bFH) = (%d, %q), want (0, moved)", st, data)
	}
	if st, data := cli2.read(dFH, 0, 64); st != nfs3OK || string(data) != "spec" {
		t.Errorf("post-restart read(READDIRPLUS dFH) = (%d, %q), want (0, spec)", st, data)
	}
	if st, bFIDAfter := getattrFileID(cli2, bFH); st != nfs3OK || bFIDAfter != bFIDBefore {
		t.Errorf("post-restart getattr(renamed bFH) = (%d, %d), want (0, %d)", st, bFIDAfter, bFIDBefore)
	}

	// Mint a new handle on srv2, then start srv3 before srv2 checkpoints (simulating SIGKILL).
	st, eFH := cli2.lookup(dirFH, "e.txt")
	if st != nfs3OK {
		t.Fatalf("lookup(e.txt) = %d", st)
	}

	cli3, close3 := startPersisted(ft, stateDir)
	defer close3()
	if st, _ := cli3.read(aFH, 0, 64); st != nfs3ErrStale {
		t.Errorf("post-crash read(aFH) = %d, want ESTALE (%d)", st, nfs3ErrStale)
	}
	if st, _ := cli3.read(eFH, 0, 64); st != nfs3ErrStale {
		t.Errorf("post-crash read(eFH) = %d, want ESTALE (%d)", st, nfs3ErrStale)
	}
	if st, freshBox := cli3.lookup(rootFH, "box"); st != nfs3OK {
		t.Fatalf("post-crash lookup(box) = %d", st)
	} else if freshDir := cli3.lookupTempDir(freshBox, root); len(freshDir) == 0 {
		t.Fatal("post-crash lookupTempDir empty")
	} else if st, freshA := cli3.lookup(freshDir, "a.txt"); st != nfs3OK {
		t.Fatalf("post-crash lookup(a.txt) = %d", st)
	} else if st, data := cli3.read(freshA, 0, 64); st != nfs3OK || string(data) != "hello" {
		t.Errorf("post-crash fresh read(a.txt) = (%d, %q), want (0, hello)", st, data)
	}

	corruptDir := t.TempDir()
	corruptPath := filepath.Join(corruptDir, "nfs-handles")
	if err := os.WriteFile(corruptPath, []byte("garbage\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cli4, close4 := startPersisted(ft, corruptDir)
	if _, err := os.Stat(corruptPath); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("corrupt handles file still present after load: err=%v", err)
	}
	if st, _ := cli4.read(aFH, 0, 64); st != nfs3ErrStale {
		t.Errorf("corrupt-load read(aFH) = %d, want ESTALE (%d)", st, nfs3ErrStale)
	}
	if st, freshBox := cli4.lookup(rootFH, "box"); st != nfs3OK {
		t.Errorf("corrupt-load lookup(box) = %d, want 0", st)
	} else if freshDir := cli4.lookupTempDir(freshBox, root); len(freshDir) == 0 {
		t.Error("corrupt-load lookupTempDir empty")
	} else if st, _ := cli4.lookup(freshDir, "a.txt"); st != nfs3OK {
		t.Errorf("corrupt-load lookup(a.txt) = %d, want 0", st)
	}
	close4()
}

func TestNFSWriteCountAndLookupDot(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "f.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	ft, _, _ := startNFSPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})
	rootFH := cli.mountRoot()
	_, boxFH := cli.lookup(rootFH, "box")
	dirFH := cli.lookupTempDir(boxFH, root)
	_, fileFH := cli.lookup(dirFH, "f.txt")

	wr := cli.call(rpcProgNFS, 3, nfsProcWrite, xdr{}.opaque(fileFH).u64(0).u32(4).u32(2).opaque([]byte("abcdefgh")))
	if st := wr.u32(); st != nfs3OK {
		t.Fatalf("WRITE(count=4, opaque=8) status = %d, want nfs3OK", st)
	}
	if wr.u32() != 0 {
		wr.take(24)
	}
	wr.skipPostOpAttr()
	if n := wr.u32(); n != 4 {
		t.Errorf("WRITE count = %d, want 4", n)
	}
	if b, err := os.ReadFile(filepath.Join(root, "f.txt")); err != nil || string(b) != "abcd" {
		t.Errorf("file contents = (%q, %v), want abcd", b, err)
	}

	wrBad := cli.call(rpcProgNFS, 3, nfsProcWrite, xdr{}.opaque(fileFH).u64(0).u32(2).u32(3).opaque([]byte("xy")))
	if st := wrBad.u32(); st != nfs3ErrInval {
		t.Errorf("WRITE(stable=3) status = %d, want %d", st, nfs3ErrInval)
	}

	for _, name := range []string{".", ".."} {
		lr := cli.call(rpcProgNFS, 3, nfsProcLookup, xdr{}.opaque(fileFH).str(name))
		if st := lr.u32(); st != nfs3ErrNotDir {
			t.Errorf("LOOKUP(fileFH, %q) status = %d, want %d", name, st, nfs3ErrNotDir)
		}
	}
}

func TestNFSReadDirPaginationCleanup(t *testing.T) {
	t.Parallel()

	t.Run("multipage_and_midstream_retry", func(t *testing.T) {
		t.Parallel()
		const total = 10
		names := make([]string, total)
		for i := range total {
			names[i] = fmt.Sprintf("f%02d", i)
		}
		var conns atomic.Int32
		var staleHandleErr atomic.Bool
		pl, stopSrv := startNFSPipeServer(context.Background(), func(w *peer.Responder, _ *peer.Request) {
			hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
			if err != nil {
				return
			}
			defer hc.Close()
			cnum := conns.Add(1)
			br := bufio.NewReader(hc)
			cur := 0
			const hid uint32 = 42
			for {
				op, tag, pl, err := readFSFrame(br)
				if err != nil {
					return
				}
				switch op {
				case fsOpReadDir:
					cur = 3
					page := fsDirPageMsg(names[:cur], maxFSFrameLen, hid)
					if err := writeFSFrame(hc, fsOpReadDir, tag, page); err != nil {
						return
					}
				case fsOpReadDirNext:
					if len(pl) < 4 || binary.BigEndian.Uint32(pl[:4]) != hid || cur == 0 {
						staleHandleErr.Store(true)
						_ = writeFSFrame(hc, fsOpError, tag, fsErrorMsg(fsErrf(fsErrStale, "stale handle")))
						return
					}
					if cnum == 1 {
						return
					}
					end := min(cur+3, len(names))
					nextH := hid
					if end >= len(names) {
						nextH = 0
					}
					page := fsDirPageMsg(names[cur:end], maxFSFrameLen, nextH)
					cur = end
					if err := writeFSFrame(hc, fsOpReadDirNext, tag, page); err != nil {
						return
					}
				default:
					_ = writeFSFrame(hc, fsOpError, tag, fsErrorMsg(fsErrf(fsErrNotSup, "unsupported")))
				}
			}
		})
		defer stopSrv()

		ft, _, cleanup := newNFSTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
		defer cleanup()
		_, cli, stopNFS := startPipeNFSClient(t, ft, []string{"box"})
		defer stopNFS()

		rootFH := cli.mountRoot()
		_, boxFH := cli.lookup(rootFH, "box")
		st, got := cli.readdirNames(boxFH)
		if st != nfs3OK {
			t.Fatalf("READDIR = %d, want NFS3_OK", st)
		}
		if staleHandleErr.Load() {
			t.Fatal("client sent stale handle to fresh connection")
		}
		if conns.Load() != 2 {
			t.Fatalf("connections = %d, want 2", conns.Load())
		}
		want := append([]string{".", ".."}, names...)
		if !slices.Equal(got, want) {
			t.Fatalf("entries = %v, want %v", got, want)
		}
	})

	t.Run("cancel_closes_open_handle", func(t *testing.T) {
		t.Parallel()
		const hid uint32 = 7
		page2Seen := make(chan struct{})
		closedH := make(chan uint32, 1)
		pl, stopSrv := startNFSPipeServer(context.Background(), func(w *peer.Responder, _ *peer.Request) {
			hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
			if err != nil {
				return
			}
			defer hc.Close()
			br := bufio.NewReader(hc)
			for {
				op, tag, pl, err := readFSFrame(br)
				if err != nil {
					return
				}
				switch op {
				case fsOpReadDir:
					page := fsDirPageMsg([]string{"a.txt"}, maxFSFrameLen, hid)
					if err := writeFSFrame(hc, fsOpReadDir, tag, page); err != nil {
						return
					}
				case fsOpReadDirNext:
					close(page2Seen)
				case fsOpCloseHandle:
					closedH <- binary.BigEndian.Uint32(pl[:4])
					_ = writeFSFrame(hc, fsOpCloseHandle, tag, nil)
				}
			}
		})
		defer stopSrv()

		ft, _, cleanup := newNFSTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
		defer cleanup()
		srv, cli, stopNFS := startPipeNFSClient(t, ft, []string{"box"})
		defer stopNFS()

		rootFH := cli.mountRoot()
		_, boxFH := cli.lookup(rootFH, "box")

		done := make(chan error, 1)
		go func() {
			var zeroVerf [8]byte
			_, err := cli.callRaw(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(boxFH).u64(0), zeroVerf[:]...).u32(65536))
			done <- err
		}()
		<-page2Seen
		srv.Close()
		<-done
		if gotH := <-closedH; gotH != hid {
			t.Fatalf("closed handle = %d, want %d", gotH, hid)
		}
	})

	t.Run("entry_cap_closes_open_handle", func(t *testing.T) {
		t.Parallel()
		const hid uint32 = 9
		closedH := make(chan uint32, 1)
		pl, stopSrv := startNFSPipeServer(context.Background(), func(w *peer.Responder, _ *peer.Request) {
			hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
			if err != nil {
				return
			}
			defer hc.Close()
			br := bufio.NewReader(hc)
			seq := 0
			writeBatch := func(op byte, tag uint32) error {
				batch := make([]string, 12000)
				for i := range batch {
					batch[i] = fmt.Sprintf("e%07d", seq)
					seq++
				}
				page := fsDirPageMsg(batch, maxFSFrameLen, hid)
				return writeFSFrame(hc, op, tag, page)
			}
			for {
				op, tag, pl, err := readFSFrame(br)
				if err != nil {
					return
				}
				switch op {
				case fsOpReadDir, fsOpReadDirNext:
					if err := writeBatch(op, tag); err != nil {
						return
					}
				case fsOpCloseHandle:
					closedH <- binary.BigEndian.Uint32(pl[:4])
					_ = writeFSFrame(hc, fsOpCloseHandle, tag, nil)
				}
			}
		})
		defer stopSrv()

		ft, _, cleanup := newNFSTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
		defer cleanup()
		_, cli, stopNFS := startPipeNFSClient(t, ft, []string{"box"})
		defer stopNFS()

		rootFH := cli.mountRoot()
		_, boxFH := cli.lookup(rootFH, "box")
		if st, _ := cli.readdirNames(boxFH); st != nfs3ErrInval {
			t.Fatalf("READDIR over entry cap = %d, want NFS3ERR_INVAL (%d)", st, nfs3ErrInval)
		}
		if gotH := <-closedH; gotH != hid {
			t.Fatalf("closed handle on cap overflow = %d, want %d", gotH, hid)
		}
	})
}

func TestNFSLookupSeesRemoteCreateImmediately(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "initial.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	ft, _, _ := startNFSPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	_, boxFH := cli.lookup(rootFH, "box")
	dirFH := cli.lookupTempDir(boxFH, root)

	if st, names := cli.readdirNames(dirFH); st != nfs3OK || !slices.Contains(names, "initial.txt") {
		t.Fatalf("initial readdir = (%d, %v)", st, names)
	}
	// File created directly on the remote disk must be visible immediately to
	// LOOKUP and cookie=0 READDIR without waiting for any dir TTL.
	if err := os.WriteFile(filepath.Join(root, "fresh.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	if st, fh := cli.lookup(dirFH, "fresh.txt"); st != nfs3OK || len(fh) == 0 {
		t.Fatalf("LOOKUP(fresh.txt) right after READDIR = (%d, %x), want NFS3_OK", st, fh)
	}
	if st, names := cli.readdirNames(dirFH); st != nfs3OK || !slices.Contains(names, "fresh.txt") {
		t.Fatalf("READDIR after remote create = (%d, %v), want fresh.txt", st, names)
	}
}

func TestNFSGroupAccessFromOwnerClass(t *testing.T) {
	t.Parallel()
	type spec struct {
		ftype uint8
		mode  uint32
		owner uint8
	}
	specs := map[string]spec{
		"/group-file": {ftype: fsTypeReg, mode: 0o640, owner: fsOwnerRoot | fsOwnerInGroup},
		"/group-dir":  {ftype: fsTypeDir, mode: 0o750, owner: fsOwnerRoot | fsOwnerInGroup},
		"/root-only":  {ftype: fsTypeReg, mode: 0o640, owner: fsOwnerRoot},
	}
	pl, stopSrv := startNFSPipeServer(context.Background(), func(w *peer.Responder, _ *peer.Request) {
		hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
		if err != nil {
			return
		}
		defer hc.Close()
		br := bufio.NewReader(hc)
		for {
			op, tag, payload, err := readFSFrame(br)
			if err != nil {
				return
			}
			if op != fsOpStat || len(payload) < 2 {
				_ = writeFSFrame(hc, fsOpError, tag, fsErrorMsg(fsErrf(fsErrNotSup, "unsupported")))
				continue
			}
			n := int(binary.BigEndian.Uint16(payload[:2]))
			p := string(payload[2 : 2+n])
			sp, ok := specs[p]
			if !ok {
				_ = writeFSFrame(hc, fsOpError, tag, fsErrorMsg(fsErrf(fsErrNoEnt, "not found")))
				continue
			}
			msg := newFSMsg().attr(fsAttr{
				Type: sp.ftype, mode: sp.mode, nlink: 1, ownerClass: sp.owner,
				Size: 10, used: 4096,
				atime: fsTime{sec: 1}, mtime: fsTime{sec: 1}, ctime: fsTime{sec: 1},
			})
			_ = writeFSFrame(hc, fsOpStat, tag, msg)
		}
	})
	defer stopSrv()

	ft, _, cleanup := newNFSTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
	defer cleanup()
	_, cli, stopNFS := startPipeNFSClient(t, ft, []string{"box"})
	defer stopNFS()

	rootFH := cli.mountRoot()
	_, boxFH := cli.lookup(rootFH, "box")

	check := func(name string, wantGID uint32, wantAccess uint32) {
		t.Helper()
		st, fh := cli.lookup(boxFH, name)
		if st != nfs3OK {
			t.Fatalf("lookup(%s) = %d", name, st)
		}
		gr := cli.call(rpcProgNFS, 3, nfsProcGetattr, xdr{}.opaque(fh))
		if st := gr.u32(); st != nfs3OK {
			t.Fatalf("GETATTR(%s) = %d", name, st)
		}
		_ = gr.u32() // ftype
		_ = gr.u32() // mode
		_ = gr.u32() // nlink
		uid := gr.u32()
		gid := gr.u32()
		if uid != 0 || gid != wantGID {
			t.Errorf("GETATTR(%s) uid=%d gid=%d, want uid=0 gid=%d", name, uid, gid, wantGID)
		}
		ar := cli.call(rpcProgNFS, 3, nfsProcAccess, xdr{}.opaque(fh).u32(access3All))
		if st := ar.u32(); st != nfs3OK {
			t.Fatalf("ACCESS(%s) = %d", name, st)
		}
		ar.skipPostOpAttr()
		got := ar.u32()
		if got != wantAccess {
			t.Errorf("ACCESS(%s) = %#x, want %#x", name, got, wantAccess)
		}
	}

	opGID := uint32(os.Getgid())
	if os.Getuid() == 0 {
		// Running as root bypasses non-root uid checks; verify GID mapping only.
		check("group-file", opGID, access3Read|access3Modify|access3Extend|access3Delete|access3Lookup)
		return
	}
	check("group-file", opGID, access3Read)
	check("group-dir", opGID, access3Read|access3Lookup)
	check("root-only", 0, 0)
}

func TestNFSDirPostOpAttrAndFreshChildAttrs(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "alpha.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	for i := range 20 {
		if err := os.WriteFile(filepath.Join(root, fmt.Sprintf("page-%02d.txt", i)), []byte("p"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	oldTime := time.Now().Add(-5 * time.Second).Truncate(time.Second)
	if err := os.Chtimes(root, oldTime, oldTime); err != nil {
		t.Fatal(err)
	}

	ft, _, _ := startNFSPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	_, boxFH := cli.lookup(rootFH, "box")
	dirFH := cli.lookupTempDir(boxFH, root)

	readAlphaSize := func() uint64 {
		t.Helper()
		var zeroVerf [8]byte
		pr := cli.call(rpcProgNFS, 3, nfsProcReaddirplus, append(xdr{}.opaque(dirFH).u64(0), zeroVerf[:]...).u32(4096).u32(65536))
		if st := pr.u32(); st != nfs3OK {
			t.Fatalf("READDIRPLUS = %d, want NFS3_OK", st)
		}
		if hasPost := pr.u32(); hasPost != 1 {
			t.Fatalf("READDIRPLUS post-op dir attr present = %d, want 1", hasPost)
		}
		if ftype := pr.u32(); ftype != nf3Dir {
			t.Fatalf("READDIRPLUS post-op dir ftype = %d, want %d", ftype, nf3Dir)
		}
		_ = pr.take(80) // remainder of dir fattr3
		_ = pr.take(8)  // cookieverf
		for pr.u32() == 1 {
			_ = pr.u64() // fileid
			name := pr.str()
			_ = pr.u64() // cookie
			var sz uint64
			if pr.u32() == 1 { // name_attributes present
				_ = pr.take(20) // ftype, mode, nlink, uid, gid
				sz = pr.u64()
				_ = pr.take(56) // remainder of fattr3
			}
			if pr.u32() == 1 { // name_handle present
				_ = pr.opaque()
			}
			if name == "alpha.txt" {
				return sz
			}
		}
		t.Fatal("alpha.txt missing from READDIRPLUS")
		return 0
	}

	if got := readAlphaSize(); got != 1 {
		t.Fatalf("initial READDIRPLUS alpha.txt size = %d, want 1", got)
	}

	// Remote in-place edit does not change parent dir mtime/ctime/size/nlink;
	// next cookie=0 READDIRPLUS must still report the new file size immediately.
	wantBody := bytes.Repeat([]byte("z"), 50)
	if err := os.WriteFile(filepath.Join(root, "alpha.txt"), wantBody, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readAlphaSize(); got != uint64(len(wantBody)) {
		t.Errorf("READDIRPLUS after remote in-place edit size = %d, want %d", got, len(wantBody))
	}

	// Interleaved LOOKUP of an uncached entry between page 0 and page 1 of a plain
	// READDIR must not drop the active pagination snapshot (no NFS3ERR_BAD_COOKIE).
	var zeroVerf, verf [8]byte
	p0 := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(0), zeroVerf[:]...).u32(256))
	if st := p0.u32(); st != nfs3OK {
		t.Fatalf("plain READDIR page 0 = %d, want NFS3_OK", st)
	}
	if hasPost := p0.u32(); hasPost != 1 {
		t.Fatalf("plain READDIR post-op dir attr present = %d, want 1", hasPost)
	}
	_ = p0.take(84) // fattr3
	copy(verf[:], p0.take(8))
	var cookie uint64
	for p0.u32() == 1 {
		_ = p0.u64()
		_ = p0.str()
		cookie = p0.u64()
	}
	if eof := p0.u32(); eof != 0 || cookie == 0 {
		t.Fatalf("plain READDIR page 0 eof=%d cookie=%d, want non-EOF", eof, cookie)
	}
	if st, fh := cli.lookup(dirFH, "page-19.txt"); st != nfs3OK || len(fh) == 0 {
		t.Fatalf("interleaved LOOKUP(page-19.txt) = (%d, %x), want NFS3_OK", st, fh)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(cookie), verf[:]...).u32(256)).u32(); st != nfs3OK {
		t.Errorf("plain READDIR page 1 after interleaved LOOKUP = %d, want NFS3_OK", st)
	}
}

func TestNFSAccessUsesCachedAttrsAndInvalidates(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "doc.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	var statCalls atomic.Int32
	ft, gate, _ := startNFSPeerTree(t, func(op byte) {
		if op == fsOpStat {
			statCalls.Add(1)
		}
	})
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	_, boxFH := cli.lookup(rootFH, "box")
	dirFH := cli.lookupTempDir(boxFH, root)

	// LOOKUP populates access cache -> immediate ACCESS issues zero remote stat RPCs.
	st, docFH := cli.lookup(dirFH, "doc.txt")
	if st != nfs3OK {
		t.Fatalf("lookup(doc.txt) = %d", st)
	}
	beforeStat := statCalls.Load()
	ar := cli.call(rpcProgNFS, 3, nfsProcAccess, xdr{}.opaque(docFH).u32(access3All))
	if st := ar.u32(); st != nfs3OK {
		t.Fatalf("ACCESS(cached) = %d, want NFS3_OK", st)
	}
	if hasPost := ar.u32(); hasPost != 0 {
		t.Errorf("ACCESS(cached) post-op attr present = %d, want 0", hasPost)
	}
	granted := ar.u32()
	if granted&access3Read == 0 || granted&access3Modify == 0 || granted&access3Execute != 0 {
		t.Errorf("ACCESS(0644) granted = %#x, want read+modify without execute", granted)
	}
	if statCalls.Load() != beforeStat {
		t.Errorf("cached ACCESS issued remote stat: %d -> %d", beforeStat, statCalls.Load())
	}

	// Paused gate must still return NFS3ERR_JUKEBOX even with cached access bits.
	gate.SetPaused(true)
	if st := cli.call(rpcProgNFS, 3, nfsProcAccess, xdr{}.opaque(docFH).u32(access3All)).u32(); st != nfs3ErrJukebox {
		t.Errorf("ACCESS while paused = %d, want NFS3ERR_JUKEBOX (%d)", st, nfs3ErrJukebox)
	}
	gate.SetPaused(false)

	// OnMemoryPressure bumps mutGen -> next ACCESS must hit remote stat again.
	ft.OnMemoryPressure()
	beforeStat = statCalls.Load()
	ar = cli.call(rpcProgNFS, 3, nfsProcAccess, xdr{}.opaque(docFH).u32(access3All))
	if st := ar.u32(); st != nfs3OK {
		t.Fatalf("ACCESS after OnMemoryPressure = %d", st)
	}
	if statCalls.Load() != beforeStat+1 {
		t.Errorf("ACCESS after OnMemoryPressure statCalls = %d -> %d, want +1", beforeStat, statCalls.Load())
	}

	// SETATTR (chmod 0755) updates cached access immediately with new mode.
	sa := append(xdr{}.opaque(docFH), sattr3Mode(0o755)...)
	sa = sa.u32(0) // guard=false
	if st := cli.call(rpcProgNFS, 3, nfsProcSetattr, sa).u32(); st != nfs3OK {
		t.Fatalf("SETATTR(0755) = %d", st)
	}
	beforeStat = statCalls.Load()
	ar = cli.call(rpcProgNFS, 3, nfsProcAccess, xdr{}.opaque(docFH).u32(access3All))
	if st := ar.u32(); st != nfs3OK {
		t.Fatalf("ACCESS after SETATTR = %d", st)
	}
	ar.skipPostOpAttr()
	if granted := ar.u32(); granted&access3Execute == 0 {
		t.Errorf("ACCESS after chmod 0755 granted = %#x, want execute bit set", granted)
	}
	if statCalls.Load() != beforeStat {
		t.Errorf("ACCESS after SETATTR issued remote stat: %d -> %d", beforeStat, statCalls.Load())
	}
}

func TestNFSDarwinFinderMetaLookup(t *testing.T) {
	t.Parallel()
	if runtime.GOOS != "darwin" {
		return
	}

	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "plain.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirty := filepath.Join(root, "dirty")
	if err := os.Mkdir(dirty, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dirty, "._existing"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}

	var statCalls atomic.Int32
	ft, _, _ := startNFSPeerTree(t, func(op byte) {
		if op == fsOpStat {
			statCalls.Add(1)
		}
	})
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	_, boxFH := cli.lookup(rootFH, "box")
	dirFH := cli.lookupTempDir(boxFH, root)
	_, dirtyFH := cli.lookup(dirFH, "dirty")

	// After plain READDIR and a normal child LOOKUP on a clean dir, Finder metadata
	// LOOKUPs still short-circuit with zero remote stat RPCs.
	if st, _ := cli.readdirNames(dirFH); st != nfs3OK {
		t.Fatalf("readdir(clean) = %d", st)
	}
	if st, _ := cli.lookup(dirFH, "plain.txt"); st != nfs3OK {
		t.Fatalf("LOOKUP(plain.txt) = %d, want NFS3_OK", st)
	}
	beforeStat := statCalls.Load()
	for _, probe := range []string{"._plain.txt", ".DS_Store", ".localized"} {
		if st, _ := cli.lookup(dirFH, probe); st != nfs3ErrNoEnt {
			t.Errorf("LOOKUP(%q) on clean cached dir = %d, want NFS3ERR_NOENT", probe, st)
		}
	}
	if statCalls.Load() != beforeStat {
		t.Errorf("Finder metadata LOOKUPs on clean cached dir issued remote stat: %d -> %d", beforeStat, statCalls.Load())
	}

	// flushCaches (also invoked by OpCP) invalidates the Finder-meta short-circuit.
	ft.flushCaches(false)
	beforeStat = statCalls.Load()
	if st, _ := cli.lookup(dirFH, ".DS_Store"); st != nfs3ErrNoEnt {
		t.Errorf("LOOKUP(.DS_Store) after flushCaches = %d, want NFS3ERR_NOENT", st)
	}
	if statCalls.Load() != beforeStat+1 {
		t.Errorf("LOOKUP(.DS_Store) after flushCaches statCalls = %d -> %d, want +1", beforeStat, statCalls.Load())
	}

	// CREATE("._plain.txt") must succeed (macOS copyfile aborts cp on xattr create error)
	// and invalidate the cached dir snapshot so subsequent LOOKUP sees it immediately.
	if st, _ := cli.readdirNames(dirFH); st != nfs3OK {
		t.Fatalf("re-prime readdir(clean) = %d", st)
	}
	createArgs := append(xdr{}.opaque(dirFH).str("._plain.txt").u32(0), sattr3Mode(0o644)...)
	if st := cli.call(rpcProgNFS, 3, nfsProcCreate, createArgs).u32(); st != nfs3OK {
		t.Fatalf("CREATE(._plain.txt) = %d, want NFS3_OK", st)
	}
	if st, fh := cli.lookup(dirFH, "._plain.txt"); st != nfs3OK || len(fh) == 0 {
		t.Fatalf("LOOKUP(._plain.txt) after CREATE = (%d, %x), want NFS3_OK", st, fh)
	}

	// Pre-existing ._existing in dirty dir remains visible to LOOKUP and deletable via REMOVE.
	if st, _ := cli.readdirNames(dirtyFH); st != nfs3OK {
		t.Fatalf("readdir(dirty) = %d", st)
	}
	if st, fh := cli.lookup(dirtyFH, "._existing"); st != nfs3OK || len(fh) == 0 {
		t.Fatalf("LOOKUP(._existing) in dirty dir = (%d, %x), want NFS3_OK", st, fh)
	}
	if st := cli.call(rpcProgNFS, 3, nfsProcRemove, xdr{}.opaque(dirtyFH).str("._existing")).u32(); st != nfs3OK {
		t.Fatalf("REMOVE(._existing) = %d, want NFS3_OK", st)
	}
}

func TestNFSUnsupportedLinkAndMknodReturnPerm(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "src.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	ft, _, _ := startNFSPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	_, boxFH := cli.lookup(rootFH, "box")
	dirFH := cli.lookupTempDir(boxFH, root)
	_, fileFH := cli.lookup(dirFH, "src.txt")

	lr := cli.call(rpcProgNFS, 3, nfsProcLink, xdr{}.opaque(fileFH).opaque(dirFH).str("dst.txt"))
	if st := lr.u32(); st != nfs3ErrPerm {
		t.Errorf("LINK status = %d, want NFS3ERR_PERM (%d)", st, nfs3ErrPerm)
	}
	if len(lr.b) != 12 {
		t.Errorf("LINK fail reply trailing bytes = %d, want 12 (3 fail words)", len(lr.b))
	}

	mr := cli.call(rpcProgNFS, 3, nfsProcMknod, xdr{}.opaque(dirFH).str("pipe").u32(7))
	if st := mr.u32(); st != nfs3ErrPerm {
		t.Errorf("MKNOD status = %d, want NFS3ERR_PERM (%d)", st, nfs3ErrPerm)
	}
	if len(mr.b) != 8 {
		t.Errorf("MKNOD fail reply trailing bytes = %d, want 8 (2 fail words)", len(mr.b))
	}

	// CREATE(EXCLUSIVE) must keep returning NFS3ERR_NOTSUPP for macOS fallback.
	var verf [8]byte
	exclArgs := xdr{}.opaque(dirFH).str("excl.txt").u32(2).fixed(verf[:])
	if st := cli.call(rpcProgNFS, 3, nfsProcCreate, exclArgs).u32(); st != nfs3ErrNotSupp {
		t.Errorf("CREATE(EXCLUSIVE) status = %d, want NFS3ERR_NOTSUPP (%d)", st, nfs3ErrNotSupp)
	}
}

func TestNFSCloseDropsInFlightWithoutEIO(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		name      string
		closeGate bool
	}{
		{"server_close_first", false},
		{"gate_close_first", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			reqSeen := make(chan struct{})
			release := make(chan struct{})
			pl, stopSrv := startNFSPipeServer(context.Background(), func(w *peer.Responder, r *peer.Request) {
				hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
				if err != nil {
					return
				}
				defer hc.Close()
				br := bufio.NewReader(hc)
				if _, _, _, err := readFSFrame(br); err != nil {
					return
				}
				close(reqSeen)
				<-release
			})
			defer stopSrv()
			defer close(release)

			ft, gate, cleanup := newNFSTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
			defer cleanup()
			srv, cli, stopNFS := startPipeNFSClient(t, ft, []string{"box"})
			defer stopNFS()

			rootFH := cli.mountRoot()
			st, boxFH := cli.lookup(rootFH, "box")
			if st != nfs3OK {
				t.Fatalf("lookup(box) = %d", st)
			}

			type res struct {
				body []byte
				err  error
			}
			ch := make(chan res, 1)
			go func() {
				body, err := cli.callRaw(rpcProgNFS, 3, nfsProcLookup, xdr{}.opaque(boxFH).str("slow"))
				ch <- res{body: body, err: err}
			}()
			<-reqSeen

			if tc.closeGate {
				gate.Close()
			} else {
				srv.Close()
			}

			got := <-ch
			if got.err == nil {
				t.Fatalf("in-flight RPC received reply (%x) during shutdown, want connection close without NFS3ERR_IO", got.body)
			}
		})
	}
}
