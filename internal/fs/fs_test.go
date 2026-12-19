package fs_test

import (
	"archive/tar"
	"bufio"
	"bytes"
	"compress/flate"
	"context"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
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

	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func TestPathResolutionAndGuards(t *testing.T) {
	t.Parallel()
	cli, br := startTreeStream(t)
	if home, err := os.UserHomeDir(); err == nil && home != "" {
		for i, p := range []string{".", "~"} {
			if op, pl := callWire(t, cli, br, wireOpStat, uint32(i+1), newWire().str(p)); op != wireOpStat || pl[0] != wireTypeDir {
				t.Fatalf("stat(%q) = (op=%#x type=%d), want wireOpStat dir", p, op, pl[0])
			}
		}
	}
	for i, bad := range []string{"../secret.txt", "../ok.txt", "~/../secret.txt"} {
		op, pl := callWire(t, cli, br, wireOpStat, uint32(10+i), newWire().str(bad))
		if code, _ := decodeWireErr(pl); op != wireOpError || code != wireErrInval {
			t.Errorf("stat %q = (op=%#x code=%d), want wireErrInval", bad, op, code)
		}
	}
	if runtime.GOOS != "windows" {
		for _, p := range []string{"/proc", "/proc/self", "/sys", "/dev", "/n", "/n/box", "/System/Volumes/Data/n", "/System/Volumes/Data/n/box"} {
			if _, _, err := fs.ResolveSelfExportPath(p, true); !errors.Is(err, fs.ErrNotExported) {
				t.Errorf("ResolveSelfExportPath(%q, true) = %v, want ErrNotExported", p, err)
			}
		}
		if runtime.GOOS == "darwin" {
			for _, p := range []string{"/DEV", "/DEV/console", "/N", "/N/box"} {
				if _, _, err := fs.ResolveSelfExportPath(p, true); !errors.Is(err, fs.ErrNotExported) {
					t.Errorf("ResolveSelfExportPath(%q, true) on darwin = %v, want ErrNotExported", p, err)
				}
			}
		}

		exportDir := t.TempDir()
		devLink := filepath.Join(exportDir, "devlink")
		if err := os.Symlink("/dev", devLink); err != nil {
			t.Fatal(err)
		}
		if _, _, err := fs.ResolveSelfExportPath(devLink, true); !errors.Is(err, fs.ErrNotExported) {
			t.Errorf("ResolveSelfExportPath(symlink->/dev) = %v, want ErrNotExported", err)
		}
		if _, _, err := fs.ResolveSelfExportPath("/", false); !errors.Is(err, fs.ErrNotExported) {
			t.Errorf("ResolveSelfExportPath(/, allowRoot=false) = %v, want ErrNotExported", err)
		}
		if local, realPath, err := fs.ResolveSelfExportPath(exportDir, false); err != nil || local != exportDir || realPath == "" {
			t.Errorf("ResolveSelfExportPath(%q) = (%q, %q, %v), want valid paths", exportDir, local, realPath, err)
		}

		fdir := t.TempDir()
		if err := os.WriteFile(filepath.Join(fdir, "real.txt"), []byte("12345"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(fdir, "realdir"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("real.txt", filepath.Join(fdir, "good")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("realdir", filepath.Join(fdir, "gooddir")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("missing.txt", filepath.Join(fdir, "dangle")); err != nil {
			t.Fatal(err)
		}
		fcli, fbr := startTreeStream(t)
		fdirWP := mustWirePath(t, fdir)
		for i, name := range []string{"gooddir", "good", "dangle"} {
			op, pl := callWire(t, fcli, fbr, wireOpStat, uint32(30+i), newWire().str(fdirWP+"/"+name))
			if op != wireOpStat || pl[0] != wireTypeLink {
				t.Errorf("stat(%s) = (op=%#x type=%d), want wireTypeLink (%d)", name, op, pl[0], wireTypeLink)
			}
		}
		op, pl := callWire(t, fcli, fbr, wireOpReadDir, 33, newWire().str(fdirWP))
		if op != wireOpReadDir {
			t.Fatalf("readdir(%s) op = %#x, want wireOpReadDir", fdirWP, op)
		}
		cnt := int(binary.BigEndian.Uint32(pl[0:4]))
		gotTypes := make(map[string]uint8, cnt)
		off := 4
		for range cnt {
			n := int(binary.BigEndian.Uint16(pl[off : off+2]))
			off += 2
			name := string(pl[off : off+n])
			off += n
			gotTypes[name] = pl[off]
			off += wireAttrLen
		}
		if len(pl)-off != 4 || binary.BigEndian.Uint32(pl[off:]) != 0 {
			t.Fatalf("readdir(%s) trailing handle = %x, want 0", fdirWP, pl[off:])
		}
		if gotTypes["good"] != wireTypeLink || gotTypes["gooddir"] != wireTypeLink || gotTypes["dangle"] != wireTypeLink {
			t.Errorf("readdir symlink types = %v, want good=3 gooddir=3 dangle=3", gotTypes)
		}
		if op, pl := callWire(t, fcli, fbr, wireOpStat, 36, newWire().str(fdirWP+"/gooddir").u8(0)); op != wireOpError {
			t.Fatalf("stat trailing byte = (op=%#x pl=%x), want wireOpError", op, pl)
		} else if code, _ := decodeWireErr(pl); code != wireErrInval {
			t.Fatalf("stat trailing byte code = %d, want wireErrInval", code)
		}
		if op, pl := callWire(t, fcli, fbr, wireOpReadDir, 37, newWire().str(fdirWP).u8(0)); op != wireOpError {
			t.Fatalf("readdir trailing byte = (op=%#x pl=%x), want wireOpError", op, pl)
		} else if code, _ := decodeWireErr(pl); code != wireErrInval {
			t.Fatalf("readdir trailing byte code = %d, want wireErrInval", code)
		}
		noFollowReq := newWire().str(fdirWP + "/good").u8(wireSetSize).u32(0).u64(3).u64(0).u32(0).u64(0).u32(0)
		if op, pl := callWire(t, fcli, fbr, wireOpSetAttr, 34, noFollowReq); op != wireOpError {
			t.Fatalf("setattr(/good, size) = (op=%#x pl=%x), want wireOpError", op, pl)
		}
		badFlagReq := newWire().str(fdirWP + "/good").u8(16).u32(0).u64(0).u64(0).u32(0).u64(0).u32(0)
		if op, pl := callWire(t, fcli, fbr, wireOpSetAttr, 35, badFlagReq); op != wireOpError {
			t.Fatalf("setattr(/good, unknown flag 16) = (op=%#x pl=%x), want wireOpError", op, pl)
		}
	}
}

func TestCreateReadOnlyFsyncThenWrite(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fp := filepath.Join(dir, "ro.bin")
	fWP := mustWirePath(t, fp)

	cli, br := startTreeStream(t)
	rop, _ := callWire(t, cli, br, wireOpCreate, 1, newWire().str(fWP).u32(0o444).u8(wireCreateExcl))
	if rop != wireOpCreate {
		t.Fatalf("CREATE(0444) op = %d, want %d", rop, wireOpCreate)
	}
	rop, _ = callWire(t, cli, br, wireOpWrite, 2, newWire().str(fWP).u64(0).u8(0).data([]byte("part1-")))
	if rop != wireOpWrite {
		t.Fatalf("first WRITE op = %d, want %d", rop, wireOpWrite)
	}
	rop, _ = callWire(t, cli, br, wireOpFsync, 3, newWire().str(fWP))
	if rop != wireOpFsync {
		t.Fatalf("FSYNC op = %d, want %d", rop, wireOpFsync)
	}
	rop, _ = callWire(t, cli, br, wireOpWrite, 4, newWire().str(fWP).u64(6).u8(0).data([]byte("part2")))
	if rop != wireOpWrite {
		t.Fatalf("second WRITE after FSYNC op = %d, want %d", rop, wireOpWrite)
	}
	got, err := os.ReadFile(fp)
	if err != nil || string(got) != "part1-part2" {
		t.Fatalf("ReadFile = (%q, %v), want %q", got, err, "part1-part2")
	}
	_ = os.Chmod(fp, 0o644)
}

func TestTarRoundTripAndSkipManifest(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	sub := filepath.Join(src, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	f1 := filepath.Join(sub, "doc.txt")
	body := bytes.Repeat([]byte("plan9-tar-stream\n"), 2000)
	if err := os.WriteFile(f1, body, 0o644); err != nil {
		t.Fatal(err)
	}
	ts := time.Unix(1700000100, 0)
	_ = os.Chtimes(f1, ts, ts)

	remoteRoot := t.TempDir()
	remoteWP := mustWirePath(t, remoteRoot)
	_, _, rt := startPeerTree(t)
	localSrv := rpctest.NewServer(rpctest.LocalHandler(rt))
	defer localSrv.Close()
	lc := &peer.LocalClient{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return localSrv.Dial(ctx, "tcp", localSrv.Addr)
	}}

	if err := fs.Push(context.Background(), lc, []string{sub}, "box", remoteWP, fs.CopyOptions{Recursive: true, IntoDir: true}); err != nil {
		t.Fatalf("Push(pkg): %v", err)
	}
	dst := t.TempDir()
	if err := fs.Pull(context.Background(), lc, "box", remoteWP+"/pkg", dst, fs.CopyOptions{Recursive: true, IntoDir: true}); err != nil {
		t.Fatalf("Pull(pkg): %v", err)
	}
	got, err := os.ReadFile(filepath.Join(dst, "pkg", "doc.txt"))
	if err != nil || !bytes.Equal(got, body) {
		t.Fatalf("extracted file mismatch: err=%v len=%d", err, len(got))
	}

	// Replace local file with same-size/same-mtime sentinel; Update pull must skip it.
	sentinel := bytes.Repeat([]byte("X"), len(body))
	dstDoc := filepath.Join(dst, "pkg", "doc.txt")
	if err := os.WriteFile(dstDoc, sentinel, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(dstDoc, ts, ts)
	if err := fs.Pull(context.Background(), lc, "box", remoteWP+"/pkg", dst, fs.CopyOptions{Recursive: true, IntoDir: true, Update: true}); err != nil {
		t.Fatalf("Pull(pkg, Update): %v", err)
	}
	if cur, err := os.ReadFile(dstDoc); err != nil || !bytes.Equal(cur, sentinel) {
		t.Fatalf("Pull(Update) overwrote unchanged file: err=%v", err)
	}
}

func TestTarMultiRootAndSymlinkEscape(t *testing.T) {
	t.Parallel()
	src := t.TempDir()
	sub := filepath.Join(src, "pkg")
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	body := bytes.Repeat([]byte("plan9-tar-stream\n"), 200)
	if err := os.WriteFile(filepath.Join(sub, "doc.txt"), body, 0o644); err != nil {
		t.Fatal(err)
	}
	extraFile := filepath.Join(src, "solo.txt")
	if err := os.WriteFile(extraFile, []byte("solo-data"), 0o644); err != nil {
		t.Fatal(err)
	}

	remoteRoot := t.TempDir()
	remoteWP := mustWirePath(t, remoteRoot)
	_, _, rt := startPeerTree(t)
	localSrv := rpctest.NewServer(rpctest.LocalHandler(rt))
	defer localSrv.Close()
	lc := &peer.LocalClient{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return localSrv.Dial(ctx, "tcp", localSrv.Addr)
	}}
	if err := fs.Push(context.Background(), lc, []string{extraFile, sub}, "box", remoteWP, fs.CopyOptions{Recursive: true, IntoDir: true}); err != nil {
		t.Fatalf("Push(multi): %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(remoteRoot, "solo.txt")); err != nil || string(b) != "solo-data" {
		t.Fatalf("multi solo.txt = (%q, %v)", b, err)
	}
	if b, err := os.ReadFile(filepath.Join(remoteRoot, "pkg", "doc.txt")); err != nil || !bytes.Equal(b, body) {
		t.Fatalf("multi pkg/doc.txt mismatch: err=%v len=%d", err, len(b))
	}

	var multiArchive bytes.Buffer
	mtw := tar.NewWriter(&multiArchive)
	_ = mtw.WriteHeader(&tar.Header{Name: "solo.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: 9})
	_, _ = mtw.Write([]byte("solo-data"))
	_ = mtw.WriteHeader(&tar.Header{Name: "pkg/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = mtw.WriteHeader(&tar.Header{Name: "pkg/doc.txt", Typeflag: tar.TypeReg, Mode: 0o644, Size: int64(len(body))})
	_, _ = mtw.Write(body)
	_ = writeTarEOF(mtw)
	_ = mtw.Close()
	if err := pullTarBytes(multiArchive.Bytes(), "/solo.txt", filepath.Join(t.TempDir(), "renamed"), fs.CopyOptions{Recursive: true}); err == nil {
		t.Error("Pull(intoDir=false) accepted multi-root archive")
	}
	if err := pullTarBytes(multiArchive.Bytes(), "/solo.txt", t.TempDir(), fs.CopyOptions{Recursive: true, IntoDir: true}); err == nil {
		t.Error("Pull(wantTop=solo.txt) accepted multi-root archive")
	}
	if runtime.GOOS == "windows" {
		return
	}
	realDir := t.TempDir()
	linkDir := filepath.Join(t.TempDir(), "dst-link")
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}
	if err := fs.Pull(context.Background(), lc, "box", remoteWP+"/pkg", linkDir, fs.CopyOptions{Recursive: true, IntoDir: true}); err != nil {
		t.Fatalf("Pull(symlinked dst): %v", err)
	}
	if b, err := os.ReadFile(filepath.Join(realDir, "pkg", "doc.txt")); err != nil || !bytes.Equal(b, body) {
		t.Fatalf("symlinked dst pkg/doc.txt mismatch: err=%v len=%d", err, len(b))
	}

	var verbArchive bytes.Buffer
	tw := tar.NewWriter(&verbArchive)
	_ = tw.WriteHeader(&tar.Header{Name: "dir1/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: "dir1/a_link", Typeflag: tar.TypeSymlink, Linkname: "z_dir", Mode: 0o777})
	_ = tw.WriteHeader(&tar.Header{Name: "dir1/z_dir/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: "dir1/abs", Typeflag: tar.TypeSymlink, Linkname: "/etc/hosts", Mode: 0o777})
	_ = tw.WriteHeader(&tar.Header{Name: "dir1/rel", Typeflag: tar.TypeSymlink, Linkname: "../solo.txt", Mode: 0o777})
	_ = writeTarEOF(tw)
	_ = tw.Close()
	if err := pullTarBytes(verbArchive.Bytes(), "/dir1", realDir, fs.CopyOptions{Recursive: true, IntoDir: true}); err != nil {
		t.Fatalf("Pull(verbatim symlinks): %v", err)
	}
	for name, want := range map[string]string{
		"a_link": "z_dir",
		"abs":    "/etc/hosts",
		"rel":    "../solo.txt",
	} {
		if got, err := os.Readlink(filepath.Join(realDir, "dir1", name)); err != nil || got != want {
			t.Errorf("Readlink(dir1/%s) = (%q, %v), want %q", name, got, err, want)
		}
	}

	outsideDir := t.TempDir()
	preEscDst := filepath.Join(realDir, "preesc")
	if err := os.MkdirAll(filepath.Join(preEscDst, "dir1"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(outsideDir, filepath.Join(preEscDst, "dir1", "escape")); err != nil {
		t.Fatal(err)
	}
	var preEscArchive bytes.Buffer
	tw = tar.NewWriter(&preEscArchive)
	_ = tw.WriteHeader(&tar.Header{Name: "dir1/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: "dir1/escape/pwn.txt", Typeflag: tar.TypeReg, Size: 3, Mode: 0o644})
	_, _ = tw.Write([]byte("pwn"))
	_ = writeTarEOF(tw)
	_ = tw.Close()
	if err := pullTarBytes(preEscArchive.Bytes(), "/dir1", preEscDst, fs.CopyOptions{Recursive: true, IntoDir: true}); err == nil {
		t.Error("Pull wrote through pre-existing symlink outside dst, want error")
	}
	if _, err := os.Stat(filepath.Join(outsideDir, "pwn.txt")); err == nil {
		t.Error("pre-existing symlink escape created file outside dst")
	}

	var inArchEsc bytes.Buffer
	tw = tar.NewWriter(&inArchEsc)
	_ = tw.WriteHeader(&tar.Header{Name: "dir2/", Typeflag: tar.TypeDir, Mode: 0o755})
	_ = tw.WriteHeader(&tar.Header{Name: "dir2/escape", Typeflag: tar.TypeSymlink, Linkname: outsideDir, Mode: 0o777})
	_ = tw.WriteHeader(&tar.Header{Name: "dir2/escape/pwn2.txt", Typeflag: tar.TypeReg, Size: 4, Mode: 0o644})
	_, _ = tw.Write([]byte("pwn2"))
	_ = writeTarEOF(tw)
	_ = tw.Close()
	_ = pullTarBytes(inArchEsc.Bytes(), "/dir2", realDir, fs.CopyOptions{Recursive: true, IntoDir: true})
	if _, err := os.Stat(filepath.Join(outsideDir, "pwn2.txt")); err == nil {
		t.Error("in-archive symlink escape created file outside dst")
	}

	dup1 := filepath.Join(src, "d1", "same.txt")
	dup2 := filepath.Join(src, "d2", "same.txt")
	_ = os.MkdirAll(filepath.Dir(dup1), 0o755)
	_ = os.MkdirAll(filepath.Dir(dup2), 0o755)
	_ = os.WriteFile(dup1, []byte("1"), 0o644)
	_ = os.WriteFile(dup2, []byte("2"), 0o644)
	if err := fs.Push(context.Background(), lc, []string{dup1, dup2}, "self", realDir, fs.CopyOptions{IntoDir: true}); err == nil {
		t.Error("Push accepted duplicate source basenames, want error")
	}
}

func TestTarAtomicSingleFileReplace(t *testing.T) {
	t.Parallel()
	ts := time.Unix(1700000100, 0)
	singleDst := filepath.Join(t.TempDir(), "single.txt")
	if err := os.WriteFile(singleDst, []byte("original"), 0o644); err != nil {
		t.Fatal(err)
	}
	var singleTar bytes.Buffer
	if err := writeTarFile(&singleTar, "single.txt", strings.NewReader("replaced"), int64(len("replaced")), 0o644, ts); err != nil {
		t.Fatal(err)
	}
	if err := pullTarBytes(singleTar.Bytes()[:singleTar.Len()/2], "/single.txt", singleDst, fs.CopyOptions{}); err == nil {
		t.Fatal("expected error on truncated single tar")
	}
	if cur, _ := os.ReadFile(singleDst); string(cur) != "original" {
		t.Fatalf("truncated tar corrupted file: %q", cur)
	}
	if err := pullTarBytes(singleTar.Bytes(), "/single.txt", singleDst, fs.CopyOptions{}); err != nil {
		t.Fatalf("Pull(single): %v", err)
	}
	if cur, _ := os.ReadFile(singleDst); string(cur) != "replaced" {
		t.Fatalf("atomic replace = %q, want replaced", cur)
	}
}

func TestPullMidStreamError(t *testing.T) {
	t.Parallel()
	lc := &peer.LocalClient{
		Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
			cli, srv := rpctest.HalfClosePipe()
			go peer.ServeConn(ctx, srv, func(w *peer.Responder, _ *peer.Request) {
				hc, err := w.AcceptStream(nil)
				if err != nil {
					return
				}
				defer hc.Close()
				_, _ = hc.Write(append(newWire(), []byte("partial-not-a-full-tar")...).frame(wireCPData, 0))
				_ = writeCPStatus(hc, peer.StatusBadGateway, "peer reset mid-transfer")
			}, 5*time.Second)
			return cli, nil
		},
	}
	err := fs.Pull(context.Background(), lc, "box", "/big.bin", filepath.Join(t.TempDir(), "big.bin"), fs.CopyOptions{})
	re, ok := errors.AsType[*peer.RPCError](err)
	if !ok || re.Status != peer.StatusBadGateway || !strings.Contains(re.Msg, "peer reset mid-transfer") {
		t.Fatalf("Pull mid-stream err = %#v, want StatusBadGateway(peer reset mid-transfer)", err)
	}
}

func TestClientSendAndUpdate(t *testing.T) {
	t.Parallel()
	srcRoot := t.TempDir()
	dstRoot := t.TempDir()
	payload := bytes.Repeat([]byte("relay-send-data\n"), 1024)
	ts := time.Unix(1700000200, 0)
	if err := os.WriteFile(filepath.Join(srcRoot, "big.txt"), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(filepath.Join(srcRoot, "big.txt"), ts, ts)

	srcWP := mustWirePath(t, srcRoot)
	dstWP := mustWirePath(t, dstRoot)
	srcH, stopSrc := startTreePeerHandler(context.Background(), nil)
	srcSrv := rpctest.NewServer(srcH)
	defer func() {
		srcSrv.Close()
		stopSrc()
	}()
	dstH, stopDst := startTreePeerHandler(context.Background(), nil)
	dstSrv := rpctest.NewServer(dstH)
	defer func() {
		dstSrv.Close()
		stopDst()
	}()

	ft, _, cleanup := newTestTree(t, "100.64.0.10:9419", "src 100.64.0.1:9419\ndst 100.64.0.2:9419\n",
		func(ctx context.Context, network, addr string) (net.Conn, error) {
			if strings.HasPrefix(addr, "100.64.0.1:") {
				return srcSrv.Dial(ctx, network, srcSrv.Addr)
			}
			return dstSrv.Dial(ctx, network, dstSrv.Addr)
		})
	defer cleanup()
	rt := &peer.Router{}
	ft.RegisterHandlers(rt)
	localSrv := rpctest.NewServer(rpctest.LocalHandler(rt))
	defer localSrv.Close()
	lc := &peer.LocalClient{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return localSrv.Dial(ctx, "tcp", localSrv.Addr)
	}}

	if err := fs.Send(context.Background(), lc, "src", srcWP+"/big.txt", "dst", dstWP+"/out.txt", fs.CopyOptions{}); err != nil {
		t.Fatalf("Send: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dstRoot, "out.txt")); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("send dst mismatch: err=%v len=%d", err, len(got))
	}

	sentinel := bytes.Repeat([]byte("S"), len(payload))
	if err := os.WriteFile(filepath.Join(dstRoot, "out.txt"), sentinel, 0o644); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(filepath.Join(dstRoot, "out.txt"), ts, ts)
	if err := fs.Send(context.Background(), lc, "src", srcWP+"/big.txt", "dst", dstWP+"/out.txt", fs.CopyOptions{Update: true}); err != nil {
		t.Fatalf("Send(Update): %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(dstRoot, "out.txt")); err != nil || !bytes.Equal(got, sentinel) {
		t.Fatalf("send(Update) overwrote unchanged file: err=%v", err)
	}
}

func TestManifestWalkers(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	for _, sub := range []string{"remote/sub", "remote/.dotfiles"} {
		if err := os.MkdirAll(filepath.Join(dir, sub), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(dir, "remote", "sub", "keep.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "remote", ".dotfiles", "._meta.txt"), []byte("yes"), 0o644); err != nil {
		t.Fatal(err)
	}

	cli, br := startTreeStream(t)
	dirWP := mustWirePath(t, dir)
	op, pl := callWire(t, cli, br, wireOpManifest, 1, newWire().str(dirWP+"/remote").str("").u8(wireManifestRecursive))
	if op != wireOpManifest || len(pl) == 0 || pl[0] != 0 {
		t.Fatalf("manifest(/remote) = (op=%#x len=%d), want non-truncated wireOpManifest", op, len(pl))
	}
	got := parseManifestBytes(t, pl[1:])
	if _, ok := got["remote/sub/keep.txt"]; !ok {
		t.Fatalf("missing remote/sub/keep.txt in %v", got)
	}
	if _, ok := got["remote/.dotfiles/._meta.txt"]; !ok {
		t.Fatalf("missing remote/.dotfiles/._meta.txt in %v", got)
	}

	op, pl = callWire(t, cli, br, wireOpManifest, 2, newWire().str(dirWP+"/remote/sub").str("keep.txt").u8(0))
	if op != wireOpManifest || len(pl) == 0 || pl[0] != 0 {
		t.Fatalf("manifest(/remote/sub) = (op=%#x len=%d)", op, len(pl))
	}
	singleGot := parseManifestBytes(t, pl[1:])
	if ent, ok := singleGot["keep.txt"]; !ok || ent.size != 2 {
		t.Fatalf("single-file manifest = %+v, want keep.txt size 2", singleGot)
	}
}

func TestServeTarErrors(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.MkdirAll(filepath.Join(dir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	dirWP := mustWirePath(t, dir)
	ft, _, cleanup := newTestTree(t, "", "", nil)
	t.Cleanup(cleanup)

	for _, tc := range []struct {
		name string
		op   byte
		req  wireBuf
	}{
		{"get_missing", wireOpTarGet, newWire().str(dirWP + "/missing.txt").u8(0)},
		{"get_dir_no_r", wireOpTarGet, newWire().str(dirWP + "/sub").u8(0)},
		{"put_raw_into_dir", wireOpTarPut, newWire().str(dirWP + "/sub").u8(wireTarFlagRaw)},
	} {
		cli, br := openTreeStream(t, ft)
		if _, err := cli.Write(tc.req.frame(tc.op, 1)); err != nil {
			t.Fatalf("%s write: %v", tc.name, err)
		}
		op, _, _, err := readWireFrame(br)
		_ = cli.Close()
		if err != nil || op != wireOpError {
			t.Errorf("%s reply = (op=%#x, err=%v), want wireOpError", tc.name, op, err)
		}
	}

	cli, br := openTreeStream(t, ft)
	bw := bufio.NewWriter(cli)
	if _, err := bw.Write(newWire().str(dirWP+"/sub").u8(wireTarFlagMode).frame(wireOpTarPut, 1)); err != nil {
		t.Fatalf("put_corrupt_tar write req: %v", err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatalf("put_corrupt_tar flush req: %v", err)
	}
	if op, _, _, err := readWireFrame(br); err != nil || op != wireOpTarPut {
		t.Fatalf("put_corrupt_tar handshake = (op=%#x, err=%v), want wireOpTarPut", op, err)
	}
	fw, err := flate.NewWriter(bw, flate.DefaultCompression)
	if err != nil {
		t.Fatalf("put_corrupt_tar flate: %v", err)
	}
	_, _ = fw.Write([]byte("not-a-valid-tar-header"))
	_ = fw.Close()
	_ = bw.Flush()
	op, _, _, err := readWireFrame(br)
	_ = cli.Close()
	if err != nil || op != wireOpError {
		t.Errorf("put_corrupt_tar reply = (op=%#x, err=%v), want wireOpError", op, err)
	}
}

func TestTreeMemoryPressureAndDialBackoff(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	fPath := filepath.Join(root, "f.txt")
	if err := os.WriteFile(fPath, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	fWP := mustWirePath(t, fPath)
	synctest.Test(t, func(t *testing.T) {
		pl, stopSrv := startPipePeerServer(context.Background(), nil)
		defer stopSrv()

		var okDials, failDials atomic.Int32
		dial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			if addr == "192.0.2.99:9419" {
				failDials.Add(1)
				return nil, errors.New("unreachable")
			}
			okDials.Add(1)
			return pl.Dial(ctx, network, addr)
		}
		ft, _, cleanup := newTestTree(t, "", "box 127.0.0.1:9419\ndown 192.0.2.99:9419\n", dial)
		defer cleanup()
		rt := &peer.Router{}
		ft.RegisterHandlers(rt)
		localPl, stopLocal := startPipeServer(context.Background(), rpctest.LocalHandler(rt))
		defer stopLocal()
		lc := &peer.LocalClient{Dial: localPl.Dial}

		if _, _, err := callCPManifest(context.Background(), lc, "box", fWP, "f.txt", false, false); err != nil {
			t.Fatalf("manifest(box): %v", err)
		}
		if _, _, err := callCPManifest(context.Background(), lc, "box", fWP, "f.txt", false, false); err != nil {
			t.Fatalf("manifest(box, pooled): %v", err)
		}
		if got := okDials.Load(); got != 1 {
			t.Fatalf("pooled dials before memory pressure = %d, want 1", got)
		}
		ft.OnMemoryPressure()
		synctest.Wait()
		if _, _, err := callCPManifest(context.Background(), lc, "box", fWP, "f.txt", false, false); err != nil {
			t.Fatalf("manifest(box, after pressure): %v", err)
		}
		if got := okDials.Load(); got != 2 {
			t.Fatalf("dials after memory pressure = %d, want 2", got)
		}

		if _, _, err := callCPManifest(context.Background(), lc, "down", fWP, "f.txt", false, false); err == nil {
			t.Fatal("expected error dialing unreachable peer")
		}
		if _, _, err := callCPManifest(context.Background(), lc, "down", fWP, "f.txt", false, false); err == nil {
			t.Fatal("expected cached backoff error")
		}
		if got := failDials.Load(); got != 1 {
			t.Fatalf("dial attempts during backoff = %d, want 1", got)
		}
		time.Sleep(2 * time.Second)
		if _, _, err := callCPManifest(context.Background(), lc, "down", fWP, "f.txt", false, false); err == nil {
			t.Fatal("expected error after backoff expired")
		}
		if got := failDials.Load(); got != 2 {
			t.Fatalf("dial attempts after backoff = %d, want 2", got)
		}
	})
}

func TestReadSmallAndEmptyFile(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	want := bytes.Repeat([]byte("a"), 128)
	if err := os.WriteFile(filepath.Join(dir, "small.txt"), want, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "empty.txt"), nil, 0o644); err != nil {
		t.Fatal(err)
	}
	cli, br := startTreeStream(t)
	dirWP := mustWirePath(t, dir)

	for _, tc := range []struct {
		name  string
		count uint32
		want  []byte
		eof   byte
	}{
		{dirWP + "/small.txt", 512 << 10, want, 1},
		{dirWP + "/empty.txt", 512 << 10, nil, 1},
		{dirWP + "/empty.txt", 0, nil, 1},
		{dirWP + "/small.txt", 0, nil, 0},
	} {
		op, payload := callWire(t, cli, br, wireOpRead, 1, newWire().str(tc.name).u64(0).u32(tc.count))
		if op != wireOpRead {
			t.Fatalf("read %s count=%d op = %d, want %d", tc.name, tc.count, op, wireOpRead)
		}
		if payload[0] != tc.eof {
			t.Errorf("read %s count=%d eof = %d, want %d", tc.name, tc.count, payload[0], tc.eof)
		}
		n := binary.BigEndian.Uint32(payload[1+wireAttrLen : 1+wireAttrLen+4])
		got := payload[1+wireAttrLen+4 : 1+wireAttrLen+4+int(n)]
		if !bytes.Equal(got, tc.want) {
			t.Errorf("read %s count=%d data len = %d, want %d", tc.name, tc.count, len(got), len(tc.want))
		}
	}
}

func TestTreePeerErrorNotBackedOff(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	okPath := filepath.Join(root, "ok.txt")
	if err := os.WriteFile(okPath, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	okWP := mustWirePath(t, okPath)
	nodeDir := t.TempDir()
	if err := os.WriteFile(peer.PeersPath(nodeDir), []byte("other 192.0.2.1:9419\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	synctest.Test(t, func(t *testing.T) {
		pl, stopSrv := startPipePeerServer(context.Background(), nil)
		defer stopSrv()

		node, err := peer.NewNode(peer.Config{
			StateDir: nodeDir,
			SelfName: "self",
			LocalIPs: func() ([]netip.Addr, error) { return nil, nil },
			Dial:     pl.Dial,
			Logf:     t.Logf,
		})
		if err != nil {
			t.Fatal(err)
		}
		defer node.Close()
		gate := &peer.StreamGate{}
		ft := fs.NewTree(node, gate, t.Logf)
		defer func() {
			gate.Close()
			ft.Close()
		}()
		rt := &peer.Router{}
		ft.RegisterHandlers(rt)
		localPl, stopLocal := startPipeServer(context.Background(), rpctest.LocalHandler(rt))
		defer stopLocal()
		lc := &peer.LocalClient{Dial: localPl.Dial}

		_, _, err1 := callCPManifest(context.Background(), lc, "BOX", okWP, "ok.txt", false, false)
		if err1 == nil || !strings.Contains(err1.Error(), `"BOX"`) {
			t.Fatalf("first unknown peer err = %v, want error naming BOX", err1)
		}
		_, _, err2 := callCPManifest(context.Background(), lc, "box", okWP, "ok.txt", false, false)
		if err2 == nil || !strings.Contains(err2.Error(), `"box"`) {
			t.Fatalf("second unknown peer err = %v, want fresh error naming box", err2)
		}
		if err := os.WriteFile(peer.PeersPath(nodeDir), []byte("box 127.0.0.1:9419\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		node.OnRouteChange()
		raw, _, err := callCPManifest(context.Background(), lc, "box", okWP, "ok.txt", false, false)
		if err != nil {
			t.Fatalf("manifest after peer added: %v", err)
		}
		if m := parseManifestBytes(t, raw); m["ok.txt"].size != 2 {
			t.Fatalf("manifest = %+v, want ok.txt size 2", m)
		}
	})
}

func TestTreeDialBackoffClearsOnRouteChange(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var failDials atomic.Int32
		dial := func(context.Context, string, string) (net.Conn, error) {
			failDials.Add(1)
			return nil, errors.New("unreachable")
		}
		ft, _, cleanup := newTestTree(t, "", "down 192.0.2.88:9419\n", dial)
		defer cleanup()
		rt := &peer.Router{}
		ft.RegisterHandlers(rt)
		localPl, stopLocal := startPipeServer(context.Background(), rpctest.LocalHandler(rt))
		defer stopLocal()
		lc := &peer.LocalClient{Dial: localPl.Dial}

		if _, _, err := callCPManifest(context.Background(), lc, "down", "/ok.txt", "ok.txt", false, false); err == nil {
			t.Fatal("expected dial error for down peer")
		}
		if _, _, err := callCPManifest(context.Background(), lc, "down", "/ok.txt", "ok.txt", false, false); err == nil {
			t.Fatal("expected backoff error for down peer")
		}
		if got := failDials.Load(); got != 1 {
			t.Fatalf("failDials before route change = %d, want 1", got)
		}
		ft.OnRouteChange()
		if _, _, err := callCPManifest(context.Background(), lc, "down", "/ok.txt", "ok.txt", false, false); err == nil {
			t.Fatal("expected redial error after route change")
		}
		if got := failDials.Load(); got != 2 {
			t.Fatalf("failDials after OnRouteChange = %d, want 2", got)
		}
	})
}

func TestFSWireMutations(t *testing.T) {
	t.Parallel()
	newStream := func(t *testing.T) (string, string, func(byte, uint32, wireBuf) (byte, []byte)) {
		t.Helper()
		dir := t.TempDir()
		cli, br := startTreeStream(t)
		return dir, mustWirePath(t, dir), func(op byte, tag uint32, req wireBuf) (byte, []byte) {
			return callWire(t, cli, br, op, tag, req)
		}
	}

	t.Run("rename_replace_and_trailing", func(t *testing.T) {
		t.Parallel()
		dir, dirWP, call := newStream(t)
		if err := os.WriteFile(filepath.Join(dir, "src.txt"), []byte("source"), 0o644); err != nil {
			t.Fatal(err)
		}
		dst := filepath.Join(dir, "dst.txt")
		if err := os.WriteFile(dst, []byte("dest"), 0o644); err != nil {
			t.Fatal(err)
		}
		if rop, pl := call(wireOpRename, 1, newWire().str(dirWP+"/src.txt").str(dirWP+"/dst.txt").u8(0)); rop != wireOpError {
			t.Fatalf("rename trailing byte op = %#x, want wireOpError", rop)
		} else if code, _ := decodeWireErr(pl); code != wireErrInval {
			t.Fatalf("rename trailing byte code = %d, want wireErrInval", code)
		}
		if rop, pl := call(wireOpRename, 2, newWire().str(dirWP+"/src.txt").str(dirWP+"/dst.txt")); rop != wireOpRename {
			t.Fatalf("rename replace = (op=%#x pl=%x), want wireOpRename", rop, pl)
		}
		if got, err := os.ReadFile(dst); err != nil || string(got) != "source" {
			t.Fatalf("dst after rename replace = (%q, %v), want source", got, err)
		}
	})

	t.Run("readonly_write_trunc_denied", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("root bypasses 0444 write permission")
		}
		dir, dirWP, call := newStream(t)
		ro := filepath.Join(dir, "ro.txt")
		if err := os.WriteFile(ro, []byte("readonly"), 0o444); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(ro, 0o444); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(ro, 0o644) })
		origFI, err := os.Stat(ro)
		if err != nil {
			t.Fatal(err)
		}
		origPerm := origFI.Mode().Perm()

		for i, tc := range []struct {
			name string
			op   byte
			req  wireBuf
		}{
			{"create_trunc", wireOpCreate, newWire().str(dirWP + "/ro.txt").u32(0o444).u8(wireCreateTrunc)},
			{"write", wireOpWrite, newWire().str(dirWP + "/ro.txt").u64(0).u8(0).data([]byte("mutated"))},
			{"setattr_size", wireOpSetAttr, newWire().str(dirWP + "/ro.txt").u8(wireSetSize).u32(0).u64(0).u64(0).u32(0).u64(0).u32(0)},
		} {
			rop, pl := call(tc.op, uint32(5+i), tc.req)
			if rop != wireOpError {
				t.Errorf("%s on 0444 = (op=%#x pl=%x), want wireOpError", tc.name, rop, pl)
				continue
			}
			if code, msg := decodeWireErr(pl); code != wireErrPerm {
				t.Errorf("%s on 0444 err = (code=%d %q), want wireErrPerm", tc.name, code, msg)
			}
		}
		if got, err := os.ReadFile(ro); err != nil || string(got) != "readonly" {
			t.Errorf("ro.txt content after denied writes = (%q, %v), want readonly", got, err)
		}
		if fi, err := os.Stat(ro); err != nil || fi.Mode().Perm() != origPerm {
			t.Errorf("ro.txt mode after denied writes = (%o, %v), want %o", fi.Mode().Perm(), err, origPerm)
		}
	})

	t.Run("create_0444_cross_lane_write_and_fsync", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("root bypasses 0444 write permission")
		}
		dir := t.TempDir()
		dirWP := mustWirePath(t, dir)
		ft, _, cleanup := newTestTree(t, "", "", nil)
		t.Cleanup(cleanup)

		metaCli, metaBR := openTreeStream(t, ft)
		dataCli, dataBR := openTreeStream(t, ft)

		target := filepath.Join(dir, "fresh-ro.txt")
		targetWP := dirWP + "/fresh-ro.txt"
		t.Cleanup(func() { _ = os.Chmod(target, 0o644) })

		if rop, pl := callWire(t, metaCli, metaBR, wireOpCreate, 1, newWire().str(targetWP).u32(0o444).u8(wireCreateExcl)); rop != wireOpCreate {
			t.Fatalf("create(0444, excl) = (op=%#x pl=%x), want wireOpCreate", rop, pl)
		}
		if rop, pl := callWire(t, dataCli, dataBR, wireOpWrite, 2, newWire().str(targetWP).u64(0).u8(0).data([]byte("hello world"))); rop != wireOpWrite {
			t.Fatalf("cross-lane write to fresh 0444 = (op=%#x pl=%x), want wireOpWrite", rop, pl)
		}
		truncReq := newWire().str(targetWP).u8(wireSetSize).u32(0).u64(5).u64(0).u32(0).u64(0).u32(0)
		if rop, pl := callWire(t, metaCli, metaBR, wireOpSetAttr, 3, truncReq); rop != wireOpSetAttr {
			t.Fatalf("setattr(size) on fresh 0444 = (op=%#x pl=%x), want wireOpSetAttr", rop, pl)
		}
		if rop, pl := callWire(t, dataCli, dataBR, wireOpFsync, 4, newWire().str(targetWP)); rop != wireOpFsync {
			t.Fatalf("cross-lane fsync on fresh 0444 = (op=%#x pl=%x), want wireOpFsync", rop, pl)
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != "hello" {
			t.Fatalf("fresh-ro.txt content = (%q, %v), want hello", got, err)
		}
		if fi, err := os.Stat(target); err != nil || fi.Mode().Perm()&0o200 != 0 {
			t.Fatalf("fresh-ro.txt mode = (%o, %v), want read-only 0444", fi.Mode().Perm(), err)
		}
		if runtime.GOOS != "windows" {
			if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o444 {
				t.Errorf("fresh-ro.txt unix mode = (%o, %v), want 0444", fi.Mode().Perm(), err)
			}
		}

		// Fsync keeps the created-write handle open so multi-chunk writes across
		// intermediate COMMITs keep working while mode stays 0444.
		if rop, pl := callWire(t, dataCli, dataBR, wireOpWrite, 5, newWire().str(targetWP).u64(5).u8(0).data([]byte("!"))); rop != wireOpWrite {
			t.Fatalf("post-fsync write on 0444 = (op=%#x pl=%x), want wireOpWrite", rop, pl)
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != "hello!" {
			t.Fatalf("fresh-ro.txt after post-fsync write = (%q, %v), want hello!", got, err)
		}
		// Explicit chmod evicts the handle so subsequent writes fail with EACCES.
		if rop, pl := callWire(t, metaCli, metaBR, wireOpSetAttr, 6, newWire().str(targetWP).u8(wireSetMode).u32(0o444).u64(0).u64(0).u32(0).u64(0).u32(0)); rop != wireOpSetAttr {
			t.Fatalf("setattr(0444) = (op=%#x pl=%x), want wireOpSetAttr", rop, pl)
		}
		if rop, pl := callWire(t, dataCli, dataBR, wireOpWrite, 7, newWire().str(targetWP).u64(0).u8(0).data([]byte("late"))); rop != wireOpError {
			t.Fatalf("post-chmod write on 0444 = (op=%#x pl=%x), want wireOpError", rop, pl)
		} else if code, _ := decodeWireErr(pl); code != wireErrPerm {
			t.Errorf("post-chmod write on 0444 code = %d, want wireErrPerm", code)
		}

		// Memory pressure preserves active created-write handles so in-flight 0444 writes succeed.
		target2 := filepath.Join(dir, "fresh-ro2.txt")
		target2WP := dirWP + "/fresh-ro2.txt"
		t.Cleanup(func() { _ = os.Chmod(target2, 0o644) })
		if rop, pl := callWire(t, metaCli, metaBR, wireOpCreate, 8, newWire().str(target2WP).u32(0o444).u8(wireCreateExcl)); rop != wireOpCreate {
			t.Fatalf("create2(0444, excl) = (op=%#x pl=%x), want wireOpCreate", rop, pl)
		}
		ft.OnMemoryPressure()
		dataCli2, dataBR2 := openTreeStream(t, ft)
		if rop, pl := callWire(t, dataCli2, dataBR2, wireOpWrite, 9, newWire().str(target2WP).u64(0).u8(0).data([]byte("kept"))); rop != wireOpWrite {
			t.Fatalf("post-pressure write on 0444 = (op=%#x pl=%x), want wireOpWrite", rop, pl)
		}
		if got, err := os.ReadFile(target2); err != nil || string(got) != "kept" {
			t.Errorf("fresh-ro2.txt after memory pressure = (%q, %v), want kept", got, err)
		}
	})

	t.Run("invalid_remove_kind", func(t *testing.T) {
		t.Parallel()
		dir, dirWP, call := newStream(t)
		dst := filepath.Join(dir, "dst.txt")
		if err := os.WriteFile(dst, []byte("dest"), 0o644); err != nil {
			t.Fatal(err)
		}
		for i, kind := range []uint8{0, 3, 99} {
			if rop, pl := call(wireOpRemove, uint32(10+i), newWire().str(dirWP+"/dst.txt").u8(kind)); rop != wireOpError {
				t.Errorf("remove kind=%d op = %#x, want wireOpError", kind, rop)
			} else if code, _ := decodeWireErr(pl); code != wireErrInval {
				t.Errorf("remove kind=%d code = %d, want wireErrInval", kind, code)
			}
		}
		if _, err := os.Stat(dst); err != nil {
			t.Fatalf("dst removed by invalid kind: %v", err)
		}
		if err := os.Mkdir(filepath.Join(dir, "empty"), 0o755); err != nil {
			t.Fatal(err)
		}
		if rop, pl := call(wireOpRemove, 13, newWire().str(dirWP+"/dst.txt").u8(wireRemoveFile)); rop != wireOpRemove {
			t.Fatalf("removeFile = (op=%#x pl=%x), want wireOpRemove", rop, pl)
		}
		if rop, pl := call(wireOpRemove, 14, newWire().str(dirWP+"/empty").u8(wireRemoveDir)); rop != wireOpRemove {
			t.Fatalf("removeDir = (op=%#x pl=%x), want wireOpRemove", rop, pl)
		}
		badMask := newWire().str(dirWP).u8(0x80).u32(0).u64(0).u64(0).u32(0).u64(0).u32(0)
		if rop, pl := call(wireOpSetAttr, 15, badMask); rop != wireOpError {
			t.Fatalf("setattr unknown mask op = %#x, want wireOpError", rop)
		} else if code, _ := decodeWireErr(pl); code != wireErrInval {
			t.Fatalf("setattr unknown mask code = %d, want wireErrInval", code)
		}
	})

	t.Run("invalid_write_durable_flag", func(t *testing.T) {
		t.Parallel()
		dir, dirWP, call := newStream(t)
		dst := filepath.Join(dir, "dst.txt")
		if err := os.WriteFile(dst, []byte("orig"), 0o644); err != nil {
			t.Fatal(err)
		}
		rop, pl := call(wireOpWrite, 15, newWire().str(dirWP+"/dst.txt").u64(0).u8(2).data([]byte("bad!")))
		if code, _ := decodeWireErr(pl); rop != wireOpError || code != wireErrInval {
			t.Fatalf("write durable=2 = (op=%#x code=%d), want wireErrInval", rop, code)
		}
		if got, err := os.ReadFile(dst); err != nil || string(got) != "orig" {
			t.Fatalf("dst modified by invalid durable flag: %q err=%v", got, err)
		}
	})

	t.Run("setattr_size_atime_preserves_mtime", func(t *testing.T) {
		t.Parallel()
		dir, dirWP, call := newStream(t)
		dst := filepath.Join(dir, "dst.txt")
		if err := os.WriteFile(dst, []byte("dest"), 0o644); err != nil {
			t.Fatal(err)
		}
		oldTime := time.Unix(1_600_000_000, 0)
		if err := os.Chtimes(dst, oldTime, oldTime); err != nil {
			t.Fatal(err)
		}
		req := newWire().str(dirWP + "/dst.txt").u8(wireSetSize | wireSetAtime).u32(0).u64(2).
			u64(uint64(oldTime.Unix())).u32(0).
			u64(0).u32(0)
		if rop, pl := call(wireOpSetAttr, 20, req); rop != wireOpSetAttr {
			t.Fatalf("setAttr(size+atime) op = %#x pl=%x, want wireOpSetAttr", rop, pl)
		}
		fi, err := os.Stat(dst)
		if err != nil {
			t.Fatal(err)
		}
		if fi.Size() != 2 {
			t.Fatalf("size = %d, want 2", fi.Size())
		}
		if !fi.ModTime().After(oldTime) {
			t.Fatalf("mtime = %v, want > %v after truncate", fi.ModTime(), oldTime)
		}
	})
}

func TestMemoryPressureClosesIdleInbound(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	filePath := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(filePath, []byte("hi"), 0o644); err != nil {
		t.Fatal(err)
	}
	wireTarget, ok := wirepath.OSPathToWire(filePath)
	if !ok {
		t.Fatalf("OSPathToWire(%q) = false", filePath)
	}
	synctest.Test(t, func(t *testing.T) {
		ft, _, cleanup := newTestTree(t, "", "", nil)
		defer cleanup()
		pl, stopSrv := startTreePeerPipe(context.Background(), ft)
		defer stopSrv()

		hc, _, err := peer.OpenStream(context.Background(), pl.Dial, "tcp", "127.0.0.1:1", peer.OpFS, 0, nil, nil, 5*time.Second)
		if err != nil {
			t.Fatalf("OpenStream(OpFS): %v", err)
		}
		defer hc.Close()

		br := bufio.NewReader(hc)
		if rop, _ := callWire(t, hc, br, wireOpStat, 1, newWire().str(wireTarget)); rop != wireOpStat {
			t.Fatalf("stat op = %#x, want wireOpStat", rop)
		}
		synctest.Wait()

		ft.OnMemoryPressure()
		synctest.Wait()

		if _, _, _, err := readWireFrame(br); err == nil {
			t.Fatal("inbound idle stream stayed open after OnMemoryPressure")
		}
	})
}

func TestSharedDialLeaderCancel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	okPath := filepath.Join(dir, "ok.txt")
	if err := os.WriteFile(okPath, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	okWP := mustWirePath(t, okPath)
	synctest.Test(t, func(t *testing.T) {
		pl, stopSrv := startPipePeerServer(context.Background(), nil)
		defer stopSrv()

		var dials atomic.Int32
		slowDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			dials.Add(1)
			select {
			case <-time.After(200 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return pl.Dial(ctx, network, addr)
		}

		ft, _, cleanup := newTestTree(t, "", "box 127.0.0.1:9419\n", slowDial)
		defer cleanup()
		rt := &peer.Router{}
		ft.RegisterHandlers(rt)
		localPl, stopLocal := startPipeServer(context.Background(), rpctest.LocalHandler(rt))
		defer stopLocal()
		lc := &peer.LocalClient{Dial: localPl.Dial}

		leaderErr := make(chan error, 1)
		go func() {
			shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			_, _, err := callCPManifest(shortCtx, lc, "box", okWP, "ok.txt", false, false)
			leaderErr <- err
		}()
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()

		longCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		raw, _, err := callCPManifest(longCtx, lc, "box", okWP, "ok.txt", false, false)
		if err != nil {
			t.Fatalf("follower manifest: %v", err)
		}
		if m := parseManifestBytes(t, raw); m["ok.txt"].size != 5 {
			t.Fatalf("follower manifest = %+v, want size 5", m)
		}
		if err := <-leaderErr; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("leader manifest err = %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestSingleTarPAXGlobalHeader(t *testing.T) {
	t.Parallel()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	if err := tw.WriteHeader(&tar.Header{
		Typeflag:   tar.TypeXGlobalHeader,
		Format:     tar.FormatPAX,
		PAXRecords: map[string]string{"comment": "global-meta"},
	}); err != nil {
		t.Fatal(err)
	}
	payload := []byte("hello-pax")
	if err := tw.WriteHeader(&tar.Header{
		Name:     "note.txt",
		Typeflag: tar.TypeReg,
		Mode:     0o644,
		Size:     int64(len(payload)),
		ModTime:  time.Unix(1700000100, 0),
	}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := writeTarEOF(tw); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}

	var got bytes.Buffer
	if err := pullTarBytesWriter(buf.Bytes(), "/note.txt", &got); err != nil {
		t.Fatalf("PullWriter(PAX global): %v", err)
	}
	if !bytes.Equal(got.Bytes(), payload) {
		t.Fatalf("PullWriter = %q, want %q", got.Bytes(), payload)
	}

	dst := filepath.Join(t.TempDir(), "note.txt")
	if err := pullTarBytes(buf.Bytes(), "/note.txt", dst, fs.CopyOptions{}); err != nil {
		t.Fatalf("Pull(PAX global): %v", err)
	}
	if data, err := os.ReadFile(dst); err != nil || !bytes.Equal(data, payload) {
		t.Fatalf("extracted file = (%q, %v), want %q", data, err, payload)
	}
	if cwd, err := os.Getwd(); err == nil {
		if relDst, err := filepath.Rel(cwd, filepath.Join(t.TempDir(), "rel-note.txt")); err == nil && !filepath.IsAbs(relDst) {
			if err := pullTarBytes(buf.Bytes(), "/note.txt", relDst, fs.CopyOptions{}); err != nil {
				t.Fatalf("Pull(relative %q): %v", relDst, err)
			}
			if data, err := os.ReadFile(relDst); err != nil || !bytes.Equal(data, payload) {
				t.Fatalf("relative extracted file = (%q, %v), want %q", data, err, payload)
			}
		}
	}

	if err := pullTarBytes(nil, "/note.txt", dst, fs.CopyOptions{Update: true}); err == nil {
		t.Fatal("Pull(empty truncated, Update) succeeded, want error")
	}
	var eofOnly bytes.Buffer
	etw := tar.NewWriter(&eofOnly)
	if err := writeTarEOF(etw); err != nil {
		t.Fatal(err)
	}
	if err := etw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := pullTarBytes(eofOnly.Bytes(), "/note.txt", dst, fs.CopyOptions{Update: true}); err != nil {
		t.Fatalf("Pull(YO.eof only, Update): %v", err)
	}
}

func TestTarSkipManifestRejectsZeroMtime(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	aPath := filepath.Join(dir, "a.txt")
	if err := os.WriteFile(aPath, []byte("0123456789"), 0o644); err != nil {
		t.Fatal(err)
	}
	cli, br := startTreeStream(t)
	badManifest := newWire().str(mustWirePath(t, aPath)).u8(wireTarFlagHaveManifest).u32(1).str("a.txt").u64(10).u64(0)
	rop, pl := callWire(t, cli, br, wireOpTarGet, 1, badManifest)
	if code, _ := decodeWireErr(pl); rop != wireOpError || code != wireErrInval {
		t.Fatalf("tarGet with zero mtime = (op=%#x code=%d), want wireErrInval", rop, code)
	}
}

func TestBulkOpValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "f.txt"), []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	dirWP := mustWirePath(t, dir)
	cases := []struct {
		name string
		op   byte
		req  wireBuf
	}{
		{"target_bad_flag", wireOpTarGet, newWire().str(dirWP + "/f.txt").u8(0x80)},
		{"target_trailing", wireOpTarGet, newWire().str(dirWP + "/f.txt").u8(0).u8(1)},
		{"tarput_bad_flag", wireOpTarPut, newWire().str(dirWP + "/out.txt").u8(0x80)},
		{"tarput_trailing", wireOpTarPut, newWire().str(dirWP + "/out.txt").u8(0).u8(1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			cli, br := startTreeStream(t)
			rop, pl := callWire(t, cli, br, tc.op, 1, tc.req)
			if code, _ := decodeWireErr(pl); rop != wireOpError || code != wireErrInval {
				t.Fatalf("%s = (op=%#x code=%d), want wireErrInval", tc.name, rop, code)
			}
		})
	}
}

func TestClientPushPullAndManifest(t *testing.T) {
	t.Parallel()
	remoteRoot := t.TempDir()
	remoteWP := mustWirePath(t, remoteRoot)
	_, _, rt := startPeerTree(t)
	localSrv := rpctest.NewServer(rpctest.LocalHandler(rt))
	defer localSrv.Close()
	lc := &peer.LocalClient{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return localSrv.Dial(ctx, "tcp", localSrv.Addr)
	}}
	ctx := context.Background()

	localDir := t.TempDir()
	srcFile := filepath.Join(localDir, "hello.txt")
	if err := os.WriteFile(srcFile, []byte("hello-client"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := fs.Push(ctx, lc, []string{srcFile}, "box", remoteWP+"/hello.txt", fs.CopyOptions{}); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if err := fs.PushReader(ctx, lc, strings.NewReader("from-reader"), "box", remoteWP+"/reader.txt", fs.CopyOptions{}); err != nil {
		t.Fatalf("PushReader: %v", err)
	}
	ents, err := os.ReadDir(remoteRoot)
	if err != nil || len(ents) != 2 {
		t.Fatalf("remoteRoot entries = (%+v, %v), want 2 entries", ents, err)
	}
	mRaw, trunc, err := callCPManifest(ctx, lc, "box", remoteWP+"/hello.txt", "hello.txt", false, false)
	if err != nil || trunc {
		t.Fatalf("callCPManifest = (trunc=%v, %v)", trunc, err)
	}
	if mMap := parseManifestBytes(t, mRaw); mMap["hello.txt"].size != 12 {
		t.Fatalf("manifest map = %+v, want hello.txt size 12", mMap)
	}
	pulled := filepath.Join(localDir, "pulled.txt")
	if err := fs.Pull(ctx, lc, "box", remoteWP+"/hello.txt", pulled, fs.CopyOptions{}); err != nil {
		t.Fatalf("Pull: %v", err)
	}
	if got, err := os.ReadFile(pulled); err != nil || string(got) != "hello-client" {
		t.Fatalf("pulled = (%q, %v), want hello-client", got, err)
	}
	var out bytes.Buffer
	if err := fs.PullWriter(ctx, lc, "box", remoteWP+"/reader.txt", &out); err != nil {
		t.Fatalf("PullWriter: %v", err)
	}
	if out.String() != "from-reader" {
		t.Fatalf("PullWriter = %q, want from-reader", out.String())
	}
	if runtime.GOOS != "windows" {
		target := filepath.Join(localDir, "real-target.txt")
		link := filepath.Join(localDir, "dotfile-link")
		if err := os.WriteFile(target, []byte("old"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(target, link); err != nil {
			t.Fatal(err)
		}
		if err := fs.Pull(ctx, lc, "box", remoteWP+"/hello.txt", link, fs.CopyOptions{}); err != nil {
			t.Fatalf("Pull(symlink dst): %v", err)
		}
		if fi, err := os.Lstat(link); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("symlink dst replaced instead of followed: fi=%v err=%v", fi, err)
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != "hello-client" {
			t.Fatalf("symlink target = (%q, %v), want hello-client", got, err)
		}

		secret := filepath.Join(localDir, "secret.txt")
		if err := os.WriteFile(secret, []byte("old"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := fs.Pull(ctx, lc, "box", remoteWP+"/hello.txt", secret, fs.CopyOptions{}); err != nil {
			t.Fatalf("Pull(0600 dst): %v", err)
		}
		if fi, err := os.Stat(secret); err != nil || fi.Mode().Perm() != 0o600 {
			t.Fatalf("0600 dst mode = %o (err=%v), want 0600", fi.Mode().Perm(), err)
		}
	}
}

func TestBlackholeEvictAndBulkRoam(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	slowPath := filepath.Join(dir, "slow.txt")
	if err := os.WriteFile(slowPath, []byte("slow-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	slowWP := mustWirePath(t, slowPath)

	t.Run("abandoned_blackhole_evicts", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			realH, stopReal := startTreePeerHandler(context.Background(), nil)
			defer stopReal()
			var dials atomic.Int32
			reqSeen := make(chan struct{})
			pl, stopSrv := startPipeServer(context.Background(), func(w *peer.Responder, r *peer.Request) {
				if dials.Add(1) == 1 {
					hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
					if err != nil {
						return
					}
					defer hc.Close()
					br := bufio.NewReader(hc)
					if _, _, _, err := readWireFrame(br); err != nil {
						return
					}
					close(reqSeen)
					<-r.Context().Done()
					return
				}
				realH(w, r)
			})
			defer stopSrv()

			ft, _, cleanup := newTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
			defer cleanup()
			rt := &peer.Router{}
			ft.RegisterHandlers(rt)
			localPl, stopLocal := startPipeServer(context.Background(), rpctest.LocalHandler(rt))
			defer stopLocal()
			lc := &peer.LocalClient{Dial: localPl.Dial}

			shortCtx, cancel := context.WithTimeout(context.Background(), time.Second)
			errCh := make(chan error, 1)
			go func() {
				_, _, err := callCPManifest(shortCtx, lc, "box", slowWP, "slow.txt", false, false)
				errCh <- err
			}()
			<-reqSeen
			if err := <-errCh; !errors.Is(err, context.DeadlineExceeded) {
				t.Fatalf("short manifest err = %v, want DeadlineExceeded", err)
			}
			cancel()

			time.Sleep(fs.HeaderTimeout + time.Second)
			synctest.Wait()

			raw, _, err := callCPManifest(context.Background(), lc, "box", slowWP, "slow.txt", false, false)
			if err != nil {
				t.Fatalf("post-evict manifest: %v", err)
			}
			if m := parseManifestBytes(t, raw); m["slow.txt"].size != 9 {
				t.Fatalf("post-evict manifest = %+v, want size 9", m)
			}
			if got := dials.Load(); got != 2 {
				t.Fatalf("dials = %d, want 2", got)
			}
		})
	})

	t.Run("repeated_short_ctx_does_not_slide_deadline", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			realH, stopReal := startTreePeerHandler(context.Background(), nil)
			defer stopReal()
			var dials atomic.Int32
			pl, stopSrv := startPipeServer(context.Background(), func(w *peer.Responder, r *peer.Request) {
				if dials.Add(1) == 1 {
					hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
					if err != nil {
						return
					}
					defer hc.Close()
					_, _ = io.Copy(io.Discard, hc)
					return
				}
				realH(w, r)
			})
			defer stopSrv()

			ft, _, cleanup := newTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
			defer cleanup()
			rt := &peer.Router{}
			ft.RegisterHandlers(rt)
			localPl, stopLocal := startPipeServer(context.Background(), rpctest.LocalHandler(rt))
			defer stopLocal()
			lc := &peer.LocalClient{Dial: localPl.Dial}

			var succeeded bool
			for range 5 {
				sctx, scancel := context.WithTimeout(context.Background(), 10*time.Second)
				raw, _, err := callCPManifest(sctx, lc, "box", slowWP, "slow.txt", false, false)
				scancel()
				if err == nil && parseManifestBytes(t, raw)["slow.txt"].size == 9 {
					succeeded = true
					break
				}
			}
			if !succeeded {
				t.Fatalf("repeated short-ctx manifest never evicted blackholed conn (dials=%d)", dials.Load())
			}
			if got := dials.Load(); got != 2 {
				t.Fatalf("dials = %d, want 2", got)
			}
		})
	})

	t.Run("bulk_roam_tightens_stalled_stream", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			inHandler := make(chan struct{})
			release := make(chan struct{})
			pl, stopSrv := startPipeServer(context.Background(), func(w *peer.Responder, _ *peer.Request) {
				hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
				if err != nil {
					return
				}
				defer hc.Close()
				br := bufio.NewReader(hc)
				op, tag, _, err := readWireFrame(br)
				if err != nil {
					return
				}
				if _, err := hc.Write(newWire().frame(op, tag)); err != nil {
					return
				}
				close(inHandler)
				<-release
			})
			defer stopSrv()
			defer close(release)

			ft, _, cleanup := newTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
			defer cleanup()
			rt := &peer.Router{}
			ft.RegisterHandlers(rt)
			localPl, stopLocal := startPipeServer(context.Background(), rpctest.LocalHandler(rt))
			defer stopLocal()
			lc := &peer.LocalClient{Dial: localPl.Dial}

			errCh := make(chan error, 1)
			go func() {
				errCh <- fs.PullWriter(context.Background(), lc, "box", "/big.bin", io.Discard)
			}()
			<-inHandler
			synctest.Wait()

			roamAt := time.Now()
			ft.OnRouteChange()
			err := <-errCh
			if err == nil {
				t.Fatal("stalled PullWriter succeeded after OnRouteChange, want error")
			}
			if elapsed := time.Since(roamAt); elapsed < 7*time.Second || elapsed >= 12*time.Second {
				t.Fatalf("stalled PullWriter failed after %v, want ~8s roam tighten", elapsed)
			}
		})
	})

	t.Run("bulk_roam_progressing_push_survives", func(t *testing.T) {
		t.Parallel()
		srcDir := t.TempDir()
		dstDir := t.TempDir()
		dstWP := mustWirePath(t, dstDir)
		want := make([]byte, 480<<10)
		if _, err := rand.Read(want); err != nil {
			t.Fatal(err)
		}
		srcFile := filepath.Join(srcDir, "blob.bin")
		if err := os.WriteFile(srcFile, want, 0o644); err != nil {
			t.Fatal(err)
		}

		synctest.Test(t, func(t *testing.T) {
			bodyStarted := make(chan struct{})
			var bodyOnce sync.Once
			pl, stopSrv := startPipePeerServer(context.Background(), func(_ int32, hc net.Conn) net.Conn {
				return &pacedTarPutConn{
					Conn: hc,
					onBodyRead: func() {
						bodyOnce.Do(func() { close(bodyStarted) })
						time.Sleep(500 * time.Millisecond)
					},
				}
			})
			defer stopSrv()

			ft, _, cleanup := newTestTree(t, "", "box 127.0.0.1:9419\n", pl.Dial)
			defer cleanup()
			rt := &peer.Router{}
			ft.RegisterHandlers(rt)
			localPl, stopLocal := startPipeServer(context.Background(), rpctest.LocalHandler(rt))
			defer stopLocal()
			lc := &peer.LocalClient{Dial: localPl.Dial}

			start := time.Now()
			errCh := make(chan error, 1)
			go func() {
				errCh <- fs.Push(context.Background(), lc, []string{srcFile}, "box", dstWP+"/blob.bin", fs.CopyOptions{})
			}()

			<-bodyStarted
			synctest.Wait()
			ft.OnRouteChange()

			if err := <-errCh; err != nil {
				t.Fatalf("progressing Push failed after OnRouteChange: %v", err)
			}
			if elapsed := time.Since(start); elapsed < 12*time.Second {
				t.Fatalf("progressing Push finished in %v, want >12s", elapsed)
			}
			got, err := os.ReadFile(filepath.Join(dstDir, "blob.bin"))
			if err != nil || !bytes.Equal(got, want) {
				t.Fatalf("blob.bin mismatch: err=%v len=%d want=%d", err, len(got), len(want))
			}
		})
	})
}

func TestPushPreservesMode(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix mode bits")
	}
	remoteDir := t.TempDir()
	secret := filepath.Join(remoteDir, "secret.txt")
	if err := os.WriteFile(secret, []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}
	localFile := filepath.Join(t.TempDir(), "new.txt")
	if err := os.WriteFile(localFile, []byte("updated"), 0o644); err != nil {
		t.Fatal(err)
	}

	_, _, rt := startPeerTree(t)
	localSrv := rpctest.NewServer(rpctest.LocalHandler(rt))
	defer localSrv.Close()
	lc := &peer.LocalClient{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return localSrv.Dial(ctx, "tcp", localSrv.Addr)
	}}

	if err := fs.Push(context.Background(), lc, []string{localFile}, "box", mustWirePath(t, secret), fs.CopyOptions{}); err != nil {
		t.Fatalf("Push: %v", err)
	}
	fi, err := os.Stat(secret)
	if err != nil {
		t.Fatal(err)
	}
	if got := fi.Mode().Perm(); got != 0o600 {
		t.Errorf("mode after single-file push = %04o, want 0600", got)
	}
}

type blockingNoDeadlineReader struct {
	prefix  []byte
	sent    bool
	started chan struct{}
	release chan struct{}
}

func (r *blockingNoDeadlineReader) Read(p []byte) (int, error) {
	if !r.sent && len(r.prefix) > 0 {
		r.sent = true
		n := copy(p, r.prefix)
		return n, nil
	}
	select {
	case <-r.started:
	default:
		close(r.started)
	}
	<-r.release
	return 0, io.EOF
}

func (r *blockingNoDeadlineReader) SetReadDeadline(time.Time) error {
	return os.ErrNoDeadline
}

func TestPushReaderStreamingAndCancel(t *testing.T) {
	t.Parallel()
	root := t.TempDir()
	rootWP := mustWirePath(t, root)
	if err := os.Mkdir(filepath.Join(root, "dir"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "secret.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	ft, _, _ := startPeerTree(t)
	rt := &peer.Router{}
	ft.RegisterHandlers(rt)
	localSrv := rpctest.NewServer(rpctest.LocalHandler(rt))
	defer localSrv.Close()
	lc := &peer.LocalClient{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return localSrv.Dial(ctx, "tcp", localSrv.Addr)
	}}

	payload := bytes.Repeat([]byte("stream-stdin-payload\n"), 8192)
	if err := fs.PushReader(context.Background(), lc, bytes.NewReader(payload), "box", rootWP+"/streamed.bin", fs.CopyOptions{}); err != nil {
		t.Fatalf("PushReader stream: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(root, "streamed.bin")); err != nil || !bytes.Equal(got, payload) {
		t.Fatalf("streamed.bin mismatch: err=%v len=%d want=%d", err, len(got), len(payload))
	}

	if err := fs.PushReader(context.Background(), lc, strings.NewReader("updated"), "box", rootWP+"/secret.txt", fs.CopyOptions{}); err != nil {
		t.Fatalf("PushReader overwrite: %v", err)
	}
	if runtime.GOOS != "windows" {
		fi, err := os.Stat(filepath.Join(root, "secret.txt"))
		if err != nil {
			t.Fatal(err)
		}
		if fi.Mode().Perm() != 0o600 {
			t.Errorf("secret.txt mode = %04o, want 0600", fi.Mode().Perm())
		}
	}

	if err := fs.PushReader(context.Background(), lc, strings.NewReader("x"), "box", rootWP+"/dir", fs.CopyOptions{IntoDir: true}); err == nil {
		t.Error("PushReader IntoDir succeeded, want error")
	}
	if err := fs.PushReader(context.Background(), lc, strings.NewReader("x"), "box", rootWP+"/dir", fs.CopyOptions{}); err == nil {
		t.Error("PushReader into existing dir succeeded, want error")
	}

	r := &blockingNoDeadlineReader{
		prefix:  []byte("partial-bytes"),
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	defer close(r.release)
	ctx, cancel := context.WithCancel(context.Background())
	errCh := make(chan error, 1)
	go func() {
		errCh <- fs.PushReader(ctx, lc, r, "box", rootWP+"/aborted.bin", fs.CopyOptions{})
	}()
	<-r.started
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("PushReader cancel err = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(filepath.Join(root, "aborted.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("aborted.bin stat = %v, want ErrNotExist", err)
	}

	pipeR, pipeW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	defer pipeR.Close()
	defer pipeW.Close()
	if _, err := pipeW.Write([]byte("head")); err != nil {
		t.Fatal(err)
	}
	pctx, pcancel := context.WithCancel(context.Background())
	perrCh := make(chan error, 1)
	go func() {
		perrCh <- fs.PushReader(pctx, lc, pipeR, "box", rootWP+"/pipe-aborted.bin", fs.CopyOptions{})
	}()
	pcancel()
	if err := <-perrCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("PushReader(os.Pipe) cancel err = %v, want context.Canceled", err)
	}
	if _, err := pipeW.Write([]byte("after-cancel")); err != nil {
		t.Fatal(err)
	}
	buf := make([]byte, 32)
	n, err := pipeR.Read(buf)
	if err != nil || !strings.HasSuffix(string(buf[:n]), "after-cancel") {
		t.Errorf("pipeR after PushReader cancel = (%q, %v), want suffix after-cancel", buf[:n], err)
	}
}

type deadlineTrackingReader struct {
	data    []byte
	dlCalls atomic.Int32
}

func (r *deadlineTrackingReader) Read(p []byte) (int, error) {
	if len(r.data) == 0 {
		return 0, io.EOF
	}
	n := copy(p, r.data)
	r.data = r.data[n:]
	return n, nil
}

func (r *deadlineTrackingReader) SetReadDeadline(time.Time) error {
	r.dlCalls.Add(1)
	return nil
}

func TestLocalCPAndPushReaderErrors(t *testing.T) {
	t.Parallel()
	var dialHits atomic.Int32
	node := rpctest.NewNode(t, "mac", "100.64.0.1:9419", "box 100.64.0.2:9419\n", func(context.Context, string, string) (net.Conn, error) {
		dialHits.Add(1)
		return nil, errors.New("unexpected dial")
	})
	var gate peer.StreamGate
	ft := fs.NewTree(node, &gate, t.Logf)
	t.Cleanup(func() {
		gate.Close()
		ft.Close()
	})
	rt := &peer.Router{}
	ft.RegisterHandlers(rt)

	serveLocal := rpctest.LocalHandler(rt)
	for _, tc := range []struct {
		name string
		meta []byte
	}{
		{"cp_get", makeCPMeta(wireCPGet, 0, "box", "/a")},
		{"cp_put", makeCPMeta(wireCPPut, 0, "box", "/a")},
		{"cp_send", makeCPMeta(wireCPSend, 0, "box", "/a", "box", "/b")},
		{"cp_manifest", makeCPMeta(wireCPManifest, 0, "box", "/a", "top")},
	} {
		if _, err := rpctest.Do(serveLocal, peer.OpCP, 0, tc.meta, nil); err == nil {
			t.Errorf("%s without FlagStream succeeded", tc.name)
		} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
			t.Errorf("%s without FlagStream err = %v, want StatusBadRequest", tc.name, err)
		}
	}
	for _, tc := range []struct {
		name string
		meta []byte
	}{
		{"short_meta", []byte{wireCPGet}},
		{"unknown_subop", makeCPMeta(99, 0, "box", "/a")},
		{"get_bad_flag", makeCPMeta(wireCPGet, wireCPFlagRaw, "box", "/a")},
		{"put_bad_flag", makeCPMeta(wireCPPut, wireCPFlagRecursive, "box", "/a")},
		{"send_bad_flag", makeCPMeta(wireCPSend, wireCPFlagRaw, "box", "/a", "box", "/b")},
		{"manifest_bad_flag", makeCPMeta(wireCPManifest, wireCPFlagSkip, "box", "/a", "top")},
	} {
		if hc, _, done, err := rpctest.OpenStream(context.Background(), serveLocal, peer.OpCP, 0, tc.meta, nil); err == nil {
			_ = hc.Close()
			<-done
			t.Errorf("%s succeeded, want StatusBadRequest", tc.name)
		} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
			t.Errorf("%s err = %v, want StatusBadRequest", tc.name, err)
		}
	}
	if dialHits.Load() != 0 {
		t.Errorf("invalid local CP dialed remote peer %d times, want 0", dialHits.Load())
	}

	failRT := &peer.Router{}
	failRT.Handle(peer.OpCP, peer.RouteLocal, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
		hc, err := w.AcceptStream(nil)
		if err != nil {
			return
		}
		var b [1]byte
		_, _ = hc.Read(b[:])
		_ = hc.Close()
	})
	ln, stopFail := startPipeServer(context.Background(), rpctest.LocalHandler(failRT))
	defer stopFail()
	lc := &peer.LocalClient{Dial: ln.Dial}
	dr := &deadlineTrackingReader{data: bytes.Repeat([]byte("x"), wireCPChunkSize*2)}
	if err := fs.PushReader(context.Background(), lc, dr, "box", "/out.bin", fs.CopyOptions{}); err == nil {
		t.Fatal("PushReader against closed stream succeeded")
	}
	if got := dr.dlCalls.Load(); got != 0 {
		t.Errorf("PushReader called SetReadDeadline %d times on write error, want 0", got)
	}
}

func TestInboundRevokedOnPeerRemoval(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	peersPath := peer.PeersPath(dir)
	if err := os.WriteFile(peersPath, []byte("mac 100.64.0.1:9419\nbox 100.64.0.2:9419\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var gate peer.StreamGate
	node, err := peer.NewNode(peer.Config{
		StateDir:   dir,
		ListenAddr: "127.0.0.1:0",
		Gate:       &gate,
		LocalIPs:   func() ([]netip.Addr, error) { return []netip.Addr{netip.MustParseAddr("100.64.0.1")}, nil },
		Logf:       t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		gate.Close()
		node.Close()
	})
	ft := fs.NewTree(node, &gate, t.Logf)
	t.Cleanup(ft.Close)

	rt := &peer.Router{}
	ft.RegisterHandlers(rt)
	caller := peer.Peer{Name: "box", IP: netip.MustParseAddr("100.64.0.2"), Addr: "100.64.0.2:9419"}
	hc, _, done, err := rpctest.OpenStream(context.Background(), func(w *peer.Responder, r *peer.Request) {
		rt.Serve(caller, w, r)
	}, peer.OpFS, 0, nil, nil)
	if err != nil {
		t.Fatalf("OpenStream(OpFS): %v", err)
	}
	defer hc.Close()

	if err := peer.RemovePeer(dir, "box"); err != nil {
		t.Fatal(err)
	}
	rt.Handle(peer.OpPeerSync, peer.RouteLocal, 0, node.ServePeerSync(nil))
	if _, err := rpctest.Do(rpctest.LocalHandler(rt), peer.OpPeerSync, 0, nil, nil); err != nil {
		t.Fatalf("OpPeerSync: %v", err)
	}
	<-done
}

func TestInboundFreshStreamPressure(t *testing.T) {
	t.Parallel()

	root := t.TempDir()
	okFile := filepath.Join(root, "ok.txt")
	if err := os.WriteFile(okFile, []byte("ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	wirePath, ok := wirepath.OSPathToWire(okFile)
	if !ok {
		t.Fatalf("OSPathToWire(%q) failed", okFile)
	}
	synctest.Test(t, func(t *testing.T) {
		var gate peer.StreamGate
		ft := fs.NewTree(nil, &gate, t.Logf)
		defer func() {
			gate.Close()
			ft.Close()
		}()
		rt := &peer.Router{}
		ft.RegisterHandlers(rt)
		pl, stopSrv := startPipeServer(context.Background(), func(w *peer.Responder, r *peer.Request) {
			rt.Serve(peer.Peer{Name: "box"}, w, r)
		})
		defer stopSrv()

		hc, _, err := peer.OpenStream(context.Background(), pl.Dial, "tcp", "pipe", peer.OpFS, 0, nil, nil, 5*time.Second)
		if err != nil {
			t.Fatalf("OpenStream(OpFS): %v", err)
		}
		defer hc.Close()
		synctest.Wait()

		ft.OnMemoryPressure()

		if _, err := hc.Write(newWire().str(wirePath).frame(wireOpStat, 1)); err != nil {
			t.Fatalf("write initial stat frame failed after memory pressure: %v", err)
		}
		br := bufio.NewReader(hc)
		rop, tag, _, err := readWireFrame(br)
		if err != nil || rop != wireOpStat || tag != 1 {
			t.Fatalf("initial stat reply = (op=%#x, tag=%d, err=%v), want (wireOpStat, 1, nil)", rop, tag, err)
		}
		synctest.Wait()

		ft.OnMemoryPressure()
		synctest.Wait()
		if _, _, _, err := readWireFrame(br); err == nil {
			t.Fatal("idle interactive stream stayed open after memory pressure")
		}
	})
}

func TestCopyUpdateReplacesSymlink(t *testing.T) {
	t.Parallel()
	if runtime.GOOS == "windows" {
		t.Skip("unix symlinks")
	}
	remoteRoot := t.TempDir()
	mtime := time.Unix(1700000000, 0)
	target := filepath.Join(remoteRoot, "target.txt")
	if err := os.WriteFile(target, []byte("same-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(target, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	dstLink := filepath.Join(remoteRoot, "dst.txt")
	if err := os.Symlink("target.txt", dstLink); err != nil {
		t.Fatal(err)
	}

	localDir := t.TempDir()
	srcFile := filepath.Join(localDir, "src.txt")
	if err := os.WriteFile(srcFile, []byte("same-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(srcFile, mtime, mtime); err != nil {
		t.Fatal(err)
	}

	remoteWP := mustWirePath(t, remoteRoot)
	_, _, rt := startPeerTree(t)
	localSrv := rpctest.NewServer(rpctest.LocalHandler(rt))
	defer localSrv.Close()
	lc := &peer.LocalClient{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return localSrv.Dial(ctx, "tcp", localSrv.Addr)
	}}

	if err := fs.Push(context.Background(), lc, []string{srcFile}, "box", remoteWP+"/dst.txt", fs.CopyOptions{Update: true}); err != nil {
		t.Fatalf("Push(-u onto symlink): %v", err)
	}
	fi, err := os.Lstat(dstLink)
	if err != nil {
		t.Fatal(err)
	}
	if fi.Mode()&os.ModeSymlink != 0 {
		t.Errorf("Push(-u) left destination symlink intact; want regular file")
	}

	realDir := filepath.Join(remoteRoot, "realdir")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	existing := filepath.Join(realDir, "src.txt")
	if err := os.WriteFile(existing, []byte("XXXX-bytes"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(existing, mtime, mtime); err != nil {
		t.Fatal(err)
	}
	dirLink := filepath.Join(remoteRoot, "dirlink")
	if err := os.Symlink("realdir", dirLink); err != nil {
		t.Fatal(err)
	}
	if err := fs.Push(context.Background(), lc, []string{srcFile}, "box", remoteWP+"/dirlink", fs.CopyOptions{Update: true}); err != nil {
		t.Fatalf("Push(-u onto dir symlink): %v", err)
	}
	if got, err := os.ReadFile(existing); err != nil || string(got) != "XXXX-bytes" {
		t.Errorf("Push(-u onto dir symlink) dst = (%q, %v), want unchanged sentinel", got, err)
	}
}

func TestSendAbortsOnDstError(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		releaseSrc := make(chan struct{})
		pl, stopSrv := startPipeServer(context.Background(), func(w *peer.Responder, _ *peer.Request) {
			hc, err := w.AcceptStream(peer.PackStreamMeta("", runtime.GOOS))
			if err != nil {
				return
			}
			defer hc.Close()
			br := bufio.NewReader(hc)
			op, tag, _, err := readWireFrame(br)
			if err != nil {
				return
			}
			if _, err := hc.Write(newWire().frame(op, tag)); err != nil {
				return
			}
			if op == wireOpTarPut {
				_, _ = hc.Write(wireErrFrame(tag, wireErrNoSpc, "disk full"))
				return
			}
			_, _ = hc.Write([]byte("partial-tar-stream"))
			<-releaseSrc
		})
		defer stopSrv()
		defer close(releaseSrc)

		ft, _, cleanup := newTestTree(t, "", "src 127.0.0.1:9419\ndst 127.0.0.2:9419\n", pl.Dial)
		defer cleanup()
		rt := &peer.Router{}
		ft.RegisterHandlers(rt)
		localPl, stopLocal := startPipeServer(context.Background(), rpctest.LocalHandler(rt))
		defer stopLocal()
		lc := &peer.LocalClient{Dial: localPl.Dial}

		start := time.Now()
		err := fs.Send(context.Background(), lc, "src", "/a.bin", "dst", "/b.bin", fs.CopyOptions{})
		if err == nil || !strings.Contains(err.Error(), "disk full") {
			t.Fatalf("Send early dst err = %v, want disk full", err)
		}
		if elapsed := time.Since(start); elapsed >= 5*time.Second {
			t.Fatalf("Send took %v on early dst error, want prompt abort", elapsed)
		}
	})
}

func TestFSReadDirWireValidation(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	want := []string{"a.txt", "b.txt", "c.txt"}
	for _, name := range want {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dirWP := mustWirePath(t, dir)
	cli, br := startTreeStream(t)

	rop, pl := callWire(t, cli, br, wireOpReadDir, 1, newWire().str(dirWP))
	if rop != wireOpReadDir {
		t.Fatalf("wireOpReadDir = %#x, want wireOpReadDir", rop)
	}
	if len(pl) < 8 {
		t.Fatalf("short readdir page len=%d", len(pl))
	}
	cnt := binary.BigEndian.Uint32(pl[:4])
	b := pl[4:]
	got := make([]string, 0, cnt)
	for range cnt {
		n := int(binary.BigEndian.Uint16(b[:2]))
		got = append(got, string(b[2:2+n]))
		b = b[2+n+wireAttrLen:]
	}
	if len(b) != 4 || binary.BigEndian.Uint32(b) != 0 || !slices.Equal(got, want) {
		t.Fatalf("ReadDir = (%v, rem=%d), want (%v, handle=0)", got, len(b), want)
	}

	for i, tc := range []struct {
		name     string
		op       byte
		handle   uint32
		wantCode uint8
	}{
		{"next_zero", wireOpReadDirNext, 0, wireErrInval},
		{"close_zero", wireOpCloseHandle, 0, wireErrInval},
		{"next_unknown", wireOpReadDirNext, 999, wireErrStale},
	} {
		rop, pl := callWire(t, cli, br, tc.op, uint32(2+i), newWire().u32(tc.handle))
		if code, _ := decodeWireErr(pl); rop != wireOpError || code != tc.wantCode {
			t.Errorf("%s = (op=%#x code=%d), want code %d", tc.name, rop, code, tc.wantCode)
		}
	}
}

func TestTreeDialsPeerWithoutSelfEntry(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "hello.txt")
	if err := os.WriteFile(srcFile, []byte("from-outbound-only"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcWP := mustWirePath(t, srcFile)

	h, stopPeer := startTreePeerHandler(context.Background(), nil)
	peerSrv := rpctest.NewServer(h)
	t.Cleanup(func() {
		peerSrv.Close()
		stopPeer()
	})

	stateDir := t.TempDir()
	if err := os.WriteFile(peer.PeersPath(stateDir), []byte("box "+peerSrv.Addr+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	node, err := peer.NewNode(peer.Config{
		StateDir:   stateDir,
		ListenAddr: "127.0.0.1:0",
		LocalIPs:   func() ([]netip.Addr, error) { return nil, nil },
		Dial:       peerSrv.Dial,
		Logf:       t.Logf,
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(node.Close)
	if node.Net().Self.Valid() {
		t.Fatalf("expected !Self.Valid(), got %+v", node.Net().Self)
	}

	var gate peer.StreamGate
	ft := fs.NewTree(node, &gate, t.Logf)
	t.Cleanup(func() {
		gate.Close()
		ft.Close()
	})
	rt := &peer.Router{}
	ft.RegisterHandlers(rt)
	localPl, stopLocal := startPipeServer(context.Background(), rpctest.LocalHandler(rt))
	t.Cleanup(stopLocal)
	lc := &peer.LocalClient{Dial: localPl.Dial}

	var out bytes.Buffer
	if err := fs.PullWriter(context.Background(), lc, "box", srcWP, &out); err != nil {
		t.Fatalf("PullWriter without self entry: %v", err)
	}
	if out.String() != "from-outbound-only" {
		t.Errorf("PullWriter = %q, want from-outbound-only", out.String())
	}

	// Oversized paths return proto.InputError instead of panicking in peer.AppendMeta.
	longPath := "/" + strings.Repeat("a", 70000)
	if err := fs.PullWriter(context.Background(), lc, "box", longPath, &out); err == nil {
		t.Error("PullWriter accepted >65535 path")
	} else if _, ok := errors.AsType[proto.InputError](err); !ok {
		t.Errorf("PullWriter oversized err = %#v, want proto.InputError", err)
	}
	if err := fs.PushReader(context.Background(), lc, strings.NewReader("x"), "box", longPath, fs.CopyOptions{}); err == nil {
		t.Error("PushReader accepted >65535 path")
	} else if _, ok := errors.AsType[proto.InputError](err); !ok {
		t.Errorf("PushReader oversized err = %#v, want proto.InputError", err)
	}
	if err := fs.Send(context.Background(), lc, "box", srcWP, "box", longPath, fs.CopyOptions{}); err == nil {
		t.Error("Send accepted >65535 path")
	} else if _, ok := errors.AsType[proto.InputError](err); !ok {
		t.Errorf("Send oversized err = %#v, want proto.InputError", err)
	}
}
