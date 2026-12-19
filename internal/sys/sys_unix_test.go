//go:build !windows

package sys_test

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Hojun-Cho/yo/internal/sys"
)

func TestBuildUserPathAndLookPathInEnv(t *testing.T) {
	t.Parallel()
	dir := t.TempDir()
	binDir := filepath.Join(dir, ".local", "bin")
	if err := os.MkdirAll(binDir, 0o755); err != nil {
		t.Fatal(err)
	}
	exeName := "yoprobe"
	exePath := filepath.Join(binDir, exeName)
	if err := os.WriteFile(exePath, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	userPath := sys.BuildUserPath(dir, []string{".local/bin"}, []string{"/usr/bin"})
	if !strings.Contains(userPath, binDir) {
		t.Errorf("BuildUserPath(%q) = %q, want %q", dir, userPath, binDir)
	}
	if got := sys.LookPathInEnv(exeName, []string{"PATH=/nonexistent", "PATH=" + userPath}); got != exePath {
		t.Errorf("LookPathInEnv(%q) = %q, want %q", exeName, got, exePath)
	}
	if got := sys.LookPathInEnv("yo-missing-tool", []string{"PATH=" + userPath}); got != "" {
		t.Errorf("LookPathInEnv(missing) = %q, want empty", got)
	}
}

func TestCheckDirOwned(t *testing.T) {
	t.Parallel()
	uid := os.Getuid()
	dir := t.TempDir()
	if err := os.Chmod(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := sys.CheckDirOwned(dir, uid); err != nil {
		t.Fatalf("CheckDirOwned(tempDir, %d) = %v, want nil", uid, err)
	}
	if err := sys.CheckDirOwned(dir, uid+1); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Errorf("CheckDirOwned(wrong uid) = %v, want ownership error", err)
	}
	missing := filepath.Join(dir, "missing")
	if err := sys.CheckDirOwned(missing, uid); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("CheckDirOwned(missing) = %v, want os.ErrNotExist", err)
	}
	if _, err := os.Lstat(missing); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("CheckDirOwned created missing dir: stat = %v", err)
	}
	link := filepath.Join(t.TempDir(), "link")
	if err := os.Symlink(dir, link); err != nil {
		t.Fatal(err)
	}
	if err := sys.CheckDirOwned(link, uid); err == nil {
		t.Error("CheckDirOwned(symlink) = nil, want error")
	}
	file := filepath.Join(dir, "file")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := sys.CheckDirOwned(file, uid); err == nil {
		t.Error("CheckDirOwned(regular file) = nil, want error")
	}
}
