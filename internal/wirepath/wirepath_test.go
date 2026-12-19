package wirepath_test

import (
	"errors"
	"os"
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
		isMount   bool
		ok        bool
	}{
		{"/n/box/work", "a.bin", "box", "/work/a.bin", true, true},
		{"/n/box/work", ".", "box", "/work/", true, true},
		{"/n/box/work", "..", "box", "/", true, true},
		{"/n/box/work", "../other/a.bin", "box", "/other/a.bin", true, true},
		{"/n/box/work", "../../other/a.bin", "", "", true, false},
		{"/System/Volumes/Data/n/box/work", ".", "box", "/work/", true, true},
		{"/System/Volumes/Data", "n/box/a.bin", "box", "/a.bin", true, true},
		{"/System/Volumes/Data", "n/box/../other/a.bin", "", "", true, false},
		{"/", "n/box/a.bin", "box", "/a.bin", true, true},
		{"/", "n/box/dir/sub/..", "box", "/dir/", true, true},
		{"/", "n/box/../other/a.bin", "", "", true, false},
		{"/", "n/box/../../etc/passwd", "", "", true, false},
		{"/", "n/", "", "", true, true},
		{"/n/box/..", "a.bin", "", "", true, false},
		{"/tmp", "../n/box/a.bin", "", "", false, false},
		{"/", "tmp/../n/box/a.bin", "", "", false, false},
		{"/n/box/work", "/tmp/local.bin", "", "", false, false},
		{"/n/box/work", "../../../etc/passwd", "", "", true, false},
		{`N:\box\work`, "a.bin", "", "", false, false},
		{"/home/bob", "a.bin", "", "", false, false},
		{`C:\Users\bob`, "a.bin", "", "", false, false},
		{"", "a.bin", "", "", false, false},
		{"/n/box/work", "", "", "", false, false},
	} {
		peer, sub, isMount, ok := wirepath.JoinNetNPath(tc.cwd, tc.rel)
		if peer != tc.peer || sub != tc.sub || isMount != tc.isMount || ok != tc.ok {
			t.Errorf("JoinNetNPath(%q, %q) = (%q, %q, %v, %v), want (%q, %q, %v, %v)",
				tc.cwd, tc.rel, peer, sub, isMount, ok, tc.peer, tc.sub, tc.isMount, tc.ok)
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
		wantOK   bool
	}{
		{"/n/box/a/../b", "box", "/b", true},
		{"/n/box/dir/sub/..", "box", "/dir/", true},
		{"//n/box/a", "box", "/a", true},
		{"/./n/box/a", "box", "/a", true},
		{"/n/box/../other", "", "", false},
		{"/n/box/../box/b", "", "", false},
		{"/n/box/..", "", "", false},
		{"/n/../etc", "", "", false},
		{"/n/.metadata_never_index", "", "", false},
		{"/n/.DS_Store", "", "", false},
		{"/n/ box /file", "", "", false},
	} {
		p, sub, isMount, ok := wirepath.SplitNetNPath(tc.in)
		if !isMount || ok != tc.wantOK || p != tc.wantPeer || sub != tc.wantSub {
			t.Errorf("SplitNetNPath(%q) = (%q, %q, mount=%v, ok=%v), want (%q, %q, mount=true, ok=%v)",
				tc.in, p, sub, isMount, ok, tc.wantPeer, tc.wantSub, tc.wantOK)
		}
	}
	for _, local := range []string{"/a/../n/box", "/tmp/../n/box/file"} {
		if p, sub, isMount, ok := wirepath.SplitNetNPath(local); isMount || ok || p != "" || sub != "" {
			t.Errorf("SplitNetNPath(%q) = (%q, %q, mount=%v, ok=%v), want non-mount", local, p, sub, isMount, ok)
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

func FuzzWirePathConversions(f *testing.F) {
	for _, s := range []string{
		"/", "/c", "/c/Users/alice/doc.txt", "/n/box/foo", "/c/CON/a",
		"/c/../escape", `/c/foo\bar`, `/C:/Users/alice/doc.txt`, `/C:`, `C:\Users\alice`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		if got, err := wirepath.WinWireToOS(s); err == nil && got != "/" {
			if _, ok := wirepath.WinOSToWire(got); !ok {
				t.Fatalf("WinOSToWire(%q) = false after WinWireToOS(%q)", got, s)
			}
		}
		if p, ok := wirepath.WinFileURIDrivePath(s); ok && len(p) < 3 {
			t.Fatalf("WinFileURIDrivePath(%q) = %q too short", s, p)
		}
		checkWireRoundTrip := func(w string) {
			osPath, err := wirepath.WirePathToOS(w)
			if err != nil {
				return
			}
			if osPath == "" {
				t.Fatalf("WirePathToOS(%q) returned empty path", w)
			}
			if osPath != "/" {
				if w2, ok2 := wirepath.OSPathToWire(osPath); !ok2 || w2 == "" || w2[0] != '/' {
					t.Fatalf("OSPathToWire(WirePathToOS(%q)=%q) = (%q, %v)", w, osPath, w2, ok2)
				}
			}
		}
		if w, ok := wirepath.OSPathToWire(s); ok {
			if w == "" || w[0] != '/' {
				t.Fatalf("OSPathToWire(%q) = %q invalid", s, w)
			}
			checkWireRoundTrip(w)
		}
		if strings.HasPrefix(s, "/") {
			checkWireRoundTrip(s)
		}
		if w, ok := wirepath.WinOSToWire(s); ok && (len(w) < 2 || w[0] != '/') {
			t.Fatalf("WinOSToWire(%q) = %q invalid", s, w)
		}
	})
}

func FuzzNormalizeAndSplit(f *testing.F) {
	for _, s := range []string{
		"N:", `N:\peer\file`, `N:\..\n\box`, "N:rel", "/System/Volumes/Data/n/box/proj",
		"main.go:42:7", "https://example.com:443", `C:\src\app.go:10`, "C://foo.go:10",
		"file:///Users/alice/a%20b.txt", "file:///tmp/a%00b", `C:\a\..\b`, `~\Documents\spec.md`,
	} {
		f.Add(s)
	}
	f.Fuzz(func(t *testing.T, s string) {
		norm := wirepath.NormalizeNetNPath(s)
		if wirepath.NormalizeNetNPath(norm) != norm {
			t.Fatalf("NormalizeNetNPath not idempotent: %q -> %q", s, norm)
		}
		if wirepath.IsNetNPath(s) && norm != "/n" && !strings.HasPrefix(norm, "/n/") {
			t.Fatalf("IsNetNPath(%q)=true but NormalizeNetNPath=%q", s, norm)
		}
		spPeer, spSub, isMount, spOK := wirepath.SplitNetNPath(s)
		if isMount != wirepath.IsNetNPath(s) {
			t.Fatalf("SplitNetNPath(%q) isMount=%v, want IsNetNPath=%v", s, isMount, wirepath.IsNetNPath(s))
		}
		if isMount && spOK && spPeer != "" && !strings.HasPrefix(spSub, "/") {
			t.Fatalf("SplitNetNPath(%q) = (%q, %q), sub must start with /", s, spPeer, spSub)
		}
		if p, ok := wirepath.ParseFileURIPath(s, "BOX-HOST", true); ok && strings.IndexByte(p, 0) >= 0 {
			t.Fatalf("ParseFileURIPath(%q) = %q contains NUL", s, p)
		}
		cleaned := wirepath.CleanTargetPath(s)
		if again := wirepath.CleanTargetPath(cleaned); again != cleaned {
			t.Fatalf("CleanTargetPath not idempotent: %q -> %q -> %q", s, cleaned, again)
		}
		if wirepath.IsWinDrivePath(s) && !wirepath.IsWinDrivePath(cleaned) {
			t.Fatalf("CleanTargetPath(%q) = %q lost drive prefix", s, cleaned)
		}
	})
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
		got, ok := wirepath.PeerToLocal(tc.remote, tc.peer, tc.self, tc.peerOS)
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

func FuzzOSC7RoundTrip(f *testing.F) {
	for _, tc := range [][2]string{
		{"mac.local", "/n/box/home/me"},
		{"", "/n/win/c/Users/a b%c#d?e"},
		{"host", "/n/box/한글;dir"},
	} {
		f.Add(tc[0], tc[1])
	}
	f.Fuzz(func(t *testing.T, host, p string) {
		uri, ok := wirepath.FormatFileURI(host, p)
		if !ok {
			return
		}
		got, ok := wirepath.ParseOSC7URI(uri, host)
		if !ok || got != p {
			t.Fatalf("ParseOSC7URI(FormatFileURI(%q, %q) = %q) = (%q, %v)", host, p, uri, got, ok)
		}
	})
}
