//go:build windows

package fs

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func TestWindowsServeStreamErrorsAndPaths(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cli, br := startTreeStream(t)

	rop, pl := callWire(t, cli, br, fsOpStat, 1, newWire().str(mustWirePath(t, filepath.Join(dir, "missing.txt"))))
	if code, msg := decodeWireErr(pl); rop != fsOpError || code != fsErrNoEnt {
		t.Fatalf("stat missing = (op=%#x code=%d msg=%q), want fsErrNoEnt", rop, code, msg)
	}

	for i, bad := range []string{"../secret.txt", `..\..\escape`} {
		rop, pl := callWire(t, cli, br, fsOpStat, uint32(i+2), newWire().str(bad))
		if code, _ := decodeWireErr(pl); rop != fsOpError || code != fsErrInval {
			t.Errorf("stat %q = (op=%#x code=%d), want fsErrInval", bad, rop, code)
		}
	}
	ft, _, cleanup := newTestTree(t, "", "", nil)
	defer cleanup()
	stop := StartMount(ft, "", t.Logf)
	defer stop()
	if root, mounted := ft.MountRoot(); mounted || root != "" {
		t.Errorf("MountRoot() on windows = (%q, %v), want (\"\", false)", root, mounted)
	}
}

func TestWindowsOpenFSFileShareDelete(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	p := filepath.Join(dir, "share-delete.txt")
	if err := os.WriteFile(p, []byte("hello"), 0o644); err != nil {
		t.Fatal(err)
	}
	f, err := openFSFile(p, os.O_RDONLY, 0)
	if err != nil {
		t.Fatalf("openFSFile: %v", err)
	}
	defer f.Close()
	if err := os.Rename(p, filepath.Join(dir, "renamed.txt")); err != nil {
		t.Fatalf("Rename while open with FILE_SHARE_DELETE failed: %v", err)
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
	req := newWire().str(wp).u8(fsSetMtime).u32(0).u64(0).u64(0).u32(0).u64(uint64(wantM.Unix())).u32(uint32(wantM.Nanosecond()))
	if rop, pl := callWire(t, cli, br, fsOpSetAttr, 1, req); rop != fsOpSetAttr {
		t.Fatalf("fsOpSetAttr = (op=%#x pl=%q)", rop, pl)
	}
	fi, err := os.Stat(p)
	if err != nil {
		t.Fatal(err)
	}
	if !fi.ModTime().UTC().Equal(wantM) {
		t.Errorf("mtime = %v, want %v", fi.ModTime().UTC(), wantM)
	}

	for i, target := range []string{"/", dirWP} {
		if rop, pl := callWire(t, cli, br, fsOpStatFS, uint32(i+2), newWire().str(target)); rop != fsOpStatFS {
			t.Errorf("fsOpStatFS(%s) = (op=%#x pl=%q)", target, rop, pl)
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
	if rop, pl := callWire(t, cli, br, fsOpFsync, 4, newWire().str(roWP)); rop != fsOpFsync {
		t.Fatalf("fsOpFsync(ro) = (op=%#x pl=%q)", rop, pl)
	}
	rfi, err := os.Stat(ro)
	if err != nil {
		t.Fatal(err)
	}
	if rfi.Mode().Perm()&0o200 != 0 {
		t.Errorf("Fsync cleared read-only bit: mode=%o", rfi.Mode().Perm())
	}
}
