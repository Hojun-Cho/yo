package sys

import (
	"flag"
	"strings"
)

// HasDashTerminator reports whether consumed (the prefix of args consumed by
// fs.Parse before fs.Args()) ended with an explicit "--" flag terminator.
func HasDashTerminator(fs *flag.FlagSet, consumed []string) bool {
	for i := 0; i < len(consumed); i++ {
		a := consumed[i]
		if a == "--" {
			return true
		}
		if len(a) < 2 || a[0] != '-' {
			break
		}
		name := a[1:]
		if name[0] == '-' {
			name = name[1:]
		}
		if strings.ContainsRune(name, '=') {
			continue
		}
		if f := fs.Lookup(name); f != nil {
			if bf, ok := f.Value.(interface{ IsBoolFlag() bool }); !ok || !bf.IsBoolFlag() {
				i++
			}
		}
	}
	return false
}
