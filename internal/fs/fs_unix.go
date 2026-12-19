//go:build (darwin && !ios) || (linux && !android)

package fs

import (
	"errors"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Hojun-Cho/yo/internal/sys"
)

var (
	processUID    = os.Geteuid()
	processGID    = os.Getegid()
	processGroups = func() []int {
		gs, _ := os.Getgroups()
		return gs
	}()
)

type pseudoDevCache struct {
	gen  atomic.Uint64
	mu   sync.RWMutex
	cgen uint64
	devs []uint64
}

func (c *pseudoDevCache) bump() {
	if c != nil {
		c.gen.Add(1)
	}
}

func (c *pseudoDevCache) contains(dev uint64) bool {
	if c == nil {
		return slices.Contains(platformPseudoDevs(), dev)
	}
	curGen := c.gen.Load() + 1
	c.mu.RLock()
	if c.cgen == curGen {
		hit := slices.Contains(c.devs, dev)
		c.mu.RUnlock()
		return hit
	}
	c.mu.RUnlock()

	devs := platformPseudoDevs()
	c.mu.Lock()
	if c.gen.Load()+1 == curGen {
		c.devs = devs
		c.cgen = curGen
	}
	c.mu.Unlock()
	return slices.Contains(devs, dev)
}

func fileInfoDev(fi os.FileInfo) (uint64, bool) {
	if fi == nil {
		return 0, false
	}
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return 0, false
	}
	return uint64(st.Dev), true
}

func platformCheckDev(cache *pseudoDevCache, fi os.FileInfo) error {
	if dev, ok := fileInfoDev(fi); ok && cache.contains(dev) {
		return fsErrf(fsErrNoEnt, "%s: no such file or directory", fi.Name())
	}
	return nil
}

func listDrives() []string { return nil }

func openFSFile(rp string, flag int, perm os.FileMode) (*os.File, error) {
	return os.OpenFile(rp, flag, perm)
}

func platformChtimes(path string, atime, mtime time.Time) error {
	return os.Chtimes(path, atime, mtime)
}

func renameReplaceRoot(root *os.Root, from, to string) error {
	return root.Rename(from, to)
}

func platformRename(from, to string) error {
	return os.Rename(from, to)
}

func platformRemove(rp string, _ bool) error {
	return os.Remove(rp)
}

func platformFsync(t *fsTarget, rp string) error {
	f, fi, err := t.open(rp, os.O_RDONLY, 0)
	if errors.Is(err, os.ErrPermission) {
		f, fi, err = t.open(rp, os.O_WRONLY, 0)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	if fi.IsDir() {
		return fsErrf(fsErrIsDir, "is a directory")
	}
	return f.Sync()
}

func fsTimeOf(ts syscall.Timespec) fsTime {
	return fsTime{sec: int64(ts.Sec), nsec: uint32(ts.Nsec)}
}

func platformFillFSAttr(a *fsAttr, fi os.FileInfo) error {
	st, ok := fi.Sys().(*syscall.Stat_t)
	if !ok {
		return fsErrf(fsErrIO, "%s: no stat data", fi.Name())
	}
	a.mode = uint32(st.Mode) & 0o7777
	a.nlink = uint32(st.Nlink)
	switch int(st.Uid) {
	case processUID:
		a.ownerClass = fsOwnerSelf
	case 0:
		a.ownerClass = fsOwnerRoot
	}
	if int(st.Gid) == processGID || slices.Contains(processGroups, int(st.Gid)) {
		a.ownerClass |= fsOwnerInGroup
	}
	a.Size = uint64(st.Size)
	a.used = uint64(st.Blocks) * 512
	at, mt, ct := sys.StatTimes(st)
	a.atime, a.mtime, a.ctime = fsTimeOf(at), fsTimeOf(mt), fsTimeOf(ct)
	return nil
}

func platformFileInfoTimes(fi os.FileInfo) (atime, mtime, ctime fsTime) {
	mt := fsTime{sec: fi.ModTime().Unix(), nsec: uint32(fi.ModTime().Nanosecond())}
	if st, ok := fi.Sys().(*syscall.Stat_t); ok && st != nil {
		a, m, c := sys.StatTimes(st)
		return fsTimeOf(a), fsTimeOf(m), fsTimeOf(c)
	}
	return mt, mt, mt
}

func platformFSErrCode(syscall.Errno) (uint8, bool) { return 0, false }

func platformStatFS(t *fsTarget, rp string) (fsStatFS, error) {
	f, _, err := t.open(rp, os.O_RDONLY, 0)
	if err != nil {
		return fsStatFS{}, err
	}
	defer f.Close()
	rc, err := f.SyscallConn()
	if err != nil {
		return fsStatFS{}, err
	}
	var st unix.Statfs_t
	var serr error
	if err := rc.Control(func(fd uintptr) { serr = unix.Fstatfs(int(fd), &st) }); err != nil {
		return fsStatFS{}, err
	}
	if serr != nil {
		return fsStatFS{}, serr
	}
	bsize := statfsBlockSize(&st)
	return fsStatFS{
		total: st.Blocks * bsize,
		free:  st.Bfree * bsize,
		avail: st.Bavail * bsize,
		files: st.Files,
		ffree: st.Ffree,
	}, nil
}
