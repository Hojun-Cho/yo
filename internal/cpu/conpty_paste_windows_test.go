//go:build windows

package cpu

import (
	"bytes"
	"io"
	"strings"
	"sync/atomic"
	"testing"
	"testing/iotest"
)

func TestDECModeReaderStrips9001(t *testing.T) {
	t.Parallel()
	in := "\x1b[?9001h\x1b[?1004hhi\x1b[?2004;9001h\x1b]0;title \x1b[?9001h\x07\x1b\x1b[?9001hworld\x1b[?9001x\x1b[?9001;1049l\x1b[?90"
	wantOut := "\x1b[?1004hhi\x1b[?2004h\x1b]0;title \x1b[?9001h\x07\x1bworld\x1b[?9001x\x1b[?1049l\x1b[?90"

	for _, tc := range []struct {
		name string
		src  func() io.Reader
	}{
		{"full", func() io.Reader { return strings.NewReader(in) }},
		{"one_byte", func() io.Reader { return iotest.OneByteReader(strings.NewReader(in)) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var flags atomic.Uint32
			r := &decModeReader{r: tc.src(), flags: &flags}
			got, err := io.ReadAll(r)
			if err != nil {
				t.Fatalf("ReadAll: %v", err)
			}
			if string(got) != wantOut {
				t.Errorf("ReadAll = %q, want %q", got, wantOut)
			}
			if flags.Load() != decMode2004 {
				t.Errorf("flags = %#x, want %#x", flags.Load(), decMode2004)
			}
		})
	}
}

func TestW32PasteEncoder(t *testing.T) {
	t.Parallel()
	const (
		w32BPStart = "\x1b[0;0;27;1;0;1_\x1b[0;0;0;0;0;1_" +
			"\x1b[0;0;91;1;0;1_\x1b[0;0;0;0;0;1_" +
			"\x1b[0;0;50;1;0;1_\x1b[0;0;0;0;0;1_" +
			"\x1b[0;0;48;1;0;1_\x1b[0;0;0;0;0;1_" +
			"\x1b[0;0;48;1;0;1_\x1b[0;0;0;0;0;1_" +
			"\x1b[0;0;126;1;0;1_\x1b[0;0;0;0;0;1_"
		w32BPEnd = "\x1b[0;0;27;1;0;1_\x1b[0;0;0;0;0;1_" +
			"\x1b[0;0;91;1;0;1_\x1b[0;0;0;0;0;1_" +
			"\x1b[0;0;50;1;0;1_\x1b[0;0;0;0;0;1_" +
			"\x1b[0;0;48;1;0;1_\x1b[0;0;0;0;0;1_" +
			"\x1b[0;0;49;1;0;1_\x1b[0;0;0;0;0;1_" +
			"\x1b[0;0;126;1;0;1_\x1b[0;0;0;0;0;1_"
		w32A    = "\x1b[0;0;97;1;0;1_\x1b[0;0;0;0;0;1_"
		w32Han  = "\x1b[0;0;54620;1;0;1_\x1b[0;0;0;0;0;1_"
		w32Surr = "\x1b[0;0;55296;1;0;1_\x1b[0;0;56320;1;0;1_\x1b[0;0;0;0;0;1_"
	)

	for _, tc := range []struct {
		name   string
		active bool
		chunks []string
		want   string
	}{
		{
			name:   "inactive_passthrough",
			active: false,
			chunks: []string{bpStart + `C:\a.png` + bpEnd},
			want:   bpStart + `C:\a.png` + bpEnd,
		},
		{
			name:   "lone_esc_and_csi_never_held",
			active: true,
			chunks: []string{"\x1b", "[", "A"},
			want:   "\x1b[A",
		},
		{
			name:   "ascii_korean_and_surrogate_split_utf8",
			active: true,
			chunks: []string{"hi\x1b[20", "0~a\xed\x95", "\x9c\xf0\x90", "\x80\x80\x1b[20", "1~tail"},
			want:   "hi" + w32BPStart + w32A + w32Han + w32Surr + w32BPEnd + "tail",
		},
		{
			name:   "start_prefix_mismatch_flushes_raw",
			active: true,
			chunks: []string{"\x1b[20", "X"},
			want:   "\x1b[20X",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var enc w32PasteEncoder
			var out bytes.Buffer
			for _, ch := range tc.chunks {
				if err := enc.write([]byte(ch), tc.active, func(p []byte) error {
					out.Write(p)
					return nil
				}); err != nil {
					t.Fatalf("write(%q): %v", ch, err)
				}
			}
			if out.String() != tc.want {
				t.Errorf("got %q, want %q", out.String(), tc.want)
			}
			var post bytes.Buffer
			if err := enc.write([]byte("\x1b[A"), tc.active, func(p []byte) error {
				post.Write(p)
				return nil
			}); err != nil {
				t.Fatalf("post write: %v", err)
			}
			if post.String() != "\x1b[A" {
				t.Errorf("post-paste write = %q, want raw %q", post.String(), "\x1b[A")
			}
		})
	}
}
