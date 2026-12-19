//go:build windows

package sys_test

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Hojun-Cho/yo/internal/sys"
)

func TestMergeEnvDriveVars(t *testing.T) {
	t.Parallel()
	base := []string{`=C:=C:\Users\a`, `=D:=D:\work`, `PATH=C:\bin`}
	got := sys.MergeEnv(base, []string{`=c:=C:\Users\b`, `path=C:\new`})
	want := []string{`=c:=C:\Users\b`, `=D:=D:\work`, `path=C:\new`}
	if !slices.Equal(got, want) {
		t.Errorf("MergeEnv = %v, want %v", got, want)
	}
}

func TestFixLongWinPath(t *testing.T) {
	t.Parallel()
	longAbs := `C:\` + strings.Repeat("a", 260)
	if got := sys.FixLongWinPath(longAbs); !strings.HasPrefix(got, `\\?\`) {
		t.Errorf("FixLongWinPath(long) = %q, want \\\\?\\ prefix", got)
	}
	if got := sys.FixLongWinPath(`C:\short`); got != `C:\short` {
		t.Errorf("FixLongWinPath(short) = %q", got)
	}
	longUNC := `\\server\share\` + strings.Repeat("a", 260)
	if got := sys.FixLongWinPath(longUNC); !strings.HasPrefix(got, `\\?\UNC\server\share\`) {
		t.Errorf("FixLongWinPath(longUNC) = %q, want \\\\?\\UNC\\ prefix", got)
	}
}

func TestListenUnixSocketInDir(t *testing.T) {
	t.Parallel()
	dir, err := os.MkdirTemp("", "ys")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })

	reg := filepath.Join(dir, "reg")
	if err := os.WriteFile(reg, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ln, err := sys.ListenUnixSocketInDir(dir, "reg"); !errors.Is(err, sys.ErrNotUnixSocket) {
		if ln != nil {
			_ = ln.Close()
		}
		t.Errorf("ListenUnixSocketInDir(regular) = %v, want ErrNotUnixSocket", err)
	}

	sockPath, ln, err := sys.ListenUnixSocketInDir(dir, "s.sock")
	if err != nil {
		t.Fatalf("ListenUnixSocketInDir: %v", err)
	}
	defer ln.Close()
	if fi, err := os.Lstat(sockPath); err != nil || fi.Mode()&os.ModeSocket == 0 {
		t.Errorf("Lstat(%s) = (%v, %v), want socket", sockPath, fi, err)
	}
}
