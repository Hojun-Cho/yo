package cpu

import (
	"bytes"
	"strings"
	"testing"
)

func TestCPUEscapeFilter(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name     string
		chunks   []string
		wantOut  string
		wantDet  bool
		wantHelp bool
	}{
		{
			name:    "detach_at_start",
			chunks:  []string{"~."},
			wantDet: true,
		},
		{
			name:    "detach_split_chunks_after_cr",
			chunks:  []string{"ls\r", "~", "."},
			wantOut: "ls\r",
			wantDet: true,
		},
		{
			name:    "detach_after_lf",
			chunks:  []string{"hi\n~.ignored"},
			wantOut: "hi\n",
			wantDet: true,
		},
		{
			name:    "literal_tilde_midline",
			chunks:  []string{"echo ~.\n"},
			wantOut: "echo ~.\n",
		},
		{
			name:    "double_tilde_sends_one",
			chunks:  []string{"~~."},
			wantOut: "~.",
		},
		{
			name:     "help_keeps_line_start",
			chunks:   []string{"~?", "~."},
			wantDet:  true,
			wantHelp: true,
		},
		{
			name:    "unknown_escape_passes_through",
			chunks:  []string{"~x~."},
			wantOut: "~x~.",
		},
		{
			name:    "tilde_newline_rearms_line_start",
			chunks:  []string{"~\n~."},
			wantOut: "~\n",
			wantDet: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var f cpuEscapeFilter
			var got []byte
			var items []stdinItem
			var detached, help bool
			for _, ch := range tc.chunks {
				var d, h bool
				items, d, h = f.processItems([]byte(ch), items)
				for _, it := range items {
					got = append(got, it.data...)
				}
				if h {
					help = true
				}
				if d {
					detached = true
					break
				}
			}
			if string(got) != tc.wantOut || detached != tc.wantDet || help != tc.wantHelp {
				t.Errorf("got (%q, detach=%v, help=%v), want (%q, detach=%v, help=%v)",
					string(got), detached, help, tc.wantOut, tc.wantDet, tc.wantHelp)
			}
		})
	}
}

func TestCPUEscapeFilterPaste(t *testing.T) {
	t.Parallel()
	cases := []struct {
		name      string
		chunks    []string
		wantItems []stdinItem
		wantDet   bool
	}{
		{
			name:   "single_line_paste_captured",
			chunks: []string{"ls ", bpStart + "/Users/u/a.png" + bpEnd, "\r"},
			wantItems: []stdinItem{
				{data: []byte("ls ")},
				{data: []byte("/Users/u/a.png"), paste: true},
				{data: []byte("\r")},
			},
		},
		{
			name:   "split_end_marker_captured",
			chunks: []string{bpStart + "/Users/u/a.png\x1b[20", "1~"},
			wantItems: []stdinItem{
				{data: []byte("/Users/u/a.png"), paste: true},
			},
		},
		{
			name:   "tilde_dot_inside_paste_does_not_detach",
			chunks: []string{bpStart + "line1\n~.\nline2" + bpEnd},
			wantItems: []stdinItem{
				{data: []byte(bpStart + "line1\n~.\nline2" + bpEnd)},
			},
		},
		{
			name:   "lone_esc_and_arrow_never_held",
			chunks: []string{"\x1b", "[A"},
			wantItems: []stdinItem{
				{data: []byte("\x1b")},
				{data: []byte("[A")},
			},
		},
		{
			name:   "oversize_paste_spills_to_stream",
			chunks: []string{bpStart + strings.Repeat("x", maxPasteInspectBytes+10) + bpEnd},
			wantItems: []stdinItem{
				{data: []byte(bpStart + strings.Repeat("x", maxPasteInspectBytes+10) + bpEnd)},
			},
		},
		{
			name:   "pending_tilde_flushed_before_paste",
			chunks: []string{"~", bpStart + "/Users/u/a.png" + bpEnd},
			wantItems: []stdinItem{
				{data: []byte("~")},
				{data: []byte("/Users/u/a.png"), paste: true},
			},
		},
		{
			name:   "split_start_marker_captured",
			chunks: []string{"ls \x1b[20", "0~/Users/u/a.png" + bpEnd},
			wantItems: []stdinItem{
				{data: []byte("ls ")},
				{data: []byte("/Users/u/a.png"), paste: true},
			},
		},
		{
			name:   "split_start_marker_3_bytes_suppresses_tilde_dot",
			chunks: []string{"\x1b[2", "00~line1\n~.\nline2" + bpEnd},
			wantItems: []stdinItem{
				{data: []byte(bpStart + "line1\n~.\nline2" + bpEnd)},
			},
		},
		{
			name:   "split_insert_key_flushed_intact",
			chunks: []string{"\x1b[2", "~"},
			wantItems: []stdinItem{
				{data: []byte("\x1b[2~")},
			},
		},
		{
			name:    "detach_works_after_paste",
			chunks:  []string{bpStart + "/Users/u/a.png" + bpEnd, "\n~."},
			wantDet: true,
			wantItems: []stdinItem{
				{data: []byte("/Users/u/a.png"), paste: true},
				{data: []byte("\n")},
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			f := cpuEscapeFilter{pasteEnabled: true}
			var all []stdinItem
			var scratch []stdinItem
			var detached bool
			for _, ch := range tc.chunks {
				var d bool
				scratch, d, _ = f.processItems([]byte(ch), scratch)
				for _, it := range scratch {
					all = append(all, stdinItem{data: bytes.Clone(it.data), paste: it.paste})
				}
				if d {
					detached = true
					break
				}
			}
			if detached != tc.wantDet {
				t.Fatalf("detach = %v, want %v", detached, tc.wantDet)
			}
			if len(all) != len(tc.wantItems) {
				t.Fatalf("items len = %d (%+v), want %d (%+v)", len(all), all, len(tc.wantItems), tc.wantItems)
			}
			for i := range all {
				if all[i].paste != tc.wantItems[i].paste || !bytes.Equal(all[i].data, tc.wantItems[i].data) {
					t.Errorf("item[%d] = (%q, paste=%v), want (%q, paste=%v)",
						i, all[i].data, all[i].paste, tc.wantItems[i].data, tc.wantItems[i].paste)
				}
			}
		})
	}
}
