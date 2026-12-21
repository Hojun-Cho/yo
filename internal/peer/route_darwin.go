//go:build darwin

package peer

import (
	"encoding/binary"
	"syscall"

	"golang.org/x/sys/unix"
)

func watchRoutesRaw(logf Logf, trigger func()) (func(), bool) {
	syscall.ForkLock.RLock()
	fd, err := unix.Socket(unix.AF_ROUTE, unix.SOCK_RAW, 0)
	if err == nil {
		unix.CloseOnExec(fd)
	}
	syscall.ForkLock.RUnlock()
	if err != nil {
		return nil, false
	}
	if err := unix.SetNonblock(fd, true); err != nil {
		_ = unix.Close(fd)
		return nil, false
	}
	ifFlags := make(map[uint16]uint32)
	return watchRouteFD(fd, "af_route", 4<<10, func(b []byte) bool {
		return parseDarwinRouteMsg(b, ifFlags)
	}, logf, trigger)
}

func parseDarwinRouteMsg(b []byte, ifFlags map[uint16]uint32) bool {
	changed := false
	for len(b) >= 4 {
		msglen := int(binary.NativeEndian.Uint16(b[0:2]))
		if msglen < 4 || msglen > len(b) {
			return true
		}
		ver := b[2]
		typ := b[3]
		if ver == unix.RTM_VERSION {
			switch typ {
			case unix.RTM_ADD, unix.RTM_DELETE, unix.RTM_CHANGE, unix.RTM_REDIRECT:
				if msglen >= 12 && binary.NativeEndian.Uint32(b[8:12])&(unix.RTF_LLINFO|unix.RTF_WASCLONED) == 0 {
					changed = true
				}
			case unix.RTM_NEWADDR, unix.RTM_DELADDR:
				changed = true
			case unix.RTM_IFINFO, unix.RTM_IFINFO2:
				if msglen >= 14 {
					up := binary.NativeEndian.Uint32(b[8:12]) & (unix.IFF_UP | unix.IFF_RUNNING)
					idx := binary.NativeEndian.Uint16(b[12:14])
					if trackIfUp(ifFlags, idx, up) {
						changed = true
					}
				}
			}
		}
		b = b[msglen:]
	}
	return changed
}
