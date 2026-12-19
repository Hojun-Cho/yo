package main

import (
	"bytes"
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func newPipeLocalClient(t *testing.T, h func(*peer.Responder, *peer.Request)) *peer.LocalClient {
	t.Helper()
	ln := rpctest.NewPipeListener()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = peer.ServeListener(ctx, ln, h, 5*time.Second)
	}()
	lc := &peer.LocalClient{Dial: ln.Dial}
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		<-done
	})
	return lc
}

func assertUsageExit(t *testing.T, err error, label string) {
	t.Helper()
	if err == nil {
		t.Errorf("%s: succeeded, want exit code 2", label)
		return
	}
	if ee, ok := errors.AsType[cliExitError](err); !ok || ee.Code != 2 {
		t.Errorf("%s: err = %#v, want exit code 2", label, err)
	}
}

func TestCLIExitDecision(t *testing.T) {
	t.Parallel()
	stdoutEPIPE := &os.PathError{Op: "write", Path: os.Stdout.Name(), Err: syscall.EPIPE}
	for _, tc := range []struct {
		name        string
		err         error
		code        int
		out, errOut string
	}{
		{"nil", nil, 0, "", ""},
		{"help", flag.ErrHelp, 0, "usage: yo x\n", ""},
		{"stdout_epipe", stdoutEPIPE, 0, "", ""},
		{"exit_141_epipe", cliExitError{Code: 141, Err: stdoutEPIPE}, 141, "", ""},
		{"usage_error", cliExitError{Code: 2, Err: errors.New("usage: yo x")}, 2, "", "usage: yo x\n"},
		{"exit_prefixed", cliExitError{Code: 3, Err: errors.New("boom")}, 3, "", "yo: boom\n"},
		{"exit_bare", cliExitError{Code: 1}, 1, "", ""},
		{"canceled", context.Canceled, 130, "", ""},
		{"canceled_wrapped", fmt.Errorf("dial: %w", context.Canceled), 130, "", ""},
		{"canceled_cli_exit", cliExitError{Code: 1, Err: context.Canceled}, 130, "", ""},
		{"canceled_usage_exit", cliExitError{Code: 2, Err: context.Canceled}, 2, "", "yo: context canceled\n"},
		{"input_error", proto.InputError{Msg: "bad"}, 2, "", "yo: bad\n"},
		{"plain", errors.New("boom"), 1, "", "yo: boom\n"},
	} {
		code, out, errOut := cliExitDecision("yo", "x", "usage: yo x", tc.err)
		if code != tc.code || out != tc.out || errOut != tc.errOut {
			t.Errorf("%s: got (%d, %q, %q), want (%d, %q, %q)", tc.name, code, out, errOut, tc.code, tc.out, tc.errOut)
		}
	}
}

func TestParseRemoteArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name           string
		args           []string
		wantPeer       string
		wantSess       string
		wantRequireCwd bool
		wantCmd        []string
	}{
		{name: "plain_shell", args: []string{"box"}, wantPeer: "box"},
		{name: "self_shell", args: []string{"self"}, wantPeer: "self"},
		{name: "require_cwd_shell", args: []string{"-C", "box"}, wantPeer: "box", wantRequireCwd: true},
		{name: "require_cwd_session_cmd", args: []string{"-C", "-s", "build", "box", "pwd"}, wantPeer: "box", wantSess: "build", wantRequireCwd: true, wantCmd: []string{"pwd"}},
		{name: "plain_cmd", args: []string{"box", "ls", "-l"}, wantPeer: "box", wantCmd: []string{"ls", "-l"}},
		{name: "session_cmd", args: []string{"-s", "build", "box", "make", "-j8", "-k"}, wantPeer: "box", wantSess: "build", wantCmd: []string{"make", "-j8", "-k"}},
		{name: "equals_sname", args: []string{"-s=work", "box"}, wantPeer: "box", wantSess: "work"},
		{name: "post_pos_flags_are_cmd", args: []string{"box", "-C", "-s", "work"}, wantPeer: "box", wantCmd: []string{"-C", "-s", "work"}},
		{name: "dashdash_peer", args: []string{"--", "box", "ls"}, wantPeer: "box", wantCmd: []string{"ls"}},
	} {
		opts, err := parseRemoteArgs(tc.args)
		if err != nil {
			t.Errorf("%s: err=%v", tc.name, err)
			continue
		}
		if opts.Peer != tc.wantPeer || opts.Session != tc.wantSess || opts.RequireCwd != tc.wantRequireCwd || !slices.Equal(opts.Cmd, tc.wantCmd) {
			t.Errorf("%s: got opts=%+v", tc.name, opts)
		}
	}
	for _, bad := range [][]string{
		nil,
		{"--"},
		{"-C"},
		{"-A", "box"},
		{"-s", "work"},
		{"-s", "", "box"},
		{"-s", "  ", "box"},
		{"-s", ".", "box"},
		{"-s", "bad/name", "box"},
		{"-x", "box"},
	} {
		_, err := parseRemoteArgs(bad)
		assertUsageExit(t, err, "parseRemoteArgs("+strings.Join(bad, " ")+")")
	}
}

func TestParseWakeAndPSArgs(t *testing.T) {
	t.Parallel()
	for _, peerName := range []string{"box", "self", ".", ":"} {
		got, err := parseWakeArgs([]string{peerName})
		if err != nil || got != peerName {
			t.Errorf("parseWakeArgs(%q) = (%q, %v), want (%q, nil)", peerName, got, err, peerName)
		}
	}
	if _, err := callLocalTarget(context.Background(), peer.NewLocalClient(""), strings.Repeat("a", 70000), peer.OpWoL, 0, nil, nil); err == nil {
		t.Error("callLocalTarget(>65535) succeeded, want InputError")
	} else if _, ok := errors.AsType[proto.InputError](err); !ok {
		t.Errorf("callLocalTarget(>65535) err = %#v, want proto.InputError", err)
	}
	for _, bad := range [][]string{
		nil,
		{" "},
		{"-bad"},
		{"box", "extra"},
		{"box", "-h"},
	} {
		_, err := parseWakeArgs(bad)
		assertUsageExit(t, err, "parseWakeArgs("+strings.Join(bad, " ")+")")
	}

	for _, tc := range []struct {
		args       []string
		peer, kill string
	}{
		{nil, "", ""},
		{[]string{"box"}, "box", ""},
		{[]string{"self"}, "self", ""},
		{[]string{"box", "kill", "work"}, "box", "work"},
		{[]string{"box", "kill", "@deadbeef"}, "box", "@deadbeef"},
		{[]string{"self", "kill", "work"}, "self", "work"},
	} {
		if spec, err := parsePSArgs(tc.args); err != nil || spec.Peer != tc.peer || spec.Kill != tc.kill {
			t.Errorf("parsePSArgs(%v) = (%+v, %v)", tc.args, spec, err)
		}
	}
	for _, bad := range [][]string{
		{"kill", "work"},
		{"box", "bad/sess"},
		{"box", "kill"},
		{"box", "kill", "bad/name"},
		{"box", "kill", "@short"},
		{"box", "kill", "@DEADBEEF"},
		{"-x"},
	} {
		_, err := parsePSArgs(bad)
		assertUsageExit(t, err, "parsePSArgs("+strings.Join(bad, " ")+")")
	}
	if got, want := formatPSRow("box", "work\trunning\ttrue\tfalse\t3725\tzsh"), "box\twork\trunning\ttrue\tfalse\t1h2m\tzsh"; got != want {
		t.Errorf("formatPSRow = %q, want %q", got, want)
	}
}

func TestOpenArgs(t *testing.T) {
	t.Parallel()
	if got, err := readOpenStdin(strings.NewReader("  https://9p.io/plan9\n")); err != nil || got != "https://9p.io/plan9" {
		t.Fatalf("readOpenStdin = (%q, %v)", got, err)
	}
	for _, bad := range []string{"   \n", "https://9p.io\nsecond\n", "a\r\nb"} {
		if _, err := readOpenStdin(strings.NewReader(bad)); err == nil {
			t.Errorf("readOpenStdin(%q) succeeded, want error", bad)
		}
	}

	const (
		linuxCwd = "/home/bob"
		winCwd   = `C:\Users\bob`
	)

	for _, tc := range []struct {
		in     string
		cwd    string
		caller string
		goos   string
		want   string
		ok     bool
	}{
		{"HTTPS://9p.io", linuxCwd, "", "linux", "HTTPS://9p.io", true},
		{"mailto:test@example.com", linuxCwd, "", "linux", "mailto:test@example.com", true},
		{"tel:+15551234567", linuxCwd, "", "linux", "tel:+15551234567", true},
		{"vscode://file/var/a", linuxCwd, "", "linux", "", false},
		{"ssh://host", linuxCwd, "", "linux", "", false},
		{"smb://host/share", linuxCwd, "", "linux", "", false},
		{`N:\box\doc.pdf`, linuxCwd, "", "linux", "", false},
		{`N:\box\doc.pdf`, winCwd, "", "windows", `N:\box\doc.pdf`, true},
		{"/n/box/doc.pdf", linuxCwd, "", "linux", "/n/box/doc.pdf", true},
		{"/n/box/a/../b", linuxCwd, "", "linux", "/n/box/b", true},
		{"/System/Volumes/Data/n/box/doc.pdf", linuxCwd, "", "darwin", "/n/box/doc.pdf", true},
		{"report.pdf", "/n/box/proj", "", "linux", "/n/box/proj/report.pdf", true},
		{"box/doc.pdf", "/n", "", "linux", "/n/box/doc.pdf", true},
		{"n/box/doc.pdf", "/", "", "linux", "/n/box/doc.pdf", true},
		{"n/box/../../etc/passwd", "/", "", "linux", "", false},
		{"n/box/../other/secret", "/System/Volumes/Data", "", "darwin", "", false},
		{"n/", "/", "", "linux", "", false},
		{"report.pdf", "/System/Volumes/Data/n/box/proj", "", "darwin", "/n/box/proj/report.pdf", true},
		{"./log:2026.txt", linuxCwd, "", "linux", "/home/bob/log:2026.txt", true},
		{`.\log.txt`, winCwd, "", "windows", `C:\Users\bob\log.txt`, true},
		{`\Users\bob\doc.pdf`, winCwd, "", "windows", `C:\Users\bob\doc.pdf`, true},
		{"/n/box/../etc/passwd", linuxCwd, "", "linux", "", false},
		{"/tmp/../n/box/doc.pdf", linuxCwd, "", "linux", "", false},
		{"../n/box/doc.pdf", "/tmp", "", "linux", "", false},
		{"FILE:///var/test.pdf", linuxCwd, "", "linux", "/var/test.pdf", true},
		{"file:/var/test.pdf", linuxCwd, "", "linux", "/var/test.pdf", true},
		{"file:/tmp/a%00b", linuxCwd, "", "linux", "", false},
		{"file:/tmp/%ff", linuxCwd, "", "linux", "", false},
		{"file:/%2fetc/hosts", linuxCwd, "", "linux", "", false},
		{"file:C:/Users/bob/doc.pdf", linuxCwd, "", "linux", "", false},
		{"file://rig/home/bob/img.png", linuxCwd, "", "linux", "/home/bob/img.png", true},
		{"file://rig.local/home/bob/img.png", linuxCwd, "", "linux", "/home/bob/img.png", true},
		{"file://rig.evil.com/etc/passwd", linuxCwd, "", "linux", "", false},
		{"file:///n/box/doc.pdf", linuxCwd, "", "linux", "/n/box/doc.pdf", true},
		{"file:///C:/Users/bob/doc.pdf", winCwd, "", "windows", `C:\Users\bob\doc.pdf`, true},
		{`file:///C:\Users\bob\img.png`, winCwd, "", "windows", `C:\Users\bob\img.png`, true},
		{"file://C:/Users/bob/img.png", winCwd, "", "windows", `C:\Users\bob\img.png`, true},
		{"file://C:/Users/bob/img.png", linuxCwd, "", "linux", "", false},
		{"file:///N:/box/doc.pdf", winCwd, "", "windows", `N:\box\doc.pdf`, true},
		{"~/Desktop/img.png", "/tmp", "", "linux", "/home/bob/Desktop/img.png", true},
		{`~\Desktop\img.png`, `C:\Temp`, "", "windows", `C:\Users\bob\Desktop\img.png`, true},
		{`~\\Desktop\img.png`, `C:\Temp`, "", "windows", `C:\Users\bob\Desktop\img.png`, true},
		{`~/\Desktop\img.png`, `C:\Temp`, "", "windows", `C:\Users\bob\Desktop\img.png`, true},
		{"~/../../n/box/doc.pdf", "/tmp", "", "linux", "", false},
		{"1bad://host", linuxCwd, "", "linux", "", false},
		{"box:/tmp/out.html", linuxCwd, "", "linux", "/n/box/tmp/out.html", true},
		{"BOX:/tmp/a/../b.html", linuxCwd, "", "linux", "/n/box/tmp/b.html", true},
		{`win:C:\Users\bob\a.pdf`, linuxCwd, "", "linux", "/n/win/c/Users/bob/a.pdf", true},
		{`win:C:\Users\bob\a.pdf`, winCwd, "", "windows", "/n/win/c/Users/bob/a.pdf", true},
		{`win:C:\..\etc`, linuxCwd, "", "linux", "", false},
		{".:/tmp/a.pdf", "/n/box/proj", "", "linux", "/n/box/tmp/a.pdf", true},
		{".:/tmp/a.pdf", linuxCwd, "", "linux", "/tmp/a.pdf", true},
		{":/tmp/a.pdf", linuxCwd, "mac", "linux", "/n/mac/tmp/a.pdf", true},
		{":/tmp/a.pdf", linuxCwd, "", "linux", "", false},
		{"box:/../etc/passwd", linuxCwd, "", "linux", "", false},
		{"box:/", linuxCwd, "", "linux", "/n/box", true},
		{"/n/box", linuxCwd, "", "linux", "/n/box", true},
		{"SELF:/tmp/a.html", linuxCwd, "", "linux", "/tmp/a.html", true},
		{"self:/n/box/../other/a.pdf", linuxCwd, "", "linux", "", false},
		{"self:/n", linuxCwd, "", "linux", "", false},
		{"self:/tmp/../n/box/doc.pdf", linuxCwd, "", "linux", "", false},
		{"self:/System/../System/Volumes/Data/n/box/doc.pdf", linuxCwd, "", "darwin", "", false},
		{".:/tmp/../n/box/doc.pdf", linuxCwd, "", "linux", "", false},
		{":/tmp/../n/box/doc.pdf", linuxCwd, "self", "linux", "", false},
		{"../../other/secret.pdf", "/n/box/proj", "", "linux", "", false},
		{`a\b.txt`, "/n/box/proj", "", "linux", `/n/box/proj/a\b.txt`, true},
		{"..", "/n/box", "", "linux", "", false},
		{"../../etc/passwd", "/n/box", "", "linux", "", false},
		{"main.go:42", linuxCwd, "", "linux", "/home/bob/main.go:42", true},
		{"log:2026.txt", linuxCwd, "", "linux", "/home/bob/log:2026.txt", true},
		{`self:C:\Users\bob\doc.pdf`, winCwd, "", "windows", `C:\Users\bob\doc.pdf`, true},
		{`\\server\share\..\..\evil`, winCwd, "", "windows", `\\server\share\evil`, true},
		{"C:rel.txt", winCwd, "", "windows", "", false},
		{"/n/ box /file", linuxCwd, "", "linux", "", false},
		{`C:\Users\bob\a.pdf`, linuxCwd, "", "linux", "", false},
		{"/tmp/out.html", winCwd, "", "windows", "", false},
		{"/tmp/a://b", linuxCwd, "", "linux", "/tmp/a:/b", true},
		{"./a://b", linuxCwd, "", "linux", "/home/bob/a:/b", true},
		{"box:/tmp/a://b", linuxCwd, "", "linux", "/n/box/tmp/a:/b", true},
		{"ftp://example.com", linuxCwd, "", "linux", "", false},
	} {
		home := linuxCwd
		if tc.goos == "windows" {
			home = winCwd
		}
		got, err := resolveClientOpenArg(tc.in, "", func() string { return tc.cwd }, home, "rig", func() string { return tc.caller }, tc.goos)
		if (err == nil) != tc.ok || (tc.ok && got != tc.want) {
			t.Errorf("resolveClientOpenArg(%q, %q, %q, %q) = (%q, %v), want (%q, ok=%v)", tc.in, tc.cwd, tc.caller, tc.goos, got, err, tc.want, tc.ok)
		}
	}
	for _, tc := range []struct {
		in, targetPeer, goos, want string
		ok                         bool
	}{
		{`C:\Users\bob\a.pdf`, "desktop", "darwin", "/n/desktop/c/Users/bob/a.pdf", true},
		{`C:\Users\bob\a.pdf`, "DESKTOP", "linux", "/n/desktop/c/Users/bob/a.pdf", true},
		{"/tmp/out.html", "rig", "windows", "/n/rig/tmp/out.html", true},
		{`C:\Users\bob\a.pdf`, "self", "linux", "", false},
		{`C:\Users\bob\a.pdf`, "SELF", "linux", "", false},
		{`C:\Users\bob\a.pdf`, "", "darwin", "", false},
		{`C:\Users\bob\a.pdf`, "bad/peer", "darwin", "", false},
		{`C:\Users\bob\a.pdf`, "@work=desktop", "darwin", "", false},
		{"file://box/home/u/doc.pdf", "box", "linux", "/n/box/home/u/doc.pdf", true},
		{"file://box/", "box", "linux", "/n/box", true},
		{"file://box/n/mac/tmp/a.pdf", "box", "linux", "/n/mac/tmp/a.pdf", true},
		{"file://box/n/../etc/passwd", "box", "linux", "", false},
		{"/", "rig", "windows", "/n/rig", true},
		{"/tmp/local.txt", "rig", "darwin", "/tmp/local.txt", true},
	} {
		got, err := resolveClientOpenArg(tc.in, tc.targetPeer, func() string { return linuxCwd }, linuxCwd, "rig", func() string { return "desktop" }, tc.goos)
		if (err == nil) != tc.ok || (tc.ok && got != tc.want) {
			t.Errorf("resolveClientOpenArg(%q, targetPeer=%q, %q) = (%q, %v), want (%q, ok=%v)", tc.in, tc.targetPeer, tc.goos, got, err, tc.want, tc.ok)
		}
	}
	if _, err := resolveClientOpenArg(`C:\Users\bob\a.pdf`, "SELF", func() string { return linuxCwd }, linuxCwd, "rig", func() string { return "" }, "linux"); err == nil {
		t.Error("resolveClientOpenArg(SELF) succeeded, want InputError")
	} else if _, ok := errors.AsType[proto.InputError](err); !ok {
		t.Errorf("resolveClientOpenArg(SELF) err = %#v, want proto.InputError", err)
	}
	noCwd := func() string { t.Fatal("cwd resolved unexpectedly"); return "" }
	for _, raw := range []string{"https://example.com", "/n/box/home/bob/doc.pdf", "box:/home/bob/doc.pdf", "/tmp/local.pdf"} {
		if _, err := resolveClientOpenArg(raw, "", noCwd, linuxCwd, "rig", func() string { return "" }, "linux"); err != nil {
			t.Errorf("resolveClientOpenArg(%q) with fatal cwd: %v", raw, err)
		}
	}
	if _, err := resolveClientOpenArg("~/img.png", "", noCwd, "", "rig", func() string { return "" }, "linux"); err == nil {
		t.Error("resolveClientOpenArg(~/img.png) with empty homeDir succeeded")
	}

	for _, tc := range []struct {
		args     []string
		wantPeer string
		wantRaw  string
		wantFlag uint8
		wantExp  bool
	}{
		{[]string{"/n/box/home/bob/doc.pdf"}, "", "/n/box/home/bob/doc.pdf", 0, false},
		{[]string{"http://localhost:5173"}, "", "http://localhost:5173", 0, false},
		{[]string{"macbook", "http://localhost:5173"}, "macbook", "http://localhost:5173", 0, true},
		{[]string{":", "http://localhost:5173"}, ":", "http://localhost:5173", 0, true},
		{[]string{"box", "http://localhost:8080"}, "box", "http://localhost:8080", 0, true},
		{[]string{"-R", "/n/box/report.pdf"}, "", "/n/box/report.pdf", peer.FlagReveal, false},
		{[]string{"box", "-R"}, "box", "-R", 0, true},
		{[]string{"--", "-"}, "", "-", 0, false},
		{[]string{"-R", "--", "box", "-"}, "box", "-", peer.FlagReveal, true},
		{[]string{"./log:2026.txt"}, "", "./log:2026.txt", 0, false},
		{[]string{"mailto:test@example.com"}, "", "mailto:test@example.com", 0, false},
	} {
		spec, err := parseOpenArgs(tc.args, nil, true)
		if err != nil || spec.peer != tc.wantPeer || spec.raw != tc.wantRaw || spec.flag != tc.wantFlag || spec.explicitPeer != tc.wantExp {
			t.Errorf("parseOpenArgs(%v) = (%+v, err=%v)", tc.args, spec, err)
		}
	}
	_, err := parseOpenArgs([]string{"-R"}, strings.NewReader("https://9p.io"), true)
	assertUsageExit(t, err, "parseOpenArgs(-R tty)")
	for _, bad := range [][]string{nil, {"-x", "box", "http://localhost:8080"}, {"-t", "/n/box/main.go"}, {"a", "b", "c"}} {
		_, err := parseOpenArgs(bad, nil, true)
		assertUsageExit(t, err, "parseOpenArgs("+strings.Join(bad, " ")+")")
	}
	if _, err := parseOpenArgs([]string{"-h"}, nil, true); err == nil {
		t.Error("parseOpenArgs(-h) returned nil")
	}
}

func TestPeerCLI(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()

	ctx := context.Background()
	if err := runPeer(ctx, stateDir, []string{"add", "BOX", "100.64.0.2", "AA-BB-CC-DD-EE-FF"}, io.Discard, nil); err != nil {
		t.Fatalf("peer add BOX: %v", err)
	}
	if err := runPeer(ctx, stateDir, []string{"add", "laptop", "100.64.0.3:0"}, io.Discard, nil); err != nil {
		t.Fatalf("peer add laptop: %v", err)
	}
	if err := runPeer(ctx, stateDir, []string{"add", "dup", "100.64.0.2:9420"}, io.Discard, nil); err == nil {
		t.Fatal("expected duplicate IP to fail")
	}
	if err := runPeer(ctx, stateDir, []string{"add", "box", "100.64.0.22:9500"}, io.Discard, nil); err != nil {
		t.Fatalf("peer upsert box: %v", err)
	}
	for _, reserved := range []string{"cp", "ps", "fwd", "open", "clip", "wake", "peer", "daemon", "help", "self"} {
		assertUsageExit(t, runPeer(ctx, stateDir, []string{"add", reserved, "100.64.0.9"}, io.Discard, nil), "peer add "+reserved)
	}
	for _, bad := range [][]string{
		{"add", "badhost", "box.local"},
		{"add", "zeroip", "0.0.0.0"},
		{"add", "badmac", "100.64.0.9", "ff:ff:ff:ff:ff:ff"},
		{"add", "emptymac", "100.64.0.9", ""},
		{"bogus"},
	} {
		assertUsageExit(t, runPeer(ctx, stateDir, bad, io.Discard, nil), "peer("+strings.Join(bad, " ")+")")
	}
	if err := runPeer(ctx, stateDir, []string{"rm", "missing"}, io.Discard, nil); err == nil {
		t.Errorf("expected peer rm missing to fail")
	}

	var lsBuf bytes.Buffer
	if err := runPeer(ctx, stateDir, nil, &lsBuf, nil); err != nil {
		t.Fatal(err)
	}
	if want := "box     100.64.0.22:9500  aa:bb:cc:dd:ee:ff\nlaptop  100.64.0.3:0\n"; lsBuf.String() != want {
		t.Fatalf("peer list = %q, want %q", lsBuf.String(), want)
	}
	if err := runPeer(ctx, stateDir, []string{"add", "box", "100.64.0.22:9500", "-"}, io.Discard, nil); err != nil {
		t.Fatalf("peer clear MAC: %v", err)
	}
	lsBuf.Reset()
	if err := runPeer(ctx, stateDir, nil, &lsBuf, nil); err != nil {
		t.Fatal(err)
	}
	if want := "box     100.64.0.22:9500\nlaptop  100.64.0.3:0\n"; lsBuf.String() != want {
		t.Fatalf("peer list after clear MAC = %q, want %q", lsBuf.String(), want)
	}
	if err := runPeer(ctx, stateDir, []string{"rm", "LAPTOP"}, io.Discard, nil); err != nil {
		t.Fatal(err)
	}
	lsBuf.Reset()
	if err := runPeer(ctx, stateDir, nil, &lsBuf, nil); err != nil || strings.Contains(lsBuf.String(), "laptop") || !strings.Contains(lsBuf.String(), "box") {
		t.Fatalf("after rm laptop: (%q, %v)", lsBuf.String(), err)
	}

	if err := syncDaemonPeers(peer.NewLocalClient(filepath.Join(t.TempDir(), "missing.sock"))); err != nil {
		t.Errorf("syncDaemonPeers(missing socket) = %v, want nil", err)
	}
	errLC := newPipeLocalClient(t, func(w *peer.Responder, r *peer.Request) {
		if r.Op != peer.OpPeerSync {
			w.Error(peer.StatusNotFound, "unexpected op")
			return
		}
		w.Error(peer.StatusBadRequest, "bad peers")
	})
	if err := syncDaemonPeers(errLC); err == nil {
		t.Error("syncDaemonPeers(StatusBadRequest) = nil, want error")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
		t.Errorf("syncDaemonPeers(StatusBadRequest) = %v, want StatusBadRequest", err)
	}
}

func TestResolveDaemonListenAddr(t *testing.T) {
	t.Parallel()
	if addr, err := resolveDaemonListenAddr(nil); err != nil || addr != "" {
		t.Fatalf("default = (%q, %v), want empty", addr, err)
	}
	if addr, err := resolveDaemonListenAddr([]string{"-l", "100.64.0.1"}); err != nil || addr != "100.64.0.1:9419" {
		t.Fatalf("-l override = (%q, %v)", addr, err)
	}
	for _, bad := range [][]string{{"-listen", "100.64.0.1"}, {"extra"}} {
		_, err := resolveDaemonListenAddr(bad)
		assertUsageExit(t, err, "resolveDaemonListenAddr("+strings.Join(bad, " ")+")")
	}
}

func TestDaemonNodeWiring(t *testing.T) {
	t.Parallel()
	stateDir := t.TempDir()
	dn, err := newDaemonNode(peer.Config{
		StateDir:   stateDir,
		ListenAddr: "127.0.0.1:0",
		Logf:       t.Logf,
	})
	if err != nil {
		t.Fatalf("newDaemonNode: %v", err)
	}
	ln := rpctest.NewPipeListener()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = dn.node.Serve(ctx, ln, dn.router.Serve, func() { close(ready) })
	}()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		<-done
		dn.close()
	})
	<-ready

	lc := &peer.LocalClient{Dial: ln.Dial}
	if raw, err := callLocalTarget(ctx, lc, "self", peer.OpCPUList, 0, nil, nil); err != nil || len(raw) != 0 {
		t.Fatalf("OpCPUList(self) = (%q, %v)", raw, err)
	}
	srcFile := filepath.Join(stateDir, "src.txt")
	if err := os.WriteFile(srcFile, []byte("wire-ok"), 0o644); err != nil {
		t.Fatal(err)
	}
	dstFile := filepath.Join(stateDir, "dst.txt")
	dstWire, ok := wirepath.OSPathToWire(dstFile)
	if !ok {
		t.Fatalf("OSPathToWire(%q) failed", dstFile)
	}
	if err := fs.Push(ctx, lc, []string{srcFile}, "self", dstWire, fs.CopyOptions{Update: true}); err != nil {
		t.Fatalf("fs.Push(Update): %v", err)
	}
	if got, err := os.ReadFile(dstFile); err != nil || string(got) != "wire-ok" {
		t.Fatalf("dst.txt = (%q, %v), want wire-ok", got, err)
	}
}

func TestReservedPeerNamesMatchCommands(t *testing.T) {
	t.Parallel()
	want := make(map[string]bool, len(commands)+1)
	want["self"] = true
	for _, c := range commands {
		want[c.name] = true
		if !wirepath.IsReservedPeerName(c.name) {
			t.Errorf("IsReservedPeerName(%q) = false, want true", c.name)
		}
		if wirepath.ValidPeerName(c.name) {
			t.Errorf("ValidPeerName(%q) = true, want false", c.name)
		}
	}
	if !wirepath.IsReservedPeerName("self") {
		t.Error("IsReservedPeerName(self) = false, want true")
	}
	for _, probe := range []string{"version", "box", "mac", "status", "ssh", "Self", "PS"} {
		if got := wirepath.IsReservedPeerName(probe); got != want[probe] {
			t.Errorf("IsReservedPeerName(%q) = %v, want %v", probe, got, want[probe])
		}
	}
}

func TestParseFlags(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name    string
		args    []string
		wantVal string
		wantPos []string
		wantErr bool
		wantHlp bool
	}{
		{"space", []string{"-s", "work", "box"}, "work", []string{"box"}, false, false},
		{"equals", []string{"-s=work", "box"}, "work", []string{"box"}, false, false},
		{"stop_at_pos", []string{"box", "-a", "-s", "work"}, "", []string{"box", "-a", "-s", "work"}, false, false},
		{"dashdash", []string{"-s=work", "--", "-x", "cmd"}, "work", []string{"-x", "cmd"}, false, false},
		{"help_short", []string{"-h"}, "", nil, false, true},
		{"help_long", []string{"--help"}, "", nil, false, true},
		{"missing", []string{"-s"}, "", nil, true, false},
		{"unknown_long", []string{"--session", "work"}, "", nil, true, false},
		{"unknown_short", []string{"-z", "x"}, "", nil, true, false},
	} {
		fs := newFlagSet(remoteSpec.name)
		fs.Bool("a", false, "")
		s := fs.String("s", "", "")
		pos, err := parseFlags(fs, tc.args)
		if tc.wantHlp {
			if !errors.Is(err, flag.ErrHelp) {
				t.Errorf("%s: err = %v, want flag.ErrHelp", tc.name, err)
			}
			continue
		}
		if tc.wantErr {
			assertUsageExit(t, err, tc.name)
			continue
		}
		if err != nil || *s != tc.wantVal || !slices.Equal(pos, tc.wantPos) {
			t.Errorf("%s: got=(%q, %v, err=%v), want=(%q, %v, nil)", tc.name, *s, pos, err, tc.wantVal, tc.wantPos)
		}
	}

	for _, args := range [][]string{{"-x"}, {"a", "b"}, {"bogus"}} {
		assertUsageExit(t, runHelp(context.Background(), args), "runHelp("+strings.Join(args, " ")+")")
	}
}

func FuzzParseOpenArgs(f *testing.F) {
	for _, s := range []struct {
		arg0, arg1, stdin, caller string
		reveal, tty               bool
	}{
		{"https://example.com", "", "", "", false, true},
		{"box:/home/doc.pdf", "", "", "mac", true, true},
		{":docs/readme.md", "", "", "mac", false, true},
		{"/n/box/etc/hosts", "", "", "", false, true},
		{"-", "", "https://example.org\nsecond", "mac", true, false},
		{"box", "file:///tmp/a.txt", "", "", false, true},
		{"", "", "box:~/a.txt", "mac", false, false},
	} {
		f.Add(s.arg0, s.arg1, s.stdin, s.caller, s.reveal, s.tty)
	}
	const cwd = "/tmp/yo-fuzz"
	f.Fuzz(func(t *testing.T, arg0, arg1, stdinStr, caller string, reveal, tty bool) {
		var args []string
		if reveal {
			args = append(args, "-R")
		}
		if arg0 != "" {
			args = append(args, arg0)
		}
		if arg1 != "" {
			args = append(args, arg1)
		}
		callerFn := func() string { return caller }
		spec, err := parseOpenArgs(args, strings.NewReader(stdinStr), tty)
		if err == nil {
			if reveal && spec.flag != peer.FlagReveal {
				t.Fatalf("reveal flag lost for args=%q", args)
			}
			targetPeer := ""
			if spec.explicitPeer && spec.peer != "" && !strings.EqualFold(spec.peer, "self") {
				targetPeer = spec.peer
			}
			if resolved, rerr := resolveClientOpenArg(spec.raw, targetPeer, func() string { return cwd }, "/home/bob", "rig", callerFn, "linux"); rerr == nil {
				if resolved == "" {
					t.Fatalf("resolveClientOpenArg(%q) returned empty path", spec.raw)
				}
				if !strings.HasPrefix(resolved, "/n/") && strings.Contains(resolved, "://") {
					if _, ok := proto.ParsePlumbURIScheme(resolved); !ok {
						t.Fatalf("resolveClientOpenArg(%q) allowed invalid URI %q", spec.raw, resolved)
					}
				}
			}
		}
	})
}

func FuzzParseFlags(f *testing.F) {
	f.Add("-s work -- -x pos")
	f.Add("box make")
	f.Add("-s=work box")
	f.Add("-s work box -x")
	f.Add("-h")
	f.Add("--unknown=1")
	f.Fuzz(func(t *testing.T, raw string) {
		args := strings.Fields(raw)
		if opts, perr := parseRemoteArgs(args); perr == nil {
			if opts.Peer == "" {
				t.Fatalf("empty peer for args=%q", args)
			}
			if opts.Session != "" && !proto.ValidSessionName(opts.Session) {
				t.Fatalf("invalid session accepted: %+v (args=%q)", opts, args)
			}
		}
	})
}

func TestParseClipArgsAndClient(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		args      []string
		wantPeer  string
		wantWrite bool
	}{
		{"default_read", nil, "", false},
		{"explicit_caller_read", []string{":"}, ":", false},
		{"explicit_peer_read", []string{"box"}, "box", false},
		{"write_default", []string{"-w"}, "", true},
		{"write_explicit_peer", []string{"-w", "box"}, "box", true},
	} {
		gotPeer, gotWrite, err := parseClipArgs(tc.args)
		if err != nil || gotPeer != tc.wantPeer || gotWrite != tc.wantWrite {
			t.Errorf("%s: parseClipArgs = (%q, %v, %v), want (%q, %v, nil)", tc.name, gotPeer, gotWrite, err, tc.wantPeer, tc.wantWrite)
		}
	}
	for _, bad := range [][]string{
		{"-r"},
		{"-l"},
		{"-t", "image/png"},
		{"a", "b"},
		{"box", "-w"},
		{" "},
	} {
		_, _, err := parseClipArgs(bad)
		assertUsageExit(t, err, strings.Join(bad, " "))
	}
	if _, _, err := parseClipArgs([]string{"-h"}); err == nil {
		t.Error("parseClipArgs(-h) returned nil")
	}

	var storedText []byte
	lc := newPipeLocalClient(t, func(w *peer.Responder, r *peer.Request) {
		if r.Op != peer.OpSnarf {
			w.Error(peer.StatusNotFound, "unexpected op")
			return
		}
		if r.Flags&peer.FlagTarget != 0 {
			var target string
			if !peer.ReadMetaExact(r.Meta, &target) || target != "box" {
				w.Error(peer.StatusBadRequest, "bad target")
				return
			}
		}
		if r.Flags&peer.FlagWrite != 0 {
			storedText = bytes.Clone(r.Body)
			w.OK(0, nil, nil)
			return
		}
		w.OK(0, nil, bytes.Clone(storedText))
	})
	if err := runClipWithClient(context.Background(), lc, "box", true, strings.NewReader("clip text"), io.Discard); err != nil {
		t.Fatalf("runClipWithClient write: %v", err)
	}
	var out bytes.Buffer
	if err := runClipWithClient(context.Background(), lc, "box", false, strings.NewReader(""), &out); err != nil {
		t.Fatalf("runClipWithClient read: %v", err)
	}
	if out.String() != "clip text" {
		t.Errorf("clip read = %q, want %q", out.String(), "clip text")
	}
	if err := runClipWithClient(context.Background(), lc, "mac", true, strings.NewReader("a\x00b"), io.Discard); err == nil {
		t.Error("runClipWithClient accepted NUL bytes")
	}
	if err := runClipWithClient(context.Background(), lc, "mac", true, strings.NewReader(""), io.Discard); err == nil {
		t.Error("runClipWithClient accepted empty clipboard write")
	} else if code, _, _ := cliExitDecision("yo clip", "clip", "", err); code != 2 {
		t.Errorf("empty clip write exit code = %d (err=%v), want 2", code, err)
	}
}

func TestResolvePeerArg(t *testing.T) {
	t.Parallel()
	localDir := t.TempDir()
	for _, tc := range []struct {
		name     string
		peer     string
		cwd      string
		caller   string
		wantPeer string
		wantCwd  string
		wantErr  bool
	}{
		{"passthrough", "box", "/n/other/proj", "", "box", "", false},
		{"colon_caller", ":", localDir, "mac", "mac", "", false},
		{"colon_no_caller", ":", localDir, "", "", "", true},
		{"dot_unix_mount", ".", "/n/box/home/alice/proj", "", "box", "/n/box/home/alice/proj", false},
		{"dot_peer_root", ".", "/n/box", "", "box", "/n/box", false},
		{"dot_darwin_firmlink", ".", "/System/Volumes/Data/n/box/proj", "", "box", "/System/Volumes/Data/n/box/proj", false},
		{"dot_win_local_dir", ".", `C:\Users\alice`, "", "self", `C:\Users\alice`, false},
		{"dot_local_dir", ".", localDir, "", "self", localDir, false},
		{"dot_n_root", ".", "/n", "", "", "", true},
		{"dot_empty_cwd", ".", "", "", "", "", true},
	} {
		cwdFn := func() string { return tc.cwd }
		if tc.peer != "." {
			cwdFn = func() string { t.Fatalf("%s: cwd resolved for peer %q", tc.name, tc.peer); return "" }
		}
		gotPeer, gotCwd, err := resolvePeerArg(tc.peer, cwdFn, func() string { return tc.caller })
		if tc.wantErr {
			if err == nil {
				t.Errorf("%s: succeeded (%q, %q), want error", tc.name, gotPeer, gotCwd)
			}
			continue
		}
		if err != nil || gotPeer != tc.wantPeer || gotCwd != tc.wantCwd {
			t.Errorf("%s: resolvePeerArg(%q, %q) = (%q, %q, %v), want (%q, %q, nil)", tc.name, tc.peer, tc.cwd, gotPeer, gotCwd, err, tc.wantPeer, tc.wantCwd)
		}
	}

	s1, err := parseOpenArgs([]string{"."}, nil, true)
	if err != nil || s1.peer != "" || s1.raw != "." {
		t.Errorf("parseOpenArgs(.) = (%+v, %v), want (peer=\"\", raw=\".\", nil)", s1, err)
	}
	s2, err := parseOpenArgs([]string{".", "foo.txt"}, nil, true)
	if err != nil || s2.peer != "." || s2.raw != "foo.txt" {
		t.Errorf("parseOpenArgs(. foo.txt) = (%+v, %v), want (peer=\".\", raw=\"foo.txt\", nil)", s2, err)
	}

	linkDir := filepath.Join(t.TempDir(), "local-link")
	if err := os.Symlink(localDir, linkDir); err == nil {
		if gotPeer, gotCwd, err := resolvePeerArg(".", func() string { return resolveRealCwd(linkDir) }, func() string { return "" }); err != nil || gotPeer != "self" || gotCwd != linkDir {
			t.Errorf("resolvePeerArg(., %q) = (%q, %q, %v), want (self, %q, nil)", linkDir, gotPeer, gotCwd, err, linkDir)
		}
	}
}

func TestParseFwdArgs(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name      string
		args      []string
		wantPeer  string
		wantSpecs []string
	}{
		{"local_peer", []string{"box", "8080", "5432"}, "box", []string{"8080", "5432"}},
		{"local_dot", []string{".", "5432"}, ".", []string{"5432"}},
		{"local_colon", []string{":", "5432"}, ":", []string{"5432"}},
	} {
		got, err := parseFwdArgs(tc.args)
		if err != nil || got.peer != tc.wantPeer || !slices.Equal(got.specs, tc.wantSpecs) {
			t.Errorf("%s: parseFwdArgs(%v) = (%+v, %v)", tc.name, tc.args, got, err)
		}
	}
	for _, bad := range [][]string{
		nil,
		{"5432"},
		{"-R", "box", "3000"},
		{" ", "5432"},
		{"-x", "box", "5432"},
	} {
		_, err := parseFwdArgs(bad)
		assertUsageExit(t, err, "parseFwdArgs("+strings.Join(bad, " ")+")")
	}
}

func TestCLIPolishEdgeCases(t *testing.T) {
	t.Parallel()

	// Oversize clipboard write exits with status 2 (proto.InputError).
	oversize := bytes.NewReader(bytes.Repeat([]byte("a"), proto.MaxSnarfBytes+1))
	err := runClipWithClient(context.Background(), nil, "self", true, oversize, io.Discard)
	code, _, _ := cliExitDecision("yo clip", "clip", "", err)
	if code != 2 {
		t.Errorf("oversize clip exit code = %d (err=%v), want 2", code, err)
	}

	// yo help yo returns usage without error.
	if _, ok := lookupCmd("yo"); ok || remoteSpec.name != "yo" {
		t.Fatalf("unexpected command table state: ok=%v name=%q", ok, remoteSpec.name)
	}
	if err := runHelp(context.Background(), []string{"yo"}); err != nil {
		t.Errorf("runHelp(yo) = %v, want nil", err)
	}
}
