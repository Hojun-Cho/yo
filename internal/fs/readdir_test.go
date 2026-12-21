package fs

import (
	"context"
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestFSReadDirKeysetPagination(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	want := []string{"a.txt", "b.txt", "c.txt", "d.txt"}
	for _, name := range want {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(name), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	dirWP := mustWirePath(t, dir)

	ft, _, _ := startPeerTree(t)
	ents, err := ft.fsReadDir(context.Background(), "box", dirWP)
	if err != nil {
		t.Fatalf("fsReadDir: %v", err)
	}
	got := make([]string, len(ents))
	for i, e := range ents {
		got[i] = e.name
	}
	if !slices.Equal(got, want) {
		t.Fatalf("fsReadDir = %v, want %v", got, want)
	}

	if err := os.Remove(filepath.Join(dir, "a.txt")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "aa.txt"), []byte("new"), 0o644); err != nil {
		t.Fatal(err)
	}
	cli, br := startTreeStream(t)
	rop, pl := callWire(t, cli, br, fsOpReadDir, 1, newWire().str(dirWP).str("b.txt"))
	if rop != fsOpReadDir {
		t.Fatalf("readdir('b.txt') = op %#x", rop)
	}
	d := fsDec{b: pl}
	cnt := d.u32()
	names := make([]string, 0, cnt)
	for range cnt {
		names = append(names, d.str())
		_ = d.attr()
	}
	more := d.u8()
	if d.err != nil || len(d.b) != 0 || more != 0 || !slices.Equal(names, []string{"c.txt", "d.txt"}) {
		t.Fatalf("readdir('b.txt') = (%v, more=%d, err=%v), want ([c.txt d.txt], 0, nil)", names, more, d.err)
	}
}
