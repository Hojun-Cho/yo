//go:build linux && !android

package sys

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

func TestLinuxSessionEnvSanitizes(t *testing.T) {
	t.Parallel()
	home := t.TempDir()
	env := LinuxSessionEnv(&LinuxSession{
		Username:   "u\nfake",
		HomeDir:    home,
		RuntimeDir: "/run/user/1000\r\nEVIL=1",
		DBusAddr:   "unix:path=/run/user/1000/bus\n",
		Wayland:    "wayland-0\r",
		Display:    ":0\n",
		XAuthority: "/tmp/xauth\r\n",
	})
	var gotPath string
	for _, kv := range env {
		if strings.ContainsAny(kv, "\r\n\x00") {
			t.Errorf("unsanitized env entry %q", kv)
		}
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			gotPath = v
		}
	}
	parts := strings.Split(gotPath, ":")
	if want := filepath.Join(home, ".local", "bin"); !slices.Contains(parts, want) {
		t.Errorf("PATH missing %q: %q", want, gotPath)
	}
}
