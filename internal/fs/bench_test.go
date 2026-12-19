package fs_test

import (
	"bufio"
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
)

func BenchmarkFSRead(b *testing.B) {
	dir := b.TempDir()
	data := bytes.Repeat([]byte("benchmark-data-line-0123456789\n"), 16<<10)
	filePath := filepath.Join(dir, "bench.bin")
	if err := os.WriteFile(filePath, data, 0o644); err != nil {
		b.Fatal(err)
	}
	wp := mustWirePath(b, filePath)
	benchReadPipe(b, wp)
}

func benchReadPipe(b *testing.B, wp string) {
	cliConn, _ := startTreeStream(b)
	br := bufio.NewReaderSize(cliConn, 64<<10)
	req := newWire().str(wp).u64(0).u32(128<<10).frame(wireOpRead, 1)
	b.ReportAllocs()
	b.SetBytes(128 << 10)
	b.ResetTimer()
	for b.Loop() {
		if _, err := cliConn.Write(req); err != nil {
			b.Fatal(err)
		}
		if _, _, _, err := readWireFrame(br); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkTarStream(b *testing.B) {
	src := b.TempDir()
	data := bytes.Repeat([]byte("tar-benchmark-payload\n"), 4096)
	if err := os.WriteFile(filepath.Join(src, "f.txt"), data, 0o644); err != nil {
		b.Fatal(err)
	}
	ft, _, cleanup := newTestTree(b, "", "", nil)
	b.Cleanup(cleanup)
	pl, stop := startTreePeerPipe(context.Background(), ft)
	b.Cleanup(stop)

	req := newWire().str(mustWirePath(b, src)).u8(wireTarFlagMode).frame(wireOpTarGet, 1)
	b.ReportAllocs()
	b.SetBytes(int64(len(data)))
	b.ResetTimer()
	for b.Loop() {
		cliConn, _, err := peer.OpenStream(context.Background(), pl.Dial, "tcp", "pipe", peer.OpFS, 0, nil, nil, 5*time.Second)
		if err != nil {
			b.Fatal(err)
		}
		if _, err := cliConn.Write(req); err != nil {
			b.Fatal(err)
		}
		if _, err := io.Copy(io.Discard, cliConn); err != nil {
			b.Fatal(err)
		}
		_ = cliConn.Close()
	}
}
