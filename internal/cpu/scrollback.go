package cpu

import (
	"sync"

	"github.com/Hojun-Cho/yo/internal/aan"
)

type scrollMark struct {
	seq    uint32
	endPos uint64
}

type cpuScrollback struct {
	mu        sync.Mutex
	buf       []byte
	head      int
	total     uint64
	wrapped   bool
	marks     []scrollMark
	marksHead int
}

func (s *cpuScrollback) writeBytesLocked(p []byte) {
	if len(p) >= cpuScrollbackCap {
		if len(s.buf) < cpuScrollbackCap {
			s.buf = make([]byte, cpuScrollbackCap)
		}
		copy(s.buf, p[len(p)-cpuScrollbackCap:])
		s.head = 0
		s.wrapped = true
		return
	}
	if len(s.buf) < cpuScrollbackCap {
		space := cpuScrollbackCap - len(s.buf)
		grow := min(len(p), space)
		if len(s.buf)+grow > cap(s.buf) {
			newCap := min(max(cap(s.buf)*2, len(s.buf)+grow, 4096), cpuScrollbackCap)
			nb := make([]byte, len(s.buf), newCap)
			copy(nb, s.buf)
			s.buf = nb
		}
		s.buf = append(s.buf, p[:grow]...)
		if rem := p[grow:]; len(rem) > 0 {
			s.wrapped = true
			copy(s.buf, rem)
			s.head = len(rem)
		}
		return
	}
	s.wrapped = true
	n := copy(s.buf[s.head:], p)
	if n < len(p) {
		copy(s.buf, p[n:])
	}
	s.head = (s.head + len(p)) % cpuScrollbackCap
}

func (s *cpuScrollback) append(seq uint32, p []byte) {
	if len(p) == 0 {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.writeBytesLocked(p)
	s.total += uint64(len(p))
	s.marks = append(s.marks, scrollMark{seq: seq, endPos: s.total})

	oldestPos := s.total - uint64(len(s.buf))
	for s.marksHead < len(s.marks) && s.marks[s.marksHead].endPos <= oldestPos {
		s.marksHead++
	}
	if excess := len(s.marks) - s.marksHead - (aan.MaxOutPackets + 1); excess > 0 {
		s.marksHead += excess
	}
	if s.marksHead >= 64 && s.marksHead*2 >= len(s.marks) {
		n := copy(s.marks, s.marks[s.marksHead:])
		s.marks = s.marks[:n]
		s.marksHead = 0
		if cap(s.marks) > 256 && len(s.marks)*4 <= cap(s.marks) {
			shrunk := make([]scrollMark, len(s.marks), max(256, len(s.marks)*2))
			copy(shrunk, s.marks)
			s.marks = shrunk
		}
	}
}

func (s *cpuScrollback) trimPTYStartLocked(oldestPos, start, end uint64) uint64 {
	if !s.wrapped {
		return start
	}
	for trim := 0; trim < 3 && start < end; trim++ {
		if s.byteAtLocked(oldestPos, start)&0xc0 != 0x80 {
			break
		}
		start++
	}
	limit := min(end, start+256)
	for pos := start; pos < limit; pos++ {
		if s.byteAtLocked(oldestPos, pos) == '\n' {
			return pos + 1
		}
	}
	return start
}

func (s *cpuScrollback) sliceRangeLocked(oldestPos, pos0, pos1 uint64) []byte {
	n := int(pos1 - pos0)
	if n <= 0 {
		return nil
	}
	out := make([]byte, n)
	start := (s.head + int(pos0-oldestPos)) % len(s.buf)
	first := copy(out, s.buf[start:])
	if first < n {
		copy(out[first:], s.buf[:n-first])
	}
	return out
}

func (s *cpuScrollback) byteAtLocked(oldestPos, pos uint64) byte {
	return s.buf[(s.head+int(pos-oldestPos))%len(s.buf)]
}

func (s *cpuScrollback) snapshotBefore(baseMsg uint32, isPTY bool) [][]byte {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.buf) == 0 {
		return nil
	}
	oldestPos := s.total - uint64(len(s.buf))
	endPos := oldestPos
	for i := s.marksHead; i < len(s.marks); i++ {
		if !aan.SeqLT(s.marks[i].seq, baseMsg) {
			break
		}
		endPos = s.marks[i].endPos
	}
	if endPos <= oldestPos {
		return nil
	}
	start := oldestPos
	if isPTY {
		start = s.trimPTYStartLocked(oldestPos, start, endPos)
	}
	if start >= endPos {
		return nil
	}
	var chunks [][]byte
	for pos := start; pos < endPos; {
		end := min(pos+uint64(aan.MaxPayload), endPos)
		chunks = append(chunks, s.sliceRangeLocked(oldestPos, pos, end))
		pos = end
	}
	return chunks
}
