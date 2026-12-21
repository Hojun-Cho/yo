//go:build windows

package cpu

import (
	"bytes"
	"io"
	"strconv"
	"sync/atomic"
	"unicode/utf16"
	"unicode/utf8"
)

const (
	w32KeyUpZero      = "\x1b[0;0;0;0;0;1_"
	w32FlushThreshold = 16 << 10
)

// decModeReader tracks ?2004/?9001 on ConPTY stdout and strips ?9001 from both
// standalone and compound CSI ? sequences outside OSC/DCS strings.
type decModeReader struct {
	r           io.Reader
	tr          decModeTracker
	flags       *atomic.Uint32
	scratch     []byte
	csiBuf      [256]byte
	csiLen      int
	csiOverflow bool
	pending     []byte
	pendOff     int
	eofErr      error
}

func (d *decModeReader) emit(p []byte, out *int, data ...byte) {
	for _, b := range data {
		if *out < len(p) {
			p[*out] = b
			*out++
		} else {
			d.pending = append(d.pending, b)
		}
	}
}

func (d *decModeReader) flushCSI(p []byte, out *int) {
	if d.csiLen > 0 {
		d.emit(p, out, d.csiBuf[:d.csiLen]...)
		d.csiLen = 0
	}
	d.csiOverflow = false
}

func (d *decModeReader) emitFilteredCSI(p []byte, out *int, final byte) {
	params := d.csiBuf[3:d.csiLen]
	var kept [256]byte
	keptLen := 0
	has9001 := false
	for start := 0; start <= len(params); {
		end := start
		for end < len(params) && params[end] != ';' {
			end++
		}
		seg := params[start:end]
		val := 0
		for _, c := range seg {
			if val < 100000 {
				val = val*10 + int(c-'0')
			}
		}
		if len(seg) > 0 && val == 9001 {
			has9001 = true
		} else {
			if keptLen > 0 {
				kept[keptLen] = ';'
				keptLen++
			}
			keptLen += copy(kept[keptLen:], seg)
		}
		start = end + 1
	}
	if !has9001 {
		d.emit(p, out, d.csiBuf[:d.csiLen]...)
		d.emit(p, out, final)
	} else if keptLen > 0 {
		d.emit(p, out, 0x1b, '[', '?')
		d.emit(p, out, kept[:keptLen]...)
		d.emit(p, out, final)
	}
	d.csiLen = 0
}

func (d *decModeReader) Read(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	if d.pendOff < len(d.pending) {
		n := copy(p, d.pending[d.pendOff:])
		d.pendOff += n
		if d.pendOff == len(d.pending) {
			d.pending = d.pending[:0]
			d.pendOff = 0
		}
		return n, nil
	}
	if d.eofErr != nil {
		return 0, d.eofErr
	}

	want := min(len(p), cpuReadChunkSize)
	if len(d.scratch) < want {
		d.scratch = make([]byte, want)
	}
	for {
		n, err := d.r.Read(d.scratch[:want])
		out := 0
		if n > 0 {
			prevModes := d.tr.modes
			for _, b := range d.scratch[:n] {
				if d.tr.inString() {
					d.tr.step(b)
					d.emit(p, &out, b)
					continue
				}
				if b == 0x1b {
					d.flushCSI(p, &out)
					d.tr.step(b)
					d.csiBuf[0] = b
					d.csiLen = 1
					continue
				}
				if d.csiOverflow {
					d.tr.step(b)
					d.emit(p, &out, b)
					if d.tr.state != vtCSIQ {
						d.csiOverflow = false
					}
					continue
				}
				switch d.csiLen {
				case 0:
					d.tr.step(b)
					d.emit(p, &out, b)
				case 1:
					if b == '[' {
						d.tr.step(b)
						d.csiBuf[1] = b
						d.csiLen = 2
					} else {
						d.flushCSI(p, &out)
						d.tr.step(b)
						d.emit(p, &out, b)
					}
				case 2:
					if b == '?' {
						d.tr.step(b)
						d.csiBuf[2] = b
						d.csiLen = 3
					} else {
						d.flushCSI(p, &out)
						d.tr.step(b)
						d.emit(p, &out, b)
					}
				default:
					if (b >= '0' && b <= '9') || b == ';' {
						d.tr.step(b)
						if d.csiLen < len(d.csiBuf)-1 {
							d.csiBuf[d.csiLen] = b
							d.csiLen++
						} else {
							d.flushCSI(p, &out)
							d.csiOverflow = true
							d.emit(p, &out, b)
						}
					} else if b == 'h' || b == 'l' {
						d.tr.step(b)
						d.emitFilteredCSI(p, &out, b)
					} else {
						d.flushCSI(p, &out)
						d.tr.step(b)
						d.emit(p, &out, b)
					}
				}
			}
			if d.tr.modes != prevModes {
				d.flags.Store(d.tr.modes)
			}
		}
		if err != nil {
			d.eofErr = err
			d.flushCSI(p, &out)
			if out > 0 {
				return out, nil
			}
			return 0, err
		}
		if out > 0 {
			return out, nil
		}
	}
}

type w32PasteState uint8

const (
	w32Pass w32PasteState = iota
	w32InPaste
)

// w32PasteEncoder streams VT bracketed pastes into win32-input-mode key-down
// UTF-16 events so Windows ConPTY delivers ESC[200~/ESC[201~ intact to TUIs.
type w32PasteEncoder struct {
	state      w32PasteState
	startMatch uint8
	endMatch   uint8
	utf8Buf    [4]byte
	utf8Len    uint8
	outBuf     []byte
}

func appendW32Down(dst []byte, u uint16) []byte {
	dst = append(dst, "\x1b[0;0;"...)
	dst = strconv.AppendUint(dst, uint64(u), 10)
	return append(dst, ";1;0;1_"...)
}

func appendW32Rune(dst []byte, r rune) []byte {
	if r >= 0 && r <= 0xffff {
		dst = appendW32Down(dst, uint16(r))
	} else {
		r1, r2 := utf16.EncodeRune(r)
		dst = appendW32Down(appendW32Down(dst, uint16(r1)), uint16(r2))
	}
	// Uc=0 key-up prevents ConPTY from coalescing repeated chars (e.g. "00" in ESC[200~]).
	return append(dst, w32KeyUpZero...)
}

func appendW32ASCII(dst []byte, s string) []byte {
	for i := range len(s) {
		dst = appendW32Rune(dst, rune(s[i]))
	}
	return dst
}

func (e *w32PasteEncoder) flushOut(emit func([]byte) error) error {
	if len(e.outBuf) == 0 {
		return nil
	}
	err := emit(e.outBuf)
	e.outBuf = e.outBuf[:0]
	return err
}

func (e *w32PasteEncoder) flushUTF8Carry() {
	for e.utf8Len > 0 {
		r, sz := utf8.DecodeRune(e.utf8Buf[:e.utf8Len])
		e.outBuf = appendW32Rune(e.outBuf, r)
		e.utf8Len = uint8(copy(e.utf8Buf[:], e.utf8Buf[sz:e.utf8Len]))
	}
}

func (e *w32PasteEncoder) feedPasteBytes(b []byte, emit func([]byte) error) error {
	for len(b) > 0 {
		if e.utf8Len > 0 {
			e.utf8Buf[e.utf8Len] = b[0]
			e.utf8Len++
			b = b[1:]
			for e.utf8Len > 0 && (utf8.FullRune(e.utf8Buf[:e.utf8Len]) || int(e.utf8Len) == len(e.utf8Buf)) {
				r, sz := utf8.DecodeRune(e.utf8Buf[:e.utf8Len])
				e.outBuf = appendW32Rune(e.outBuf, r)
				e.utf8Len = uint8(copy(e.utf8Buf[:], e.utf8Buf[sz:e.utf8Len]))
				if len(e.outBuf) >= w32FlushThreshold {
					if err := e.flushOut(emit); err != nil {
						return err
					}
				}
			}
			continue
		}
		if b[0] < utf8.RuneSelf {
			e.outBuf = appendW32Rune(e.outBuf, rune(b[0]))
			b = b[1:]
		} else if !utf8.FullRune(b) {
			e.utf8Len = uint8(copy(e.utf8Buf[:], b))
			return nil
		} else {
			r, sz := utf8.DecodeRune(b)
			e.outBuf = appendW32Rune(e.outBuf, r)
			b = b[sz:]
		}
		if len(e.outBuf) >= w32FlushThreshold {
			if err := e.flushOut(emit); err != nil {
				return err
			}
		}
	}
	return nil
}

func (e *w32PasteEncoder) enterPaste() {
	e.state = w32InPaste
	e.startMatch = 0
	e.endMatch = 0
	e.utf8Len = 0
	e.outBuf = appendW32ASCII(e.outBuf[:0], bpStart)
}

func (e *w32PasteEncoder) write(in []byte, active bool, emit func([]byte) error) error {
	if len(in) == 0 {
		return nil
	}
	if e.state == w32Pass && e.startMatch == 0 && !active {
		return emit(in)
	}
	for len(in) > 0 {
		if e.state == w32Pass {
			if e.startMatch > 0 {
				if active && in[0] == bpStart[e.startMatch] {
					e.startMatch++
					in = in[1:]
					if int(e.startMatch) == len(bpStart) {
						e.enterPaste()
					}
					continue
				}
				m := e.startMatch
				e.startMatch = 0
				if err := emit(bpStartBytes[:m]); err != nil {
					return err
				}
				continue
			}
			if !active {
				return emit(in)
			}
			if idx := bytes.Index(in, bpStartBytes); idx >= 0 {
				if idx > 0 {
					if err := emit(in[:idx]); err != nil {
						return err
					}
				}
				in = in[idx+len(bpStartBytes):]
				e.enterPaste()
				continue
			}
			// Never hold lone ESC or ESC[ (would stall interactive Esc/arrow keys).
			tail := 0
			for k := min(len(in), len(bpStart)-1); k >= 3; k-- {
				if bytes.Equal(in[len(in)-k:], bpStartBytes[:k]) {
					tail = k
					break
				}
			}
			if tail > 0 {
				if len(in) > tail {
					if err := emit(in[:len(in)-tail]); err != nil {
						return err
					}
				}
				e.startMatch = uint8(tail)
				return nil
			}
			return emit(in)
		}

		if !active {
			if err := e.flushOut(emit); err != nil {
				return err
			}
			if e.utf8Len > 0 {
				var carry [4]byte
				n := copy(carry[:], e.utf8Buf[:e.utf8Len])
				e.utf8Len = 0
				if err := emit(carry[:n]); err != nil {
					return err
				}
			}
			if e.endMatch > 0 {
				m := e.endMatch
				e.endMatch = 0
				if err := emit(bpEndBytes[:m]); err != nil {
					return err
				}
			}
			e.state = w32Pass
			continue
		}

		if e.endMatch == 0 {
			esc := bytes.IndexByte(in, 0x1b)
			if esc < 0 {
				if err := e.feedPasteBytes(in, emit); err != nil {
					return err
				}
				return e.flushOut(emit)
			}
			if esc > 0 {
				if err := e.feedPasteBytes(in[:esc], emit); err != nil {
					return err
				}
				in = in[esc:]
			}
			e.endMatch = 1
			in = in[1:]
			continue
		}

		if in[0] == bpEnd[e.endMatch] {
			e.endMatch++
			in = in[1:]
			if int(e.endMatch) == len(bpEnd) {
				e.flushUTF8Carry()
				e.outBuf = appendW32ASCII(e.outBuf, bpEnd)
				if err := e.flushOut(emit); err != nil {
					return err
				}
				e.state = w32Pass
				e.endMatch = 0
				e.utf8Len = 0
			}
			continue
		}

		m := e.endMatch
		e.endMatch = 0
		if err := e.feedPasteBytes(bpEndBytes[:m], emit); err != nil {
			return err
		}
	}
	return e.flushOut(emit)
}

func (e *w32PasteEncoder) reset(active bool, emit func([]byte) error) {
	e.startMatch = 0
	if e.state != w32InPaste {
		return
	}
	e.state = w32Pass
	e.endMatch = 0
	e.utf8Len = 0
	if active && emit != nil {
		e.outBuf = appendW32ASCII(e.outBuf[:0], bpEnd)
		_ = emit(e.outBuf)
	}
	e.outBuf = e.outBuf[:0]
}
