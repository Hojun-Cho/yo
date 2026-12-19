//go:build darwin

package peer

import (
	"encoding/binary"
	"testing"

	"golang.org/x/sys/unix"
)

func TestParseDarwinRouteMsg(t *testing.T) {
	t.Parallel()
	mkMsg := func(typ byte, flags uint32, idx uint16) []byte {
		b := make([]byte, 16)
		binary.NativeEndian.PutUint16(b[0:2], uint16(len(b)))
		b[2] = unix.RTM_VERSION
		b[3] = typ
		binary.NativeEndian.PutUint32(b[8:12], flags)
		binary.NativeEndian.PutUint16(b[12:14], idx)
		return b
	}
	ifFlags := make(map[uint16]uint32)
	if !parseDarwinRouteMsg(mkMsg(unix.RTM_NEWADDR, 0, 0), ifFlags) {
		t.Error("RTM_NEWADDR did not trigger")
	}
	if parseDarwinRouteMsg(mkMsg(unix.RTM_ADD, unix.RTF_LLINFO, 0), ifFlags) {
		t.Error("RTM_ADD with RTF_LLINFO should be ignored")
	}
	if !parseDarwinRouteMsg(mkMsg(unix.RTM_IFINFO, unix.IFF_UP|unix.IFF_RUNNING, 3), ifFlags) {
		t.Error("first IFINFO up did not trigger")
	}
	if parseDarwinRouteMsg(mkMsg(unix.RTM_IFINFO, unix.IFF_UP|unix.IFF_RUNNING, 3), ifFlags) {
		t.Error("duplicate IFINFO up should not trigger")
	}
	if !parseDarwinRouteMsg(mkMsg(unix.RTM_IFINFO, 0, 3), ifFlags) {
		t.Error("IFINFO down did not trigger")
	}
	if parseDarwinRouteMsg(mkMsg(unix.RTM_IFINFO, 0, 3), ifFlags) {
		t.Error("duplicate IFINFO down should not trigger")
	}
}
