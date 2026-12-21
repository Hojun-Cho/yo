//go:build linux && !android

package sys

import (
	"cmp"
	"errors"
	"fmt"
	"net/url"
	"os"
	"os/user"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

type LinuxSession struct {
	Username          string
	HomeDir           string
	RuntimeDir        string
	DBusAddr          string
	Wayland           string
	Display           string
	XAuthority        string
	XDGCurrentDesktop string
	XDGDataDirs       string
}

var linuxGUIEnvFields = [...]struct {
	key string
	dst func(*LinuxSession) *string
}{
	{"WAYLAND_DISPLAY", func(s *LinuxSession) *string { return &s.Wayland }},
	{"DISPLAY", func(s *LinuxSession) *string { return &s.Display }},
	{"XAUTHORITY", func(s *LinuxSession) *string { return &s.XAuthority }},
	{"DBUS_SESSION_BUS_ADDRESS", func(s *LinuxSession) *string { return &s.DBusAddr }},
	{"XDG_CURRENT_DESKTOP", func(s *LinuxSession) *string { return &s.XDGCurrentDesktop }},
	{"XDG_DATA_DIRS", func(s *LinuxSession) *string { return &s.XDGDataDirs }},
}

func linuxBaseSession() (*LinuxSession, error) {
	u, err := user.Current()
	if err != nil {
		return nil, err
	}
	uid := uint32(os.Geteuid())
	sess := &LinuxSession{
		Username: u.Username,
		HomeDir:  u.HomeDir,
	}
	runDir := os.Getenv("XDG_RUNTIME_DIR")
	validRun := filepath.IsAbs(runDir) && dirOwnedByUID(runDir, uid)
	if !validRun {
		runDir = fmt.Sprintf("/run/user/%d", uid)
		validRun = dirOwnedByUID(runDir, uid)
	}
	if validRun {
		sess.RuntimeDir = runDir
	}
	return sess, nil
}

func parseDBusUnixPath(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	for part := range strings.SplitSeq(addr, ";") {
		after, ok := strings.CutPrefix(strings.TrimSpace(part), "unix:")
		if !ok {
			continue
		}
		for kv := range strings.SplitSeq(after, ",") {
			if raw, ok := strings.CutPrefix(kv, "path="); ok && raw != "" {
				if p, err := url.PathUnescape(raw); err == nil && p != "" {
					return p
				}
			}
		}
	}
	return ""
}

func applyDefaultDBusAddr(sess *LinuxSession, uid uint32) {
	if sess.DBusAddr != "" {
		if p := parseDBusUnixPath(sess.DBusAddr); filepath.IsAbs(p) {
			if owner, _, ok := socketStat(p); !ok || owner != uid || !socketListening(p) {
				sess.DBusAddr = ""
			}
		}
	}
	if sess.DBusAddr != "" || sess.RuntimeDir == "" {
		return
	}
	busPath := filepath.Join(sess.RuntimeDir, "bus")
	if owner, _, ok := socketStat(busPath); ok && owner == uid && socketListening(busPath) {
		sess.DBusAddr = "unix:path=" + busPath
	}
}

func applyProcessGUIEnv(sess *LinuxSession) {
	for _, f := range linuxGUIEnvFields {
		p := f.dst(sess)
		if *p == "" {
			*p = strings.TrimSpace(os.Getenv(f.key))
		}
	}
}

func socketStat(path string) (uint32, time.Time, bool) {
	fi, err := os.Lstat(path)
	if err != nil || fi.Mode()&os.ModeSocket == 0 {
		return 0, time.Time{}, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, time.Time{}, false
	}
	return st.Uid, fi.ModTime(), true
}

func socketListening(path string) bool {
	if path == "" || len(path) >= len(unix.RawSockaddrUnix{}.Path) {
		return false
	}
	fd, err := unix.Socket(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, 0)
	if err != nil {
		return false
	}
	defer unix.Close(fd)
	for {
		err = unix.Connect(fd, &unix.SockaddrUnix{Name: path})
		if !errors.Is(err, unix.EINTR) {
			break
		}
	}
	return err == nil || errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINPROGRESS)
}

type guiSockCandidate struct {
	label string
	path  string
	mt    time.Time
}

func newestListeningSocket(cands []guiSockCandidate) string {
	slices.SortFunc(cands, func(a, b guiSockCandidate) int {
		if c := b.mt.Compare(a.mt); c != 0 {
			return c
		}
		return cmp.Compare(a.label, b.label)
	})
	for _, c := range cands {
		if socketListening(c.path) {
			return c.label
		}
	}
	return ""
}

func localX11DisplayNum(display string) (string, bool) {
	rest, ok := strings.CutPrefix(display, ":")
	if !ok {
		return "", false
	}
	num, _, _ := strings.Cut(rest, ".")
	if !isASCIIDigits(num) {
		return "", false
	}
	return num, true
}

func isASCIIDigits(s string) bool {
	if s == "" {
		return false
	}
	for i := range len(s) {
		if s[i] < '0' || s[i] > '9' {
			return false
		}
	}
	return true
}

func hasRegularFile(path string) bool {
	fi, err := os.Stat(path)
	return err == nil && fi.Mode().IsRegular()
}

// probeLinuxGUI validates preset display env vars and fills Wayland/X11 fields
// from active sockets owned by uid, preferring the newest socket ModTime.
func probeLinuxGUI(sess *LinuxSession, x11Dir string, uid uint32) {
	xauth := sess.XAuthority
	if xauth == "" && sess.HomeDir != "" {
		if p := filepath.Join(sess.HomeDir, ".Xauthority"); hasRegularFile(p) {
			xauth = p
		}
	}

	if sess.Wayland != "" {
		var p string
		if filepath.IsAbs(sess.Wayland) {
			p = sess.Wayland
		} else if sess.RuntimeDir != "" {
			p = filepath.Join(sess.RuntimeDir, sess.Wayland)
		}
		if owner, _, ok := socketStat(p); !ok || owner != uid || !socketListening(p) {
			sess.Wayland = ""
		}
	}
	if sess.Display != "" && x11Dir != "" {
		if num, ok := localX11DisplayNum(sess.Display); ok {
			p := filepath.Join(x11Dir, "X"+num)
			if owner, _, ok := socketStat(p); !ok || (owner != uid && (owner != 0 || xauth == "")) || !socketListening(p) {
				sess.Display = ""
			}
		}
	}

	if sess.Wayland == "" && sess.RuntimeDir != "" {
		if entries, err := os.ReadDir(sess.RuntimeDir); err == nil {
			var cands []guiSockCandidate
			for _, e := range entries {
				name := e.Name()
				if !strings.HasPrefix(name, "wayland-") || strings.HasSuffix(name, ".lock") {
					continue
				}
				p := filepath.Join(sess.RuntimeDir, name)
				owner, mt, ok := socketStat(p)
				if !ok || owner != uid {
					continue
				}
				cands = append(cands, guiSockCandidate{label: name, path: p, mt: mt})
			}
			sess.Wayland = newestListeningSocket(cands)
		}
	}
	if sess.Wayland == "" && sess.Display == "" && x11Dir != "" {
		if entries, err := os.ReadDir(x11Dir); err == nil {
			var cands []guiSockCandidate
			for _, e := range entries {
				num, ok := strings.CutPrefix(e.Name(), "X")
				if !ok || !isASCIIDigits(num) {
					continue
				}
				p := filepath.Join(x11Dir, e.Name())
				owner, mt, ok := socketStat(p)
				if !ok || (owner != uid && (owner != 0 || xauth == "")) {
					continue
				}
				cands = append(cands, guiSockCandidate{label: num, path: p, mt: mt})
			}
			if bestNum := newestListeningSocket(cands); bestNum != "" {
				sess.Display = ":" + bestNum
			}
		}
	}
	if sess.Display != "" && sess.XAuthority == "" {
		sess.XAuthority = xauth
	}
}

// LinuxGUISession returns the current user's active graphical session, if any.
func LinuxGUISession() (*LinuxSession, bool) {
	sess, err := linuxBaseSession()
	if err != nil {
		return nil, false
	}
	uid := uint32(os.Geteuid())
	applyProcessGUIEnv(sess)
	applyDefaultDBusAddr(sess, uid)
	probeLinuxGUI(sess, "/tmp/.X11-unix", uid)
	if sess.Wayland == "" && sess.Display == "" {
		return nil, false
	}
	return sess, true
}

func linuxSessionLang() string {
	if v := strings.TrimSpace(os.Getenv("LANG")); isUTF8Locale(v) {
		return v
	}
	for _, p := range []string{"/etc/locale.conf", "/etc/default/locale"} {
		b, err := os.ReadFile(p)
		if err != nil {
			continue
		}
		for _, line := range strings.Split(string(b), "\n") {
			line = strings.TrimSpace(line)
			if line == "" || strings.HasPrefix(line, "#") {
				continue
			}
			if val, ok := strings.CutPrefix(line, "LANG="); ok {
				val = strings.TrimSpace(val)
				if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
					val = val[1 : len(val)-1]
				}
				if isUTF8Locale(val) {
					return val
				}
			}
		}
	}
	return "C.UTF-8"
}

// LinuxSessionEnv builds a sanitized environment slice for sess.
func LinuxSessionEnv(sess *LinuxSession) []string {
	baseDirs := append(filepath.SplitList(os.Getenv("PATH")), "/usr/local/bin", "/usr/bin", "/bin", "/usr/local/sbin", "/usr/sbin", "/sbin")
	pathVal := BuildUserPath(
		sess.HomeDir,
		[]string{".local/bin", "go/bin", "bin"},
		baseDirs,
	)
	lang := linuxSessionLang()
	home := SanitizeEnvValue(sess.HomeDir)
	u := SanitizeEnvValue(sess.Username)
	env := []string{
		"PATH=" + pathVal,
		"HOME=" + home,
		"USER=" + u,
		"LOGNAME=" + u,
		"LANG=" + lang,
		"LC_CTYPE=" + lang,
	}
	if v := SanitizeEnvValue(sess.RuntimeDir); v != "" {
		env = append(env, "XDG_RUNTIME_DIR="+v)
	}
	for _, f := range linuxGUIEnvFields {
		if v := SanitizeEnvValue(*f.dst(sess)); v != "" {
			env = append(env, f.key+"="+v)
		}
	}
	return env
}

func parsePasswdShell(username string) string {
	b, err := os.ReadFile("/etc/passwd")
	if err != nil {
		return ""
	}
	prefix := username + ":"
	for line := range strings.SplitSeq(string(b), "\n") {
		if !strings.HasPrefix(line, prefix) {
			continue
		}
		parts := strings.Split(line, ":")
		if len(parts) >= 7 {
			if sh := strings.TrimSpace(parts[6]); sh != "" && !strings.HasSuffix(sh, "/nologin") && !strings.HasSuffix(sh, "/false") {
				return sh
			}
		}
	}
	return ""
}

// LinuxUserSession returns the current user's session details and login shell.
func LinuxUserSession() (*LinuxSession, string, error) {
	sess, err := linuxBaseSession()
	if err != nil {
		return nil, "", err
	}
	applyProcessGUIEnv(sess)
	applyDefaultDBusAddr(sess, uint32(os.Geteuid()))

	shell := parsePasswdShell(sess.Username)
	if shell == "" {
		shell = strings.TrimSpace(os.Getenv("SHELL"))
	}
	if shell == "" {
		if _, serr := os.Stat("/bin/bash"); serr == nil {
			shell = "/bin/bash"
		} else {
			shell = "/bin/sh"
		}
	}

	return sess, shell, nil
}

func isUTF8Locale(v string) bool {
	v = strings.TrimSpace(v)
	if v == "" || strings.HasPrefix(v, ".") || IsBareUTF8Locale(v) || strings.ContainsAny(v, "\x00\r\n") {
		return false
	}
	low := strings.ToLower(v)
	return strings.Contains(low, "utf-8") || strings.Contains(low, "utf8")
}

func dirOwnedByUID(dir string, uid uint32) bool {
	fi, err := os.Lstat(dir)
	if err != nil || !fi.IsDir() {
		return false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	return ok && st.Uid == uid
}
