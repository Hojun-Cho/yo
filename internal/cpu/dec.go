package cpu

import "bytes"

const (
	decMode2004 uint32 = 1 << 0
	decMode9001 uint32 = 1 << 1

	bpStart = "\x1b[200~"
	bpEnd   = "\x1b[201~"
)

var (
	bpStartBytes = []byte(bpStart)
	bpEndBytes   = []byte(bpEnd)
)

type vtScanState uint8

const (
	vtGround vtScanState = iota
	vtEsc
	vtCSI
	vtCSIQ
	vtCSIBang
	vtOSC
	vtOSCEsc
	vtString
	vtStringEsc
)

// decModeTracker tracks DEC private modes ?2004 and ?9001 across chunked VT output.
type decModeTracker struct {
	state   vtScanState
	param   int
	pending uint32
	modes   uint32
}

func (t *decModeTracker) inString() bool {
	return t.state >= vtOSC
}

func (t *decModeTracker) resetSeq() {
	t.state = vtGround
	t.param = 0
	t.pending = 0
}

func (t *decModeTracker) noteParam() {
	switch t.param {
	case 2004:
		t.pending |= decMode2004
	case 9001:
		t.pending |= decMode9001
	}
	t.param = 0
}

func (t *decModeTracker) stepString(c byte, allowBEL bool) {
	inEsc := t.state == vtOSCEsc || t.state == vtStringEsc
	if c == 0x18 || c == 0x1a || (allowBEL && c == 0x07) || (inEsc && c == '\\') {
		t.resetSeq()
		return
	}
	if c == 0x1b {
		if allowBEL {
			t.state = vtOSCEsc
		} else {
			t.state = vtStringEsc
		}
		return
	}
	if inEsc {
		if allowBEL {
			t.state = vtOSC
		} else {
			t.state = vtString
		}
	}
}

func (t *decModeTracker) step(c byte) (cleared2004 bool) {
	if t.state >= vtOSC {
		t.stepString(c, t.state == vtOSC || t.state == vtOSCEsc)
		return false
	}
	if c == 0x1b {
		t.resetSeq()
		t.state = vtEsc
		return false
	}
	if c == 0x18 || c == 0x1a {
		t.resetSeq()
		return false
	}
	switch t.state {
	case vtEsc:
		switch c {
		case '[':
			t.state = vtCSI
		case ']':
			t.state = vtOSC
		case 'P', 'X', '_', '^':
			t.state = vtString
		case 'c':
			t.modes &^= decMode2004
			t.resetSeq()
			return true
		default:
			t.resetSeq()
		}
	case vtCSI:
		switch c {
		case '?':
			t.state = vtCSIQ
		case '!':
			t.state = vtCSIBang
		default:
			t.resetSeq()
		}
	case vtCSIBang:
		if c == 'p' {
			t.modes &^= decMode2004
			t.resetSeq()
			return true
		}
		t.resetSeq()
	case vtCSIQ:
		switch {
		case c >= '0' && c <= '9':
			if t.param < 100000 {
				t.param = t.param*10 + int(c-'0')
			}
		case c == ';':
			t.noteParam()
		case c == 'h':
			t.noteParam()
			t.modes |= t.pending
			t.resetSeq()
		case c == 'l':
			t.noteParam()
			cleared := t.pending&decMode2004 != 0
			t.modes &^= t.pending
			t.resetSeq()
			return cleared
		default:
			t.resetSeq()
		}
	}
	return false
}

func (t *decModeTracker) update(b []byte) uint32 {
	if t.state == vtGround && bytes.IndexByte(b, 0x1b) < 0 {
		return t.modes
	}
	for _, c := range b {
		t.step(c)
	}
	return t.modes
}

// rewriteKeep2004 advances remote mode state and immediately re-asserts ?2004h
// right after any ?2004l, RIS, or DECSTR byte so output chunks never split CSI/OSC/UTF-8.
// scratch must not alias in; nextScratch may be reused on subsequent calls.
func (t *decModeTracker) rewriteKeep2004(in, scratch []byte) (out, nextScratch []byte, active2004 bool) {
	if t.state == vtGround && bytes.IndexByte(in, 0x1b) < 0 {
		return in, scratch, t.modes&decMode2004 != 0
	}
	copying := false
	for i, c := range in {
		cleared := t.step(c)
		if copying {
			scratch = append(scratch, c)
		}
		if cleared {
			if !copying {
				scratch = append(scratch[:0], in[:i+1]...)
				copying = true
			}
			scratch = append(scratch, "\x1b[?2004h"...)
		}
	}
	if !copying {
		return in, scratch, t.modes&decMode2004 != 0
	}
	return scratch, scratch, t.modes&decMode2004 != 0
}
