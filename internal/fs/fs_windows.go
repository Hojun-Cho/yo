//go:build windows

package fs

import (
	"errors"
	"math"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/windows"

	"github.com/Hojun-Cho/yo/internal/sys"
)

const (
	winEpochDiffSec   int64 = 11644473600
	winTicksPerSecond int64 = 10_000_000
)

func timeToWinFileTime(t time.Time) windows.Filetime {
	const maxSec = (math.MaxInt64-9_999_999)/winTicksPerSecond - winEpochDiffSec
	sec := t.Unix()
	var ticks uint64
	switch {
	case sec < -winEpochDiffSec:
		ticks = 1
	case sec > maxSec:
		ticks = math.MaxInt64
	default:
		v := (sec+winEpochDiffSec)*winTicksPerSecond + int64(t.Nanosecond())/100
		if v <= 0 {
			v = 1
		}
		ticks = uint64(v)
	}
	return windows.Filetime{LowDateTime: uint32(ticks), HighDateTime: uint32(ticks >> 32)}
}

func winFileTimeToFSTime(ft syscall.Filetime) (fsTime, bool) {
	v := uint64(ft.HighDateTime)<<32 | uint64(ft.LowDateTime)
	if v == 0 || v >= 1<<63 {
		return fsTime{}, false
	}
	ticks := int64(v)
	return fsTime{
		sec:  ticks/winTicksPerSecond - winEpochDiffSec,
		nsec: uint32((ticks % winTicksPerSecond) * 100),
	}, true
}

func platformChtimes(path string, atime, mtime time.Time) error {
	p16, err := windows.UTF16PtrFromString(sys.FixLongWinPath(path))
	if err != nil {
		return err
	}
	h, err := windows.CreateFile(
		p16,
		windows.FILE_WRITE_ATTRIBUTES,
		windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE|windows.FILE_SHARE_DELETE,
		nil,
		windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS,
		0,
	)
	if err != nil {
		return &os.PathError{Op: "chtimes", Path: path, Err: err}
	}
	var at, mt windows.Filetime
	var atPtr, mtPtr *windows.Filetime
	if !atime.IsZero() {
		at = timeToWinFileTime(atime)
		atPtr = &at
	}
	if !mtime.IsZero() {
		mt = timeToWinFileTime(mtime)
		mtPtr = &mt
	}
	err = windows.SetFileTime(h, nil, atPtr, mtPtr)
	_ = windows.CloseHandle(h)
	if err != nil {
		return &os.PathError{Op: "chtimes", Path: path, Err: err}
	}
	return nil
}

func retryWinRO(err error, lstat func() (os.FileInfo, error), match func(os.FileInfo) bool, tempPerm os.FileMode, chmod func(os.FileMode) error, op func() error) error {
	if err == nil || !errors.Is(err, os.ErrPermission) {
		return err
	}
	fi, lerr := lstat()
	if lerr != nil || !match(fi) {
		return err
	}
	origPerm := fi.Mode().Perm()
	if chmod(tempPerm) != nil {
		return err
	}
	if rerr := op(); rerr != nil {
		_ = chmod(origPerm)
		return rerr
	}
	return nil
}

func isRegularFileInfo(fi os.FileInfo) bool { return fi.Mode().IsRegular() }

func renameReplaceRoot(root *os.Root, from, to string) error {
	return retryWinRO(
		root.Rename(from, to),
		func() (os.FileInfo, error) { return root.Lstat(to) },
		isRegularFileInfo, 0o600,
		func(m os.FileMode) error { return root.Chmod(to, m) },
		func() error { return root.Rename(from, to) },
	)
}

func platformRename(from, to string) error {
	return retryWinRO(
		os.Rename(from, to),
		func() (os.FileInfo, error) { return os.Lstat(to) },
		isRegularFileInfo, 0o600,
		func(m os.FileMode) error { return os.Chmod(to, m) },
		func() error { return os.Rename(from, to) },
	)
}

func platformRemove(rp string, isDir bool) error {
	match, perm := isRegularFileInfo, os.FileMode(0o600)
	if isDir {
		match, perm = os.FileInfo.IsDir, 0o700
	}
	return retryWinRO(
		os.Remove(rp),
		func() (os.FileInfo, error) { return os.Lstat(rp) },
		match, perm,
		func(m os.FileMode) error { return os.Chmod(rp, m) },
		func() error { return os.Remove(rp) },
	)
}

func platformFsync(t *fsTarget, rp string) error {
	f, fi, err := t.open(rp, os.O_WRONLY, 0)
	if err == nil {
		defer f.Close()
		if fi.IsDir() {
			return fsErrf(fsErrIsDir, "is a directory")
		}
		return f.Sync()
	}
	if errors.Is(err, os.ErrPermission) {
		f, fi, rerr := t.open(rp, os.O_RDONLY, 0)
		if rerr != nil {
			return rerr
		}
		defer f.Close()
		if fi.IsDir() {
			return fsErrf(fsErrIsDir, "is a directory")
		}
		return nil
	}
	return err
}

type pseudoDevCache struct{}

func platformCheckDev(*pseudoDevCache, os.FileInfo) error { return nil }
func platformCheckOpenFS(*os.File) error                    { return nil }

func listDrives() []string {
	mask, err := windows.GetLogicalDrives()
	if err != nil || mask == 0 {
		return nil
	}
	drives := make([]string, 0, 8)
	for i := range 26 {
		if mask&(1<<i) != 0 {
			drives = append(drives, string(byte('a'+i)))
		}
	}
	return drives
}

func openFSFile(rp string, flag int, perm os.FileMode) (*os.File, error) {
	if rp == "" {
		return nil, &os.PathError{Op: "open", Path: rp, Err: syscall.ENOENT}
	}
	namep, err := windows.UTF16PtrFromString(sys.FixLongWinPath(rp))
	if err != nil {
		return nil, &os.PathError{Op: "open", Path: rp, Err: err}
	}

	accessFlags := flag & (os.O_RDONLY | os.O_WRONLY | os.O_RDWR)
	var access uint32
	switch accessFlags {
	case os.O_RDONLY:
		access = windows.GENERIC_READ
	case os.O_WRONLY:
		access = windows.GENERIC_WRITE
	case os.O_RDWR:
		access = windows.GENERIC_READ | windows.GENERIC_WRITE
	}
	if flag&os.O_CREATE != 0 {
		access |= windows.GENERIC_WRITE
	}

	shareMode := uint32(windows.FILE_SHARE_READ | windows.FILE_SHARE_WRITE | windows.FILE_SHARE_DELETE)
	attrs := uint32(windows.FILE_ATTRIBUTE_NORMAL)
	if flag&os.O_CREATE != 0 && perm&0o200 == 0 {
		attrs = windows.FILE_ATTRIBUTE_READONLY
	}
	if accessFlags == os.O_RDONLY && flag&os.O_CREATE == 0 {
		attrs |= windows.FILE_FLAG_BACKUP_SEMANTICS
	}

	var createMode uint32
	switch {
	case flag&(os.O_CREATE|os.O_EXCL) == os.O_CREATE|os.O_EXCL:
		createMode = windows.CREATE_NEW
		attrs |= windows.FILE_FLAG_OPEN_REPARSE_POINT
	case flag&os.O_CREATE != 0:
		createMode = windows.OPEN_ALWAYS
	default:
		createMode = windows.OPEN_EXISTING
	}

	h, err := windows.CreateFile(namep, access, shareMode, nil, createMode, attrs, 0)
	if err != nil {
		if errors.Is(err, windows.ERROR_ACCESS_DENIED) && attrs&windows.FILE_FLAG_BACKUP_SEMANTICS == 0 {
			if fa, ferr := windows.GetFileAttributes(namep); ferr == nil && fa&windows.FILE_ATTRIBUTE_DIRECTORY != 0 {
				err = syscall.EISDIR
			}
		}
		return nil, &os.PathError{Op: "open", Path: rp, Err: err}
	}

	return os.NewFile(uintptr(h), rp), nil
}

func platformFSErrCode(errno syscall.Errno) (uint8, bool) {
	switch errno {
	case windows.ERROR_FILE_NOT_FOUND,
		windows.ERROR_PATH_NOT_FOUND,
		windows.ERROR_BAD_NETPATH,
		windows.ERROR_INVALID_DRIVE,
		windows.ERROR_BAD_PATHNAME,
		windows.ERROR_INVALID_NAME,
		windows.ERROR_NO_MORE_FILES:
		return fsErrNoEnt, true
	case windows.ERROR_ACCESS_DENIED,
		windows.ERROR_SHARING_VIOLATION,
		windows.ERROR_LOCK_VIOLATION,
		windows.ERROR_PRIVILEGE_NOT_HELD:
		return fsErrPerm, true
	case windows.ERROR_WRITE_PROTECT:
		return fsErrROFS, true
	case windows.ERROR_FILE_EXISTS, windows.ERROR_ALREADY_EXISTS:
		return fsErrExist, true
	case syscall.EISDIR:
		return fsErrIsDir, true
	case windows.ERROR_DIRECTORY:
		return fsErrNotDir, true
	case windows.ERROR_DIR_NOT_EMPTY:
		return fsErrNotEmpty, true
	case windows.ERROR_DISK_FULL, windows.ERROR_HANDLE_DISK_FULL:
		return fsErrNoSpc, true
	case windows.ERROR_FILENAME_EXCED_RANGE:
		return fsErrNameTooLong, true
	case windows.ERROR_NOT_SAME_DEVICE, windows.ERROR_NOT_SUPPORTED, windows.ERROR_CALL_NOT_IMPLEMENTED:
		return fsErrNotSup, true
	case windows.ERROR_INVALID_PARAMETER, windows.ERROR_NEGATIVE_SEEK:
		return fsErrInval, true
	}
	return 0, false
}

func platformFileInfoTimes(fi os.FileInfo) (atime, mtime, ctime fsTime) {
	mt := fsTime{sec: fi.ModTime().Unix(), nsec: uint32(fi.ModTime().Nanosecond())}
	if fad, ok := fi.Sys().(*syscall.Win32FileAttributeData); ok && fad != nil {
		conv := func(ft syscall.Filetime) fsTime {
			if t, ok := winFileTimeToFSTime(ft); ok {
				return t
			}
			return mt
		}
		return conv(fad.LastAccessTime), conv(fad.LastWriteTime), conv(fad.CreationTime)
	}
	return mt, mt, mt
}

func platformFillFSAttr(a *fsAttr, fi os.FileInfo) error {
	mode := uint32(fi.Mode().Perm()) &^ 0o022
	if fi.IsDir() {
		mode |= 0o311
		a.nlink = 2
	} else {
		a.nlink = 1
		switch strings.ToLower(filepath.Ext(fi.Name())) {
		case ".exe", ".bat", ".cmd", ".ps1":
			mode |= 0o111
		}
	}
	a.mode = mode
	a.ownerClass = fsOwnerSelf
	sz := uint64(max(fi.Size(), 0))
	a.Size = sz
	a.used = ((sz + 4095) / 4096) * 4096
	a.atime, a.mtime, a.ctime = platformFileInfoTimes(fi)
	return nil
}

func winDiskFreeSpace(p string) (total, free, avail uint64, err error) {
	p16, err := windows.UTF16PtrFromString(sys.FixLongWinPath(p))
	if err != nil {
		return 0, 0, 0, err
	}
	err = windows.GetDiskFreeSpaceEx(p16, &avail, &total, &free)
	return total, free, avail, err
}

func platformStatFS(t *fsTarget, rp string) (fsStatFS, error) {
	if _, err := t.lstat(rp); err != nil {
		return fsStatFS{}, err
	}
	total, free, avail, err := winDiskFreeSpace(rp)
	if err != nil {
		vol := filepath.VolumeName(rp)
		if vol == "" {
			return fsStatFS{}, err
		}
		if total, free, avail, err = winDiskFreeSpace(vol + `\`); err != nil {
			return fsStatFS{}, err
		}
	}
	return fsStatFS{total: total, free: free, avail: avail}, nil
}
