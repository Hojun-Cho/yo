//go:build linux

package peer

import (
	"encoding/binary"
	"testing"

	"golang.org/x/sys/unix"
)

func TestParseLinuxNetlinkMsg(t *testing.T) {
	t.Parallel()
	mkMsg := func(typ uint16, payload []byte) []byte {
		b := make([]byte, 16+len(payload))
		binary.NativeEndian.PutUint32(b[0:4], uint32(len(b)))
		binary.NativeEndian.PutUint16(b[4:6], typ)
		copy(b[16:], payload)
		return b
	}
	mkIf := func(idx int32, flags uint32) []byte {
		p := make([]byte, 12)
		binary.NativeEndian.PutUint32(p[4:8], uint32(idx))
		binary.NativeEndian.PutUint32(p[8:12], flags)
		return p
	}
	ifFlags := make(map[int32]uint32)
	if !parseLinuxNetlinkMsg(mkMsg(unix.RTM_NEWADDR, nil), ifFlags) {
		t.Error("RTM_NEWADDR did not trigger")
	}
	if !parseLinuxNetlinkMsg(mkMsg(unix.RTM_NEWLINK, mkIf(2, unix.IFF_UP|unix.IFF_RUNNING)), ifFlags) {
		t.Error("first NEWLINK up did not trigger")
	}
	if parseLinuxNetlinkMsg(mkMsg(unix.RTM_NEWLINK, mkIf(2, unix.IFF_UP|unix.IFF_RUNNING)), ifFlags) {
		t.Error("duplicate NEWLINK up should not trigger")
	}
	if !parseLinuxNetlinkMsg(mkMsg(unix.RTM_NEWLINK, mkIf(2, 0)), ifFlags) {
		t.Error("NEWLINK down did not trigger")
	}
	if parseLinuxNetlinkMsg(mkMsg(unix.RTM_NEWLINK, mkIf(2, 0)), ifFlags) {
		t.Error("duplicate NEWLINK down should not trigger")
	}
}
