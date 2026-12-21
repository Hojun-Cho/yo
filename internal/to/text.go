package to

import (
	"io"
	"strings"
	"unicode"
	"unicode/utf8"
)

// ValidText reports whether s is valid UTF-8 without NUL bytes.
func ValidText(s string) bool {
	return utf8.ValidString(s) && strings.IndexByte(s, 0) < 0
}

// ValidToken reports whether s is valid UTF-8 without whitespace or control characters.
func ValidToken(s string) bool {
	if !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return false
		}
	}
	return true
}

func isInvisibleRune(r rune) bool {
	switch r {
	case 0x00AD, 0x200B, 0x2060, 0xFEFF, 0xFFFC:
		return true
	}
	return false
}

func hasVisibleText(s string) bool {
	for _, r := range s {
		if !unicode.IsSpace(r) && !isInvisibleRune(r) {
			return true
		}
	}
	return false
}

// Wrap records indentation, line endings, and outer blank lines stripped by
// Clean so they can be restored while streaming output.
type Wrap struct {
	indent        string
	newline       string
	leadNewlines  int
	trailNewlines int
	keepLeadSpace bool
}

// ForMode adapts w for mode and ensures at least one trailing newline when
// ensureNewline is true.
func (w Wrap) ForMode(mode Mode, ensureNewline bool) Wrap {
	if mode == ModeExplain {
		w.indent = ""
		w.leadNewlines = 0
		w.keepLeadSpace = false
		if w.trailNewlines > 1 {
			w.trailNewlines = 1
		}
	}
	if ensureNewline && w.trailNewlines == 0 {
		w.trailNewlines = 1
	}
	return w
}

// Clean strips invisible formatting runes, common leading indentation, and
// outer blank lines, returning the cleaned body and its surrounding Wrap.
func Clean(text string) (string, Wrap) {
	lines, nl := splitCleanLines(text)

	first, last := -1, -1
	for i, line := range lines {
		if line != "" {
			if first < 0 {
				first = i
			}
			last = i
		}
	}
	if first < 0 {
		return "", Wrap{}
	}

	body := lines[first : last+1]
	indent := commonIndent(body)
	var b strings.Builder
	for i, line := range body {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(strings.TrimPrefix(line, indent))
	}
	cleaned := b.String()
	return cleaned, Wrap{
		indent:        indent,
		newline:       nl,
		leadNewlines:  first,
		trailNewlines: len(lines) - 1 - last,
		keepLeadSpace: strings.HasPrefix(cleaned, " ") || strings.HasPrefix(cleaned, "\t"),
	}
}

func splitCleanLines(s string) ([]string, string) {
	var lines []string
	var b strings.Builder
	var hasCRLF, hasOther bool
	flush := func() {
		lines = append(lines, strings.TrimRight(b.String(), " \t"))
		b.Reset()
	}
	for i := 0; i < len(s); {
		if s[i] == '\r' {
			flush()
			i++
			if i < len(s) && s[i] == '\n' {
				hasCRLF = true
				i++
			} else {
				hasOther = true
			}
			continue
		}
		if s[i] == '\n' {
			hasOther = true
			flush()
			i++
			continue
		}
		r, size := utf8.DecodeRuneInString(s[i:])
		i += size
		if isInvisibleRune(r) {
			continue
		}
		if r == 0x00A0 {
			b.WriteByte(' ')
		} else {
			b.WriteRune(r)
		}
	}
	flush()
	if hasCRLF && !hasOther {
		return lines, "\r\n"
	}
	return lines, "\n"
}

func commonIndent(lines []string) string {
	var shared string
	hasShared := false
	for _, line := range lines {
		if line == "" {
			continue
		}
		n := 0
		for n < len(line) && (line[n] == ' ' || line[n] == '\t') {
			n++
		}
		lead := line[:n]
		if !hasShared {
			shared = lead
			hasShared = true
			continue
		}
		i := 0
		for i < len(shared) && i < len(lead) && shared[i] == lead[i] {
			i++
		}
		shared = shared[:i]
		if shared == "" {
			break
		}
	}
	return shared
}

type wrapState uint8

const (
	wrapLead wrapState = iota
	wrapBody
)

// WrapStream restores indentation, line endings, and outer blank lines while streaming.
type WrapStream struct {
	dst      io.Writer
	wrap     Wrap
	state    wrapState
	skipLF   bool
	newlines int
	spaces   []byte
	buf      []byte
}

// NewWrapStream returns a streaming writer that applies wrap to output sent to dst.
func NewWrapStream(dst io.Writer, wrap Wrap) *WrapStream {
	if wrap.newline == "" {
		wrap.newline = "\n"
	}
	return &WrapStream{dst: dst, wrap: wrap}
}

// Wrote reports whether any output has been written to the underlying writer.
func (s *WrapStream) Wrote() bool {
	return s.state == wrapBody
}

func (s *WrapStream) appendPrefix(newlines int) {
	for range newlines {
		s.buf = append(s.buf, s.wrap.newline...)
	}
	s.buf = append(s.buf, s.wrap.indent...)
}

func (s *WrapStream) Write(p []byte) (int, error) {
	state := s.state
	s.buf = s.buf[:0]
	for i := 0; i < len(p); i++ {
		b := p[i]
		if s.skipLF {
			s.skipLF = false
			if b == '\n' {
				continue
			}
		}
		if b == '\r' {
			s.skipLF = true
			b = '\n'
		}

		if b == '\n' {
			if state == wrapBody {
				s.newlines++
			}
			s.spaces = s.spaces[:0]
			continue
		}
		if b == ' ' || b == '\t' {
			if state == wrapBody || s.wrap.keepLeadSpace {
				s.spaces = append(s.spaces, b)
			}
			continue
		}

		if state == wrapLead {
			s.appendPrefix(s.wrap.leadNewlines)
			state = wrapBody
		} else if s.newlines > 0 {
			s.appendPrefix(s.newlines)
			s.newlines = 0
		}
		if len(s.spaces) > 0 {
			s.buf = append(s.buf, s.spaces...)
			s.spaces = s.spaces[:0]
		}

		j := i + 1
		for j < len(p) && p[j] != ' ' && p[j] != '\t' && p[j] != '\r' && p[j] != '\n' {
			j++
		}
		s.buf = append(s.buf, p[i:j]...)
		i = j - 1
	}
	if len(s.buf) == 0 {
		s.state = state
		return len(p), nil
	}
	n, err := s.dst.Write(s.buf)
	s.buf = s.buf[:0]
	if n > 0 {
		s.state = state
	}
	if err != nil {
		return 0, err
	}
	return len(p), nil
}

// Flush drops trailing model whitespace and emits trailing newlines if needed.
func (s *WrapStream) Flush() error {
	if s.state != wrapBody || s.wrap.trailNewlines == 0 {
		return nil
	}
	s.buf = s.buf[:0]
	for range s.wrap.trailNewlines {
		s.buf = append(s.buf, s.wrap.newline...)
	}
	s.wrap.trailNewlines = 0
	_, err := s.dst.Write(s.buf)
	s.buf = s.buf[:0]
	return err
}
