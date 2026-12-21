//go:build linux && !android

package fs

import (
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/wirepath"
	"golang.org/x/sys/unix"
)

func statfsBlockSize(st *unix.Statfs_t) uint64 {
	if st.Frsize > 0 {
		return uint64(st.Frsize)
	}
	return uint64(st.Bsize)
}

func unescapeMountinfoField(s string) string {
	if !strings.ContainsRune(s, '\\') {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] == '\\' && i+3 < len(s) &&
			s[i+1] >= '0' && s[i+1] <= '7' &&
			s[i+2] >= '0' && s[i+2] <= '7' &&
			s[i+3] >= '0' && s[i+3] <= '7' {
			v := (s[i+1]-'0')<<6 | (s[i+2]-'0')<<3 | (s[i+3] - '0')
			b.WriteByte(v)
			i += 3
			continue
		}
		b.WriteByte(s[i])
	}
	return b.String()
}

func platformPseudoDevs() []uint64 {
	mi, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	var devs []uint64
	for line := range strings.SplitSeq(string(mi), "\n") {
		fields := strings.Fields(line)
		sep := slices.Index(fields, "-")
		if sep < 6 || len(fields) < sep+4 {
			continue
		}
		mnt := unescapeMountinfoField(fields[4])
		if !wirepath.IsHiddenExportPath(mnt) {
			continue
		}
		majStr, minStr, ok := strings.Cut(fields[2], ":")
		if !ok {
			continue
		}
		maj, err1 := strconv.ParseUint(majStr, 10, 32)
		min, err2 := strconv.ParseUint(minStr, 10, 32)
		if err1 != nil || err2 != nil {
			continue
		}
		dev := unix.Mkdev(uint32(maj), uint32(min))
		if !slices.Contains(devs, dev) {
			devs = append(devs, dev)
		}
	}
	return devs
}

type pseudoDevCache struct{}

var linuxPseudoDevs = sync.OnceValue(platformPseudoDevs)

func platformCheckDev(_ *pseudoDevCache, fi os.FileInfo) error {
	if dev, ok := fileInfoDev(fi); ok && slices.Contains(linuxPseudoDevs(), dev) {
		return fsErrf(fsErrNoEnt, "%s: no such file or directory", fi.Name())
	}
	return nil
}

func platformCheckOpenFS(f *os.File) error {
	rc, err := f.SyscallConn()
	if err != nil {
		return nil
	}
	var st unix.Statfs_t
	var serr error
	if err := rc.Control(func(fd uintptr) { serr = unix.Fstatfs(int(fd), &st) }); err != nil || serr != nil {
		return nil
	}
	switch st.Type {
	case unix.PROC_SUPER_MAGIC, unix.SYSFS_MAGIC, unix.DEBUGFS_MAGIC, unix.TRACEFS_MAGIC, unix.BINFMTFS_MAGIC, unix.HUGETLBFS_MAGIC:
		return fsErrf(fsErrNoEnt, "%s: no such file or directory", f.Name())
	}
	return nil
}

// StartMount is a no-op on Linux; only macOS mounts /n.
func StartMount(*Tree, string, peer.Logf) func() { return func() {} }
