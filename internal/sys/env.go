package sys

import (
	"cmp"
	"runtime"
	"slices"
	"strings"
)

func SanitizeEnvValue(s string) string {
	return strings.Map(func(r rune) rune {
		if r == 0 || r == '\r' || r == '\n' {
			return -1
		}
		return r
	}, s)
}

func IsBareUTF8Locale(v string) bool {
	s := strings.TrimSpace(v)
	return strings.EqualFold(s, "UTF-8") || strings.EqualFold(s, "UTF8")
}

func envKey(entry string, windows bool) (string, bool) {
	if entry == "" {
		return "", false
	}
	start := 0
	if windows && entry[0] == '=' {
		start = 1
	}
	eq := strings.IndexByte(entry[start:], '=')
	if eq <= 0 {
		return "", false
	}
	return entry[:start+eq], true
}

func MergeEnv(base []string, overrides []string) []string {
	win := runtime.GOOS == "windows"
	type envEntry struct {
		key string
		raw string
	}
	idx := make(map[string]int, len(base))
	entries := make([]envEntry, 0, len(base)+len(overrides))
	for _, list := range [2][]string{base, overrides} {
		for _, entry := range list {
			k, ok := envKey(entry, win)
			if !ok {
				continue
			}
			if win {
				k = strings.ToUpper(k)
			}
			if i, dup := idx[k]; dup {
				entries[i].raw = entry
				continue
			}
			idx[k] = len(entries)
			entries = append(entries, envEntry{key: k, raw: entry})
		}
	}
	if win {
		slices.SortFunc(entries, func(a, b envEntry) int {
			return cmp.Compare(a.key, b.key)
		})
	}
	out := make([]string, len(entries))
	for i, e := range entries {
		out[i] = e.raw
	}
	return out
}
