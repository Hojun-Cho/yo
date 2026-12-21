package proto_test

import (
	"strings"
	"testing"

	"github.com/Hojun-Cho/yo/internal/proto"
)

func TestValidSessionName(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in string
		ok bool
	}{
		{"work", true},
		{"dev-1.0_a", true},
		{"", false},
		{".hidden", false},
		{"-flag", false},
		{"a/b", false},
		{"a b", false},
		{"@01234567", false},
		{strings.Repeat("a", 65), false},
	} {
		if got := proto.ValidSessionName(tc.in); got != tc.ok {
			t.Errorf("ValidSessionName(%q) = %v, want %v", tc.in, got, tc.ok)
		}
	}

	for _, tc := range []struct {
		in string
		ok bool
	}{
		{"work", true},
		{"@01234567", true},
		{"@0123456789abcdef0123456789abcdef", true},
		{"@", false},
		{"@0123456", false},
		{"@0123456789abcdef0123456789abcdef0", false},
		{"@DEADBEEF", false},
		{"@0123456g", false},
		{"@../etc", false},
		{"bad/name", false},
		{".dot", false},
		{"-dash", false},
	} {
		if got := proto.ValidSessionTarget(tc.in); got != tc.ok {
			t.Errorf("ValidSessionTarget(%q) = %v, want %v", tc.in, got, tc.ok)
		}
	}
}

func TestValidatePlumbText(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		raw, want string
		ok        bool
	}{
		{"/home/me/a b.txt\r\n", "/home/me/a b.txt", true},
		{"/home/me/x\n", "/home/me/x", true},
		{strings.Repeat("a", proto.MaxPlumbBytes) + "\n", strings.Repeat("a", proto.MaxPlumbBytes), true},
		{"\r\n", "", false},
		{strings.Repeat("a", proto.MaxPlumbBytes+1), "", false},
		{"/home/\xff", "", false},
		{"/home/a\tb", "", false},
		{"/home/a\x7f", "", false},
		{"/home/a\n\n", "", false},
	} {
		got, err := proto.ValidatePlumbText(tc.raw)
		if (err == nil) != tc.ok || got != tc.want {
			t.Errorf("ValidatePlumbText(%q) = (%q, %v), want (%q, ok=%v)", tc.raw, got, err, tc.want, tc.ok)
		}
	}
}

func TestParsePlumbTarget(t *testing.T) {
	t.Parallel()
	for _, raw := range []string{
		"",
		"javascript:alert(1)",
		"JavaScript:alert(1)",
		"box:file.txt",
		"https://",
		"https://:80/x",
		"http:no-slashes",
		"vscode://file/Users/me/app.go:42:1",
		"ssh://user@host",
		"mailto:",
		"https://example.com/a b",
		"https://example.com\nhttps://evil.example",
		"https://example.com\x00",
		"c:\\Users\\me\\file.txt",
		"/etc/passwd",
		"/n",
		"/n/",
		"/n/..",
		"/n/box/../other/foo",
		"/n/.DS_Store",
		"/n/ box /foo",
		`/n/box/..\..\secret`,
		"-a Calculator",
		"file:///etc/passwd",
	} {
		if _, _, err := proto.ParsePlumbTarget(raw); err == nil {
			t.Errorf("ParsePlumbTarget(%q) succeeded, want error", raw)
		}
	}
	for _, tc := range []struct {
		raw  string
		want string
	}{
		{"https://news.ycombinator.com/item?id=1\r\n", "https://news.ycombinator.com/item?id=1"},
		{"http://localhost:8080/app", "http://localhost:8080/app"},
		{"mailto:alice@example.com", "mailto:alice@example.com"},
		{"tel:+15551234", "tel:+15551234"},
	} {
		kind, got, err := proto.ParsePlumbTarget(tc.raw)
		if err != nil || kind != proto.PlumbURL || got != tc.want {
			t.Errorf("ParsePlumbTarget(%q) = (%v, %q, %v), want (PlumbURL, %q, nil)", tc.raw, kind, got, err, tc.want)
		}
	}
	kind, p, err := proto.ParsePlumbTarget("/n/box/home/My Report.pdf\n")
	if err != nil || kind != proto.PlumbPath || p != "/n/box/home/My Report.pdf" {
		t.Fatalf("ParsePlumbTarget(path) = (%v, %q, %v)", kind, p, err)
	}
	kind, p, err = proto.ParsePlumbTarget("/n/box/a/../b")
	if err != nil || kind != proto.PlumbPath || p != "/n/box/b" {
		t.Fatalf("ParsePlumbTarget(/n/box/a/../b) = (%v, %q, %v)", kind, p, err)
	}
	kind, p, err = proto.ParsePlumbTarget("/System/Volumes/Data/n/box/doc.pdf")
	if err != nil || kind != proto.PlumbPath || p != "/n/box/doc.pdf" {
		t.Fatalf("ParsePlumbTarget(firmlink) = (%v, %q, %v)", kind, p, err)
	}
	if peer, rest, ok := proto.SplitPlumbNPath("/n/box/../other/foo"); ok {
		t.Errorf("SplitPlumbNPath(/n/box/../other/foo) = (%q, %q, %v), want false", peer, rest, ok)
	}
	if peer, rest, ok := proto.SplitPlumbNPath("/n/box/a/../b"); !ok || peer != "box" || rest != "/b" {
		t.Errorf("SplitPlumbNPath(/n/box/a/../b) = (%q, %q, %v), want (box, /b, true)", peer, rest, ok)
	}
}

func TestValidateSnarf(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name string
		in   []byte
		ok   bool
	}{
		{"empty", nil, true},
		{"ascii", []byte("hello\nworld"), true},
		{"utf8", []byte("안녕 Plan 9"), true},
		{"nul", []byte("a\x00b"), false},
		{"bad_utf8", []byte{0xff, 0xfe}, false},
	} {
		err := proto.ValidateSnarf(tc.in)
		if (err == nil) != tc.ok {
			t.Errorf("%s: ValidateSnarf = %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}
