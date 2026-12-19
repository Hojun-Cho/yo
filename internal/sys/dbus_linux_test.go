//go:build linux && !android

package sys

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"golang.org/x/sys/unix"
)

func TestParseDBusUnixPath(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		in, want string
	}{
		{"", ""},
		{"unix:path=/run/dbus/system_bus_socket", "/run/dbus/system_bus_socket"},
		{"unix:path=/tmp/my%20bus.sock", "/tmp/my bus.sock"},
		{"tcp:host=127.0.0.1;unix:abstract=/org/test/bus", "@/org/test/bus"},
		{"tcp:host=127.0.0.1", ""},
	} {
		if got := parseDBusUnixPath(tc.in); got != tc.want {
			t.Errorf("parseDBusUnixPath(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestDBusLogindInhibitFD(t *testing.T) {
	t.Parallel()
	sock := filepath.Join(t.TempDir(), "bus.sock")
	ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatalf("ListenUnix: %v", err)
	}
	defer ln.Close()

	pr, pw, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	defer pr.Close()
	defer pw.Close()

	srvErr := make(chan error, 1)
	go func() {
		uc, err := ln.AcceptUnix()
		if err != nil {
			srvErr <- err
			return
		}
		defer uc.Close()
		br := bufio.NewReader(uc)
		if b, err := br.ReadByte(); err != nil || b != 0 {
			srvErr <- io.ErrUnexpectedEOF
			return
		}
		line, err := br.ReadString('\n')
		if err != nil || !strings.HasPrefix(line, "AUTH EXTERNAL ") {
			srvErr <- io.ErrUnexpectedEOF
			return
		}
		if _, err := io.WriteString(uc, "OK deadbeef\r\n"); err != nil {
			srvErr <- err
			return
		}
		line, err = br.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "NEGOTIATE_UNIX_FD" {
			srvErr <- io.ErrUnexpectedEOF
			return
		}
		if _, err := io.WriteString(uc, "AGREE_UNIX_FD\r\n"); err != nil {
			srvErr <- err
			return
		}
		line, err = br.ReadString('\n')
		if err != nil || strings.TrimSpace(line) != "BEGIN" {
			srvErr <- io.ErrUnexpectedEOF
			return
		}
		hello, err := ReadDBusMsg(br)
		if err != nil {
			srvErr <- err
			return
		}
		helloReply := EncodeDBusMsg(DBusMsg{
			Type:        DBusMsgReturn,
			Serial:      1,
			ReplySerial: hello.Serial,
			Signature:   "s",
			Body:        DBusAppendString(nil, ":1.42"),
		})
		if _, err := uc.Write(helloReply); err != nil {
			srvErr <- err
			return
		}
		call, err := ReadDBusMsg(br)
		if err != nil {
			srvErr <- err
			return
		}
		var body [4]byte
		binary.LittleEndian.PutUint32(body[:], 0)
		reply := EncodeDBusMsg(DBusMsg{
			Type:        DBusMsgReturn,
			Serial:      2,
			ReplySerial: call.Serial,
			Signature:   "h",
			Body:        body[:],
		})
		if _, _, err := uc.WriteMsgUnix(reply, unix.UnixRights(int(pr.Fd())), nil); err != nil {
			srvErr <- err
			return
		}
		srvErr <- nil
	}()

	conn, err := net.DialUnix("unix", nil, &net.UnixAddr{Name: sock, Net: "unix"})
	if err != nil {
		t.Fatalf("DialUnix: %v", err)
	}
	defer conn.Close()

	fd, err := DBusLogindInhibitFD(context.Background(), conn, "sleep", "yo", "pause mesh streams", "delay")
	if err != nil {
		t.Fatalf("DBusLogindInhibitFD: %v", err)
	}
	defer unix.Close(fd)

	flags, err := unix.FcntlInt(uintptr(fd), unix.F_GETFD, 0)
	if err != nil || flags&unix.FD_CLOEXEC == 0 {
		t.Fatalf("received fd flags = %#x, err = %v, want FD_CLOEXEC", flags, err)
	}
	if _, err := pw.Write([]byte("ok")); err != nil {
		t.Fatalf("pipe write: %v", err)
	}
	var got [2]byte
	if n, err := unix.Read(fd, got[:]); err != nil || n != 2 || string(got[:]) != "ok" {
		t.Fatalf("read from received fd = (%d, %q, %v), want (2, ok, nil)", n, got[:], err)
	}
	if err := <-srvErr; err != nil {
		t.Fatalf("mock dbus server: %v", err)
	}
}

func TestReadDBusMsgBigEndian(t *testing.T) {
	t.Parallel()
	var fields []byte
	appendBEStr := func(code, sig byte, s string) {
		for len(fields)%8 != 0 {
			fields = append(fields, 0)
		}
		fields = append(fields, code, 1, sig, 0)
		fields = binary.BigEndian.AppendUint32(fields, uint32(len(s)))
		fields = append(fields, s...)
		fields = append(fields, 0)
	}
	appendBEStr(1, 'o', "/org/freedesktop/login1")
	appendBEStr(2, 's', "org.freedesktop.login1.Manager")
	appendBEStr(3, 's', "PrepareForSleep")
	for len(fields)%8 != 0 {
		fields = append(fields, 0)
	}
	fields = append(fields, 8, 1, 'g', 0, 1, 'b', 0)
	fieldsLen := uint32(len(fields))
	for len(fields)%8 != 0 {
		fields = append(fields, 0)
	}
	body := binary.BigEndian.AppendUint32(nil, 1)
	raw := []byte{'B', DBusMsgSignal, 0, 1}
	raw = binary.BigEndian.AppendUint32(raw, uint32(len(body)))
	raw = binary.BigEndian.AppendUint32(raw, 7)
	raw = binary.BigEndian.AppendUint32(raw, fieldsLen)
	raw = append(raw, fields...)
	raw = append(raw, body...)

	got, err := ReadDBusMsg(bufio.NewReader(bytes.NewReader(raw)))
	if err != nil {
		t.Fatalf("ReadDBusMsg: %v", err)
	}
	if got.ByteOrder != binary.BigEndian || got.Serial != 7 || got.Member != "PrepareForSleep" || !bytes.Equal(got.Body, body) {
		t.Fatalf("big-endian decode = %+v", got)
	}
}

func TestDBusCodecUnixFDsAndUnknownHeaders(t *testing.T) {
	t.Parallel()

	want := DBusMsg{
		Type:      DBusMsgMethodCall,
		Flags:     DBusFlagNoReply,
		Serial:    42,
		Path:      "/org/freedesktop/login1",
		Iface:     "org.freedesktop.login1.Manager",
		Member:    "Inhibit",
		Dest:      "org.freedesktop.login1",
		Signature: "ssss",
		UnixFDs:   2,
	}
	wire := EncodeDBusMsg(want)
	got, err := ReadDBusMsg(bytes.NewReader(wire))
	if err != nil {
		t.Fatalf("ReadDBusMsg: %v", err)
	}
	if got.Serial != want.Serial || got.Path != want.Path || got.Signature != want.Signature || got.UnixFDs != want.UnixFDs || got.ByteOrder != binary.LittleEndian {
		t.Errorf("round-trip = %+v, want %+v", got, want)
	}

	// Unknown header fields (>= 10) with basic variant types ('t', 'y', 's') must be skipped.
	var fields []byte
	align8 := func() {
		for len(fields)%8 != 0 {
			fields = append(fields, 0)
		}
	}
	// Field 1 (Path = "/p")
	fields = append(fields, 1, 1, 'o', 0)
	fields = DBusAppendString(fields, "/p")
	// Unknown field 10 (uint64 't', 8-byte aligned after 4-byte field header)
	align8()
	fields = append(fields, 10, 1, 't', 0, 0, 0, 0, 0)
	fields = binary.LittleEndian.AppendUint64(fields, 0x1122334455667788)
	// Unknown field 11 (byte 'y')
	align8()
	fields = append(fields, 11, 1, 'y', 0, 0xab)
	// Unknown field 12 (string 's')
	align8()
	fields = append(fields, 12, 1, 's', 0)
	fields = DBusAppendString(fields, "future-meta")
	// Field 3 (Member = "PrepareForSleep")
	align8()
	fields = append(fields, 3, 1, 's', 0)
	fields = DBusAppendString(fields, "PrepareForSleep")
	fieldsLen := uint32(len(fields))
	align8()

	raw := []byte{'l', DBusMsgSignal, 0, 1}
	raw = binary.LittleEndian.AppendUint32(raw, 0)
	raw = binary.LittleEndian.AppendUint32(raw, 9)
	raw = binary.LittleEndian.AppendUint32(raw, fieldsLen)
	raw = append(raw, fields...)

	msg, err := ReadDBusMsg(bytes.NewReader(raw))
	if err != nil {
		t.Fatalf("ReadDBusMsg(unknown headers): %v", err)
	}
	if msg.Path != "/p" || msg.Member != "PrepareForSleep" || msg.Serial != 9 {
		t.Errorf("decoded = %+v, want Path=/p Member=PrepareForSleep Serial=9", msg)
	}
}

func TestReadDBusMsgRejectsInvalid(t *testing.T) {
	t.Parallel()
	valid := EncodeDBusMsg(DBusMsg{
		Type:      DBusMsgSignal,
		Serial:    1,
		Path:      "/a",
		Signature: "s",
		Body:      DBusAppendString(nil, "x"),
	})

	badType := bytes.Clone(valid)
	badType[1] = 0
	if _, err := ReadDBusMsg(bufio.NewReader(bytes.NewReader(badType))); err == nil {
		t.Error("ReadDBusMsg accepted message type 0")
	}

	// Non-zero trailing padding after header fields.
	fieldsLen := binary.LittleEndian.Uint32(valid[12:16])
	paddedFields := (int(fieldsLen) + 7) &^ 7
	if paddedFields > int(fieldsLen) {
		badPad := bytes.Clone(valid)
		badPad[16+int(fieldsLen)] = 1
		if _, err := ReadDBusMsg(bufio.NewReader(bytes.NewReader(badPad))); err == nil {
			t.Error("ReadDBusMsg accepted non-zero header padding")
		}
	}

	// Field code 1 (PATH) encoded with signature "s" instead of "o".
	var badFields []byte
	badFields = append(badFields, 1, 1, 's', 0)
	badFields = DBusAppendString(badFields, "/a")
	fLen := uint32(len(badFields))
	for len(badFields)%8 != 0 {
		badFields = append(badFields, 0)
	}
	badSig := []byte{'l', DBusMsgSignal, 0, 1}
	badSig = binary.LittleEndian.AppendUint32(badSig, 0)
	badSig = binary.LittleEndian.AppendUint32(badSig, 1)
	badSig = binary.LittleEndian.AppendUint32(badSig, fLen)
	badSig = append(badSig, badFields...)
	if _, err := ReadDBusMsg(bufio.NewReader(bytes.NewReader(badSig))); err == nil {
		t.Error("ReadDBusMsg accepted mismatched field signature")
	}
}

func FuzzReadDBusMsg(f *testing.F) {
	f.Add(EncodeDBusMsg(DBusMsg{
		Type:      DBusMsgMethodCall,
		Serial:    1,
		Path:      "/org/freedesktop/FileManager1",
		Iface:     "org.freedesktop.FileManager1",
		Member:    "ShowItems",
		Dest:      "org.freedesktop.FileManager1",
		Signature: "s",
		Body:      DBusAppendString(nil, "file:///tmp/a"),
	}))
	f.Add([]byte("l\x01\x00\x01"))
	f.Fuzz(func(t *testing.T, data []byte) {
		msg, err := ReadDBusMsg(bufio.NewReader(bytes.NewReader(data)))
		if err != nil {
			return
		}
		enc := EncodeDBusMsg(msg)
		rt, err := ReadDBusMsg(bufio.NewReader(bytes.NewReader(enc)))
		if err != nil {
			t.Fatalf("ReadDBusMsg(EncodeDBusMsg) failed: %v", err)
		}
		if rt.Type != msg.Type || rt.Serial != msg.Serial || rt.Path != msg.Path || rt.Member != msg.Member || !bytes.Equal(rt.Body, msg.Body) {
			t.Fatalf("round-trip mismatch: %+v != %+v", rt, msg)
		}
	})
}
