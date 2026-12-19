package sys

import (
	"crypto/rand"
	"encoding/hex"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// ExpandHome expands a leading ~, ~/, or (on Windows) ~\ using os.UserHomeDir.
func ExpandHome(p string) string {
	if p != "~" && !strings.HasPrefix(p, "~/") && !(runtime.GOOS == "windows" && strings.HasPrefix(p, `~\`)) {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return p
	}
	if p == "~" {
		return home
	}
	return filepath.Join(home, p[2:])
}

// RandHex returns 16 random lowercase hex characters.
func RandHex() string {
	var b [8]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

// IPMatchesPrefix reports whether local address lip belongs to a prefix in
// prefixes that also contains dst (loopback matches loopback directly).
func IPMatchesPrefix(lip, dst netip.Addr, prefixes []netip.Prefix) bool {
	lip, dst = lip.Unmap(), dst.Unmap()
	if !lip.IsValid() || lip.IsUnspecified() || !dst.IsValid() || lip.Is4() != dst.Is4() {
		return false
	}
	if lip.IsLoopback() || dst.IsLoopback() {
		return lip.IsLoopback() && dst.IsLoopback()
	}
	for _, p := range prefixes {
		if p.Addr().Unmap() == lip && p.Contains(dst) {
			return true
		}
	}
	return false
}

// CloseWrite half-closes c's write side if supported and reports whether it succeeded.
func CloseWrite(c net.Conn) bool {
	if cw, ok := c.(interface{ CloseWrite() error }); ok {
		return cw.CloseWrite() == nil
	}
	return false
}
