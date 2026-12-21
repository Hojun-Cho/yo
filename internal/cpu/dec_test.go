package cpu

import (
	"strings"
	"testing"
)

func TestDECModeTrackerUpdate(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name   string
		chunks []string
		want   uint32
	}{
		{"single_enable", []string{"\x1b[?2004h\x1b[?9001h"}, decMode2004 | decMode9001},
		{"compound_and_disable", []string{"\x1b[?1049;2004;9001h", "\x1b[?1049;2004l"}, decMode9001},
		{"one_byte_splits", strings.Split("\x1b[?1000;2004;9001h", ""), decMode2004 | decMode9001},
		{"ris_resets_2004_keeps_9001", []string{"\x1b[?2004;9001h", "hello\x1bc"}, decMode9001},
		{"decstr_resets_2004_keeps_9001", []string{"\x1b[?2004;9001h", "\x1b[!p"}, decMode9001},
		{"osc_and_dcs_ignored", []string{"\x1b[?2004;9001h", "\x1b]0;\x1b[?2004l\x1bc\x07\x1bP\x1b[?2004l\x1b\\"}, decMode2004 | decMode9001},
		{"can_sub_abort_dcs", []string{"\x1b[?2004;9001h", "\x1bPunterm\x18\x1b[?2004l\x1b_unterm\x1a\x1b[?2004h"}, decMode2004 | decMode9001},
		{"esc_bel_exits_osc", []string{"\x1b]0;title\x1b\x07\x1b[?2004h"}, decMode2004},
		{"invalid_final_and_overflow", []string{"\x1b[?2004x\x1b[?999999999;2004h"}, decMode2004},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var tr decModeTracker
			var got uint32
			for _, ch := range tc.chunks {
				got = tr.update([]byte(ch))
			}
			if got != tc.want {
				t.Errorf("update(%q) = %#x, want %#x", tc.chunks, got, tc.want)
			}
		})
	}
}

func TestDECModeTrackerRewriteKeep2004(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name       string
		chunks     []string
		wantOut    string
		wantActive bool
	}{
		{
			name:       "enable_2004_untouched",
			chunks:     []string{"\x1b[?2004hhi"},
			wantOut:    "\x1b[?2004hhi",
			wantActive: true,
		},
		{
			name:       "disable_reasserts_inline",
			chunks:     []string{"\x1b[?2004lprompt"},
			wantOut:    "\x1b[?2004l\x1b[?2004hprompt",
			wantActive: false,
		},
		{
			name:       "split_csi_not_corrupted",
			chunks:     []string{"\x1b[?2004l\x1b[31", "mERR"},
			wantOut:    "\x1b[?2004l\x1b[?2004h\x1b[31mERR",
			wantActive: false,
		},
		{
			name:       "split_osc_not_swallowed",
			chunks:     []string{"\x1b[?2004l\x1b]0;my ", "title\x07"},
			wantOut:    "\x1b[?2004l\x1b[?2004h\x1b]0;my title\x07",
			wantActive: false,
		},
		{
			name:       "split_utf8_not_corrupted",
			chunks:     []string{"\x1b[?2004l\xed\x95", "\x9c"},
			wantOut:    "\x1b[?2004l\x1b[?2004h한",
			wantActive: false,
		},
		{
			name:       "ris_and_decstr_reassert",
			chunks:     []string{"\x1bc\x1b[!p"},
			wantOut:    "\x1bc\x1b[?2004h\x1b[!p\x1b[?2004h",
			wantActive: false,
		},
		{
			name:       "disable_then_reenable",
			chunks:     []string{"\x1b[?2004l\x1b[?2004h"},
			wantOut:    "\x1b[?2004l\x1b[?2004h\x1b[?2004h",
			wantActive: true,
		},
		{
			name:       "osc_title_2004l_ignored",
			chunks:     []string{"\x1b]0;\x1b[?2004l\x07"},
			wantOut:    "\x1b]0;\x1b[?2004l\x07",
			wantActive: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			var tr decModeTracker
			var scratch, got []byte
			var active bool
			for _, ch := range tc.chunks {
				var out []byte
				out, scratch, active = tr.rewriteKeep2004([]byte(ch), scratch)
				got = append(got, out...)
			}
			if string(got) != tc.wantOut || active != tc.wantActive {
				t.Errorf("rewriteKeep2004(%q) = (%q, %v), want (%q, %v)", tc.chunks, got, active, tc.wantOut, tc.wantActive)
			}
		})
	}
}
