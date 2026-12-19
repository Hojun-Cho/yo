//go:build linux && !android

package sys

import (
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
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

func TestProbeLinuxGUI(t *testing.T) {
	t.Parallel()
	uid := uint32(os.Geteuid())

	runDir := t.TempDir()
	x11Dir := t.TempDir()
	homeDir := t.TempDir()

	if err := os.WriteFile(filepath.Join(runDir, "wayland-0"), []byte("not-a-socket"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(runDir, "wayland-0.lock"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	wlLn, err := net.Listen("unix", filepath.Join(runDir, "wayland-1"))
	if err != nil {
		t.Fatal(err)
	}
	defer wlLn.Close()

	sess := &LinuxSession{HomeDir: homeDir, RuntimeDir: runDir}
	probeLinuxGUI(sess, x11Dir, uid)
	if sess.Wayland != "wayland-1" || sess.Display != "" {
		t.Errorf("Wayland probe = (%q, %q), want (wayland-1, \"\")", sess.Wayland, sess.Display)
	}

	wrongUIDSess := &LinuxSession{HomeDir: homeDir, RuntimeDir: runDir}
	probeLinuxGUI(wrongUIDSess, x11Dir, uid+1)
	if wrongUIDSess.Wayland != "" || wrongUIDSess.Display != "" {
		t.Errorf("wrong UID probe = (%q, %q), want empty", wrongUIDSess.Wayland, wrongUIDSess.Display)
	}

	emptyRunDir := t.TempDir()
	x11Ln, err := net.Listen("unix", filepath.Join(x11Dir, "X0"))
	if err != nil {
		t.Fatal(err)
	}
	defer x11Ln.Close()
	xauth := filepath.Join(homeDir, ".Xauthority")
	if err := os.WriteFile(xauth, []byte("cookie"), 0o600); err != nil {
		t.Fatal(err)
	}

	xSess := &LinuxSession{HomeDir: homeDir, RuntimeDir: emptyRunDir}
	probeLinuxGUI(xSess, x11Dir, uid)
	if xSess.Wayland != "" || xSess.Display != ":0" || xSess.XAuthority != xauth {
		t.Errorf("X11 probe = (wayland=%q display=%q xauth=%q), want (\"\", :0, %q)", xSess.Wayland, xSess.Display, xSess.XAuthority, xauth)
	}

	presetAuth := filepath.Join(t.TempDir(), "xauth_custom")
	if err := os.WriteFile(presetAuth, []byte("cookie"), 0o600); err != nil {
		t.Fatal(err)
	}
	pSess := &LinuxSession{HomeDir: t.TempDir(), RuntimeDir: emptyRunDir, XAuthority: presetAuth}
	probeLinuxGUI(pSess, x11Dir, uid)
	if pSess.Display != ":0" || pSess.XAuthority != presetAuth {
		t.Errorf("preset XAuthority probe = (display=%q xauth=%q), want (:0, %q)", pSess.Display, pSess.XAuthority, presetAuth)
	}

	// Stale preset env values are cleared and fall back to live sockets.
	staleSess := &LinuxSession{HomeDir: homeDir, RuntimeDir: runDir, Wayland: "wayland-stale", Display: ":99"}
	probeLinuxGUI(staleSess, x11Dir, uid)
	if staleSess.Wayland != "wayland-1" || staleSess.Display != "" {
		t.Errorf("stale env fallback = (wayland=%q display=%q), want (wayland-1, \"\")", staleSess.Wayland, staleSess.Display)
	}

	// Multiple sockets pick the newest ModTime rather than alphabetical first.
	multiX11 := t.TempDir()
	xOld := filepath.Join(multiX11, "X145")
	xNew := filepath.Join(multiX11, "X57")
	lnOld, err := net.Listen("unix", xOld)
	if err != nil {
		t.Fatal(err)
	}
	defer lnOld.Close()
	lnNew, err := net.Listen("unix", xNew)
	if err != nil {
		t.Fatal(err)
	}
	defer lnNew.Close()
	tOld := time.Date(2026, 11, 25, 0, 0, 0, 0, time.UTC)
	tNew := time.Date(2026, 12, 5, 0, 0, 0, 0, time.UTC)
	if err := os.Chtimes(xOld, tOld, tOld); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(xNew, tNew, tNew); err != nil {
		t.Fatal(err)
	}
	newestSess := &LinuxSession{HomeDir: homeDir, RuntimeDir: emptyRunDir}
	probeLinuxGUI(newestSess, multiX11, uid)
	if newestSess.Display != ":57" {
		t.Errorf("newest X11 socket = %q, want :57", newestSess.Display)
	}

	makeDeadSock := func(p string) {
		t.Helper()
		ln, err := net.Listen("unix", p)
		if err != nil {
			t.Fatal(err)
		}
		ln.(*net.UnixListener).SetUnlinkOnClose(false)
		_ = ln.Close()
	}

	// Dead X11 and Wayland sockets are skipped, and dead presets are cleared.
	deadRun := t.TempDir()
	deadX11 := t.TempDir()
	makeDeadSock(filepath.Join(deadRun, "wayland-0"))
	makeDeadSock(filepath.Join(deadRun, "bus"))
	makeDeadSock(filepath.Join(deadX11, "X57"))

	deadSess := &LinuxSession{HomeDir: homeDir, RuntimeDir: deadRun, Wayland: "wayland-0", Display: ":57"}
	applyDefaultDBusAddr(deadSess, uid)
	probeLinuxGUI(deadSess, deadX11, uid)
	if deadSess.Wayland != "" || deadSess.Display != "" || deadSess.DBusAddr != "" {
		t.Errorf("dead sockets selected = (wayland=%q display=%q dbus=%q), want all empty",
			deadSess.Wayland, deadSess.Display, deadSess.DBusAddr)
	}

	// A newer dead X11 socket must not shadow an older live X11 socket.
	mixX11 := t.TempDir()
	liveX0 := filepath.Join(mixX11, "X0")
	deadX57 := filepath.Join(mixX11, "X57")
	liveLn, err := net.Listen("unix", liveX0)
	if err != nil {
		t.Fatal(err)
	}
	defer liveLn.Close()
	makeDeadSock(deadX57)
	if err := os.Chtimes(liveX0, tOld, tOld); err != nil {
		t.Fatal(err)
	}
	if err := os.Chtimes(deadX57, tNew, tNew); err != nil {
		t.Fatal(err)
	}
	mixSess := &LinuxSession{HomeDir: homeDir, RuntimeDir: emptyRunDir}
	probeLinuxGUI(mixSess, mixX11, uid)
	if mixSess.Display != ":0" {
		t.Errorf("mixed live/dead X11 = %q, want :0", mixSess.Display)
	}

	// A live D-Bus session socket is accepted, and a stale preset D-Bus path falls back to it.
	liveRun := t.TempDir()
	busLn, err := net.Listen("unix", filepath.Join(liveRun, "bus"))
	if err != nil {
		t.Fatal(err)
	}
	defer busLn.Close()
	dbusSess := &LinuxSession{HomeDir: homeDir, RuntimeDir: liveRun}
	applyDefaultDBusAddr(dbusSess, uid)
	wantBus := "unix:path=" + filepath.Join(liveRun, "bus")
	if dbusSess.DBusAddr != wantBus {
		t.Errorf("live D-Bus = %q, want %q", dbusSess.DBusAddr, wantBus)
	}
	staleBusSess := &LinuxSession{
		HomeDir:    homeDir,
		RuntimeDir: liveRun,
		DBusAddr:   "unix:path=" + filepath.Join(deadRun, "bus"),
	}
	applyDefaultDBusAddr(staleBusSess, uid)
	if staleBusSess.DBusAddr != wantBus {
		t.Errorf("stale preset D-Bus fallback = %q, want %q", staleBusSess.DBusAddr, wantBus)
	}
}
