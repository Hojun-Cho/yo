package fs

import (
	"bytes"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func TestPathResolutionAndGuards(t *testing.T) {
	home := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	} else {
		t.Setenv("HOME", home)
	}
	cli, br := startTreeStream(t)
	for i, p := range []string{".", "~"} {
		if op, pl := callWire(t, cli, br, fsOpStat, uint32(i+1), newWire().str(p)); op != fsOpStat || pl[0] != fsTypeDir {
			t.Fatalf("stat(%q) = (op=%#x type=%d), want fsOpStat dir", p, op, pl[0])
		}
	}
	for i, bad := range []string{"../secret.txt", "../ok.txt", "~/../secret.txt"} {
		op, pl := callWire(t, cli, br, fsOpStat, uint32(10+i), newWire().str(bad))
		if code, _ := decodeWireErr(pl); op != fsOpError || code != fsErrInval {
			t.Errorf("stat %q = (op=%#x code=%d), want fsErrInval", bad, op, code)
		}
	}
	if runtime.GOOS != "windows" {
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
			op, pl := callWire(t, fcli, fbr, fsOpStat, uint32(30+i), newWire().str(fdirWP+"/"+name))
			if op != fsOpStat || pl[0] != fsTypeLink {
				t.Errorf("stat(%s) = (op=%#x type=%d), want fsTypeLink (%d)", name, op, pl[0], fsTypeLink)
			}
		}
		op, pl := callWire(t, fcli, fbr, fsOpReadDir, 33, newWire().str(fdirWP).str(""))
		if op != fsOpReadDir {
			t.Fatalf("readdir(%s) op = %#x, want fsOpReadDir", fdirWP, op)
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
			off += fsAttrLen
		}
		if len(pl)-off != 1 || pl[off] != 0 {
			t.Fatalf("readdir(%s) trailing more = %x, want 0", fdirWP, pl[off:])
		}
		if gotTypes["good"] != fsTypeLink || gotTypes["gooddir"] != fsTypeLink || gotTypes["dangle"] != fsTypeLink {
			t.Errorf("readdir symlink types = %v, want good=3 gooddir=3 dangle=3", gotTypes)
		}
		if op, pl := callWire(t, fcli, fbr, fsOpStat, 36, newWire().str(fdirWP+"/gooddir").u8(0)); op != fsOpError {
			t.Fatalf("stat trailing byte = (op=%#x pl=%x), want fsOpError", op, pl)
		} else if code, _ := decodeWireErr(pl); code != fsErrInval {
			t.Fatalf("stat trailing byte code = %d, want fsErrInval", code)
		}
		if op, pl := callWire(t, fcli, fbr, fsOpReadDir, 37, newWire().str(fdirWP).str("").u8(0)); op != fsOpError {
			t.Fatalf("readdir trailing byte = (op=%#x pl=%x), want fsOpError", op, pl)
		} else if code, _ := decodeWireErr(pl); code != fsErrInval {
			t.Fatalf("readdir trailing byte code = %d, want fsErrInval", code)
		}
		noFollowReq := newWire().str(fdirWP + "/good").u8(fsSetSize).u32(0).u64(3).u64(0).u32(0).u64(0).u32(0)
		if op, pl := callWire(t, fcli, fbr, fsOpSetAttr, 34, noFollowReq); op != fsOpError {
			t.Fatalf("setattr(/good, size) = (op=%#x pl=%x), want fsOpError", op, pl)
		}
		badFlagReq := newWire().str(fdirWP + "/good").u8(16).u32(0).u64(0).u64(0).u32(0).u64(0).u32(0)
		if op, pl := callWire(t, fcli, fbr, fsOpSetAttr, 35, badFlagReq); op != fsOpError {
			t.Fatalf("setattr(/good, unknown flag 16) = (op=%#x pl=%x), want fsOpError", op, pl)
		}
	}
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
		op, payload := callWire(t, cli, br, fsOpRead, 1, newWire().str(tc.name).u64(0).u32(tc.count))
		if op != fsOpRead {
			t.Fatalf("read %s count=%d op = %d, want %d", tc.name, tc.count, op, fsOpRead)
		}
		if payload[0] != tc.eof {
			t.Errorf("read %s count=%d eof = %d, want %d", tc.name, tc.count, payload[0], tc.eof)
		}
		n := binary.BigEndian.Uint32(payload[1+fsAttrLen : 1+fsAttrLen+4])
		got := payload[1+fsAttrLen+4 : 1+fsAttrLen+4+int(n)]
		if !bytes.Equal(got, tc.want) {
			t.Errorf("read %s count=%d data len = %d, want %d", tc.name, tc.count, len(got), len(tc.want))
		}
	}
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
		if rop, pl := call(fsOpRename, 1, newWire().str(dirWP+"/src.txt").str(dirWP+"/dst.txt").u8(0)); rop != fsOpError {
			t.Fatalf("rename trailing byte op = %#x, want fsOpError", rop)
		} else if code, _ := decodeWireErr(pl); code != fsErrInval {
			t.Fatalf("rename trailing byte code = %d, want fsErrInval", code)
		}
		if rop, pl := call(fsOpRename, 2, newWire().str(dirWP+"/src.txt").str(dirWP+"/dst.txt")); rop != fsOpRename {
			t.Fatalf("rename replace = (op=%#x pl=%x), want fsOpRename", rop, pl)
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
			{"create_trunc", fsOpCreate, newWire().str(dirWP + "/ro.txt").u32(0o444).u8(fsCreateTrunc)},
			{"write", fsOpWrite, newWire().str(dirWP + "/ro.txt").u64(0).u8(0).data([]byte("mutated"))},
			{"setattr_size", fsOpSetAttr, newWire().str(dirWP + "/ro.txt").u8(fsSetSize).u32(0).u64(0).u64(0).u32(0).u64(0).u32(0)},
		} {
			rop, pl := call(tc.op, uint32(5+i), tc.req)
			if rop != fsOpError {
				t.Errorf("%s on 0444 = (op=%#x pl=%x), want fsOpError", tc.name, rop, pl)
				continue
			}
			if code, msg := decodeWireErr(pl); code != fsErrPerm {
				t.Errorf("%s on 0444 err = (code=%d %q), want fsErrPerm", tc.name, code, msg)
			}
		}
		if got, err := os.ReadFile(ro); err != nil || string(got) != "readonly" {
			t.Errorf("ro.txt content after denied writes = (%q, %v), want readonly", got, err)
		}
		if fi, err := os.Stat(ro); err != nil || fi.Mode().Perm() != origPerm {
			t.Errorf("ro.txt mode after denied writes = (%o, %v), want %o", fi.Mode().Perm(), err, origPerm)
		}
	})

	t.Run("create_0444_per_stream_write_and_fsync", func(t *testing.T) {
		t.Parallel()
		if os.Geteuid() == 0 {
			t.Skip("root bypasses 0444 write permission")
		}
		dir := t.TempDir()
		dirWP := mustWirePath(t, dir)
		ft, _, cleanup := newTestTree(t, "", "", nil)
		t.Cleanup(cleanup)

		cli, br := openTreeStream(t, ft)
		otherCli, otherBR := openTreeStream(t, ft)

		target := filepath.Join(dir, "fresh-ro.txt")
		targetWP := dirWP + "/fresh-ro.txt"
		t.Cleanup(func() { _ = os.Chmod(target, 0o644) })

		if rop, pl := callWire(t, cli, br, fsOpCreate, 1, newWire().str(targetWP).u32(0o444).u8(fsCreateExcl)); rop != fsOpCreate {
			t.Fatalf("create(0444, excl) = (op=%#x pl=%x), want fsOpCreate", rop, pl)
		}
		if rop, pl := callWire(t, otherCli, otherBR, fsOpWrite, 1, newWire().str(targetWP).u64(0).u8(0).data([]byte("other"))); rop != fsOpError {
			t.Fatalf("other-stream write to 0444 = (op=%#x pl=%x), want fsOpError", rop, pl)
		} else if code, _ := decodeWireErr(pl); code != fsErrPerm {
			t.Errorf("other-stream write to 0444 code = %d, want fsErrPerm", code)
		}
		if rop, pl := callWire(t, cli, br, fsOpWrite, 2, newWire().str(targetWP).u64(0).u8(0).data([]byte("hello world"))); rop != fsOpWrite {
			t.Fatalf("same-stream write to fresh 0444 = (op=%#x pl=%x), want fsOpWrite", rop, pl)
		}
		truncReq := newWire().str(targetWP).u8(fsSetSize).u32(0).u64(5).u64(0).u32(0).u64(0).u32(0)
		if rop, pl := callWire(t, cli, br, fsOpSetAttr, 3, truncReq); rop != fsOpSetAttr {
			t.Fatalf("setattr(size) on fresh 0444 = (op=%#x pl=%x), want fsOpSetAttr", rop, pl)
		}
		if rop, pl := callWire(t, cli, br, fsOpFsync, 4, newWire().str(targetWP)); rop != fsOpFsync {
			t.Fatalf("fsync on fresh 0444 = (op=%#x pl=%x), want fsOpFsync", rop, pl)
		}
		if got, err := os.ReadFile(target); err != nil || string(got) != "hello" {
			t.Fatalf("fresh-ro.txt content = (%q, %v), want hello", got, err)
		}
		if runtime.GOOS != "windows" {
			if fi, err := os.Stat(target); err != nil || fi.Mode().Perm() != 0o444 {
				t.Errorf("fresh-ro.txt unix mode = (%o, %v), want 0444", fi.Mode().Perm(), err)
			}
		}

		if rop, pl := callWire(t, cli, br, fsOpSetAttr, 5, newWire().str(targetWP).u8(fsSetMode).u32(0o444).u64(0).u64(0).u32(0).u64(0).u32(0)); rop != fsOpSetAttr {
			t.Fatalf("setattr(0444) = (op=%#x pl=%x), want fsOpSetAttr", rop, pl)
		}
		if rop, pl := callWire(t, cli, br, fsOpWrite, 6, newWire().str(targetWP).u64(0).u8(0).data([]byte("late"))); rop != fsOpError {
			t.Fatalf("post-chmod write on 0444 = (op=%#x pl=%x), want fsOpError", rop, pl)
		} else if code, _ := decodeWireErr(pl); code != fsErrPerm {
			t.Errorf("post-chmod write on 0444 code = %d, want fsErrPerm", code)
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
			if rop, pl := call(fsOpRemove, uint32(10+i), newWire().str(dirWP+"/dst.txt").u8(kind)); rop != fsOpError {
				t.Errorf("remove kind=%d op = %#x, want fsOpError", kind, rop)
			} else if code, _ := decodeWireErr(pl); code != fsErrInval {
				t.Errorf("remove kind=%d code = %d, want fsErrInval", kind, code)
			}
		}
		if _, err := os.Stat(dst); err != nil {
			t.Fatalf("dst removed by invalid kind: %v", err)
		}
		if err := os.Mkdir(filepath.Join(dir, "empty"), 0o755); err != nil {
			t.Fatal(err)
		}
		if rop, pl := call(fsOpRemove, 13, newWire().str(dirWP+"/dst.txt").u8(fsRemoveFile)); rop != fsOpRemove {
			t.Fatalf("removeFile = (op=%#x pl=%x), want fsOpRemove", rop, pl)
		}
		if rop, pl := call(fsOpRemove, 14, newWire().str(dirWP+"/empty").u8(fsRemoveDir)); rop != fsOpRemove {
			t.Fatalf("removeDir = (op=%#x pl=%x), want fsOpRemove", rop, pl)
		}
		badMask := newWire().str(dirWP).u8(0x80).u32(0).u64(0).u64(0).u32(0).u64(0).u32(0)
		if rop, pl := call(fsOpSetAttr, 15, badMask); rop != fsOpError {
			t.Fatalf("setattr unknown mask op = %#x, want fsOpError", rop)
		} else if code, _ := decodeWireErr(pl); code != fsErrInval {
			t.Fatalf("setattr unknown mask code = %d, want fsErrInval", code)
		}
	})

	t.Run("invalid_write_durable_flag", func(t *testing.T) {
		t.Parallel()
		dir, dirWP, call := newStream(t)
		dst := filepath.Join(dir, "dst.txt")
		if err := os.WriteFile(dst, []byte("orig"), 0o644); err != nil {
			t.Fatal(err)
		}
		rop, pl := call(fsOpWrite, 15, newWire().str(dirWP+"/dst.txt").u64(0).u8(2).data([]byte("bad!")))
		if code, _ := decodeWireErr(pl); rop != fsOpError || code != fsErrInval {
			t.Fatalf("write durable=2 = (op=%#x code=%d), want fsErrInval", rop, code)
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
		req := newWire().str(dirWP + "/dst.txt").u8(fsSetSize | fsSetAtime).u32(0).u64(2).
			u64(uint64(oldTime.Unix())).u32(0).
			u64(0).u32(0)
		if rop, pl := call(fsOpSetAttr, 20, req); rop != fsOpSetAttr {
			t.Fatalf("setAttr(size+atime) op = %#x pl=%x, want fsOpSetAttr", rop, pl)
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

func TestSharedDialLeaderCancel(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	okPath := filepath.Join(dir, "ok.txt")
	if err := os.WriteFile(okPath, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	okWP := mustWirePath(t, okPath)
	synctest.Test(t, func(t *testing.T) {
		pl, stopSrv := startPipePeerServer(t, context.Background())
		defer stopSrv()

		slowDial := func(ctx context.Context, network, addr string) (net.Conn, error) {
			select {
			case <-time.After(200 * time.Millisecond):
			case <-ctx.Done():
				return nil, ctx.Err()
			}
			return pl.Dial(ctx, network, addr)
		}

		ft, _, cleanup := newTestTree(t, "", "box 127.0.0.1:9419\n", slowDial)
		defer cleanup()

		leaderErr := make(chan error, 1)
		go func() {
			shortCtx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
			defer cancel()
			_, err := ft.stat(shortCtx, "box", okWP)
			leaderErr <- err
		}()
		time.Sleep(10 * time.Millisecond)
		synctest.Wait()

		longCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		attr, err := ft.stat(longCtx, "box", okWP)
		if err != nil {
			t.Fatalf("follower stat: %v", err)
		}
		if attr.Size != 5 {
			t.Fatalf("follower stat size = %d, want 5", attr.Size)
		}
		if err := <-leaderErr; !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("leader stat err = %v, want context.DeadlineExceeded", err)
		}
	})
}

func TestBlackholeEvictRecovery(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	slowPath := filepath.Join(dir, "slow.txt")
	if err := os.WriteFile(slowPath, []byte("slow-data"), 0o644); err != nil {
		t.Fatal(err)
	}
	slowWP := mustWirePath(t, slowPath)

	synctest.Test(t, func(t *testing.T) {
		realH, stopReal := startTreePeerHandler(t)
		defer stopReal()
		var first atomic.Bool
		pl, stopSrv := startPipeServer(context.Background(), func(w *peer.Responder, r *peer.Request) {
			if first.CompareAndSwap(false, true) {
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

		var succeeded bool
		for range 5 {
			sctx, scancel := context.WithTimeout(context.Background(), 3*time.Second)
			a, err := ft.stat(sctx, "box", slowWP)
			scancel()
			if err == nil && a.Size == 9 {
				succeeded = true
				break
			}
		}
		if !succeeded {
			t.Fatal("repeated short-ctx stat never evicted blackholed conn")
		}
	})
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

func TestSingleFileCopyAndPushReader(t *testing.T) {
	t.Parallel()
	remoteDir := t.TempDir()
	remoteWP := mustWirePath(t, remoteDir)
	localDir := t.TempDir()

	if err := os.Mkdir(filepath.Join(remoteDir, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(remoteDir, "secret.txt"), []byte("old"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, _, rt := startPeerTree(t)
	localSrv := rpctest.NewServer(rpctest.LocalHandler(rt))
	defer localSrv.Close()
	lc := &peer.LocalClient{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return localSrv.Dial(ctx, "tcp", localSrv.Addr)
	}}

	bigData := bytes.Repeat([]byte("chunk-data-"), 70000)
	srcExec := filepath.Join(localDir, "tool.sh")
	if err := os.WriteFile(srcExec, bigData, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := Push(context.Background(), lc, srcExec, "box", remoteWP+"/sub", true); err != nil {
		t.Fatalf("Push(intoDir): %v", err)
	}
	dstRemote := filepath.Join(remoteDir, "sub", "tool.sh")
	if got, err := os.ReadFile(dstRemote); err != nil || !bytes.Equal(got, bigData) {
		t.Fatalf("remote tool.sh mismatch: err=%v len=%d want=%d", err, len(got), len(bigData))
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(dstRemote); err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("remote tool.sh mode = (%04o, %v), want 0755", fi.Mode().Perm(), err)
		}
	}

	pullDir := t.TempDir()
	if err := Pull(context.Background(), lc, "box", remoteWP+"/sub/tool.sh", pullDir); err != nil {
		t.Fatalf("Pull(dir): %v", err)
	}
	pulled := filepath.Join(pullDir, "tool.sh")
	if got, err := os.ReadFile(pulled); err != nil || !bytes.Equal(got, bigData) {
		t.Fatalf("pulled tool.sh mismatch: err=%v len=%d want=%d", err, len(got), len(bigData))
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(pulled); err != nil || fi.Mode().Perm() != 0o755 {
			t.Errorf("pulled tool.sh mode = (%04o, %v), want 0755", fi.Mode().Perm(), err)
		}

		srcWorld := filepath.Join(localDir, "world.sh")
		if err := os.WriteFile(srcWorld, []byte("w"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(srcWorld, 0o777); err != nil {
			t.Fatal(err)
		}
		probeExec := filepath.Join(localDir, "probe-umask.sh")
		if f, err := os.OpenFile(probeExec, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o777); err != nil {
			t.Fatal(err)
		} else {
			_ = f.Close()
		}
		wantExecMode := func() os.FileMode {
			fi, err := os.Stat(probeExec)
			if err != nil {
				t.Fatal(err)
			}
			return fi.Mode().Perm()
		}()
		if err := Push(context.Background(), lc, srcWorld, "box", remoteWP+"/world.sh", false); err != nil {
			t.Fatalf("Push(0777): %v", err)
		}
		if fi, err := os.Stat(filepath.Join(remoteDir, "world.sh")); err != nil || fi.Mode().Perm() != wantExecMode {
			t.Errorf("pushed 0777 mode = (%04o, %v), want %04o", fi.Mode().Perm(), err, wantExecMode)
		}
		remoteWorld := filepath.Join(remoteDir, "world.txt")
		if err := os.WriteFile(remoteWorld, []byte("w"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(remoteWorld, 0o666); err != nil {
			t.Fatal(err)
		}
		pulledWorld := filepath.Join(pullDir, "world.txt")
		if err := Pull(context.Background(), lc, "box", remoteWP+"/world.txt", pulledWorld); err != nil {
			t.Fatalf("Pull(0666): %v", err)
		}
		if fi, err := os.Stat(pulledWorld); err != nil || fi.Mode().Perm() != wantExecMode&^0o111 {
			t.Errorf("pulled 0666 mode = (%04o, %v), want %04o", fi.Mode().Perm(), err, wantExecMode&^0o111)
		}

		linkTarget := filepath.Join(remoteDir, "sub", "real.conf")
		if err := os.WriteFile(linkTarget, []byte("before"), 0o600); err != nil {
			t.Fatal(err)
		}
		fileLink := filepath.Join(remoteDir, "rc.link")
		if err := os.Symlink(filepath.Join("sub", "real.conf"), fileLink); err != nil {
			t.Fatal(err)
		}
		if err := PushReader(context.Background(), lc, strings.NewReader("after"), "box", remoteWP+"/rc.link"); err != nil {
			t.Fatalf("PushReader(file symlink): %v", err)
		}
		if fi, err := os.Lstat(fileLink); err != nil || fi.Mode()&os.ModeSymlink == 0 {
			t.Errorf("rc.link symlink replaced: mode=%v err=%v", fi.Mode(), err)
		}
		if got, err := os.ReadFile(linkTarget); err != nil || string(got) != "after" {
			t.Errorf("link target = (%q, %v), want after", got, err)
		}
		if fi, err := os.Stat(linkTarget); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("link target mode = (%04o, %v), want 0600", fi.Mode().Perm(), err)
		}
		dirLink := filepath.Join(remoteDir, "sub.link")
		if err := os.Symlink("sub", dirLink); err != nil {
			t.Fatal(err)
		}
		if err := Push(context.Background(), lc, srcWorld, "box", remoteWP+"/sub.link", true); err != nil {
			t.Fatalf("Push(dir symlink intoDir): %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(remoteDir, "sub", "world.sh")); err != nil || string(got) != "w" {
			t.Errorf("dir symlink push target = (%q, %v), want w", got, err)
		}

		dataRoot := filepath.Join(remoteDir, "data")
		if err := os.MkdirAll(filepath.Join(dataRoot, "proj"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.MkdirAll(filepath.Join(dataRoot, "shared"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(filepath.Join(dataRoot, "proj"), filepath.Join(remoteDir, "proj")); err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink("../shared/out.txt", filepath.Join(dataRoot, "proj", "out.link")); err != nil {
			t.Fatal(err)
		}
		if err := PushReader(context.Background(), lc, strings.NewReader("via-parent-link"), "box", remoteWP+"/proj/out.link"); err != nil {
			t.Fatalf("PushReader(parent symlink + relative dangling symlink): %v", err)
		}
		if got, err := os.ReadFile(filepath.Join(dataRoot, "shared", "out.txt")); err != nil || string(got) != "via-parent-link" {
			t.Errorf("data/shared/out.txt = (%q, %v), want via-parent-link", got, err)
		}
	}

	var out bytes.Buffer
	if err := PullWriter(context.Background(), lc, "box", remoteWP+"/secret.txt", &out); err != nil || out.String() != "old" {
		t.Fatalf("PullWriter = (%q, %v), want (old, nil)", out.String(), err)
	}

	if err := PushReader(context.Background(), lc, strings.NewReader("updated"), "box", remoteWP+"/secret.txt"); err != nil {
		t.Fatalf("PushReader overwrite: %v", err)
	}
	if got, err := os.ReadFile(filepath.Join(remoteDir, "secret.txt")); err != nil || string(got) != "updated" {
		t.Fatalf("secret.txt = (%q, %v), want updated", got, err)
	}
	if runtime.GOOS != "windows" {
		if fi, err := os.Stat(filepath.Join(remoteDir, "secret.txt")); err != nil || fi.Mode().Perm() != 0o600 {
			t.Errorf("secret.txt mode = (%04o, %v), want 0600", fi.Mode().Perm(), err)
		}
	}
	if err := PushReader(context.Background(), lc, strings.NewReader("x"), "box", remoteWP+"/sub"); err == nil {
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
		errCh <- PushReader(ctx, lc, r, "box", remoteWP+"/aborted.bin")
	}()
	<-r.started
	cancel()
	if err := <-errCh; !errors.Is(err, context.Canceled) {
		t.Fatalf("PushReader cancel err = %v, want context.Canceled", err)
	}
	if _, err := os.Stat(filepath.Join(remoteDir, "aborted.bin")); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("aborted.bin stat = %v, want ErrNotExist", err)
	}

	dropSrv := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		hc, err := w.AcceptStream(nil)
		if err == nil {
			_ = hc.Close()
		}
	})
	defer dropSrv.Close()
	dropLC := &peer.LocalClient{Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return dropSrv.Dial(ctx, "tcp", dropSrv.Addr)
	}}
	dropR := &blockingNoDeadlineReader{
		prefix:  nil,
		started: make(chan struct{}),
		release: make(chan struct{}),
	}
	defer close(dropR.release)
	if err := PushReader(context.Background(), dropLC, dropR, "box", remoteWP+"/dropped.bin"); err == nil || errors.Is(err, context.Canceled) {
		t.Errorf("PushReader on daemon stream drop = %v, want non-Canceled error", err)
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
	ft := NewTree(node, &gate, t.Logf)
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

func TestTreeDialsPeerWithoutSelfEntry(t *testing.T) {
	t.Parallel()

	srcDir := t.TempDir()
	srcFile := filepath.Join(srcDir, "hello.txt")
	if err := os.WriteFile(srcFile, []byte("from-outbound-only"), 0o644); err != nil {
		t.Fatal(err)
	}
	srcWP := mustWirePath(t, srcFile)

	h, stopPeer := startTreePeerHandler(t)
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
	ft := NewTree(node, &gate, t.Logf)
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
	if err := PullWriter(context.Background(), lc, "box", srcWP, &out); err != nil {
		t.Fatalf("PullWriter without self entry: %v", err)
	}
	if out.String() != "from-outbound-only" {
		t.Errorf("PullWriter = %q, want from-outbound-only", out.String())
	}
}

func TestPeerHome(t *testing.T) {
	home := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	} else {
		t.Setenv("HOME", home)
	}
	wantHome, ok := wirepath.OSPathToWire(filepath.Clean(home))
	if !ok {
		t.Fatalf("OSPathToWire(%q) failed", home)
	}

	_, _, rt := startPeerTree(t)
	localPl, stopLocal := startPipeServer(context.Background(), rpctest.LocalHandler(rt))
	t.Cleanup(stopLocal)
	lc := &peer.LocalClient{Dial: localPl.Dial}

	got, err := PeerHome(context.Background(), lc, "box")
	if err != nil || got != wantHome {
		t.Fatalf("PeerHome(box) = (%q, %v), want (%q, nil)", got, err, wantHome)
	}
	if gotSelf, err := PeerHome(context.Background(), lc, "self"); err != nil || gotSelf != wantHome {
		t.Fatalf("PeerHome(self) = (%q, %v), want (%q, nil)", gotSelf, err, wantHome)
	}
}
