//go:build darwin && !ios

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
	"testing"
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

func encodeFSFrame(op byte, tag uint32, payload []byte) []byte {
	var buf bytes.Buffer
	_ = writeFSFrame(&buf, op, tag, payload)
	return buf.Bytes()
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
	}, ln, "")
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
	srv, _, cli, stop := startPipeNFSServer(t, ft, peers, "")
	return srv, cli, stop
}

func startPipeNFSServer(t *testing.T, ft *Tree, peers []string, stateDir string) (*nfsServer, *rpctest.PipeListener, *nfsTestClient, func()) {
	t.Helper()
	pl := rpctest.NewPipeListener()
	srv := newNFSServer(ft, func() []string { return slices.Clone(peers) }, pl, stateDir)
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

func TestNFSv3MountAndReadOps(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "hello.txt"), []byte("hello nfs"), 0o644); err != nil {
		t.Fatal(err)
	}
	ft, _, _ := startPeerTree(t)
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
	ft, _, _ := startPeerTree(t)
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

func TestNFSSleepFlush(t *testing.T) {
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
	ft, gate, _ := startPeerTree(t)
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
	if st := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(cookie), verf[:]...).u32(256)).u32(); st != nfs3OK {
		t.Fatalf("READDIR page 1 before sleep = %d, want NFS3_OK", st)
	}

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
	ft, _, _ := startPeerTree(t)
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
	for _, name := range []string{"a.txt", "b.txt", "c.txt", "d.txt", "e.txt"} {
		if err := os.WriteFile(filepath.Join(root, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	ft, _, rt := startPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})

	rootFH := cli.mountRoot()
	st, boxFH := cli.lookup(rootFH, "box")
	if st != nfs3OK {
		t.Fatalf("lookup(box) = %d", st)
	}
	dirFH := cli.lookupTempDir(boxFH, root)

	var zeroVerf [8]byte
	r := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(0), zeroVerf[:]...).u32(160))
	if st := r.u32(); st != nfs3OK {
		t.Fatalf("page 1 READDIR = %d", st)
	}
	r.skipPostOpAttr()
	verf := slices.Clone(r.take(8))
	var cookie uint64
	var seen []string
	for r.u32() == 1 {
		_ = r.u64()
		seen = append(seen, r.str())
		cookie = r.u64()
	}
	if r.u32() == 1 {
		t.Fatal("expected multi-page READDIR (got eof=true on page 1)")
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
	if err := Push(context.Background(), lc, fresh, "BOX", mustWirePath(t, filepath.Join(root, "fresh.txt")), false); err != nil {
		t.Fatalf("Push(fresh.txt): %v", err)
	}

	for {
		p := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(dirFH).u64(cookie), verf...).u32(160))
		if st := p.u32(); st != nfs3OK {
			t.Fatalf("continuation READDIR after Push = %d, want NFS3_OK", st)
		}
		p.skipPostOpAttr()
		verf = slices.Clone(p.take(8))
		for p.u32() == 1 {
			_ = p.u64()
			seen = append(seen, p.str())
			cookie = p.u64()
		}
		if p.u32() == 1 {
			break
		}
	}
	if !slices.Contains(seen, "fresh.txt") {
		t.Fatalf("continuation READDIR after Push missed fresh.txt: got %v", seen)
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
	remoteFT, _, stopRemote := newTestTree(t, "100.64.0.20:9419", "", nil)
	defer stopRemote()
	peerSrv := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		hc, err := w.AcceptStream(peer.PackStreamMeta("", "windows"))
		if err != nil {
			return
		}
		remoteFT.serveFS(hc, nil)
	})
	defer peerSrv.Close()

	ft, _, cleanup := newTestTree(t, "100.64.0.10:9419", "winbox "+peerSrv.Addr+"\n", peerSrv.Dial)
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

func TestNFSPausedReturnsJukebox(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	ft, gate, _ := startPeerTree(t)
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
	ft, _, _ := startPeerTree(t)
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
	ft, _, _ := startPeerTree(t)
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

func TestNFSFsstatPeerRoot(t *testing.T) {
	t.Parallel()
	ft, _, _ := startPeerTree(t)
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
	if r.u64() == 0 {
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

func TestNFSReaddirplusConcurrentMutations(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	for _, f := range []struct{ name, body string }{
		{"recreate.txt", "old"},
		{"src.txt", "moved-new"},
		{"dst.txt", "stale"},
		{"extra0.txt", "0"},
		{"extra1.txt", "1"},
		{"extra2.txt", "2"},
		{"extra3.txt", "3"},
	} {
		if err := os.WriteFile(filepath.Join(root, f.name), []byte(f.body), 0o644); err != nil {
			t.Fatal(err)
		}
	}

	enterRD := make(chan struct{})
	releaseRD := make(chan struct{})
	var blockOnce sync.Once
	realH, stopReal := startTreePeerHandler(t)
	t.Cleanup(stopReal)
	realPl, stopRealPl := startPipeServer(context.Background(), realH)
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

	ft, _, cleanup := newTestTree(t, "100.64.0.10:9419", "box "+peerSrv.Addr+"\n", peerSrv.Dial)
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
		body, err := cli1.callRaw(rpcProgNFS, 3, nfsProcReaddirplus, append(xdr{}.opaque(dirFH).u64(0), zeroVerf[:]...).u32(192).u32(512))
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
	seen := make(map[string]int)
	r.skipPostOpAttr()
	verf := slices.Clone(r.take(8))
	var cookie uint64
	for r.u32() == 1 {
		_ = r.u64()
		name := r.str()
		cookie = r.u64()
		seen[name]++
		if r.u32() == 1 {
			attrs[name] = r.fattrSize()
		}
		if r.u32() == 1 {
			_ = r.opaque()
		}
	}
	eof := r.u32() == 1
	if eof {
		t.Fatalf("expected multi-page READDIRPLUS (got eof=true on page 1)")
	}
	if sz, ok := attrs["recreate.txt"]; ok {
		t.Errorf("READDIRPLUS attached stale recreate.txt attr (size=%d) across REMOVE+CREATE", sz)
	}
	if sz, ok := attrs["dst.txt"]; ok {
		t.Errorf("READDIRPLUS attached stale dst.txt attr (size=%d) across RENAME", sz)
	}

	for !eof {
		p := cli1.call(rpcProgNFS, 3, nfsProcReaddirplus, append(xdr{}.opaque(dirFH).u64(cookie), verf...).u32(192).u32(512))
		if st := p.u32(); st != nfs3OK {
			t.Fatalf("READDIRPLUS continuation after concurrent mutation = %d, want NFS3_OK", st)
		}
		p.skipPostOpAttr()
		verf = slices.Clone(p.take(8))
		for p.u32() == 1 {
			_ = p.u64()
			name := p.str()
			cookie = p.u64()
			seen[name]++
			if p.u32() == 1 {
				_ = p.fattrSize()
			}
			if p.u32() == 1 {
				_ = p.opaque()
			}
		}
		eof = p.u32() == 1
	}
	for _, want := range []string{"extra0.txt", "extra1.txt", "extra2.txt", "extra3.txt"} {
		if seen[want] != 1 {
			t.Errorf("multi-page READDIRPLUS after concurrent mutation saw %q %d times, want 1", want, seen[want])
		}
	}
}

func TestNFSRenameFileIDAndSymlink(t *testing.T) {
	t.Parallel()
	root := realTempDir(t)
	if err := os.WriteFile(filepath.Join(root, "orig.txt"), []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}

	ft, _, _ := startPeerTree(t)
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

func TestNFSHomeSymlink(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	wantWire, ok := wirepath.OSPathToWire(filepath.Clean(home))
	if !ok {
		t.Fatalf("OSPathToWire(%q) failed", home)
	}
	wantTarget := strings.TrimPrefix(wantWire, "/")
	if wantTarget == "" {
		wantTarget = "."
	}

	ft, _, _ := startPeerTree(t)
	_, cli := startNFSClient(t, ft, []string{"box"})
	rootFH := cli.mountRoot()
	_, boxFH := cli.lookup(rootFH, "box")

	lk := cli.call(rpcProgNFS, 3, nfsProcLookup, xdr{}.opaque(boxFH).str("~"))
	if lk.u32() != nfs3OK {
		t.Fatal("LOOKUP /n/box/~ failed")
	}
	homeFH := slices.Clone(lk.opaque())
	if lk.u32() != 1 || lk.u32() != nf3Lnk {
		t.Fatalf("LOOKUP /n/box/~ post-op attr did not return nf3Lnk")
	}
	_ = lk.take(16) // mode, nlink, uid, gid
	if sz := lk.u64(); sz != uint64(len(wantTarget)) {
		t.Errorf("LOOKUP /n/box/~ size = %d, want %d", sz, len(wantTarget))
	}

	ga := cli.call(rpcProgNFS, 3, nfsProcGetattr, xdr{}.opaque(homeFH))
	if ga.u32() != nfs3OK || ga.u32() != nf3Lnk {
		t.Fatalf("GETATTR /n/box/~ did not return nf3Lnk")
	}
	_ = ga.take(16)
	if sz := ga.u64(); sz != uint64(len(wantTarget)) {
		t.Errorf("GETATTR /n/box/~ size = %d, want %d", sz, len(wantTarget))
	}

	acc := cli.call(rpcProgNFS, 3, nfsProcAccess, xdr{}.opaque(homeFH).u32(access3All))
	if acc.u32() != nfs3OK {
		t.Fatal("ACCESS /n/box/~ failed")
	}
	acc.skipPostOpAttr()
	if got := acc.u32(); got != access3Read {
		t.Errorf("ACCESS /n/box/~ = %#x, want %#x", got, access3Read)
	}

	hrl := cli.call(rpcProgNFS, 3, nfsProcReadlink, xdr{}.opaque(homeFH))
	if hrl.u32() != nfs3OK {
		t.Fatal("READLINK /n/box/~ failed")
	}
	if hrl.u32() != 1 || hrl.u32() != nf3Lnk {
		t.Fatalf("READLINK /n/box/~ post-op attr did not return nf3Lnk")
	}
	_ = hrl.take(16)
	if sz := hrl.u64(); sz != uint64(len(wantTarget)) {
		t.Errorf("READLINK /n/box/~ attr size = %d, want %d", sz, len(wantTarget))
	}
	_ = hrl.take(84 - 28) // rest of fattr3 (used, rdev, fsid, fileid, atime, mtime, ctime)
	if got := hrl.str(); got != wantTarget {
		t.Errorf("READLINK /n/box/~ = %q, want %q", got, wantTarget)
	}

	if rst := cli.call(rpcProgNFS, 3, nfsProcRead, xdr{}.opaque(homeFH).u64(0).u32(64)).u32(); rst != nfs3ErrInval {
		t.Errorf("READ /n/box/~ = %d, want nfs3ErrInval", rst)
	}
	if wst := cli.call(rpcProgNFS, 3, nfsProcWrite, xdr{}.opaque(homeFH).u64(0).u32(1).u32(2).opaque([]byte("x"))).u32(); wst != nfs3ErrInval {
		t.Errorf("WRITE /n/box/~ = %d, want nfs3ErrInval", wst)
	}
	if sast := cli.call(rpcProgNFS, 3, nfsProcSetattr, append(xdr{}.opaque(homeFH), sattr3Empty()...).u32(0)).u32(); sast != nfs3ErrAcces {
		t.Errorf("SETATTR /n/box/~ = %d, want nfs3ErrAcces", sast)
	}
	createHome := append(xdr{}.opaque(boxFH).str("~").u32(0), sattr3Empty()...)
	if cst := cli.call(rpcProgNFS, 3, nfsProcCreate, createHome).u32(); cst != nfs3ErrAcces {
		t.Errorf("CREATE /n/box/~ = %d, want nfs3ErrAcces", cst)
	}
	mkdirHome := append(xdr{}.opaque(boxFH).str("~"), sattr3Empty()...)
	if mst := cli.call(rpcProgNFS, 3, nfsProcMkdir, mkdirHome).u32(); mst != nfs3ErrAcces {
		t.Errorf("MKDIR /n/box/~ = %d, want nfs3ErrAcces", mst)
	}
	symHome := append(xdr{}.opaque(boxFH).str("~"), sattr3Empty()...).str("/tmp")
	if sst := cli.call(rpcProgNFS, 3, nfsProcSymlink, symHome).u32(); sst != nfs3ErrAcces {
		t.Errorf("SYMLINK /n/box/~ = %d, want nfs3ErrAcces", sst)
	}
	if rmst := cli.call(rpcProgNFS, 3, nfsProcRemove, xdr{}.opaque(boxFH).str("~")).u32(); rmst != nfs3ErrAcces {
		t.Errorf("REMOVE /n/box/~ = %d, want nfs3ErrAcces", rmst)
	}
	if rnst := cli.call(rpcProgNFS, 3, nfsProcRename, xdr{}.opaque(boxFH).str("~").opaque(boxFH).str("other")).u32(); rnst != nfs3ErrAcces {
		t.Errorf("RENAME /n/box/~ = %d, want nfs3ErrAcces", rnst)
	}
	var zeroVerf [8]byte
	prd := cli.call(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(boxFH).u64(0), zeroVerf[:]...).u32(32768))
	if prd.u32() != nfs3OK {
		t.Fatal("READDIR /n/box failed")
	}
	prd.skipPostOpAttr()
	_ = prd.take(8)
	for prd.u32() != 0 {
		_ = prd.u64()
		if name := prd.str(); name == "~" {
			t.Errorf("READDIR /n/box unexpectedly listed %q", name)
		}
		_ = prd.u64()
	}
}

func TestNFSHomeTargetBounds(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name  string
		extra []byte
		want  string
	}{
		{"root_home", peer.AppendMeta(nil, "/"), "/"},
		{"normal_home", peer.AppendMeta(nil, "/Users/u"), "/Users/u"},
		{"old_peer_empty_extra", nil, ""},
		{"reject_self_loop", peer.AppendMeta(nil, "/~"), ""},
		{"reject_self_loop_sub", peer.AppendMeta(nil, "/~/sub"), ""},
		{"reject_netn", peer.AppendMeta(nil, "/n/other/home"), ""},
		{"reject_firmlink", peer.AppendMeta(nil, "/System/Volumes/Data/n/other"), ""},
	} {
		if got := parsePeerHomeExtra(tc.extra); got != tc.want {
			t.Errorf("%s: parsePeerHomeExtra = %q, want %q", tc.name, got, tc.want)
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
	ft, _, _ := startPeerTree(t)
	ftCrash, _, _ := startPeerTree(t)
	stateDir := t.TempDir()

	startPersisted := func(tree *Tree, dir string) (*nfsTestClient, func()) {
		_, _, cli, stop := startPipeNFSServer(t, tree, []string{"box"}, dir)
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
	ft, _, _ := startPeerTree(t)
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

func TestNFSGroupAccessFromOwnerClass(t *testing.T) {
	t.Parallel()
	const opUID, opGID = 501, 20
	s := &nfsServer{opUID: opUID, opGID: opGID}
	for _, tc := range []struct {
		name       string
		fa         fsAttr
		wantGID    uint32
		wantAccess uint32
	}{
		{"group_file", fsAttr{Type: fsTypeReg, mode: 0o640, ownerClass: fsOwnerRoot | fsOwnerInGroup}, opGID, access3Read},
		{"group_dir", fsAttr{Type: fsTypeDir, mode: 0o750, ownerClass: fsOwnerRoot | fsOwnerInGroup}, opGID, access3Read | access3Lookup},
		{"root_only", fsAttr{Type: fsTypeReg, mode: 0o640, ownerClass: fsOwnerRoot}, 0, 0},
	} {
		na := s.remoteAttr(tc.fa, 10)
		if na.uid != 0 || na.gid != tc.wantGID {
			t.Errorf("%s: uid=%d gid=%d, want 0, %d", tc.name, na.uid, na.gid, tc.wantGID)
		}
		if got := nfsAccessBits(na, opUID, opUID, opGID); got != tc.wantAccess {
			t.Errorf("%s: nfsAccessBits = %#x, want %#x", tc.name, got, tc.wantAccess)
		}
	}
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

	ft, _, _ := startPeerTree(t)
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

	wantBody := bytes.Repeat([]byte("z"), 50)
	if err := os.WriteFile(filepath.Join(root, "alpha.txt"), wantBody, 0o644); err != nil {
		t.Fatal(err)
	}
	if got := readAlphaSize(); got != uint64(len(wantBody)) {
		t.Errorf("READDIRPLUS after remote in-place edit size = %d, want %d", got, len(wantBody))
	}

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
			pl, stopSrv := startPipeServer(context.Background(), func(w *peer.Responder, r *peer.Request) {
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

			ft, gate, cleanup := newTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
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
