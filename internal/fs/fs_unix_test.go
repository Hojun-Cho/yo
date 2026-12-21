//go:build !windows

package fs

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
)

func TestUnixFIFOReadNonBlocking(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	fifo := filepath.Join(dir, "pipe")
	if err := syscall.Mkfifo(fifo, 0o644); err != nil {
		t.Fatalf("Mkfifo: %v", err)
	}
	cli, br := startTreeStream(t)
	rop, pl := callWire(t, cli, br, fsOpRead, 1, newWire().str(mustWirePath(t, fifo)).u64(0).u32(64))
	if code, _ := decodeWireErr(pl); rop != fsOpError || code != fsErrPerm {
		t.Fatalf("FIFO read = (op=%#x code=%d), want fsErrPerm", rop, code)
	}
}

func TestUnixCreateDanglingSymlinkRejected(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	dangle := filepath.Join(dir, "dangle")
	if err := os.Symlink(filepath.Join(dir, "missing-target"), dangle); err != nil {
		t.Fatal(err)
	}
	cli, br := startTreeStream(t)
	rop, pl := callWire(t, cli, br, fsOpCreate, 1, newWire().str(mustWirePath(t, dangle)).u32(0o644).u8(fsCreateExcl))
	if code, _ := decodeWireErr(pl); rop != fsOpError || code != fsErrExist {
		t.Fatalf("excl create over dangling symlink = (op=%#x code=%d), want fsErrExist", rop, code)
	}
}

func TestUnixParentSymlinkIntoHiddenRejected(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	devLink := filepath.Join(dir, "devlink")
	if err := os.Symlink("/dev", devLink); err != nil {
		t.Fatal(err)
	}
	cli, br := startTreeStream(t)
	target := mustWirePath(t, filepath.Join(devLink, "yo-should-not-create"))

	if rop, pl := callWire(t, cli, br, fsOpCreate, 1, newWire().str(target).u32(0o644).u8(fsCreateExcl)); rop != fsOpError {
		t.Errorf("Create via /dev symlink = %#x, want fsOpError", rop)
	} else if code, _ := decodeWireErr(pl); code != fsErrNoEnt && code != fsErrPerm {
		t.Errorf("Create via /dev symlink code = %d, want NoEnt or Perm", code)
	}
	if rop, pl := callWire(t, cli, br, fsOpMkdir, 2, newWire().str(target).u32(0o755)); rop != fsOpError {
		t.Errorf("Mkdir via /dev symlink = %#x, want fsOpError", rop)
	} else if code, _ := decodeWireErr(pl); code != fsErrNoEnt && code != fsErrPerm {
		t.Errorf("Mkdir via /dev symlink code = %d, want NoEnt or Perm", code)
	}
	if rop, pl := callWire(t, cli, br, fsOpSymlink, 3, newWire().str(target).str("x")); rop != fsOpError {
		t.Errorf("Symlink via /dev symlink = %#x, want fsOpError", rop)
	} else if code, _ := decodeWireErr(pl); code != fsErrNoEnt && code != fsErrPerm {
		t.Errorf("Symlink via /dev symlink code = %d, want NoEnt or Perm", code)
	}

	// Raw stdin push via /dev parent symlink must also be rejected before OpenRoot.
	_, _, rt := startPeerTree(t)
	localPl, stopLocal := startPipeServer(context.Background(), rpctest.LocalHandler(rt))
	defer stopLocal()
	lc := &peer.LocalClient{Dial: localPl.Dial}
	if err := PushReader(context.Background(), lc, strings.NewReader("nope"), "box", target); err == nil {
		t.Error("PushReader via /dev symlink succeeded, want error")
	}
}

func TestUnixCreateDanglingSymlinkIntoHiddenRejected(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	cli, br := startTreeStream(t)
	if err := os.Symlink("/n/other/tmp", filepath.Join(dir, "d")); err != nil {
		t.Fatal(err)
	}
	for i, dst := range []string{"/n/other/tmp/probe", "/dev/yo-dangling-probe", "d/../tmp/probe"} {
		link := filepath.Join(dir, "dangling-"+string(rune('a'+i)))
		if err := os.Symlink(dst, link); err != nil {
			t.Fatal(err)
		}
		rop, pl := callWire(t, cli, br, fsOpCreate, uint32(i+1), newWire().str(mustWirePath(t, link)).u32(0o644).u8(0))
		if code, _ := decodeWireErr(pl); rop != fsOpError || code != fsErrNoEnt {
			t.Errorf("Create over dangling symlink to %q = (op=%#x code=%d), want fsErrNoEnt", dst, rop, code)
		}
	}
}
