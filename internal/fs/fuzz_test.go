package fs_test

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/peer"
)

func FuzzFSWireFrames(f *testing.F) {
	dir := f.TempDir()
	if err := os.Chmod(dir, 0o555); err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() { _ = os.Chmod(dir, 0o755) })
	dirWP := mustWirePath(f, dir)

	f.Add(newWire().str(dirWP).frame(wireOpStat, 1))
	f.Add(newWire().str(dirWP).frame(wireOpReadDir, 2))
	f.Add(newWire().str(dirWP+"/x").u64(0).u32(64).frame(wireOpRead, 3))
	f.Add(newWire().u32(1).frame(wireOpReadDirNext, 4))
	f.Add(newWire().u32(1).frame(wireOpCloseHandle, 5))
	f.Add([]byte{0xff, 0xff, 0xff, 0xff, wireOpStat, 0, 0, 0, 1})

	gate := &peer.StreamGate{}
	ft := fs.NewTree(nil, gate, func(string, ...any) {})
	f.Cleanup(func() {
		gate.Close()
		ft.Close()
	})
	pl, stop := startTreePeerPipe(context.Background(), ft)
	f.Cleanup(stop)

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 64<<10 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cli, _, err := peer.OpenStream(ctx, pl.Dial, "tcp", "pipe", peer.OpFS, 0, nil, nil, 2*time.Second)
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
			_, _ = cli.Write(raw)
			_ = cli.Close()
		}()
		wg.Wait()
	})
}

func FuzzTarExtract(f *testing.F) {
	var ok bytes.Buffer
	_ = writeTarFile(&ok, "a.txt", bytes.NewReader([]byte("hi")), 2, 0o644, time.Unix(1700000000, 0))
	f.Add(ok.Bytes())
	f.Add([]byte("not a tar archive"))
	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		parent := t.TempDir()
		dst := filepath.Join(parent, "dst")
		if err := os.Mkdir(dst, 0o755); err != nil {
			t.Fatal(err)
		}
		_ = pullTarBytes(data, "/a.txt", dst, fs.CopyOptions{Recursive: true, IntoDir: true})
		ents, err := os.ReadDir(parent)
		if err != nil {
			t.Fatal(err)
		}
		if len(ents) != 1 || ents[0].Name() != "dst" {
			t.Fatalf("Pull escaped dst: parent entries = %v", ents)
		}
	})
}

func FuzzTarSkipManifest(f *testing.F) {
	valid := []byte(newWire().u32(1).str("a/b.txt").u64(123).u64(1700000000)[wireHdrLen:])
	f.Add(valid)
	f.Add([]byte{0, 0, 0, 1, 0, 2, '.', '.'})

	dir := f.TempDir()
	fp := filepath.Join(dir, "f.txt")
	if err := os.WriteFile(fp, []byte("x"), 0o644); err != nil {
		f.Fatal(err)
	}
	fWP := mustWirePath(f, fp)

	gate := &peer.StreamGate{}
	ft := fs.NewTree(nil, gate, func(string, ...any) {})
	f.Cleanup(func() {
		gate.Close()
		ft.Close()
	})
	pl, stop := startTreePeerPipe(context.Background(), ft)
	f.Cleanup(stop)

	f.Fuzz(func(t *testing.T, data []byte) {
		if len(data) > 64<<10 {
			return
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		cli, _, err := peer.OpenStream(ctx, pl.Dial, "tcp", "pipe", peer.OpFS, 0, nil, nil, 2*time.Second)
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
			req := append(newWire().str(fWP).u8(wireTarFlagHaveManifest), data...).frame(wireOpTarGet, 1)
			_, _ = cli.Write(req)
			_ = cli.Close()
		}()
		wg.Wait()
	})
}
