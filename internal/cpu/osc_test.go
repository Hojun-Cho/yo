package cpu

import (
	"bytes"
	"strings"
	"testing"
)

func TestCWDFilter(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name     string
		peer     string
		peerHost string
		self     string
		peerOS   string
		host     string
		localCwd string
		chunks   []string
		want     string
	}{
		{
			name:     "bel_split_across_chunks_and_restore",
			peer:     "box",
			self:     "mac",
			peerOS:   "linux",
			host:     "mac.local",
			localCwd: "/Users/me/proj",
			chunks:   []string{"pre\x1b]7;file://box/ho", "me/a\x07post"},
			want:     "pre\x1b]7;file://mac.local/n/box/home/a\x07post\x1b]7;file://mac.local/Users/me/proj\x1b\\",
		},
		{
			name:     "st_percent_encoding_roundtrip",
			peer:     "box",
			self:     "mac",
			peerOS:   "linux",
			host:     "mac.local",
			localCwd: "/Users/me",
			chunks:   []string{"\x1b]7;file://box/a%20b%25c\x1b\\"},
			want:     "\x1b]7;file://mac.local/n/box/a%20b%25c\x1b\\\x1b]7;file://mac.local/Users/me\x1b\\",
		},
		{
			name:   "strip_self_loopback",
			peer:   "box",
			self:   "mac",
			peerOS: "linux",
			host:   "mac.local",
			chunks: []string{"\x1b]7;file://box/n/mac/Users/me/proj\x07"},
			want:   "\x1b]7;file://mac.local/Users/me/proj\x07",
		},
		{
			name:   "keep_other_peer_nested",
			peer:   "box",
			self:   "mac",
			peerOS: "linux",
			host:   "mac.local",
			chunks: []string{"\x1b]7;file://box/n/win/c/Users/user\x07"},
			want:   "\x1b]7;file://mac.local/n/win/c/Users/user\x07",
		},
		{
			name:   "windows_drive_and_unc_passthrough",
			peer:   "win",
			self:   "mac",
			peerOS: "windows",
			host:   "mac.local",
			chunks: []string{
				"\x1b]7;file:///C:/Users/user/my%20app\x1b\\",
				"\x1b]7;file://srv/share/x\x07",
			},
			want: "\x1b]7;file://mac.local/n/win/c/Users/user/my%20app\x1b\\\x1b]7;file://srv/share/x\x07",
		},
		{
			name:   "esc_abort_and_rescan",
			peer:   "box",
			self:   "mac",
			peerOS: "linux",
			host:   "mac.local",
			chunks: []string{
				"\x1b]7;file://box/a\x1b[0m",
				"\x1b]7;file://box/a\x1b]7;file://box/b\x07",
				"\x1b\x1b]7;file://box/c\x07",
			},
			want: "\x1b]7;file://box/a\x1b[0m" +
				"\x1b]7;file://box/a\x1b]7;file://mac.local/n/box/b\x07" +
				"\x1b\x1b]7;file://mac.local/n/box/c\x07",
		},
		{
			name:     "non_osc7_passthrough_without_restore",
			peer:     "box",
			self:     "mac",
			peerOS:   "linux",
			host:     "mac.local",
			localCwd: "/Users/me",
			chunks: []string{
				"\x1b]70;foo\x07",
				"\x1b]777;notify;hi\x07",
				"\x1b]8;;file:///etc/hosts\x07h\x1b]8;;\x07",
			},
			want: "\x1b]70;foo\x07" +
				"\x1b]777;notify;hi\x07" +
				"\x1b]8;;file:///etc/hosts\x07h\x1b]8;;\x07",
		},
		{
			name:     "unrewritten_osc7_passthrough_still_restores",
			peer:     "box",
			self:     "mac",
			peerOS:   "linux",
			host:     "mac.local",
			localCwd: "/Users/me",
			chunks: []string{
				"\x1b]7;file://other/home/x\x07",
				"\x1b]7;file://box/tmp/a#b\x07",
				"\x1b]7;file://box/tmp/a?b\x07",
				"\x1b]7;kitty-shell-cwd://box/tmp\x07",
			},
			want: "\x1b]7;file://other/home/x\x07" +
				"\x1b]7;file://box/tmp/a#b\x07" +
				"\x1b]7;file://box/tmp/a?b\x07" +
				"\x1b]7;kitty-shell-cwd://box/tmp\x07" +
				"\x1b]7;file://mac.local/Users/me\x1b\\",
		},
		{
			name:   "utf8_0x9c_does_not_terminate",
			peer:   "box",
			self:   "mac",
			peerOS: "linux",
			host:   "mac.local",
			// U+201C “ is UTF-8 0xE2 0x80 0x9C.
			chunks: []string{"\x1b]7;file://box/a\u201cb\x07"},
			want:   "\x1b]7;file://mac.local/n/box/a%E2%80%9Cb\x07",
		},
		{
			name:     "remote_hostname_differs_from_peer_alias",
			peer:     "box",
			peerHost: "ubuntu-dev",
			self:     "mac",
			peerOS:   "linux",
			host:     "mac.local",
			localCwd: "/Users/me",
			chunks:   []string{"\x1b]7;file://ubuntu-dev/home/u/proj\x1b\\"},
			want:     "\x1b]7;file://mac.local/n/box/home/u/proj\x1b\\\x1b]7;file://mac.local/Users/me\x1b\\",
		},
		{
			name:     "eof_flushes_incomplete_sequence",
			peer:     "box",
			self:     "mac",
			peerOS:   "linux",
			host:     "mac.local",
			localCwd: "/Users/me",
			chunks:   []string{"hi\x1b]7;file://box/partial"},
			want:     "hi\x1b]7;file://box/partial",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := &cwdFilter{peer: tc.peer, peerHost: tc.peerHost, self: tc.self, peerOS: tc.peerOS, host: tc.host}
			var got, scratch []byte
			for _, ch := range tc.chunks {
				scratch = f.process([]byte(ch), scratch)
				got = append(got, scratch...)
			}
			got = f.end(got, tc.localCwd)
			if string(got) != tc.want {
				t.Errorf("got %q, want %q", string(got), tc.want)
			}
		})
	}

	t.Run("byte_by_byte_split", func(t *testing.T) {
		t.Parallel()
		in := "a\x1b]7;file://box/tmp/x\x1b\\b\x1b]7;file://box/tmp/y\x07c"
		f := &cwdFilter{peer: "box", self: "mac", peerOS: "linux", host: "mac.local"}
		var got, scratch []byte
		for i := range len(in) {
			scratch = f.process([]byte{in[i]}, scratch)
			got = append(got, scratch...)
		}
		got = f.end(got, "/Users/me")
		want := "a\x1b]7;file://mac.local/n/box/tmp/x\x1b\\b\x1b]7;file://mac.local/n/box/tmp/y\x07c\x1b]7;file://mac.local/Users/me\x1b\\"
		if string(got) != want {
			t.Errorf("byte-by-byte = %q, want %q", string(got), want)
		}
	})

	t.Run("oversized_unterminated_bounded", func(t *testing.T) {
		t.Parallel()
		payload := "\x1b]7;file://box/" + strings.Repeat("a", 1<<20)
		f := &cwdFilter{peer: "box", self: "mac", peerOS: "linux", host: "mac.local"}
		var got, scratch []byte
		for off := 0; off < len(payload); off += 4096 {
			end := min(off+4096, len(payload))
			scratch = f.process([]byte(payload[off:end]), scratch)
			if len(f.held) > maxOSCCwdBytes+1 {
				t.Fatalf("held exceeded bound: %d", len(f.held))
			}
			got = append(got, scratch...)
		}
		got = f.end(got, "/Users/me")
		if !bytes.Equal(got, []byte(payload)) {
			t.Errorf("oversized passthrough mismatch: len=%d want=%d", len(got), len(payload))
		}
	})
}
