//go:build darwin && !ios

package fs

/*
#include <errno.h>
#include <stdint.h>
#include <string.h>
#include <sys/mount.h>
#include <sys/param.h>
#include <sys/sysctl.h>

static int yoLookupCtlByFSIDMIB(int *mib, size_t *miblen) {
	if (sysctlnametomib("vfs.generic.ctlbyfsid", mib, miblen) != 0 || *miblen + 1 > CTL_MAXNAME) {
		return -1;
	}
	return 0;
}

static int yoUnmountByFSID(const int *base, size_t baseLen, int32_t fsid0, int32_t fsid1, int flags) {
	if (base == NULL || baseLen == 0 || baseLen + 1 > CTL_MAXNAME) {
		return EINVAL;
	}
	int mib[CTL_MAXNAME];
	memcpy(mib, base, baseLen * sizeof(int));
	mib[baseLen] = VFS_CTL_UMOUNT;
	int uflags = flags;
	struct vfsidctl vc;
	memset(&vc, 0, sizeof(vc));
	vc.vc_vers = VFS_CTL_VERS1;
	vc.vc_fsid.val[0] = fsid0;
	vc.vc_fsid.val[1] = fsid1;
	vc.vc_ptr = &uflags;
	vc.vc_len = sizeof(uflags);
	if (sysctl(mib, (u_int)(baseLen + 1), NULL, NULL, &vc, sizeof(vc)) != 0) {
		return errno ? errno : EIO;
	}
	return 0;
}

static int yoMountDeadByFSID(const int *base, size_t baseLen, int32_t fsid0, int32_t fsid1) {
	if (base == NULL || baseLen == 0 || baseLen + 1 > CTL_MAXNAME) {
		return 0;
	}
	int mib[CTL_MAXNAME];
	memcpy(mib, base, baseLen * sizeof(int));
	mib[baseLen] = VFS_CTL_QUERY;
	struct vfsquery vq;
	size_t vqlen = sizeof(vq);
	memset(&vq, 0, sizeof(vq));
	struct vfsidctl vc;
	memset(&vc, 0, sizeof(vc));
	vc.vc_vers = VFS_CTL_VERS1;
	vc.vc_fsid.val[0] = fsid0;
	vc.vc_fsid.val[1] = fsid1;
	if (sysctl(mib, (u_int)(baseLen + 1), &vq, &vqlen, &vc, sizeof(vc)) != 0) {
		return 0;
	}
	return (vq.vq_flags & VQ_DEAD) != 0 ? 1 : 0;
}

*/
import "C"

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/wirepath"

	"golang.org/x/sys/unix"
)

type pseudoDevCache struct {
	gen  atomic.Uint64
	mu   sync.RWMutex
	cgen uint64
	devs []uint64
}

func (c *pseudoDevCache) bump() { c.gen.Add(1) }

func (c *pseudoDevCache) contains(dev uint64) bool {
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

func platformCheckDev(cache *pseudoDevCache, fi os.FileInfo) error {
	if dev, ok := fileInfoDev(fi); ok && cache.contains(dev) {
		return fsErrf(fsErrNoEnt, "%s: no such file or directory", fi.Name())
	}
	return nil
}

func platformCheckOpenFS(*os.File) error { return nil }

func (ft *Tree) registerMount(h mountHooks) func() {
	p := &h
	ft.mount.Store(p)
	return func() { ft.mount.CompareAndSwap(p, nil) }
}

func (ft *Tree) mountRootNames() []string {
	var names []string
	nm := ft.b.Net()
	for _, t := range peer.DialablePeers(nm) {
		names = append(names, t.Name)
	}
	self := peer.SelfHostName(nm)
	if !slices.Contains(names, self) {
		names = append(names, self)
	}
	slices.Sort(names)
	return names
}

func runMount(ctx context.Context, timeout time.Duration, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANGUAGE=C")
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if msg := strings.TrimSpace(string(out)); msg != "" {
		return fmt.Errorf("%s: %w (%s)", name, err, msg)
	}
	return fmt.Errorf("%s: %w", name, err)
}

func startMount(
	srv *nfsServer,
	mountPoint string,
	logf peer.Logf,
	isHealthy func() bool,
	doMount func(context.Context) error,
	watch func() (<-chan struct{}, func(), error),
) func() {
	srv.Start()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	fsCh, stopWatch, werr := watch()
	if werr != nil {
		logf("yo: watch mounts: %v", werr)
		fsCh = nil
	}
	initState := mountUnmounted
	if isHealthy() {
		initState = mountMounted
	}
	var teardownOnce sync.Once
	teardown := func() {
		teardownOnce.Do(func() {
			srv.setMounted(false)
			if werr == nil {
				stopWatch()
			}
			srv.Close()
		})
	}
	go func() {
		defer close(done)
		(&mountLoop{
			mp:         mountPoint,
			logf:       logf,
			eventCh:    fsCh,
			onState:    srv.setMounted,
			isHealthy:  isHealthy,
			doMount:    doMount,
			pseudoDevs: &srv.ft.pseudoDevs,
			state:      initState,
		}).run(ctx)
		if ctx.Err() == nil {
			teardown()
		}
	}()

	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			cancel()
			<-done
			teardown()
		})
	}
}

func statfsBlockSize(st *unix.Statfs_t) uint64 { return uint64(st.Bsize) }

var ctlByFSIDMIB = sync.OnceValues(func() ([]C.int, bool) {
	var mib [C.CTL_MAXNAME]C.int
	miblen := C.size_t(C.CTL_MAXNAME)
	if C.yoLookupCtlByFSIDMIB(&mib[0], &miblen) != 0 || miblen == 0 {
		return nil, false
	}
	out := make([]C.int, int(miblen))
	copy(out, mib[:int(miblen)])
	return out, true
})

const darwinMountPoint = "/System/Volumes/Data/n"

func mountDeadByFSID(fs unix.Statfs_t) bool {
	mib, ok := ctlByFSIDMIB()
	if !ok {
		return false
	}
	return C.yoMountDeadByFSID(&mib[0], C.size_t(len(mib)), C.int32_t(fs.Fsid.Val[0]), C.int32_t(fs.Fsid.Val[1])) != 0
}

func darwinMountList() []unix.Statfs_t {
	n, err := unix.Getfsstat(nil, unix.MNT_NOWAIT)
	if err != nil || n <= 0 {
		return nil
	}
	buf := make([]unix.Statfs_t, n+8)
	n, err = unix.Getfsstat(buf, unix.MNT_NOWAIT)
	if err != nil || n <= 0 {
		return nil
	}
	return buf[:n]
}

func platformPseudoDevs() []uint64 {
	var devs []uint64
	for _, st := range darwinMountList() {
		mnt := unix.ByteSliceToString(st.Mntonname[:])
		if !wirepath.IsHiddenExportPath(mnt) {
			continue
		}
		dev := uint64(st.Fsid.Val[0])
		if !slices.Contains(devs, dev) {
			devs = append(devs, dev)
		}
	}
	return devs
}

func mountedFS(p string) (unix.Statfs_t, bool) {
	list := darwinMountList()
	for i := len(list) - 1; i >= 0; i-- {
		if unix.ByteSliceToString(list[i].Mntonname[:]) == p {
			return list[i], true
		}
	}
	return unix.Statfs_t{}, false
}

func nfsMountPresent(p, sockPath string) bool {
	fs, ok := mountedFS(p)
	if !ok || unix.ByteSliceToString(fs.Fstypename[:]) != "nfs" {
		return false
	}
	if sockPath != "" && unix.ByteSliceToString(fs.Mntfromname[:]) != "<"+sockPath+">:/" {
		return false
	}
	return !mountDeadByFSID(fs)
}

func defaultNFSSocketPath() string {
	return filepath.Join(filepath.Dir(sys.DefaultSocketPath()), "nfs.sock")
}

func platformMountRoot() (string, bool) {
	if fi, err := os.Lstat("/n"); err == nil && (fi.Mode()&os.ModeSymlink != 0 || fi.IsDir()) {
		return "/n", true
	}
	return darwinMountPoint, true
}

const darwinUnmountTimeout = 6 * time.Second

var darwinUnmountSlot = make(chan struct{}, 1)

func forceUnmount(fs unix.Statfs_t) error {
	if mib, ok := ctlByFSIDMIB(); ok {
		rc := C.yoUnmountByFSID(&mib[0], C.size_t(len(mib)), C.int32_t(fs.Fsid.Val[0]), C.int32_t(fs.Fsid.Val[1]), unix.MNT_FORCE)
		if rc == 0 {
			return nil
		}
		err := unix.Errno(rc)
		if err == unix.ENOENT || err == unix.EINVAL {
			return nil
		}
		return err
	}
	err := unix.Unmount(unix.ByteSliceToString(fs.Mntonname[:]), unix.MNT_FORCE)
	if err == unix.ENOENT || err == unix.EINVAL {
		return nil
	}
	return err
}

func unmountStale(ctx context.Context, p string) error {
	fs, ok := mountedFS(p)
	if !ok || unix.ByteSliceToString(fs.Fstypename[:]) != "nfs" {
		return nil
	}
	select {
	case darwinUnmountSlot <- struct{}{}:
	default:
		return fmt.Errorf("%s: previous force unmount still blocked", p)
	}
	done := make(chan error, 1)
	go func() {
		defer func() { <-darwinUnmountSlot }()
		done <- forceUnmount(fs)
	}()
	t := time.NewTimer(darwinUnmountTimeout)
	defer t.Stop()
	select {
	case err := <-done:
		if err != nil {
			return fmt.Errorf("unmount %s: %w", p, err)
		}
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return fmt.Errorf("unmount %s: timed out after %s", p, darwinUnmountTimeout)
	}
}

func checkDarwinMountPrereqs(target string) error {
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
	if os.Geteuid() != 0 {
		if st, ok := fi.Sys().(*syscall.Stat_t); ok && int(st.Uid) != os.Getuid() {
			return fmt.Errorf("%s not owned by uid %d: %w", target, os.Getuid(), errPersistentMount)
		}
	}
	return nil
}

func mountPlatformNFS(ctx context.Context, sock, target string, pseudoDevs *pseudoDevCache) error {
	if nfsMountPresent(target, sock) {
		return nil
	}
	if err := unmountStale(ctx, target); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if fs, still := mountedFS(target); still {
		fstype := unix.ByteSliceToString(fs.Fstypename[:])
		if fstype != "nfs" {
			return fmt.Errorf("%s: non-nfs mount (%s): %w", target, fstype, errPersistentMount)
		}
		return fmt.Errorf("%s remains mounted", target)
	}
	if err := checkDarwinMountPrereqs(target); err != nil {
		return err
	}
	if err := runMount(ctx, 15*time.Second, "/sbin/mount_nfs", "-o", fmt.Sprintf(nfsMountOpts, sock), "<"+sock+">:/", target); err != nil {
		return err
	}
	pseudoDevs.bump()
	return nil
}

// StartMount starts the local macOS NFSv3 mount server and mount watcher.
func StartMount(ft *Tree, stateDir string, logf peer.Logf) func() {
	sock := defaultNFSSocketPath()
	if err := sys.EnsurePrivateDirOwned(filepath.Dir(sock), os.Getuid()); err != nil {
		logf("yo: nfs server: %v", err)
		return func() {}
	}
	_, ln, err := sys.ListenUnixSocketInDir(filepath.Dir(sock), filepath.Base(sock))
	if err != nil {
		logf("yo: nfs server: %v", err)
		return func() {}
	}
	srv := newNFSServer(ft, ft.mountRootNames, ln, stateDir)
	return startMount(
		srv,
		darwinMountPoint,
		logf,
		func() bool { return nfsMountPresent(darwinMountPoint, sock) },
		func(ctx context.Context) error { return mountPlatformNFS(ctx, sock, darwinMountPoint, &ft.pseudoDevs) },
		watchFSMountEvents,
	)
}

func watchFSMountEvents() (<-chan struct{}, func(), error) {
	kq, err := syscall.Kqueue()
	if err != nil {
		return nil, nil, fmt.Errorf("kqueue: %w", err)
	}
	syscall.CloseOnExec(kq)

	reg := [2]syscall.Kevent_t{
		{
			Ident:  0,
			Filter: syscall.EVFILT_FS,
			Flags:  syscall.EV_ADD | syscall.EV_CLEAR,
			Fflags: uint32(C.VQ_MOUNT | C.VQ_UNMOUNT | C.VQ_DEAD),
		},
		{
			Ident:  1,
			Filter: syscall.EVFILT_USER,
			Flags:  syscall.EV_ADD | syscall.EV_CLEAR,
		},
	}
	if _, err := syscall.Kevent(kq, reg[:], nil, nil); err != nil {
		_ = syscall.Close(kq)
		return nil, nil, fmt.Errorf("kevent register: %w", err)
	}

	ch := make(chan struct{}, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		var evs [4]syscall.Kevent_t
		for {
			n, err := syscall.Kevent(kq, nil, evs[:], nil)
			if err != nil {
				if errors.Is(err, syscall.EINTR) {
					continue
				}
				return
			}
			var fsChanged bool
			for i := range n {
				if evs[i].Filter == syscall.EVFILT_USER {
					return
				}
				if evs[i].Filter == syscall.EVFILT_FS {
					fsChanged = true
				}
			}
			if fsChanged {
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
			wake := [1]syscall.Kevent_t{{
				Ident:  1,
				Filter: syscall.EVFILT_USER,
				Fflags: syscall.NOTE_TRIGGER,
			}}
			for {
				if _, err := syscall.Kevent(kq, wake[:], nil, nil); !errors.Is(err, syscall.EINTR) {
					break
				}
			}
			<-done
			_ = syscall.Close(kq)
		})
	}
	return ch, stop, nil
}

const nfsMountOpts = "vers=3,proto=ticotsord,port=%[1]s,mountport=%[1]s,rsize=524288,wsize=524288,dsize=65536,readahead=2,retrans=2,nobrowse,noresvport,locallocks,noquota,rdirplus,nfc,nosuid,nodev,soft,intr,timeo=350,mutejukebox,acrootdirmin=3,acrootdirmax=5,acdirmin=3,acdirmax=15,acregmin=3,acregmax=15,retrycnt=0"
