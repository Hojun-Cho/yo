package to

import (
	"fmt"
	"strings"
	"unicode"
	"unicode/utf8"
)

// Lang identifies a supported language.
type Lang uint8

const (
	LangNone Lang = iota
	LangKo
	LangEn
)

var langNames = [...]string{
	LangKo: "Korean",
	LangEn: "English",
}

// ParseLang parses "ko" or "en".
func ParseLang(s string) (Lang, error) {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "ko":
		return LangKo, nil
	case "en":
		return LangEn, nil
	default:
		return LangNone, fmt.Errorf("unsupported language %q (use ko or en)", s)
	}
}

func (l Lang) name() string {
	if int(l) < len(langNames) {
		return langNames[l]
	}
	return ""
}

// Mode selects the operation performed on input.
type Mode uint8

const (
	ModeTranslate Mode = iota
	ModeProofread
	ModeExplain
)

var autoTarget = [3][3]Lang{
	ModeTranslate: {LangKo: LangEn, LangEn: LangKo},
	ModeProofread: {LangKo: LangKo, LangEn: LangEn},
	ModeExplain:   {LangKo: LangKo, LangEn: LangKo},
}

// Detect returns LangKo if text contains any Hangul outside URLs, otherwise LangEn.
func Detect(text string) Lang {
	for i := 0; i < len(text); {
		if strings.HasPrefix(text[i:], "://") {
			i += 3
			for i < len(text) {
				r, size := utf8.DecodeRuneInString(text[i:])
				if unicode.IsSpace(r) || (r < 128 && strings.IndexByte(")]>\"'", byte(r)) >= 0) {
					break
				}
				i += size
			}
			continue
		}
		r, size := utf8.DecodeRuneInString(text[i:])
		if unicode.Is(unicode.Hangul, r) {
			return LangKo
		}
		i += size
	}
	return LangEn
}

func targetLang(mode Mode, text string, override Lang) Lang {
	if override != LangNone {
		return override
	}
	return autoTarget[mode][Detect(text)]
}
