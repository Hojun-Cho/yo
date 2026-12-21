package proto

import (
	"fmt"
	"strings"
	"time"
)

const (
	DialTimeout   = 4 * time.Second
	HeaderTimeout = 20 * time.Second
	RedialMin     = 150 * time.Millisecond
	RedialMax     = 5 * time.Minute
)

type InputError struct {
	Msg string
}

func (e InputError) Error() string { return e.Msg }

func BadInputf(format string, a ...any) error {
	return InputError{Msg: fmt.Sprintf(format, a...)}
}

func ValidSessionName(s string) bool {
	if s == "" || len(s) > 64 || s[0] == '.' || s[0] == '-' {
		return false
	}
	for i := range len(s) {
		c := s[i]
		ok := (c >= 'a' && c <= 'z') ||
			(c >= 'A' && c <= 'Z') ||
			(c >= '0' && c <= '9') ||
			c == '.' || c == '_' || c == '-'
		if !ok {
			return false
		}
	}
	return true
}

func ValidSessionTarget(s string) bool {
	if ValidSessionName(s) {
		return true
	}
	hexPart, ok := strings.CutPrefix(s, "@")
	if !ok || len(hexPart) < 8 || len(hexPart) > 32 {
		return false
	}
	for i := range len(hexPart) {
		c := hexPart[i]
		if !((c >= '0' && c <= '9') || (c >= 'a' && c <= 'f')) {
			return false
		}
	}
	return true
}

func SplitTSVLines(raw []byte) []string {
	var lines []string
	for line := range strings.SplitSeq(string(raw), "\n") {
		line = strings.TrimSuffix(line, "\r")
		if line != "" {
			lines = append(lines, line)
		}
	}
	return lines
}
