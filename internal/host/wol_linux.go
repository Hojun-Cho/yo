//go:build linux

package host

import (
	"os"
	"path/filepath"
	"strings"

	"github.com/Hojun-Cho/yo/internal/peer"
)

func detectPlatformWakeMACs() ([]string, bool) {
	const sysfsNetDir = "/sys/class/net"
	entries, err := os.ReadDir(sysfsNetDir)
	if err != nil {
		return nil, false
	}
	var up []string
	for _, entry := range entries {
		name := entry.Name()
		ifDir := filepath.Join(sysfsNetDir, name)
		if _, err := os.Stat(filepath.Join(ifDir, "device")); err != nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(ifDir, "wireless")); err == nil {
			continue
		}
		if _, err := os.Stat(filepath.Join(ifDir, "bridge")); err == nil {
			continue
		}
		opBytes, err := os.ReadFile(filepath.Join(ifDir, "operstate"))
		if err != nil || strings.TrimSpace(string(opBytes)) != "up" {
			continue
		}
		addrBytes, err := os.ReadFile(filepath.Join(ifDir, "address"))
		if err != nil {
			continue
		}
		if hw, ok := peer.ParseUnicastMAC(string(addrBytes)); ok && hw[0]&0x02 == 0 {
			up = append(up, hw.String())
		}
	}
	return peer.NormalizeMACs(up), true
}
