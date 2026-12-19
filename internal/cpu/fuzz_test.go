package cpu

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

func FuzzDecodeHandshakeReq(f *testing.F) {
	if b, err := encodeHandshakeReq(cpuHandshake{
		PTY:     true,
		Rows:    24,
		Cols:    80,
		Session: "work",
		InstID:  "inst1",
		Cwd:     "/tmp",
		Term:    "xterm-256color",
		Caller:  "mac",
		Cmd:     []string{"sh", "-c", "echo hi"},
	}); err == nil {
		f.Add(b)
	}
	f.Add([]byte{})
	f.Add([]byte{0xff, 0xff, 0, 0, 0, 0, 0, 0, 0, 0})

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > cpuMaxHandshake {
			return
		}
		h, err := decodeHandshakeReq(raw)
		if err != nil {
			return
		}
		re, err := encodeHandshakeReq(h)
		if err != nil {
			t.Fatalf("re-encode valid handshake: %v", err)
		}
		if !bytes.Equal(re, raw) {
			t.Fatalf("round-trip mismatch: %x != %x", re, raw)
		}
	})
}

func FuzzDecodeHandshakeResp(f *testing.F) {
	if b, err := encodeHandshakeResp(cpuHandshakeResp{
		InstID:  "inst1",
		Host:    "ubuntu-dev",
		Resumed: true,
		Acked:   3,
		BaseMsg: 4,
		PTY:     true,
	}); err == nil {
		f.Add(b)
	}
	if b, err := encodeHandshakeResp(cpuHandshakeResp{
		InstID: "legacy-inst",
		PTY:    true,
	}); err == nil {
		f.Add(b)
	}
	f.Add([]byte{})

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > cpuMaxHandshake {
			return
		}
		r, err := decodeHandshakeResp(raw)
		if err != nil {
			return
		}
		re, err := encodeHandshakeResp(r)
		if err != nil {
			t.Fatalf("re-encode valid resp: %v", err)
		}
		if !bytes.Equal(re, raw) {
			t.Fatalf("round-trip mismatch: %x != %x", re, raw)
		}
	})
}

func FuzzDecodePeerSessions(f *testing.F) {
	f.Add(encodePeerSessions(nil))
	f.Add(encodePeerSessions([]PeerSessions{
		{Peer: "mac"},
		{Peer: "box", Lines: []string{"build\trunning\tfalse\tfalse\t5\tmake"}},
		{Peer: "down", Err: errors.New("unreachable")},
	}))
	f.Add(encodePeerSessions([]PeerSessions{{
		Peer:  strings.Repeat("x", 70000),
		Err:   errors.New(strings.Repeat("y", 70000)),
		Lines: []string{strings.Repeat("z", 70000)},
	}}))
	f.Add([]byte{})
	f.Add([]byte{0xff, 0xff})

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 64<<10 {
			return
		}
		got, err := decodePeerSessions(raw)
		if err != nil {
			return
		}
		if re := encodePeerSessions(got); !bytes.Equal(re, raw) {
			t.Fatalf("round-trip mismatch: %x != %x", re, raw)
		}
	})
}

func FuzzCWDFilter(f *testing.F) {
	f.Add([]byte("\x1b]7;file://box/home/me\x07"))
	f.Add([]byte("\x1b]7;file://box/a%20b\x1b\\"))
	f.Add([]byte("\x1b]7;file://box/a\x1b[0m"))
	f.Add([]byte("\x1b]7;file:///C:/Users/user\x07"))
	f.Add([]byte("\x1b]8;;file:///etc/hosts\x07h\x1b]8;;\x07"))

	f.Fuzz(func(t *testing.T, raw []byte) {
		if len(raw) > 32<<10 {
			return
		}
		f1 := &cwdFilter{peer: "box", self: "mac", peerOS: "linux", host: "mac.local"}
		var out1, scratch []byte
		for off := 0; off < len(raw); off += 7 {
			end := min(off+7, len(raw))
			scratch = f1.process(raw[off:end], scratch)
			if len(f1.held) > maxOSCCwdBytes+1 {
				t.Fatalf("held exceeded bound: %d", len(f1.held))
			}
			out1 = append(out1, scratch...)
		}
		out1 = f1.end(out1, "")

		f2 := &cwdFilter{peer: "box", self: "mac", peerOS: "linux", host: "mac.local"}
		out2 := f2.process(raw, nil)
		out2 = f2.end(out2, "")
		if !bytes.Equal(out1, out2) {
			t.Fatalf("chunking changed output: %q != %q", out1, out2)
		}
		if !bytes.Contains(raw, []byte("\x1b]7;")) && !bytes.Equal(out2, raw) {
			t.Fatalf("non-OSC7 input modified: %q -> %q", raw, out2)
		}
	})
}
