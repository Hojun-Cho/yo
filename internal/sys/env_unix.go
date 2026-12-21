//go:build !windows

package sys

import (
	"os"
	"path/filepath"
	"strings"

	"golang.org/x/sys/unix"
)

func LookPathInEnv(prog string, env []string) string {
	if prog == "" {
		return ""
	}
	if strings.ContainsRune(prog, '/') {
		if fi, err := os.Stat(prog); err == nil && !fi.IsDir() && unix.Access(prog, unix.X_OK) == nil {
			return prog
		}
		return ""
	}
	var pathVal string
	for _, kv := range env {
		if v, ok := strings.CutPrefix(kv, "PATH="); ok {
			pathVal = v
		}
	}
	if pathVal == "" {
		return ""
	}
	for _, dir := range filepath.SplitList(pathVal) {
		if !filepath.IsAbs(dir) {
			continue
		}
		cand := filepath.Join(dir, prog)
		if fi, err := os.Stat(cand); err == nil && !fi.IsDir() && unix.Access(cand, unix.X_OK) == nil {
			return cand
		}
	}
	return ""
}
