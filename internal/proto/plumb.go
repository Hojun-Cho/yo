package proto

import (
	"net/url"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/Hojun-Cho/yo/internal/wirepath"
)

const MaxPlumbBytes = 4 << 10

type PlumbKind uint8

const (
	PlumbURL PlumbKind = iota + 1
	PlumbPath
)

type plumbSchemeKind uint8

const (
	schemeOpaque plumbSchemeKind = iota + 1
	schemeHTTP
)

var plumbAllowedSchemes = map[string]plumbSchemeKind{
	"http":   schemeHTTP,
	"https":  schemeHTTP,
	"mailto": schemeOpaque,
	"tel":    schemeOpaque,
}

func ParsePlumbURIScheme(s string) (string, bool) {
	colon := strings.IndexByte(s, ':')
	if colon < 2 {
		return "", false
	}
	scheme := s[:colon]
	if !wirepath.IsASCIIAlpha(scheme[0]) {
		return "", false
	}
	for i := 1; i < len(scheme); i++ {
		c := scheme[i]
		if !wirepath.IsASCIIAlpha(c) && !(c >= '0' && c <= '9') && c != '+' && c != '-' && c != '.' {
			return "", false
		}
	}
	low := strings.ToLower(scheme)
	kind, allowed := plumbAllowedSchemes[low]
	if !allowed {
		return "", false
	}
	rest := s[colon+1:]
	if kind == schemeOpaque {
		if rest != "" {
			return low, true
		}
		return "", false
	}
	if strings.HasPrefix(rest, "//") {
		return low, true
	}
	return "", false
}

func SplitPlumbNPath(s string) (peer, rest string, ok bool) {
	if !wirepath.IsNetNPath(s) || strings.ContainsRune(s, '\\') {
		return "", "", false
	}
	peer, sub, _, ok := wirepath.SplitNetNPath(s)
	if !ok || peer == "" {
		return "", "", false
	}
	if len(sub) > 1 {
		sub = strings.TrimSuffix(sub, "/")
	}
	return peer, sub, true
}

func ValidatePlumbText(raw string) (string, error) {
	s := strings.TrimSuffix(raw, "\n")
	s = strings.TrimSuffix(s, "\r")
	if s == "" {
		return "", BadInputf("empty open target")
	}
	if len(s) > MaxPlumbBytes {
		return "", BadInputf("open target exceeds %d bytes", MaxPlumbBytes)
	}
	if !utf8.ValidString(s) {
		return "", BadInputf("open target must be valid UTF-8")
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", BadInputf("open target contains control characters")
		}
	}
	return s, nil
}

func ParsePlumbTarget(raw string) (PlumbKind, string, error) {
	s, err := ValidatePlumbText(raw)
	if err != nil {
		return 0, "", err
	}

	if wirepath.IsNetNPath(s) {
		peer, rest, ok := SplitPlumbNPath(s)
		if !ok {
			return 0, "", BadInputf("invalid /n/ path %q", s)
		}
		if rest == "/" {
			return PlumbPath, "/n/" + peer, nil
		}
		return PlumbPath, "/n/" + peer + rest, nil
	}

	if scheme, ok := ParsePlumbURIScheme(s); ok {
		for _, r := range s {
			if unicode.IsSpace(r) {
				return 0, "", BadInputf("open URL contains whitespace")
			}
		}
		u, err := url.Parse(s)
		if err != nil {
			return 0, "", BadInputf("invalid open URL %q", s)
		}
		switch plumbAllowedSchemes[scheme] {
		case schemeHTTP:
			if u.Hostname() == "" {
				return 0, "", BadInputf("invalid open URL %q", s)
			}
		}
		return PlumbURL, s, nil
	}

	return 0, "", BadInputf("open target %q must be a URI or /n/... path", s)
}
