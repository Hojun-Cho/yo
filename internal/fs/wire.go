package fs

import (
	"bufio"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"syscall"
	"time"
)

const (
	fsHdrLen            = 9
	maxFSFrameLen       = 1 << 20
	maxFSIOLen          = 512 << 10
	maxFSPath           = 4096
	maxFSReadDirEntries = 262144
	fsAttrLen           = 62
)

const (
	fsErrPerm uint8 = iota + 1
	fsErrNoEnt
	fsErrIO
	fsErrExist
	fsErrNotDir
	fsErrIsDir
	fsErrInval
	fsErrNoSpc
	fsErrROFS
	fsErrNameTooLong
	fsErrNotEmpty
	fsErrStale
	fsErrNotSup
)

var fsCodeToErrno = [...]syscall.Errno{
	fsErrPerm:        syscall.EACCES,
	fsErrNoEnt:       syscall.ENOENT,
	fsErrIO:          syscall.EIO,
	fsErrExist:       syscall.EEXIST,
	fsErrNotDir:      syscall.ENOTDIR,
	fsErrIsDir:       syscall.EISDIR,
	fsErrInval:       syscall.EINVAL,
	fsErrNoSpc:       syscall.ENOSPC,
	fsErrROFS:        syscall.EROFS,
	fsErrNameTooLong: syscall.ENAMETOOLONG,
	fsErrNotEmpty:    syscall.ENOTEMPTY,
	fsErrStale:       syscall.ESTALE,
	fsErrNotSup:      syscall.ENOTSUP,
}

type fsError struct {
	Code uint8
	Msg  string
}

func (e *fsError) Error() string { return e.Msg }
func (e *fsError) Unwrap() error { return fsCodeErrno(e.Code) }

func fsErrf(code uint8, format string, args ...any) error {
	return &fsError{Code: code, Msg: fmt.Sprintf(format, args...)}
}

func fsCodeErrno(code uint8) syscall.Errno {
	if int(code) < len(fsCodeToErrno) && fsCodeToErrno[code] != 0 {
		return fsCodeToErrno[code]
	}
	return syscall.EIO
}

const (
	fsOpStat        byte = 1
	fsOpReadDir     byte = 2
	fsOpReadlink    byte = 3
	fsOpRead        byte = 4
	fsOpWrite       byte = 5
	fsOpCreate      byte = 6
	fsOpMkdir       byte = 7
	fsOpSymlink     byte = 8
	fsOpRemove      byte = 9
	fsOpRename      byte = 10
	fsOpSetAttr     byte = 11
	fsOpFsync    byte = 12
	fsOpStatFS   byte = 13
	fsOpRealpath byte = 14
	fsOpError    byte = 0x7f
)

const (
	fsTypeReg  uint8 = 1
	fsTypeDir  uint8 = 2
	fsTypeLink uint8 = 3

	fsOwnerSelf    uint8 = 1
	fsOwnerRoot    uint8 = 2
	fsOwnerInGroup uint8 = 1 << 2

	fsRemoveFile uint8 = 1
	fsRemoveDir  uint8 = 2

	fsCreateExcl  uint8 = 1 << 0
	fsCreateTrunc uint8 = 1 << 1
	fsCreateUmask uint8 = 1 << 2

	fsSetMode  uint8 = 1
	fsSetSize  uint8 = 2
	fsSetAtime uint8 = 4
	fsSetMtime uint8 = 8
)

func fsErrCode(err error) uint8 {
	if fe, ok := errors.AsType[*fsError](err); ok {
		return fe.Code
	}
	if errno, ok := errors.AsType[syscall.Errno](err); ok {
		if code, ok := platformFSErrCode(errno); ok {
			return code
		}
		switch errno {
		case syscall.EPERM, syscall.ELOOP:
			return fsErrPerm
		case syscall.EDQUOT, syscall.EFBIG:
			return fsErrNoSpc
		case syscall.EOPNOTSUPP, syscall.EXDEV:
			return fsErrNotSup
		}
		for code, e := range fsCodeToErrno {
			if e != 0 && e == errno {
				return uint8(code)
			}
		}
		return fsErrIO
	}
	if pe, ok := errors.AsType[*os.PathError](err); ok && pe.Err != nil && pe.Err.Error() == "path escapes from parent" {
		return fsErrPerm
	}
	switch {
	case errors.Is(err, os.ErrNotExist):
		return fsErrNoEnt
	case errors.Is(err, os.ErrExist):
		return fsErrExist
	case errors.Is(err, os.ErrPermission):
		return fsErrPerm
	}
	return fsErrIO
}

type fsTime struct {
	sec  int64
	nsec uint32
}

func (t fsTime) time() time.Time { return time.Unix(t.sec, int64(t.nsec)) }

type fsAttr struct {
	Type       uint8
	mode       uint32
	nlink      uint32
	ownerClass uint8
	Size       uint64
	used       uint64
	atime      fsTime
	mtime      fsTime
	ctime      fsTime
}

func fsAttrOf(fi os.FileInfo) (fsAttr, error) {
	var a fsAttr
	switch m := fi.Mode(); {
	case m.IsRegular():
		a.Type = fsTypeReg
	case m.IsDir():
		a.Type = fsTypeDir
	case m&os.ModeSymlink != 0:
		a.Type = fsTypeLink
	default:
		return a, fsErrf(fsErrPerm, "%s: not a regular file, directory, or symlink", fi.Name())
	}
	if err := platformFillFSAttr(&a, fi); err != nil {
		return a, err
	}
	return a, nil
}

func fsFileMode(m uint32) os.FileMode {
	mode := os.FileMode(m & 0o777)
	if m&0o4000 != 0 {
		mode |= os.ModeSetuid
	}
	if m&0o2000 != 0 {
		mode |= os.ModeSetgid
	}
	if m&0o1000 != 0 {
		mode |= os.ModeSticky
	}
	return mode
}

type fsMsg []byte

func newFSMsg() fsMsg { return make(fsMsg, 0, 256) }

func (m fsMsg) u8(v uint8) fsMsg   { return append(m, v) }
func (m fsMsg) u32(v uint32) fsMsg { return binary.BigEndian.AppendUint32(m, v) }
func (m fsMsg) u64(v uint64) fsMsg { return binary.BigEndian.AppendUint64(m, v) }
func (m fsMsg) str(s string) fsMsg {
	if len(s) > 0xffff {
		panic(fmt.Sprintf("yo-fs: string length %d exceeds 65535", len(s)))
	}
	return append(binary.BigEndian.AppendUint16(m, uint16(len(s))), s...)
}
func (m fsMsg) data(b []byte) fsMsg {
	return append(binary.BigEndian.AppendUint32(m, uint32(len(b))), b...)
}
func (m fsMsg) time(t fsTime) fsMsg { return m.u64(uint64(t.sec)).u32(t.nsec) }
func (m fsMsg) attr(a fsAttr) fsMsg {
	return m.u8(a.Type).u32(a.mode).u32(a.nlink).u8(a.ownerClass).
		u64(a.Size).u64(a.used).
		time(a.atime).time(a.mtime).time(a.ctime)
}

func putFSHdr(hdr *[fsHdrLen]byte, op byte, tag uint32, payloadLen int) {
	binary.BigEndian.PutUint32(hdr[0:4], uint32(payloadLen))
	hdr[4] = op
	binary.BigEndian.PutUint32(hdr[5:9], tag)
}

func writeFSFrame(w io.Writer, op byte, tag uint32, payload []byte) error {
	if len(payload) <= 512 {
		var buf [fsHdrLen + 512]byte
		putFSHdr((*[fsHdrLen]byte)(buf[:fsHdrLen]), op, tag, len(payload))
		copy(buf[fsHdrLen:], payload)
		_, err := w.Write(buf[:fsHdrLen+len(payload)])
		return err
	}
	var hdr [fsHdrLen]byte
	putFSHdr(&hdr, op, tag, len(payload))
	if _, err := w.Write(hdr[:]); err != nil {
		return err
	}
	_, err := w.Write(payload)
	return err
}

func fsErrorMsg(err error) fsMsg {
	msg := err.Error()
	if len(msg) > 1024 {
		msg = msg[:1024]
	}
	return newFSMsg().u8(fsErrCode(err)).str(msg)
}

type fsDec struct {
	b   []byte
	err error
}

func (d *fsDec) take(n int) []byte {
	if d.err != nil {
		return nil
	}
	if n < 0 || len(d.b) < n {
		d.err = errFSShort
		return nil
	}
	v := d.b[:n]
	d.b = d.b[n:]
	return v
}

func (d *fsDec) u8() uint8 {
	if b := d.take(1); len(b) == 1 {
		return b[0]
	}
	return 0
}

func (d *fsDec) u16() uint16 {
	if b := d.take(2); len(b) == 2 {
		return binary.BigEndian.Uint16(b)
	}
	return 0
}

func (d *fsDec) u32() uint32 {
	if b := d.take(4); len(b) == 4 {
		return binary.BigEndian.Uint32(b)
	}
	return 0
}

func (d *fsDec) u64() uint64 {
	if b := d.take(8); len(b) == 8 {
		return binary.BigEndian.Uint64(b)
	}
	return 0
}

func (d *fsDec) str() string  { return string(d.take(int(d.u16()))) }
func (d *fsDec) data() []byte { return d.take(int(d.u32())) }
func (d *fsDec) done() bool   { return d.err == nil && len(d.b) == 0 }
func (d *fsDec) time() fsTime {
	sec := int64(d.u64())
	return fsTime{sec: sec, nsec: d.u32()}
}

func (d *fsDec) attr() fsAttr {
	var a fsAttr
	a.Type = d.u8()
	a.mode = d.u32()
	a.nlink = d.u32()
	a.ownerClass = d.u8()
	a.Size = d.u64()
	a.used = d.u64()
	a.atime = d.time()
	a.mtime = d.time()
	a.ctime = d.time()
	return a
}

func readFSFrame(r io.Reader) (op byte, tag uint32, payload []byte, err error) {
	var hdr [fsHdrLen]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, nil, err
	}
	n := binary.BigEndian.Uint32(hdr[0:])
	if n > maxFSFrameLen {
		return 0, 0, nil, fmt.Errorf("yo-fs frame of %d bytes exceeds %d", n, maxFSFrameLen)
	}
	payload = make([]byte, n)
	if _, err := io.ReadFull(r, payload); err != nil {
		if errors.Is(err, io.EOF) {
			return 0, 0, nil, io.ErrUnexpectedEOF
		}
		return 0, 0, nil, err
	}
	return hdr[4], binary.BigEndian.Uint32(hdr[5:]), payload, nil
}

func decodeFSError(payload []byte) error {
	d := fsDec{b: payload}
	code := d.u8()
	msg := d.str()
	if d.err != nil {
		return fsErrf(fsErrIO, "malformed yo-fs error frame")
	}
	return &fsError{Code: code, Msg: msg}
}

type fsOutFrame struct {
	op       byte
	tag      uint32
	payload  []byte
	deadline time.Time
}

func writeFSBatch(bw *bufio.Writer, skip func(uint32, time.Time) bool, first fsOutFrame, ch <-chan fsOutFrame, done <-chan struct{}) (int, error) {
	written := 0
	writeOne := func(f fsOutFrame) error {
		if skip != nil && skip(f.tag, f.deadline) {
			return nil
		}
		written++
		return writeFSFrame(bw, f.op, f.tag, f.payload)
	}
	if err := writeOne(first); err != nil {
		return written, err
	}
drain:
	for {
		select {
		case <-done:
			return written, nil
		case next, ok := <-ch:
			if !ok {
				break drain
			}
			if err := writeOne(next); err != nil {
				return written, err
			}
		default:
			break drain
		}
	}
	if written == 0 {
		return 0, nil
	}
	if err := bw.Flush(); err != nil {
		return written, err
	}
	return written, nil
}
