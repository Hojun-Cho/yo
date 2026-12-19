//go:build !windows

package fs

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/sys"
)

func FuzzNFSRPC(f *testing.F) {
	mkRecord := func(prog, vers, proc uint32, args xdr) []byte {
		var body xdr
		body = body.u32(1).u32(0).u32(2).u32(prog).u32(vers).u32(proc)
		body = body.u32(1).opaque(authSysCred(uint32(os.Getuid()))).u32(0).opaque(nil)
		body = append(body, args...)
		var mark [4]byte
		binary.BigEndian.PutUint32(mark[:], 0x80000000|uint32(len(body)))
		return append(mark[:], body...)
	}

	seedBoot := []byte("YOFUZZBT")
	mkFH := func(id uint64) []byte {
		var fh [16]byte
		if id != 1 {
			copy(fh[:8], seedBoot)
		}
		binary.BigEndian.PutUint64(fh[8:], id)
		return fh[:]
	}
	rootFH := mkFH(1)
	boxFH := mkFH(2)
	fileFH := mkFH(3)
	var zeroVerf [8]byte

	f.Add(mkRecord(rpcProgMount, 3, 0, nil))
	f.Add(mkRecord(rpcProgMount, 3, 1, xdr{}.str("/")))
	f.Add(mkRecord(rpcProgMount, 3, 5, nil))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcNull, nil))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcGetattr, xdr{}.opaque(rootFH)))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcGetattr, xdr{}.opaque(fileFH)))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcLookup, xdr{}.opaque(rootFH).str("box")))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcLookup, xdr{}.opaque(boxFH).str("a.txt")))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcAccess, xdr{}.opaque(fileFH).u32(0x3f)))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcRead, xdr{}.opaque(fileFH).u64(0).u32(64)))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcReaddir, append(xdr{}.opaque(boxFH).u64(0), zeroVerf[:]...).u32(4096)))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcReaddirplus, append(xdr{}.opaque(boxFH).u64(0), zeroVerf[:]...).u32(4096).u32(4096)))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcFsstat, xdr{}.opaque(boxFH)))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcFsinfo, xdr{}.opaque(rootFH)))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcPathconf, xdr{}.opaque(rootFH)))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcSetattr, append(xdr{}.opaque(fileFH), sattr3Size(5)...).u32(0)))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcCreate, append(xdr{}.opaque(boxFH).str(".DS_Store").u32(0), sattr3Mode(0o644)...)))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcWrite, xdr{}.opaque(fileFH).u64(0).u32(4).u32(2).opaque([]byte("data"))))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcMkdir, append(xdr{}.opaque(boxFH).str("d"), sattr3Mode(0o755)...)))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcRemove, xdr{}.opaque(boxFH).str("x")))
	f.Add(mkRecord(rpcProgNFS, 3, nfsProcRename, xdr{}.opaque(boxFH).str("x").opaque(boxFH).str("y")))
	f.Add([]byte{0x80, 0, 0, 4, 0, 0, 0, 0})
	f.Add([]byte{0xff, 0xff, 0xff, 0xff})

	lookupFH := func(tb testing.TB, nfsPl *rpctest.PipeListener, dirFH []byte, name string) []byte {
		tb.Helper()
		cli, err := nfsPl.Dial(context.Background(), "pipe", "")
		if err != nil {
			tb.Fatal(err)
		}
		raw := mkRecord(rpcProgNFS, 3, nfsProcLookup, xdr{}.opaque(dirFH).str(name))
		if _, err := cli.Write(raw); err != nil {
			tb.Fatal(err)
		}
		sys.CloseWrite(cli)
		br := bufio.NewReader(cli)
		var hdr [4]byte
		if _, err := io.ReadFull(br, hdr[:]); err != nil {
			tb.Fatal(err)
		}
		body := make([]byte, binary.BigEndian.Uint32(hdr[:])&0x7fffffff)
		if _, err := io.ReadFull(br, body); err != nil {
			tb.Fatal(err)
		}
		_, _ = io.Copy(io.Discard, br)
		_ = cli.Close()
		if len(body) < 32 || binary.BigEndian.Uint32(body[24:28]) != nfs3OK {
			tb.Fatalf("seed lookup(%q) failed", name)
		}
		fhLen := binary.BigEndian.Uint32(body[28:32])
		return slices.Clone(body[32 : 32+fhLen])
	}

	root := realTempDir(f)
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("hello"), 0o644); err != nil {
		f.Fatal(err)
	}
	if err := os.Chmod(root, 0o555); err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = os.Chmod(root, 0o755) })

	pl, stopSrv := startNFSPipePeerServer(context.Background(), nil)
	f.Cleanup(stopSrv)

	node := rpctest.NewNode(f, "self", "", "box 127.0.0.1:9419\n", pl.Dial)
	gate := &peer.StreamGate{}
	ft := NewTree(node, gate, func(string, ...any) {})
	f.Cleanup(func() {
		gate.Close()
		ft.Close()
	})

	nfsPl := rpctest.NewPipeListener()
	srv := newNFSServer(ft, func() []string { return []string{"box"} }, nfsPl, false, "")
	srv.Start()
	f.Cleanup(srv.Close)

	ib := lookupFH(f, nfsPl, rootFH, "box")
	dirFH := ib
	for _, seg := range strings.Split(strings.TrimPrefix(filepath.ToSlash(root), "/"), "/") {
		if seg != "" {
			dirFH = lookupFH(f, nfsPl, dirFH, seg)
		}
	}
	_ = lookupFH(f, nfsPl, dirFH, "a.txt")
	realBoot := ib[:8]

	f.Fuzz(func(_ *testing.T, raw []byte) {
		if len(raw) > 32<<10 {
			return
		}
		input := raw
		if bytes.Contains(raw, seedBoot) {
			input = bytes.ReplaceAll(raw, seedBoot, realBoot)
		}

		cli, err := nfsPl.Dial(context.Background(), "pipe", "")
		if err != nil {
			return
		}
		var wg sync.WaitGroup
		wg.Add(2)
		go func() {
			defer wg.Done()
			_, _ = io.Copy(io.Discard, cli)
		}()
		go func() {
			defer wg.Done()
			_, _ = cli.Write(input)
			sys.CloseWrite(cli)
		}()
		wg.Wait()
		_ = cli.Close()
	})
}

func FuzzLoadHandles(f *testing.F) {
	f.Add([]byte("0102030405060708\t10\n2\t200\t2\tbox\t\"/\"\n3\t300\t1\tbox\t\"/A.txt\"\t\"/a.txt\"\n"))
	f.Add([]byte("0102030405060708\t18446744073709551615\n"))
	f.Add([]byte("0102030405060708\t2\n18446744073709551615\t10\t1\tbox\t\"/x\"\n"))
	f.Add([]byte("0102030405060708\t5\n2\t10\t1\tbox\t\"rel/path\"\n3\t1\t1\tbox\t\"/badfid\"\n"))
	f.Add([]byte("0102030405060708\t5\n2\t10\t1\t\t\"/.metadata_never_index\"\n"))
	f.Add([]byte("garbage\n"))

	ft := NewTree(nil, &peer.StreamGate{}, func(string, ...any) {})
	f.Cleanup(ft.Close)

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		dir := t.TempDir()
		hp := filepath.Join(dir, "nfs-handles")
		if err := os.WriteFile(hp, data, 0o600); err != nil {
			t.Fatal(err)
		}
		nfsPl := rpctest.NewPipeListener()
		srv := newNFSServer(ft, func() []string { return []string{"box"} }, nfsPl, false, dir)
		srv.Start()
		defer srv.Close()
		if _, err := os.Stat(hp); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("nfs-handles not consumed on startup: err=%v", err)
		}
		c1, err := nfsPl.Dial(context.Background(), "pipe", "")
		if err != nil {
			t.Fatal(err)
		}
		defer c1.Close()
		cli := &nfsTestClient{t: t, conn: c1, br: bufio.NewReader(c1)}
		rootFH := cli.mountRoot()
		if st := cli.getattr(rootFH); st != nfs3OK {
			t.Fatalf("GETATTR(rootFH) = %d, want NFS3_OK", st)
		}
		if st, boxFH := cli.lookup(rootFH, "box"); st != nfs3OK || len(boxFH) == 0 {
			t.Fatalf("LOOKUP(box) = (%d, len=%d), want NFS3_OK", st, len(boxFH))
		}
	})
}
