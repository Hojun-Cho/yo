package sys_test

import (
	"net/netip"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Hojun-Cho/yo/internal/sys"
)

func TestLocalIPMatchesTarget(t *testing.T) {
	t.Parallel()
	prefixes := []netip.Prefix{
		netip.MustParsePrefix("192.168.1.10/24"),
		netip.MustParsePrefix("fd00::10/64"),
	}

	for _, tc := range []struct {
		name string
		lip  string
		dst  string
		want bool
	}{
		{"other_to_lan", "100.64.0.10", "192.168.1.2", false},
		{"lan_to_other", "192.168.1.10", "100.64.0.2", false},
		{"unassigned", "192.168.1.11", "192.168.1.25", false},
		{"lan_same_subnet", "192.168.1.10", "192.168.1.25", true},
		{"lan_other_subnet", "192.168.1.10", "192.168.2.25", false},
		{"v6_same_prefix", "fd00::10", "fd00::2", true},
		{"v6_other_prefix", "fd00::10", "fd01::2", false},
		{"loopback_match", "127.0.0.1", "127.0.0.2", true},
		{"loopback_to_lan", "127.0.0.1", "192.168.1.2", false},
		{"af_mismatch", "192.168.1.10", "fd00::1", false},
		{"unspec", "0.0.0.0", "100.64.0.1", false},
	} {
		lip := netip.MustParseAddr(tc.lip)
		dst := netip.MustParseAddr(tc.dst)
		if got := sys.IPMatchesPrefix(lip, dst, prefixes); got != tc.want {
			t.Errorf("%s: IPMatchesPrefix(%s, %s) = %v, want %v", tc.name, tc.lip, tc.dst, got, tc.want)
		}
	}
}

func TestIsBareUTF8Locale(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in   string
		want bool
	}{
		{"UTF-8", true},
		{"utf-8", true},
		{" UTF8 ", true},
		{"en_US.UTF-8", false},
		{"C.UTF-8", false},
		{"", false},
	} {
		if got := sys.IsBareUTF8Locale(tc.in); got != tc.want {
			t.Errorf("IsBareUTF8Locale(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
}

func TestWithFileLock(t *testing.T) {
	t.Parallel()
	lockPath := filepath.Join(t.TempDir(), "sub", ".test.lock")
	var active atomic.Int32
	var overlap atomic.Bool
	var wg sync.WaitGroup
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range 10 {
				if err := sys.WithFileLock(lockPath, func() error {
					if active.Add(1) > 1 {
						overlap.Store(true)
					}
					active.Add(-1)
					return nil
				}); err != nil {
					t.Errorf("WithFileLock: %v", err)
				}
			}
		}()
	}
	wg.Wait()
	if overlap.Load() {
		t.Error("WithFileLock allowed overlapping critical sections")
	}
}

func TestExpandHome(t *testing.T) {
	home := t.TempDir()
	if runtime.GOOS == "windows" {
		t.Setenv("USERPROFILE", home)
	} else {
		t.Setenv("HOME", home)
	}

	winBackslashWant := `~\sub\file`
	if runtime.GOOS == "windows" {
		winBackslashWant = filepath.Join(home, "sub", "file")
	}
	for _, tc := range []struct {
		in   string
		want string
	}{
		{"", ""},
		{"~", home},
		{"~/", home},
		{"~/a/b", filepath.Join(home, "a", "b")},
		{`~\sub\file`, winBackslashWant},
		{"~other/a", "~other/a"},
		{"/abs/path", "/abs/path"},
		{"rel/path", "rel/path"},
	} {
		if got := sys.ExpandHome(tc.in); got != tc.want {
			t.Errorf("ExpandHome(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestUserHomeDir(t *testing.T) {
	home := t.TempDir()
	envVar := "HOME"
	if runtime.GOOS == "windows" {
		envVar = "USERPROFILE"
	}
	t.Setenv(envVar, home+string(filepath.Separator))
	if got := sys.UserHomeDir(); got != filepath.Clean(home) {
		t.Errorf("UserHomeDir(abs) = %q, want %q", got, filepath.Clean(home))
	}

	t.Setenv(envVar, "relative/home")
	if got := sys.UserHomeDir(); got != "" && !filepath.IsAbs(got) {
		t.Errorf("UserHomeDir(relative) = %q, want absolute or empty", got)
	}
}
