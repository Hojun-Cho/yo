package proto

import (
	"bytes"
	"unicode/utf8"
)

// MaxSnarfBytes bounds a clipboard payload.
const MaxSnarfBytes = 1 << 20

// ValidateSnarf reports whether data is NUL-free UTF-8 text.
func ValidateSnarf(data []byte) error {
	if bytes.IndexByte(data, 0) >= 0 {
		return BadInputf("clipboard data contains NUL byte")
	}
	if !utf8.Valid(data) {
		return BadInputf("clipboard data must be valid UTF-8")
	}
	return nil
}
