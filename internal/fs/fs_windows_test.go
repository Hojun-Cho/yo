//go:build windows

package fs_test

import (
	"bufio"
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func TestWindowsServeStreamErrorsAndPaths(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cli, br := startTreeStream(t)

	rop, pl := callWire(t, cli, br, wireOpStat, 1, newWire().str(mustWirePath(t, filepath.Join(dir, "missing.txt"))))
	if code, msg := decodeWireErr(pl); rop != wireOpError || code != wireErrNoEnt {
		t.Fatalf("stat missing = (op=%#x code=%d msg=%q), want wireErrNoEnt", rop, code, msg)
	}

	for i, bad := range []string{"../secret.txt", `..\..\escape`} {
		rop, pl := callWire(t, cli, br, wireOpStat, uint32(i+2), newWire().str(bad))
		if code, _ := decodeWireErr(pl); rop != wireOpError || code != wireErrInval {
			t.Errorf("stat %q = (op=%#x code=%d), want wireErrInval", bad, rop, code)
		}
	}
	if _, _, err := fs.ResolveSelfExportPath("/", true); !errors.Is(err, fs.ErrNotExported) {
		t.Errorf("ResolveSelfExportPath(/, true) on windows = %v, want ErrNotExported", err)
	}
	ft, _, cleanup := newTestTree(t, "", "", nil)
	defer cleanup()
	stop := fs.StartMount(ft, "", t.Logf)
	defer stop()
	if root, mounted := ft.MountRoot(); mounted || root != "" {
		t.Errorf("MountRoot() on windows = (%q, %v), want (\"\", false)", root, mounted)
	}
}

func TestWindowsOpenFSFileShareDelete(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "share-delete.txt")
	if err := os.WriteFile(p, bytes.Repeat([]byte("hello"), 64<<10), 0o644); err != nil {
		t.Fatal(err)
	}
	dst := filepath.Join(dir, "renamed.txt")
	var (
		once      sync.Once
		renameErr error
	)
	rt := &peer.Router{}
	rt.Handle(peer.OpCP, peer.RouteLocal, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
		hc, err := w.AcceptStream(nil)
		if err != nil {
			return
		}
		defer hc.Close()
		br := bufio.NewReader(hc)
		for {
			op, _, _, err := readWireFrame(br)
			if err != nil {
				return
			}
			if op == wireCPData {
				once.Do(func() { renameErr = os.Rename(p, dst) })
			}
			if op == wireCPDone {
				_ = writeCPStatus(hc, peer.StatusOK, "")
				return
			}
		}
	})
	pl, stop := startPipeServer(context.Background(), rpctest.LocalHandler(rt))
	defer stop()
	lc := &peer.LocalClient{Dial: pl.Dial}
	if err := fs.Push(context.Background(), lc, []string{p}, "box", "/share-delete.txt", fs.CopyOptions{}); err != nil {
		t.Fatalf("Push: %v", err)
	}
	if renameErr != nil {
		t.Fatalf("Rename while open with FILE_SHARE_DELETE failed: %v", renameErr)
	}
}

func TestWindowsChtimesStatFSAndReadOnlyFsync(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cli, br := startTreeStream(t)

	p := filepath.Join(dir, "time.txt")
	if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	wp, ok := wirepath.WinOSToWire(p)
	if !ok {
		t.Fatalf("WinOSToWire(%q) = false", p)
	}
	dirWP, ok := wirepath.WinOSToWire(dir)
	if !ok {
		t.Fatalf("WinOSToWire(%q) = false", dir)
	}

	wantM := time.Date(2025, 2, 3, 4, 5, 6, 0, time.UTC)
	req := newWire().str(wp).u8(wireSetMtime).u32(0).u64(0).u64(0).u32(0).u64(uint64(wantM.Unix())).u32(uint32(wantM.Nanosecond()))
	if rop, pl := callWire(t, cli, br, wireOpSetAttr, 1, req); rop != wireOpSetAttr {
		t.Fatalf("wireOpSetAttr = (op=%#x pl=%q)", rop, pl)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().UTC().Equal(wantM) {
		t.Errorf("mtime = %v, want %v", fi.ModTime().UTC(), wantM)
	}

	for i, target := range []string{"/", dirWP} {
		if rop, pl := callWire(t, cli, br, wireOpStatFS, uint32(i+2), newWire().str(target)); rop != wireOpStatFS {
			t.Errorf("wireOpStatFS(%s) = (op=%#x pl=%q)", target, rop, pl)
		}
	}

	ro := filepath.Join(dir, "ro.txt")
	if err := os.WriteFile(ro, []byte("readonly"), 0o444); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(ro, 0o644) })
	roWP, ok := wirepath.WinOSToWire(ro)
	if !ok {
		t.Fatalf("WinOSToWire(%q) = false", ro)
	}
	if rop, pl := callWire(t, cli, br, wireOpFsync, 4, newWire().str(roWP)); rop != wireOpFsync {
		t.Fatalf("wireOpFsync(ro) = (op=%#x pl=%q)", rop, pl)
	}
	rfi, err := os.Stat(ro)
	if err != nil {
		t.Fatal(err)
	}
	if rfi.Mode().Perm()&0o200 != 0 {
		t.Errorf("Fsync cleared read-only bit: mode=%o", rfi.Mode().Perm())
	}
}
