//go:build linux && !android

package fs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"

	"golang.org/x/sys/unix"
)

const (
	defaultLinuxNFSPort = 19490
	linuxMountPoint     = "/n"
)

func statfsBlockSize(st *unix.Statfs_t) uint64 {
	if st.Frsize > 0 {
		return uint64(st.Frsize)
	}
	return uint64(st.Bsize)
}

func linuxFstabUserMount(target string) (port int, hasSoft, hasNolock, ok bool) {
	data, err := os.ReadFile("/etc/fstab")
	if err != nil {
		return 0, false, false, false
	}
	return parseLinuxFstab(data, target)
}

func forEachMountinfo(mountinfo []byte, fn func(fields []string, sep int)) {
	for line := range strings.SplitSeq(string(mountinfo), "\n") {
		fields := strings.Fields(line)
		sep := slices.Index(fields, "-")
		if sep < 6 || len(fields) < sep+4 {
			continue
		}
		fn(fields, sep)
	}
}

func platformPseudoDevs() []uint64 {
	mi, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return nil
	}
	var devs []uint64
	forEachMountinfo(mi, func(fields []string, _ int) {
		mnt := unescapeMountinfoField(fields[4])
		if !hiddenPath(mnt) {
			return
		}
		majStr, minStr, ok := strings.Cut(fields[2], ":")
		if !ok {
			return
		}
		maj, err1 := strconv.ParseUint(majStr, 10, 32)
		min, err2 := strconv.ParseUint(minStr, 10, 32)
		if err1 != nil || err2 != nil {
			return
		}
		dev := unix.Mkdev(uint32(maj), uint32(min))
		if !slices.Contains(devs, dev) {
			devs = append(devs, dev)
		}
	})
	return devs
}

type linuxMount struct {
	fsType    string
	source    string
	superOpts string
}

func mountedLinuxFS(mountinfo []byte, target string) (linuxMount, bool) {
	want := filepath.Clean(target)
	var found bool
	var info linuxMount
	forEachMountinfo(mountinfo, func(fields []string, sep int) {
		if unescapeMountinfoField(fields[4]) != want {
			return
		}
		info = linuxMount{
			fsType:    fields[sep+1],
			source:    fields[sep+2],
			superOpts: fields[sep+3],
		}
		found = true
	})
	return info, found
}

func linuxNFSMountPort(mountinfo []byte, target string) (int, bool) {
	info, ok := mountedLinuxFS(mountinfo, target)
	if !ok || info.fsType != "nfs" || info.source != "127.0.0.1:/" {
		return 0, false
	}
	var hasAddr, hasVers, hasProto bool
	port := 2049
	for opt := range strings.SplitSeq(info.superOpts, ",") {
		switch opt {
		case "addr=127.0.0.1":
			hasAddr = true
		case "vers=3":
			hasVers = true
		case "proto=tcp":
			hasProto = true
		default:
			if raw, has := strings.CutPrefix(opt, "port="); has {
				if p, err := strconv.Atoi(raw); err == nil && p >= 1024 && p <= 65535 {
					port = p
				} else {
					port = 0
				}
			}
		}
	}
	if !hasAddr || !hasVers || !hasProto || port == 0 {
		return 0, false
	}
	return port, true
}

func linuxNFSMountMatches(mountinfo []byte, target string, port int) bool {
	p, ok := linuxNFSMountPort(mountinfo, target)
	return ok && p == port
}

func platformMountRoot() (string, bool) {
	return linuxMountPoint, true
}

func unmountStaleLinuxNFS(ctx context.Context, mountinfo []byte, target string) error {
	info, mounted := mountedLinuxFS(mountinfo, target)
	if !mounted {
		return nil
	}
	if info.fsType != "nfs" && info.fsType != "nfs4" {
		return fmt.Errorf("%s: non-nfs mount (%s): %w", target, info.fsType, errPersistentMount)
	}
	if err := runMount(ctx, 6*time.Second, "umount", target); err != nil {
		return err
	}
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	if _, still := mountedLinuxFS(mountinfo, target); still {
		return fmt.Errorf("%s remains mounted", target)
	}
	return nil
}

func mountLinuxPlatformNFS(ctx context.Context, port int, target string, pseudoDevs *pseudoDevCache) error {
	mountinfo, err := os.ReadFile("/proc/self/mountinfo")
	if err != nil {
		return err
	}
	if linuxNFSMountMatches(mountinfo, target, port) {
		return nil
	}
	if err := unmountStaleLinuxNFS(ctx, mountinfo, target); err != nil {
		return err
	}
	fi, err := os.Lstat(target)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("%s missing: %w", target, errPersistentMount)
		}
		return fmt.Errorf("stat %s: %w", target, err)
	}
	if !fi.IsDir() {
		return fmt.Errorf("%s is not a directory: %w", target, errPersistentMount)
	}
	if _, err := exec.LookPath("mount"); err != nil {
		return fmt.Errorf("mount binary missing: %v: %w", err, errPersistentMount)
	}
	if err := runMount(ctx, 15*time.Second, "mount", target); err != nil {
		return err
	}
	pseudoDevs.bump()
	return nil
}

func watchLinuxMountEvents() (<-chan struct{}, func(), error) {
	mountFD, err := unix.Open("/proc/self/mountinfo", unix.O_RDONLY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, nil, fmt.Errorf("open /proc/self/mountinfo: %w", err)
	}
	var pipeFDs [2]int
	if err := unix.Pipe2(pipeFDs[:], unix.O_CLOEXEC|unix.O_NONBLOCK); err != nil {
		_ = unix.Close(mountFD)
		return nil, nil, fmt.Errorf("mount watch pipe: %w", err)
	}
	wakeR, wakeW := pipeFDs[0], pipeFDs[1]
	ch := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		fds := [2]unix.PollFd{
			{Fd: int32(mountFD), Events: unix.POLLPRI | unix.POLLERR},
			{Fd: int32(wakeR), Events: unix.POLLIN},
		}
		for {
			fds[0].Revents = 0
			fds[1].Revents = 0
			_, perr := unix.Poll(fds[:], -1)
			if perr != nil {
				if errors.Is(perr, unix.EINTR) {
					continue
				}
				return
			}
			if fds[1].Revents != 0 {
				return
			}
			if fds[0].Revents != 0 {
				select {
				case ch <- struct{}{}:
				default:
				}
			}
		}
	}()
	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			_, _ = unix.Write(wakeW, []byte{1})
			_ = unix.Close(wakeW)
			<-done
			_ = unix.Close(wakeR)
			_ = unix.Close(mountFD)
		})
	}
	return ch, stop, nil
}

// StartMount starts the local Linux NFSv3 loopback server and mount watcher.
func StartMount(ft *Tree, stateDir string, logf peer.Logf) func() {
	fstabPort, hasSoft, hasNolock, hasFstab := linuxFstabUserMount(linuxMountPoint)
	if !hasFstab {
		logf("yo: mount %s: no user fstab entry (port %d)", linuxMountPoint, defaultLinuxNFSPort)
		return func() {}
	}
	if fstabPort == 0 {
		logf("yo: mount %s: fstab missing port=; refusing mount", linuxMountPoint)
		return func() {}
	}
	if !hasSoft || !hasNolock {
		logf("yo: mount %s: fstab missing soft,nolock; refusing mount", linuxMountPoint)
		return func() {}
	}
	port := fstabPort
	ln, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", port))
	if err != nil {
		logf("yo: nfs server: bind loopback NFS port %d: %v", port, err)
		return func() {}
	}
	srv := newNFSServer(ft, ft.mountRootNames, ln, true, stateDir)
	return startMountDriver(mountDriver{
		MountPoint: linuxMountPoint,
		Server:     srv,
		Logf:       logf,
		IsHealthy: func() bool {
			data, rerr := os.ReadFile("/proc/self/mountinfo")
			return rerr == nil && linuxNFSMountMatches(data, linuxMountPoint, port)
		},
		Mount: func(ctx context.Context) error {
			return mountLinuxPlatformNFS(ctx, port, linuxMountPoint, &ft.pseudoDevs)
		},
		Watch: watchLinuxMountEvents,
	})
}
