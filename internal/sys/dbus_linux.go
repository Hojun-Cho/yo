//go:build linux && !android

package sys

import (
	"bufio"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"
)

const (
	dbusMaxFields = 64 << 10
	dbusMaxBody   = 256 << 10

	DBusMsgMethodCall = 1
	DBusMsgReturn     = 2
	DBusMsgError      = 3
	DBusMsgSignal     = 4

	DBusFlagNoReply = 0x01
)

type DBusMsg struct {
	Type        byte
	Flags       byte
	Serial      uint32
	Path        string
	Iface       string
	Member      string
	Dest        string
	Sender      string
	ErrorName   string
	ReplySerial uint32
	Signature   string
	UnixFDs     uint32
	Body        []byte
	ByteOrder   binary.ByteOrder
}

func dbusAppendAlign(buf []byte, align int) []byte {
	rem := len(buf) % align
	if rem == 0 {
		return buf
	}
	var pad [8]byte
	return append(buf, pad[:align-rem]...)
}

func dbusAppendUint32(buf []byte, v uint32) []byte {
	return binary.LittleEndian.AppendUint32(buf, v)
}

func DBusAppendString(buf []byte, s string) []byte {
	buf = dbusAppendAlign(buf, 4)
	buf = dbusAppendUint32(buf, uint32(len(s)))
	buf = append(buf, s...)
	return append(buf, 0)
}

func appendDBusFieldStr(buf []byte, code, sig byte, val string) []byte {
	buf = dbusAppendAlign(buf, 8)
	buf = append(buf, code, 1, sig, 0)
	return DBusAppendString(buf, val)
}

func appendDBusFieldU32(buf []byte, code byte, val uint32) []byte {
	buf = dbusAppendAlign(buf, 8)
	buf = append(buf, code, 1, 'u', 0)
	return dbusAppendUint32(buf, val)
}

func appendDBusFieldSig(buf []byte, sig string) []byte {
	buf = dbusAppendAlign(buf, 8)
	buf = append(buf, 8, 1, 'g', 0, byte(len(sig)))
	buf = append(buf, sig...)
	return append(buf, 0)
}

func parseDBusBodyString(body []byte, bo binary.ByteOrder, off int) (string, int, bool) {
	off = (off + 3) &^ 3
	if off > len(body) || len(body)-off < 4 {
		return "", off, false
	}
	slen := uint64(bo.Uint32(body[off : off+4]))
	off += 4
	if slen >= uint64(len(body)-off) || body[off+int(slen)] != 0 {
		return "", off, false
	}
	return string(body[off : off+int(slen)]), off + int(slen) + 1, true
}

func EncodeDBusMsg(m DBusMsg) []byte {
	var fields []byte
	if m.Path != "" {
		fields = appendDBusFieldStr(fields, 1, 'o', m.Path)
	}
	if m.Iface != "" {
		fields = appendDBusFieldStr(fields, 2, 's', m.Iface)
	}
	if m.Member != "" {
		fields = appendDBusFieldStr(fields, 3, 's', m.Member)
	}
	if m.ErrorName != "" {
		fields = appendDBusFieldStr(fields, 4, 's', m.ErrorName)
	}
	if m.ReplySerial != 0 {
		fields = appendDBusFieldU32(fields, 5, m.ReplySerial)
	}
	if m.Dest != "" {
		fields = appendDBusFieldStr(fields, 6, 's', m.Dest)
	}
	if m.Sender != "" {
		fields = appendDBusFieldStr(fields, 7, 's', m.Sender)
	}
	if m.Signature != "" && len(m.Signature) <= 255 {
		fields = appendDBusFieldSig(fields, m.Signature)
	}
	if m.UnixFDs != 0 {
		fields = appendDBusFieldU32(fields, 9, m.UnixFDs)
	}
	fieldsLen := uint32(len(fields))
	fields = dbusAppendAlign(fields, 8)

	out := make([]byte, 0, 16+len(fields)+len(m.Body))
	out = append(out, 'l', m.Type, m.Flags, 1)
	out = dbusAppendUint32(out, uint32(len(m.Body)))
	out = dbusAppendUint32(out, m.Serial)
	out = dbusAppendUint32(out, fieldsLen)
	out = append(out, fields...)
	out = append(out, m.Body...)
	return out
}

func readDBusMsg(readFull func([]byte) error) (DBusMsg, error) {
	var hdr [16]byte
	if err := readFull(hdr[:]); err != nil {
		return DBusMsg{}, err
	}
	var bo binary.ByteOrder
	switch hdr[0] {
	case 'l':
		bo = binary.LittleEndian
	case 'B':
		bo = binary.BigEndian
	default:
		return DBusMsg{}, errors.New("invalid dbus endianness")
	}
	if hdr[1] == 0 {
		return DBusMsg{}, errors.New("invalid dbus message type")
	}
	if hdr[3] != 1 {
		return DBusMsg{}, fmt.Errorf("unsupported dbus protocol version %d", hdr[3])
	}
	bodyLen := bo.Uint32(hdr[4:8])
	serial := bo.Uint32(hdr[8:12])
	fieldsLen := bo.Uint32(hdr[12:16])
	if fieldsLen > dbusMaxFields || bodyLen > dbusMaxBody || serial == 0 {
		return DBusMsg{}, errors.New("invalid dbus message size or serial")
	}
	paddedFields := (int(fieldsLen) + 7) &^ 7
	var fieldsBuf []byte
	if paddedFields > 0 {
		fieldsBuf = make([]byte, paddedFields)
		if err := readFull(fieldsBuf); err != nil {
			return DBusMsg{}, err
		}
		for i := int(fieldsLen); i < paddedFields; i++ {
			if fieldsBuf[i] != 0 {
				return DBusMsg{}, errors.New("non-zero dbus header padding")
			}
		}
	}
	var body []byte
	if bodyLen > 0 {
		body = make([]byte, bodyLen)
		if err := readFull(body); err != nil {
			return DBusMsg{}, err
		}
	}
	msg := DBusMsg{
		Type:      hdr[1],
		Flags:     hdr[2],
		Serial:    serial,
		Body:      body,
		ByteOrder: bo,
	}
	if !parseDBusHeaderFields(fieldsBuf[:fieldsLen], bo, &msg) {
		return DBusMsg{}, errors.New("malformed dbus header fields")
	}
	return msg, nil
}

func ReadDBusMsg(r io.Reader) (DBusMsg, error) {
	return readDBusMsg(func(b []byte) error {
		_, err := io.ReadFull(r, b)
		return err
	})
}

var dbusHeaderFieldSig = [10]string{
	1: "o",
	2: "s",
	3: "s",
	4: "s",
	5: "u",
	6: "s",
	7: "s",
	8: "g",
	9: "u",
}

// Fixed-size D-Bus basic types: wire size equals alignment.
var dbusFixedTypeSize = [256]int{
	'y': 1,
	'n': 2, 'q': 2,
	'b': 4, 'i': 4, 'u': 4, 'h': 4,
	'x': 8, 't': 8, 'd': 8,
}

func alignDBusZeroPad(b []byte, off, align int) (int, bool) {
	padEnd := (off + align - 1) &^ (align - 1)
	if padEnd > len(b) {
		return off, false
	}
	for i := off; i < padEnd; i++ {
		if b[i] != 0 {
			return off, false
		}
	}
	return padEnd, true
}

func parseDBusHeaderFields(b []byte, bo binary.ByteOrder, out *DBusMsg) bool {
	off := 0
	for off < len(b) {
		var ok bool
		off, ok = alignDBusZeroPad(b, off, 8)
		if !ok || off >= len(b) {
			return false
		}
		code := b[off]
		if code == 0 {
			return false
		}
		off++
		if off >= len(b) {
			return false
		}
		sigLen := int(b[off])
		off++
		if sigLen >= len(b)-off {
			return false
		}
		sig := string(b[off : off+sigLen])
		off += sigLen
		if b[off] != 0 {
			return false
		}
		off++
		if int(code) < len(dbusHeaderFieldSig) && dbusHeaderFieldSig[code] != sig {
			return false
		}
		switch sig {
		case "s", "o":
			val, next, ok := parseDBusBodyString(b, bo, off)
			if !ok {
				return false
			}
			off = next
			switch code {
			case 1:
				out.Path = val
			case 2:
				out.Iface = val
			case 3:
				out.Member = val
			case 4:
				out.ErrorName = val
			case 6:
				out.Dest = val
			case 7:
				out.Sender = val
			}
		case "g":
			if off >= len(b) {
				return false
			}
			glen := int(b[off])
			off++
			if glen >= len(b)-off || b[off+glen] != 0 {
				return false
			}
			if code == 8 {
				out.Signature = string(b[off : off+glen])
			}
			off += glen + 1
		case "u":
			off, ok = alignDBusZeroPad(b, off, 4)
			if !ok || len(b)-off < 4 {
				return false
			}
			v := bo.Uint32(b[off : off+4])
			off += 4
			switch code {
			case 5:
				out.ReplySerial = v
			case 9:
				out.UnixFDs = v
			}
		default:
			if int(code) < len(dbusHeaderFieldSig) || len(sig) != 1 {
				return false
			}
			sz := dbusFixedTypeSize[sig[0]]
			if sz == 0 {
				return false
			}
			off, ok = alignDBusZeroPad(b, off, sz)
			if !ok || len(b)-off < sz {
				return false
			}
			off += sz
		}
	}
	return true
}

func dbusSASLAuth(conn net.Conn, readLine func() (string, error), negotiateFD bool) error {
	// D-Bus SASL EXTERNAL requires a leading NUL byte (triggers kernel SCM_CREDENTIALS)
	// followed by the ASCII decimal euid encoded as lowercase hex.
	uidHex := hex.EncodeToString([]byte(strconv.Itoa(os.Geteuid())))
	if _, err := fmt.Fprintf(conn, "\x00AUTH EXTERNAL %s\r\n", uidHex); err != nil {
		return err
	}
	line, err := readLine()
	if err != nil {
		return err
	}
	if !strings.HasPrefix(line, "OK ") {
		return fmt.Errorf("dbus SASL rejected: %s", line)
	}
	if negotiateFD {
		if _, err := io.WriteString(conn, "NEGOTIATE_UNIX_FD\r\n"); err != nil {
			return err
		}
		line, err = readLine()
		if err != nil {
			return err
		}
		if line != "AGREE_UNIX_FD" {
			return fmt.Errorf("dbus unix fd unsupported: %s", line)
		}
	}
	_, err = io.WriteString(conn, "BEGIN\r\n")
	return err
}

func dbusCallMsg(conn net.Conn, readNext func() (DBusMsg, []int, error), serial uint32, dest, path, iface, member, sig string, body []byte) (DBusMsg, []int, error) {
	if len(sig) > 255 {
		return DBusMsg{}, nil, errors.New("dbus signature exceeds 255 bytes")
	}
	wire := EncodeDBusMsg(DBusMsg{
		Type:      DBusMsgMethodCall,
		Serial:    serial,
		Path:      path,
		Iface:     iface,
		Member:    member,
		Dest:      dest,
		Signature: sig,
		Body:      body,
	})
	if _, err := conn.Write(wire); err != nil {
		return DBusMsg{}, nil, err
	}
	for {
		msg, fds, err := readNext()
		if err != nil {
			return DBusMsg{}, nil, err
		}
		if msg.ReplySerial != serial {
			closeFDs(fds)
			continue
		}
		switch msg.Type {
		case DBusMsgReturn:
			return msg, fds, nil
		case DBusMsgError:
			closeFDs(fds)
			return DBusMsg{}, nil, dbusErrorMsg(msg)
		default:
			closeFDs(fds)
		}
	}
}

func dbusHandshake(conn net.Conn, readLine func() (string, error), readNext func() (DBusMsg, []int, error), negotiateFD bool) error {
	if err := dbusSASLAuth(conn, readLine, negotiateFD); err != nil {
		return err
	}
	_, fds, err := dbusCallMsg(conn, readNext,
		1, "org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus", "Hello", "", nil)
	closeFDs(fds)
	if err != nil {
		return fmt.Errorf("dbus Hello: %w", err)
	}
	return nil
}

func DBusHandshake(conn net.Conn) (*bufio.Reader, error) {
	br := bufio.NewReaderSize(conn, 4096)
	readLine := func() (string, error) {
		line, isPrefix, err := br.ReadLine()
		if err != nil || isPrefix {
			return "", cmp.Or(err, errors.New("dbus SASL handshake failed"))
		}
		return string(line), nil
	}
	readNext := func() (DBusMsg, []int, error) {
		m, err := ReadDBusMsg(br)
		return m, nil, err
	}
	if err := dbusHandshake(conn, readLine, readNext, false); err != nil {
		return nil, err
	}
	return br, nil
}

func DBusCall(conn net.Conn, br *bufio.Reader, serial uint32, dest, path, iface, member, sig string, body []byte) (DBusMsg, error) {
	msg, _, err := dbusCallMsg(conn, func() (DBusMsg, []int, error) {
		m, rerr := ReadDBusMsg(br)
		return m, nil, rerr
	}, serial, dest, path, iface, member, sig, body)
	return msg, err
}

type DBusError struct {
	Name string
	Msg  string
}

func (e *DBusError) Error() string {
	switch {
	case e.Name != "" && e.Msg != "":
		return e.Name + ": " + e.Msg
	case e.Name != "":
		return e.Name
	case e.Msg != "":
		return e.Msg
	default:
		return "dbus method error"
	}
}

func dbusErrorMsg(msg DBusMsg) error {
	var text string
	if strings.HasPrefix(msg.Signature, "s") {
		if s, _, ok := parseDBusBodyString(msg.Body, msg.ByteOrder, 0); ok {
			text = s
		}
	}
	return &DBusError{Name: msg.ErrorName, Msg: text}
}

func readUnbufLine(r io.Reader, maxLen int) (string, error) {
	var b [1]byte
	buf := make([]byte, 0, 64)
	for range maxLen {
		n, err := r.Read(b[:])
		if n == 1 {
			if b[0] == '\n' {
				return strings.TrimSuffix(string(buf), "\r"), nil
			}
			buf = append(buf, b[0])
		}
		if err != nil {
			return "", err
		}
	}
	return "", errors.New("dbus SASL line too long")
}

func closeFDs(fds []int) {
	for _, fd := range fds {
		if fd >= 0 {
			_ = unix.Close(fd)
		}
	}
}

func readFullUnixFD(conn *net.UnixConn, buf, oob []byte, fds *[]int) error {
	raw, err := conn.SyscallConn()
	if err != nil {
		return err
	}
	off := 0
	for off < len(buf) {
		var (
			n     int
			oobn  int
			flags int
			rerr  error
		)
		cerr := raw.Read(func(fd uintptr) bool {
			for {
				n, oobn, flags, _, rerr = unix.Recvmsg(int(fd), buf[off:], oob, unix.MSG_CMSG_CLOEXEC)
				if rerr != unix.EINTR {
					break
				}
			}
			return rerr != unix.EAGAIN && rerr != unix.EWOULDBLOCK
		})
		if cerr != nil {
			return cerr
		}
		if oobn > 0 {
			scms, perr := unix.ParseSocketControlMessage(oob[:oobn])
			if perr != nil {
				return perr
			}
			for _, scm := range scms {
				got, uerr := unix.ParseUnixRights(&scm)
				if uerr != nil {
					continue
				}
				*fds = append(*fds, got...)
			}
		}
		if flags&unix.MSG_CTRUNC != 0 {
			return errors.New("dbus ancillary data truncated")
		}
		if n > 0 {
			off += n
		}
		if rerr != nil {
			return rerr
		}
		if n == 0 {
			if off == 0 {
				return io.EOF
			}
			return io.ErrUnexpectedEOF
		}
	}
	return nil
}

func readDBusMsgFD(conn *net.UnixConn) (DBusMsg, []int, error) {
	var fds []int
	oob := make([]byte, unix.CmsgSpace(4*8))
	msg, err := readDBusMsg(func(b []byte) error {
		return readFullUnixFD(conn, b, oob, &fds)
	})
	if err != nil {
		closeFDs(fds)
		return DBusMsg{}, nil, err
	}
	return msg, fds, nil
}

func parseDBusUnixPath(addr string) string {
	addr = strings.TrimSpace(addr)
	if addr == "" {
		return ""
	}
	for part := range strings.SplitSeq(addr, ";") {
		after, ok := strings.CutPrefix(strings.TrimSpace(part), "unix:")
		if !ok {
			continue
		}
		for kv := range strings.SplitSeq(after, ",") {
			if raw, ok := strings.CutPrefix(kv, "path="); ok && raw != "" {
				if p, err := url.PathUnescape(raw); err == nil && p != "" {
					return p
				}
			}
			if raw, ok := strings.CutPrefix(kv, "abstract="); ok && raw != "" {
				if p, err := url.PathUnescape(raw); err == nil && p != "" {
					return "@" + p
				}
			}
		}
	}
	return ""
}

func SystemDBusPath() string {
	if raw := strings.TrimSpace(os.Getenv("DBUS_SYSTEM_BUS_ADDRESS")); raw != "" {
		return parseDBusUnixPath(raw)
	}
	return "/run/dbus/system_bus_socket"
}

func dbusCallFD(conn *net.UnixConn, serial uint32, dest, path, iface, member, sig string, body []byte) (int, error) {
	msg, fds, err := dbusCallMsg(conn, func() (DBusMsg, []int, error) { return readDBusMsgFD(conn) },
		serial, dest, path, iface, member, sig, body)
	if err != nil {
		return -1, err
	}
	if msg.Signature != "h" || len(msg.Body) < 4 {
		closeFDs(fds)
		return -1, errors.New("dbus reply missing fd index")
	}
	idx := msg.ByteOrder.Uint32(msg.Body[:4])
	if uint64(idx) >= uint64(len(fds)) {
		closeFDs(fds)
		return -1, fmt.Errorf("dbus fd index %d out of range (%d)", idx, len(fds))
	}
	keep := fds[idx]
	for i, fd := range fds {
		if i != int(idx) && fd >= 0 {
			_ = unix.Close(fd)
		}
	}
	return keep, nil
}

func DBusLogindInhibitFD(ctx context.Context, uc *net.UnixConn, what, who, why, mode string) (int, error) {
	stopCtx := context.AfterFunc(ctx, func() { _ = uc.Close() })
	defer stopCtx()
	dl, ok := ctx.Deadline()
	if !ok {
		dl = time.Now().Add(3 * time.Second)
	}
	_ = uc.SetDeadline(dl)
	defer func() { _ = uc.SetDeadline(time.Time{}) }()
	if err := dbusHandshake(uc, func() (string, error) { return readUnbufLine(uc, 256) }, func() (DBusMsg, []int, error) { return readDBusMsgFD(uc) }, true); err != nil {
		return -1, err
	}
	var body []byte
	body = DBusAppendString(body, what)
	body = DBusAppendString(body, who)
	body = DBusAppendString(body, why)
	body = DBusAppendString(body, mode)
	return dbusCallFD(uc, 2,
		"org.freedesktop.login1",
		"/org/freedesktop/login1",
		"org.freedesktop.login1.Manager",
		"Inhibit",
		"ssss",
		body,
	)
}
