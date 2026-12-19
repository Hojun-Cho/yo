//go:build linux

package peer

import (
	"encoding/binary"

	"golang.org/x/sys/unix"
)

func watchRoutesRaw(logf Logf, trigger func()) (func(), bool) {
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC|unix.SOCK_NONBLOCK, unix.NETLINK_ROUTE)
	if err != nil {
		return nil, false
	}
	sa := &unix.SockaddrNetlink{
		Family: unix.AF_NETLINK,
		Groups: unix.RTMGRP_LINK | unix.RTMGRP_IPV4_IFADDR | unix.RTMGRP_IPV6_IFADDR |
			unix.RTMGRP_IPV4_ROUTE | unix.RTMGRP_IPV6_ROUTE,
	}
	if err := unix.Bind(fd, sa); err != nil {
		_ = unix.Close(fd)
		return nil, false
	}
	ifFlags := make(map[int32]uint32)
	return watchRouteFD(fd, "netlink_route", 8<<10, func(b []byte) bool {
		return parseLinuxNetlinkMsg(b, ifFlags)
	}, logf, trigger)
}

func parseLinuxNetlinkMsg(b []byte, ifFlags map[int32]uint32) bool {
	const hdrLen = 16
	changed := false
	for len(b) >= hdrLen {
		msgLen := int(binary.NativeEndian.Uint32(b[0:4]))
		msgType := binary.NativeEndian.Uint16(b[4:6])
		if msgLen < hdrLen || msgLen > len(b) {
			return true
		}
		switch msgType {
		case unix.NLMSG_OVERRUN, unix.RTM_NEWADDR, unix.RTM_DELADDR:
			changed = true
		case unix.RTM_DELLINK:
			if msgLen >= hdrLen+8 {
				idx := int32(binary.NativeEndian.Uint32(b[hdrLen+4 : hdrLen+8]))
				delete(ifFlags, idx)
			}
			changed = true
		case unix.RTM_NEWLINK:
			if msgLen >= hdrLen+12 {
				idx := int32(binary.NativeEndian.Uint32(b[hdrLen+4 : hdrLen+8]))
				up := binary.NativeEndian.Uint32(b[hdrLen+8:hdrLen+12]) & (unix.IFF_UP | unix.IFF_RUNNING)
				if trackIfUp(ifFlags, idx, up) {
					changed = true
				}
			}
		case unix.RTM_NEWROUTE, unix.RTM_DELROUTE:
			if msgLen >= hdrLen+12 {
				rtType := b[hdrLen+7]
				rtFlags := binary.NativeEndian.Uint32(b[hdrLen+8 : hdrLen+12])
				if rtFlags&unix.RTM_F_CLONED == 0 &&
					rtType != unix.RTN_MULTICAST &&
					rtType != unix.RTN_BROADCAST &&
					rtType != unix.RTN_LOCAL {
					changed = true
				}
			}
		}
		step := (msgLen + 3) &^ 3
		if step > len(b) {
			break
		}
		b = b[step:]
	}
	return changed
}
