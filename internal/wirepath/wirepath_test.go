package wirepath_test

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"syscall"
	"testing"

	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func TestWinWireToOS(t *testing.T) {
	t.Parallel()
	cases := []struct {
		wire    string
		want    string
		wantErr error
	}{
		{wire: "/", want: "/"},
		{wire: "/c", want: `C:\`},
		{wire: "/c/", want: `C:\`},
		{wire: "/d/Users/alice/file.txt", want: `D:\Users\alice\file.txt`},
		{wire: "relative", wantErr: syscall.EINVAL},
		{wire: `/c/foo\bar`, wantErr: syscall.EINVAL},
		{wire: "/cc/foo", wantErr: syscall.ENOENT},
		{wire: "/c/CON/a", wantErr: syscall.EINVAL},
		{wire: "/c/CON .txt/a", wantErr: syscall.EINVAL},
		{wire: "/c/com1.txt/a", wantErr: syscall.EINVAL},
		{wire: "/c/foo /bar", wantErr: syscall.EINVAL},
		{wire: "/c/foo./bar", wantErr: syscall.EINVAL},
		{wire: "/c/foo:bar", wantErr: syscall.EINVAL},
		{wire: "/c/foo\x00bar", wantErr: syscall.EINVAL},
		{wire: "/c/foo\x01bar", wantErr: syscall.EINVAL},
		{wire: "/c/foo<bar", wantErr: syscall.EINVAL},
		{wire: "/c/foo|bar", wantErr: syscall.EINVAL},
		{wire: "/c/foo?bar", wantErr: syscall.EINVAL},
		{wire: "/c/foo*bar", wantErr: syscall.EINVAL},
		{wire: `/c/foo"bar`, wantErr: syscall.EINVAL},
		{wire: "/c/../x", wantErr: syscall.EINVAL},
	}
	for _, tc := range cases {
		got, err := wirepath.WinWireToOS(tc.wire)
		if tc.wantErr != nil {
			if !errors.Is(err, tc.wantErr) {
				t.Errorf("WinWireToOS(%q) err = %v, want %v", tc.wire, err, tc.wantErr)
			}
			if tc.wantErr == syscall.ENOENT && !errors.Is(err, os.ErrNotExist) {
				t.Errorf("WinWireToOS(%q) err = %v, want os.ErrNotExist", tc.wire, err)
			}
			continue
		}
		if err != nil || got != tc.want {
			t.Errorf("WinWireToOS(%q) = (%q, %v), want (%q, nil)", tc.wire, got, err, tc.want)
		}
	}
	if err := wirepath.ValidateWinPathSegs(`/c/foo\bar`, `foo\bar`); !errors.Is(err, syscall.EINVAL) {
		t.Errorf(`ValidateWinPathSegs(foo\bar) = %v, want EINVAL`, err)
	}
	if runtime.GOOS != "windows" {
		if got, err := wirepath.WirePathToOS("/a/b"); err != nil || got != "/a/b" {
			t.Errorf("WirePathToOS(/a/b) = (%q, %v), want (/a/b, nil)", got, err)
		}
		if got, ok := wirepath.OSPathToWire("/a/../b"); !ok || got != "/b" {
			t.Errorf("OSPathToWire(/a/../b) = (%q, %v), want (/b, true)", got, ok)
		}
	}
}

func TestParseFileURIPath(t *testing.T) {
	t.Parallel()
	uriCases := []struct {
		in, host string
		win      bool
		want     string
		ok       bool
	}{
		{in: "file:///Users/alice/a%20b.txt", want: "/Users/alice/a b.txt", ok: true},
		{in: "file:/etc/hosts", want: "/etc/hosts", ok: true},
		{in: "FILE://localhost/C:/foo/bar", want: "/C:/foo/bar", ok: true},
		{in: "file://127.0.0.1/tmp/a.png", want: "/tmp/a.png", ok: true},
		{in: "file://[::1]/tmp/a.png", want: "/tmp/a.png", ok: true},
		{in: "file://myhost/tmp/a.png", host: "myhost", want: "/tmp/a.png", ok: true},
		{in: "file://myhost.local/tmp/a.png", host: "myhost", want: "/tmp/a.png", ok: true},
		{in: "file://myhost.evil.com/etc/passwd", host: "myhost", ok: false},
		{in: "file://web.staging.example/etc/passwd", host: "web.prod.example", ok: false},
		{in: "file://C:/Users/alice/a.png", win: true, want: "/C:/Users/alice/a.png", ok: true},
		{in: "file://C:/Users/alice/a.png", win: false, ok: false},
		{in: `file:///C:\Users\alice\a.png`, win: true, want: `/C:\Users\alice\a.png`, ok: true},
		{in: "file:///tmp/100%_ok.png", want: "/tmp/100%_ok.png", ok: true},
		{in: "file:///tmp/a%2fb", ok: false},
		{in: "file://remote/share/x", host: "myhost", ok: false},
		{in: "https://example.com/x", ok: false},
		{in: "file:///tmp/a%00b", ok: false},
		{in: "file:///tmp/%ff", ok: false},
		{in: "file:///tmp/a.txt?x=1", ok: false},
		{in: "file:///tmp/a.txt#L10", ok: false},
	}
	for _, tc := range uriCases {
		got, ok := wirepath.ParseFileURIPath(tc.in, tc.host, tc.win)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ParseFileURIPath(%q, %q, %v) = (%q, %v), want (%q, %v)", tc.in, tc.host, tc.win, got, ok, tc.want, tc.ok)
		}
	}
}

func TestStripDarwinNFirmlinkAndNetN(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, want string
	}{
		{"/System/Volumes/Data/n", "/n"},
		{"/System/Volumes/Data/n/box/proj", "/n/box/proj"},
		{"/system/volumes/data/n/Box/File", "/n/Box/File"},
		{"/System/Volumes/Data/notes", "/System/Volumes/Data/notes"},
		{"/n/box/proj", "/n/box/proj"},
	} {
		if got := wirepath.StripDarwinNFirmlink(tc.in); got != tc.want {
			t.Errorf("StripDarwinNFirmlink(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	for _, tc := range []struct {
		in, want string
		isNetN   bool
	}{
		{"/n", "/n", true},
		{"/n/box/proj", "/n/box/proj", true},
		{"/n/box/../other", "/n/box/../other", true},
		{"/a/../n/box", "/a/../n/box", false},
		{"/n/../etc", "/n/../etc", true},
		{"/System/Volumes/Data/n/box/proj", "/n/box/proj", true},
		{`N:\box\work`, `N:\box\work`, false},
		{`C:\Users\u`, `C:\Users\u`, false},
		{"/net/peer", "/net/peer", false},
		{"", "", false},
	} {
		if got := wirepath.NormalizeNetNPath(tc.in); got != tc.want {
			t.Errorf("NormalizeNetNPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
		if got := wirepath.IsNetNPath(tc.in); got != tc.isNetN {
			t.Errorf("IsNetNPath(%q) = %v, want %v", tc.in, got, tc.isNetN)
		}
	}
	if runtime.GOOS == "darwin" {
		if got := wirepath.StripDarwinNFirmlink("/N/box"); got != "/n/box" {
			t.Errorf("StripDarwinNFirmlink(/N/box) = %q, want /n/box", got)
		}
	}
}

func TestJoinNetNPath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		cwd, rel  string
		peer, sub string
		kind      wirepath.MountKind
	}{
		{"/n/box/work", "a.bin", "box", "/work/a.bin", wirepath.MountPeer},
		{"/n/box/work", ".", "box", "/work/", wirepath.MountPeer},
		{"/n/box/work", "..", "box", "/", wirepath.MountPeer},
		{"/n/box/work", "../other/a.bin", "box", "/other/a.bin", wirepath.MountPeer},
		{"/n/box/work", "../../other/a.bin", "", "", wirepath.MountInvalid},
		{"/System/Volumes/Data/n/box/work", ".", "box", "/work/", wirepath.MountPeer},
		{"/System/Volumes/Data", "n/box/a.bin", "box", "/a.bin", wirepath.MountPeer},
		{"/System/Volumes/Data", "n/box/../other/a.bin", "", "", wirepath.MountInvalid},
		{"/", "n/box/a.bin", "box", "/a.bin", wirepath.MountPeer},
		{"/", "n/box/dir/sub/..", "box", "/dir/", wirepath.MountPeer},
		{"/", "n/box/../other/a.bin", "", "", wirepath.MountInvalid},
		{"/", "n/box/../../etc/passwd", "", "", wirepath.MountInvalid},
		{"/", "n/", "", "", wirepath.MountRoot},
		{"/n/box/..", "a.bin", "", "", wirepath.MountInvalid},
		{"/tmp", "../n/box/a.bin", "", "", wirepath.MountNone},
		{"/", "tmp/../n/box/a.bin", "", "", wirepath.MountNone},
		{"/n/box/work", "/tmp/local.bin", "", "", wirepath.MountNone},
		{"/n/box/work", "../../../etc/passwd", "", "", wirepath.MountInvalid},
		{`N:\box\work`, "a.bin", "", "", wirepath.MountNone},
		{"/home/bob", "a.bin", "", "", wirepath.MountNone},
		{`C:\Users\bob`, "a.bin", "", "", wirepath.MountNone},
		{"", "a.bin", "", "", wirepath.MountNone},
		{"/n/box/work", "", "", "", wirepath.MountNone},
	} {
		peer, sub, kind := wirepath.JoinNetNPath(tc.cwd, tc.rel)
		if peer != tc.peer || sub != tc.sub || kind != tc.kind {
			t.Errorf("JoinNetNPath(%q, %q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.cwd, tc.rel, peer, sub, kind, tc.peer, tc.sub, tc.kind)
		}
	}
}

func TestWinFileURIDrivePath(t *testing.T) {
	t.Parallel()
	if got, ok := wirepath.WinFileURIDrivePath("/C:/Users/alice"); !ok || got != "C:/Users/alice" {
		t.Errorf("WinFileURIDrivePath = (%q, %v)", got, ok)
	}
	if got, ok := wirepath.WinFileURIDrivePath(`/C:\Users\alice`); !ok || got != "C:/Users/alice" {
		t.Errorf("WinFileURIDrivePath(backslash) = (%q, %v)", got, ok)
	}
	if got, ok := wirepath.WinFileURIDrivePath("/C:"); !ok || got != "C:/" {
		t.Errorf("WinFileURIDrivePath(/C:) = (%q, %v), want (C:/, true)", got, ok)
	}
	if _, ok := wirepath.WinFileURIDrivePath("/usr/bin"); ok {
		t.Error("WinFileURIDrivePath accepted unix path")
	}
}

func TestWinPathNormalization(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, want string
		ok       bool
	}{
		{`C:`, "/c", true},
		{`C:\`, "/c", true},
		{`C:\..\etc`, "/c/etc", true},
		{`C:\..`, "/c", true},
		{`\\?\C:\Users\alice\doc.txt`, "/c/Users/alice/doc.txt", true},
		{`C:foo`, "", false},
	} {
		if got, ok := wirepath.WinOSToWire(tc.in); ok != tc.ok || got != tc.want {
			t.Errorf("WinOSToWire(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}
	if runtime.GOOS == "windows" {
		for _, tc := range []struct {
			in, want string
		}{
			{`\\?\C:\Users\alice\doc.txt`, `/c/Users/alice/doc.txt`},
			{`D:\work\a`, `/d/work/a`},
			{`..\rel\file`, `../rel/file`},
		} {
			if got := wirepath.NormalizeReadlink(tc.in); got != tc.want {
				t.Errorf("NormalizeReadlink(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	}
}

func TestCleanTargetAndNetN(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, want string
	}{
		{"/a/b/../c", "/a/c"},
		{"/", "/"},
		{`C:\a\..\b`, `C:\b`},
		{"rel/path", "rel/path"},
		{"", "."},
	} {
		if got := wirepath.CleanTargetPath(tc.in); got != tc.want {
			t.Errorf("CleanTargetPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
	for _, tc := range []struct {
		in       string
		wantPeer string
		wantSub  string
		wantKind wirepath.MountKind
	}{
		{"/n/box/a/../b", "box", "/b", wirepath.MountPeer},
		{"/n/box/dir/sub/..", "box", "/dir/", wirepath.MountPeer},
		{"//n/box/a", "box", "/a", wirepath.MountPeer},
		{"/./n/box/a", "box", "/a", wirepath.MountPeer},
		{"/n", "", "", wirepath.MountRoot},
		{"/n/box/../other", "", "", wirepath.MountInvalid},
		{"/n/box/../box/b", "", "", wirepath.MountInvalid},
		{"/n/box/..", "", "", wirepath.MountInvalid},
		{"/n/../etc", "", "", wirepath.MountInvalid},
		{"/n/.metadata_never_index", "", "", wirepath.MountInvalid},
		{"/n/.DS_Store", "", "", wirepath.MountInvalid},
		{"/n/ box /file", "", "", wirepath.MountInvalid},
	} {
		p, sub, kind := wirepath.SplitNetNPath(tc.in)
		if kind != tc.wantKind || p != tc.wantPeer || sub != tc.wantSub {
			t.Errorf("SplitNetNPath(%q) = (%q, %q, %v), want (%q, %q, %v)",
				tc.in, p, sub, kind, tc.wantPeer, tc.wantSub, tc.wantKind)
		}
	}
	for _, local := range []string{"/a/../n/box", "/tmp/../n/box/file"} {
		if p, sub, kind := wirepath.SplitNetNPath(local); kind != wirepath.MountNone || p != "" || sub != "" {
			t.Errorf("SplitNetNPath(%q) = (%q, %q, %v), want MountNone", local, p, sub, kind)
		}
	}
	if runtime.GOOS != "windows" {
		for _, bad := range []string{"", "rel/path", "/bad\x00path"} {
			if got, err := wirepath.WirePathToOS(bad); err == nil {
				t.Errorf("WirePathToOS(%q) = %q, want error", bad, got)
			}
		}
	}
}

func TestValidPeerName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		ok   bool
	}{
		{"box", true},
		{"p1", true},
		{"dev-01.lan_2", true},
		{"version", true},
		{"a", false},
		{"self", false},
		{"cp", false},
		{"ps", false},
		{"fwd", false},
		{"open", false},
		{"clip", false},
		{"wake", false},
		{"peer", false},
		{"daemon", false},
		{"help", false},
		{"", false},
		{"Upper", false},
		{"-bad", false},
		{".bad", false},
	} {
		if got := wirepath.ValidPeerName(tc.name); got != tc.ok {
			t.Errorf("ValidPeerName(%q) = %v, want %v", tc.name, got, tc.ok)
		}
	}
}

func TestOSC7URIAndPeerToLocal(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in   string
		peer string
		want string
		ok   bool
	}{
		{"file://box/home/me", "box", "/home/me", true},
		{"file://box.local/home/me", "box", "/home/me", true},
		{"file://localhost/home/me", "box", "/home/me", true},
		{"file:///C:/Users/user", "win", "/C:/Users/user", true},
		{"FILE:///C:/Users/a%20b%25c", "win", "/C:/Users/a b%c", true},
		{"file://box/tmp/a%23b%3Fc", "box", "/tmp/a#b?c", true},
		{"file://other/home/x", "box", "", false},
		{"file://DESKTOP-1/C:/Users/user", "win", "", false},
		{"file://box/tmp/a#b", "box", "", false},
		{"file://box/tmp/a?b", "box", "", false},
		{"file:/etc/hosts", "box", "", false},
		{"file://user@box/tmp", "box", "", false},
		{"file://box:22/tmp", "box", "", false},
		{"file://box//share/x", "box", "", false},
		{"file://box/tmp/a%2fb", "box", "", false},
		{"file://box/tmp/a%00b", "box", "", false},
		{"file://box/tmp/a%07b", "box", "", false},
		{"file://box/tmp/100%_bad", "box", "", false},
		{"kitty-shell-cwd://box/tmp", "box", "", false},
	} {
		got, ok := wirepath.ParseOSC7URI(tc.in, tc.peer)
		if ok != tc.ok || got != tc.want {
			t.Errorf("ParseOSC7URI(%q, %q) = (%q, %v), want (%q, %v)", tc.in, tc.peer, got, ok, tc.want, tc.ok)
		}
	}

	for _, tc := range []struct {
		host, path, want string
		ok               bool
	}{
		{"mac.local", "/n/box/home/me", "file://mac.local/n/box/home/me", true},
		{"", "/n/box/tmp", "file:///n/box/tmp", true},
		{"mac.local", "/n/box/a b%c#d?e;한글", "file://mac.local/n/box/a%20b%25c%23d%3Fe;%ED%95%9C%EA%B8%80", true},
		{"mac.local", "rel/path", "", false},
		{"mac.local", "//share/x", "", false},
		{"mac.local", "/tmp/a\x07b", "", false},
		{".", "/tmp", "", false},
		{"bad host", "/tmp", "", false},
		{"bad/host", "/tmp", "", false},
	} {
		got, ok := wirepath.FormatFileURI(tc.host, tc.path)
		if ok != tc.ok || got != tc.want {
			t.Errorf("FormatFileURI(%q, %q) = (%q, %v), want (%q, %v)", tc.host, tc.path, got, ok, tc.want, tc.ok)
		}
		if ok {
			if round, rok := wirepath.ParseOSC7URI(got, tc.host); !rok || round != tc.path {
				t.Errorf("ParseOSC7URI(FormatFileURI(%q, %q)=%q) = (%q, %v)", tc.host, tc.path, got, round, rok)
			}
		}
	}

	for _, tc := range []struct {
		remote, peer, self, peerOS, want string
		ok                               bool
	}{
		{"/home/me/proj", "box", "mac", "linux", "/n/box/home/me/proj", true},
		{"/", "box", "mac", "linux", "/n/box", true},
		{"/a/../b", "box", "mac", "linux", "/n/box/b", true},
		{"/n/mac/Users/me/proj", "box", "mac", "linux", "/Users/me/proj", true},
		{"/n/mac", "box", "mac", "linux", "/", true},
		{"/n/win/c/Users/user", "box", "mac", "linux", "/n/win/c/Users/user", true},
		{"/System/Volumes/Data/n/mac/Users/me", "box", "mac", "linux", "/Users/me", true},
		{"/N/box2/x", "box", "mac", "linux", "/n/box/N/box2/x", true},
		{"/N/box2/x", "mbp", "mac", "darwin", "/n/box2/x", true},
		{"/n", "box", "mac", "linux", "/n", true},
		{"/n/bad/../../x", "box", "mac", "linux", "", false},
		{"/C:/Users/user/proj", "win", "mac", "windows", "/n/win/c/Users/user/proj", true},
		{"/C:/", "win", "mac", "windows", "/n/win/c", true},
		{"/share/x", "win", "mac", "windows", "", false},
		{"/home/me", "x", "mac", "linux", "", false},
	} {
		got, ok := wirepath.PeerToLocal(tc.remote, tc.peer, tc.self, tc.peerOS, "")
		if ok != tc.ok || got != tc.want {
			t.Errorf("PeerToLocal(%q, %q, %q, %q) = (%q, %v), want (%q, %v)", tc.remote, tc.peer, tc.self, tc.peerOS, got, ok, tc.want, tc.ok)
		}
	}
}

func TestMatchFileURIHostGolden(t *testing.T) {
	t.Parallel()
	data, err := os.ReadFile("../../testdata/fileuri_hosts.txt")
	if err != nil {
		t.Fatalf("read golden table: %v", err)
	}
	count := 0
	for i, line := range strings.Split(strings.TrimSuffix(string(data), "\n"), "\n") {
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		parts := strings.Split(line, "\t")
		if len(parts) != 3 {
			t.Fatalf("line %d: malformed row %q", i+1, line)
		}
		want := parts[2] == "true"
		if parts[2] != "true" && parts[2] != "false" {
			t.Fatalf("line %d: invalid bool %q", i+1, parts[2])
		}
		count++
		if got := wirepath.MatchFileURIHost(parts[0], parts[1]); got != want {
			t.Errorf("line %d: MatchFileURIHost(%q, %q) = %v, want %v", i+1, parts[0], parts[1], got, want)
		}
	}
	if count == 0 {
		t.Fatal("golden table has no cases")
	}
}

func TestParseFileURI(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw           string
		allowWinDrive bool
		allowFrag     bool
		wantHost      string
		wantPath      string
		wantFrag      string
		wantHasFrag   bool
		wantOK        bool
	}{
		{"file:///work/100%.go#L2", false, true, "", "/work/100%.go", "L2", true, true},
		{"file:///work/100%25.go#L2", false, true, "", "/work/100%.go", "L2", true, true},
		{"file://box/work/a%23b.go", false, true, "box", "/work/a#b.go", "", false, true},
		{"file://C:/dir/a.go#L5", true, true, "", "/C:/dir/a.go", "L5", true, true},
		{"file://C:/dir/a.go#L5", false, true, "C", "/dir/a.go", "L5", true, true},
		{"file:///work/a.go?#L1", false, true, "", "", "", false, false},
		{"file:///work/a.go?x=1#L1", false, true, "", "", "", false, false},
		{"file:///work/a.go#L1", false, false, "", "", "", false, false},
		{"file:///work%2Fa.go#L1", false, true, "", "", "", false, false},
		{"file:///work/a.go#%ZZ", false, true, "", "", "", false, false},
	} {
		h, p, f, hasF, ok := wirepath.ParseFileURI(tc.raw, tc.allowWinDrive, tc.allowFrag)
		if ok != tc.wantOK || h != tc.wantHost || p != tc.wantPath || f != tc.wantFrag || hasF != tc.wantHasFrag {
			t.Errorf("ParseFileURI(%q, %v, %v) = (%q, %q, %q, %v, %v), want (%q, %q, %q, %v, %v)",
				tc.raw, tc.allowWinDrive, tc.allowFrag, h, p, f, hasF, ok,
				tc.wantHost, tc.wantPath, tc.wantFrag, tc.wantHasFrag, tc.wantOK)
		}
	}
}

func TestCheckMountedContainment(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("symlink containment test uses Unix symlinks")
	}
	t.Parallel()
	root := t.TempDir()
	peerRoot := filepath.Join(root, "box")
	inside := filepath.Join(peerRoot, "proj")
	outside := t.TempDir()
	if err := os.MkdirAll(inside, 0o755); err != nil {
		t.Fatal(err)
	}
	escapeLink := filepath.Join(peerRoot, "escape")
	if err := os.Symlink(outside, escapeLink); err != nil {
		t.Fatal(err)
	}
	if err := wirepath.CheckMountedContainment(peerRoot, inside); err != nil {
		t.Errorf("CheckMountedContainment(inside) = %v, want nil", err)
	}
	if err := wirepath.CheckMountedContainment(peerRoot, escapeLink); err == nil {
		t.Errorf("CheckMountedContainment(escape) = nil, want error")
	}
}

func TestStripNetNHomeAndResolveSelfHome(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in       string
		wantRest string
		wantCut  bool
		wantStrp string
	}{
		{"/~", "", true, "~"},
		{"/~/", "", true, "~/"},
		{"/~/proj/a.txt", "proj/a.txt", true, "~/proj/a.txt"},
		{"/~user", "", false, "/~user"},
		{"/home/alice", "", false, "/home/alice"},
		{"/", "", false, "/"},
	} {
		if rest, ok := wirepath.CutNetNHome(tc.in); ok != tc.wantCut || rest != tc.wantRest {
			t.Errorf("CutNetNHome(%q) = (%q, %v), want (%q, %v)", tc.in, rest, ok, tc.wantRest, tc.wantCut)
		}
		if got := wirepath.StripNetNHome(tc.in); got != tc.wantStrp {
			t.Errorf("StripNetNHome(%q) = %q, want %q", tc.in, got, tc.wantStrp)
		}
	}

	// Lexical /~/.. cannot collapse above ~ to peer root, while staying within ~ works.
	for _, bad := range []string{
		"/n/box/~/..",
		"/n/box/~/../etc/passwd",
		"/n/box/./~/../etc/passwd",
		"/n/box/~/proj/../../bob/a.txt",
		"/n/box/a/../~/../etc/passwd",
	} {
		if _, _, kind := wirepath.SplitNetNPath(bad); kind != wirepath.MountInvalid {
			t.Errorf("SplitNetNPath(%q) = %v, want MountInvalid", bad, kind)
		}
	}
	for _, tc := range []struct{ cwd, rel string }{
		{"/n/box/~/proj", "../../bob/a.txt"},
		{"/n/box/a", "../~/../etc"},
	} {
		if _, _, kind := wirepath.JoinNetNPath(tc.cwd, tc.rel); kind != wirepath.MountInvalid {
			t.Errorf("JoinNetNPath(%q, %q) = %v, want MountInvalid", tc.cwd, tc.rel, kind)
		}
	}
	if peer, sub, kind := wirepath.SplitNetNPath("/n/box/~/proj/../a.txt"); kind != wirepath.MountPeer || peer != "box" || sub != "/~/a.txt" {
		t.Errorf("SplitNetNPath(within ~) = (%q, %q, %v), want (box, /~/a.txt, MountPeer)", peer, sub, kind)
	}
	if peer, sub, kind := wirepath.SplitNetNPath("/n/box/a/~/../b"); kind != wirepath.MountPeer || peer != "box" || sub != "/a/b" {
		t.Errorf("SplitNetNPath(non-leading ~) = (%q, %q, %v), want (box, /a/b, MountPeer)", peer, sub, kind)
	}

	home := t.TempDir()
	proj := filepath.Join(home, "proj")
	if err := os.Mkdir(proj, 0o755); err != nil {
		t.Fatal(err)
	}
	local, realPath, err := wirepath.ResolveSelfExportPath("/~/proj", home, false)
	if err != nil || local != proj || realPath == "" {
		t.Errorf("ResolveSelfExportPath(/~/proj) = (%q, %q, %v), want %q", local, realPath, err, proj)
	}
	localHome, realHome, err := wirepath.ResolveSelfExportPath("/~", home, true)
	if err != nil || localHome != home || realHome == "" {
		t.Errorf("ResolveSelfExportPath(/~) = (%q, %q, %v), want %q", localHome, realHome, err, home)
	}
	if _, _, err := wirepath.ResolveSelfExportPath("/~/proj", "", false); err == nil {
		t.Errorf("ResolveSelfExportPath(/~/proj, empty home) = nil, want error")
	}
	if got, err := wirepath.SelfNetNToOS("/~/proj", home); err != nil || got != proj {
		t.Errorf("SelfNetNToOS(/~/proj) = (%q, %v), want (%q, nil)", got, err, proj)
	}
	for _, tc := range []struct {
		name string
		sub  string
		home string
	}{
		{"empty_home", "/~/proj", ""},
		{"relative_home", "/~/proj", "rel/home"},
		{"nul_in_sub", "/~/a\x00b", home},
	} {
		if got, err := wirepath.SelfNetNToOS(tc.sub, tc.home); err == nil {
			t.Errorf("SelfNetNToOS(%s) = %q, want error", tc.name, got)
		}
	}

	for _, tc := range []struct {
		remote   string
		selfHome string
		want     string
		ok       bool
	}{
		{"/n/mac/~/proj", "/Users/me", "/Users/me/proj", true},
		{"/n/mac/~", "/Users/me", "/Users/me", true},
		{"/n/mac/~/proj", `C:\Users\me`, "/C:/Users/me/proj", true},
		{"/n/mac/~", `C:\Users\me`, "/C:/Users/me", true},
		{"/n/mac/~/proj", "", "", false},
		{"/n/mac/~/proj", "rel/home", "", false},
	} {
		got, ok := wirepath.PeerToLocal(tc.remote, "box", "mac", "linux", tc.selfHome)
		if ok != tc.ok || got != tc.want {
			t.Errorf("PeerToLocal(%q, selfHome=%q) = (%q, %v), want (%q, %v)", tc.remote, tc.selfHome, got, ok, tc.want, tc.ok)
		}
		if ok {
			if _, fok := wirepath.FormatFileURI("", got); !fok {
				t.Errorf("FormatFileURI(%q) failed for PeerToLocal(%q, %q)", got, tc.remote, tc.selfHome)
			}
		}
	}
}
