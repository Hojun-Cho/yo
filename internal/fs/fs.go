package fs

import (
	"bufio"
	"context"
	"encoding/binary"
	"errors"
	"io"
	"math"
	"net"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

const (
	fsMaxInFlight          = 64
	maxInboundFSStreams    = 32
	maxCreatedWriteHandles = 32
	fsIOTimeout            = 30 * time.Second
	fsMetaTimeout          = 10 * time.Second
)

var (
	errPaused       = errors.New("yo fs paused for sleep")
	errFSClosed     = errors.New("yo fs closed")
	errFSShort      = errors.New("short yo-fs frame")
	errPeerDown     = errors.New("peer backend unavailable")
	errMalformedReq = &fsError{Code: fsErrInval, Msg: "malformed request"}
)

type fsTarget struct {
	homeDir       string
	pseudoDevs    *pseudoDevCache
	createdWrites *createdWriteCache
}

type createdWriteEntry struct {
	rp   string
	f    *os.File
	fi   os.FileInfo
	refs int // 1 while cached, +1 per active caller
}

// createdWriteCache holds per-stream writable handles for freshly created
// read-only files (e.g. NFSv3 CREATE(0444) followed by WRITE) without chmodding
// existing read-only files.
type createdWriteCache struct {
	mu      sync.Mutex
	closed  bool
	entries []*createdWriteEntry // oldest at index 0, MRU at end
}

func createdWriteKey(rp string) string {
	if runtime.GOOS == "windows" {
		return strings.ToLower(rp)
	}
	return rp
}

func pathMatchesOrUnder(p, prefix string) bool {
	if p == prefix {
		return true
	}
	sep := string(filepath.Separator)
	return strings.HasPrefix(p, strings.TrimSuffix(prefix, sep)+sep)
}

func (c *createdWriteCache) put(rp string, f *os.File, fi os.FileInfo) {
	key := createdWriteKey(rp)
	c.mu.Lock()
	if c.closed {
		c.mu.Unlock()
		_ = f.Close()
		return
	}
	var toClose []*os.File
	for i, e := range c.entries {
		if e.rp == key {
			c.entries = slices.Delete(c.entries, i, i+1)
			e.refs--
			if e.refs == 0 {
				toClose = append(toClose, e.f)
			}
			break
		}
	}
	for len(c.entries) >= maxCreatedWriteHandles {
		old := c.entries[0]
		copy(c.entries, c.entries[1:])
		c.entries[len(c.entries)-1] = nil
		c.entries = c.entries[:len(c.entries)-1]
		old.refs--
		if old.refs == 0 {
			toClose = append(toClose, old.f)
		}
	}
	c.entries = append(c.entries, &createdWriteEntry{rp: key, f: f, fi: fi, refs: 1})
	c.mu.Unlock()
	for _, cf := range toClose {
		_ = cf.Close()
	}
}

func (c *createdWriteCache) acquire(rp string, curFI os.FileInfo) *createdWriteEntry {
	key := createdWriteKey(rp)
	c.mu.Lock()
	for i, e := range c.entries {
		if e.rp != key {
			continue
		}
		if curFI == nil || !curFI.Mode().IsRegular() || !os.SameFile(e.fi, curFI) {
			c.entries = slices.Delete(c.entries, i, i+1)
			e.refs--
			var closeFile *os.File
			if e.refs == 0 {
				closeFile = e.f
			}
			c.mu.Unlock()
			if closeFile != nil {
				_ = closeFile.Close()
			}
			return nil
		}
		if i < len(c.entries)-1 {
			copy(c.entries[i:], c.entries[i+1:])
			c.entries[len(c.entries)-1] = e
		}
		e.refs++
		c.mu.Unlock()
		return e
	}
	c.mu.Unlock()
	return nil
}

func (c *createdWriteCache) release(e *createdWriteEntry) {
	if e == nil {
		return
	}
	c.mu.Lock()
	e.refs--
	var closeFile *os.File
	if e.refs == 0 {
		closeFile = e.f
	}
	c.mu.Unlock()
	if closeFile != nil {
		_ = closeFile.Close()
	}
}

func (c *createdWriteCache) evict(rp string) {
	key := createdWriteKey(rp)
	c.mu.Lock()
	var evicted []*createdWriteEntry
	n := 0
	for _, cur := range c.entries {
		if pathMatchesOrUnder(cur.rp, key) {
			evicted = append(evicted, cur)
			continue
		}
		c.entries[n] = cur
		n++
	}
	clear(c.entries[n:])
	c.entries = c.entries[:n]
	c.mu.Unlock()
	for _, e := range evicted {
		c.release(e)
	}
}

func (c *createdWriteCache) close() {
	c.mu.Lock()
	c.closed = true
	var toClose []*os.File
	for _, e := range c.entries {
		e.refs--
		if e.refs == 0 {
			toClose = append(toClose, e.f)
		}
	}
	clear(c.entries)
	c.entries = nil
	c.mu.Unlock()
	for _, f := range toClose {
		_ = f.Close()
	}
}

func validateFSPath(p string) error {
	if len(p) > maxFSPath {
		return fsErrf(fsErrNameTooLong, "path too long")
	}
	if strings.IndexByte(p, 0) >= 0 {
		return fsErrf(fsErrInval, "path contains NUL")
	}
	return nil
}

func (t *fsTarget) resolve(p string) (rp string, virtualRoot bool, err error) {
	if err := validateFSPath(p); err != nil {
		return "", false, err
	}
	if runtime.GOOS == "windows" && strings.ContainsAny(p, `\:`) {
		return "", false, fsErrf(fsErrInval, "%s: invalid path", p)
	}
	if p == "~" || strings.HasPrefix(p, "~/") || !strings.HasPrefix(p, "/") {
		if t.homeDir == "" {
			return "", false, fsErrf(fsErrNoEnt, "%s: no home directory", p)
		}
		sub := p
		if p == "~" || strings.HasPrefix(p, "~/") {
			sub = strings.TrimPrefix(p, "~")
		}
		for seg := range strings.SplitSeq(sub, "/") {
			if seg == ".." {
				return "", false, fsErrf(fsErrInval, "%s: invalid path", p)
			}
		}
		cleanSub := path.Clean("/" + strings.TrimPrefix(sub, "/"))
		if runtime.GOOS == "windows" && cleanSub != "/" {
			if err := wirepath.ValidateWinPathSegs(p, cleanSub[1:]); err != nil {
				return "", false, err
			}
		}
		rp = filepath.Clean(t.homeDir)
		if cleanSub != "/" {
			rp = filepath.Join(rp, filepath.FromSlash(cleanSub[1:]))
		}
		if t.isHiddenFullPath(rp) {
			return "", false, fsErrf(fsErrNoEnt, "%s: no such file or directory", p)
		}
		return rp, false, nil
	}
	clean := path.Clean(p)
	if wirepath.IsHiddenExportPath(clean) {
		return "", false, fsErrf(fsErrNoEnt, "%s: no such file or directory", clean)
	}
	if runtime.GOOS == "windows" {
		if clean == "/" {
			return "", true, nil
		}
		rp, err = wirepath.WinWireToOS(clean)
		return rp, false, err
	}
	return clean, false, nil
}

func (t *fsTarget) checkDev(fi os.FileInfo) error {
	return platformCheckDev(t.pseudoDevs, fi)
}

func (t *fsTarget) lstat(rp string) (os.FileInfo, error) {
	fi, err := os.Lstat(rp)
	if err != nil {
		return nil, err
	}
	return fi, t.checkDev(fi)
}

func (t *fsTarget) isHiddenFullPath(p string) bool {
	if runtime.GOOS == "windows" {
		return false
	}
	return wirepath.IsHiddenExportPath(filepath.ToSlash(filepath.Clean(p)))
}

func (t *fsTarget) checkExistingDir(dir string) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	cur := filepath.Clean(dir)
	for {
		fi, err := os.Stat(cur)
		if err == nil {
			if err := t.checkDev(fi); err != nil {
				return err
			}
			if realDir, rerr := filepath.EvalSymlinks(cur); rerr == nil && t.isHiddenFullPath(realDir) {
				return fsErrf(fsErrNoEnt, "%s: no such file or directory", filepath.Base(dir))
			}
			return nil
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return nil
		}
		cur = parent
	}
}

func (t *fsTarget) hideBase(p, rp string) string {
	if strings.HasPrefix(p, "/") {
		return path.Clean(p)
	}
	return filepath.ToSlash(filepath.Clean(rp))
}

func (t *fsTarget) open(rp string, flag int, perm os.FileMode) (*os.File, os.FileInfo, error) {
	if flag&os.O_CREATE != 0 {
		if err := t.checkExistingDir(filepath.Dir(rp)); err != nil {
			return nil, nil, err
		}
	}
	trunc := flag&os.O_TRUNC != 0
	f, err := openFSFile(rp, (flag&^os.O_TRUNC)|syscall.O_NONBLOCK, perm)
	if err != nil {
		return nil, nil, err
	}
	fi, err := f.Stat()
	if err == nil {
		err = t.checkDev(fi)
	}
	if err == nil {
		err = platformCheckOpenFS(f)
	}
	if err == nil && !fi.Mode().IsRegular() && !fi.IsDir() {
		err = fsErrf(fsErrPerm, "not a regular file or directory")
	}
	if err == nil && trunc {
		if fi.IsDir() {
			err = fsErrf(fsErrIsDir, "%s: is a directory", rp)
		} else {
			err = f.Truncate(0)
			if err == nil {
				fi, err = f.Stat()
			}
		}
	}
	if err != nil {
		_ = f.Close()
		return nil, nil, err
	}
	return f, fi, nil
}

func (t *fsTarget) mkdir(rp string, perm os.FileMode) error {
	if err := t.checkExistingDir(filepath.Dir(rp)); err != nil {
		return err
	}
	return os.Mkdir(rp, perm)
}

func (t *fsTarget) symlink(target, rp string) error {
	if err := t.checkExistingDir(filepath.Dir(rp)); err != nil {
		return err
	}
	return os.Symlink(target, rp)
}

func (t *fsTarget) readlink(rp string) (string, error) {
	if _, err := t.lstat(rp); err != nil {
		return "", err
	}
	target, err := os.Readlink(rp)
	if err != nil {
		return "", err
	}
	return wirepath.NormalizeReadlink(target), nil
}

func (t *fsTarget) attrAt(rp string) (fsMsg, error) {
	fi, err := t.lstat(rp)
	if err != nil {
		return nil, err
	}
	a, err := fsAttrOf(fi)
	if err != nil {
		return nil, err
	}
	return newFSMsg().attr(a), nil
}

var virtualRootErr = [...]uint8{
	fsOpRead:     fsErrIsDir,
	fsOpWrite:    fsErrIsDir,
	fsOpCreate:   fsErrIsDir,
	fsOpMkdir:    fsErrExist,
	fsOpReadlink: fsErrInval,
	fsOpSymlink:  fsErrPerm,
	fsOpRemove:   fsErrPerm,
	fsOpRename:   fsErrPerm,
	fsOpSetAttr:  fsErrPerm,
	fsOpFsync:    fsErrPerm,
}

func (t *fsTarget) handleVirtualRoot(op byte, d *fsDec) (fsMsg, error) {
	switch op {
	case fsOpStat:
		if !d.done() {
			return nil, errMalformedReq
		}
		return newFSMsg().attr(fsAttr{
			Type:       fsTypeDir,
			mode:       0o555,
			nlink:      2,
			ownerClass: fsOwnerRoot,
			Size:       4096,
			used:       4096,
		}), nil
	case fsOpReadDir:
		afterName := d.str()
		if !d.done() {
			return nil, errMalformedReq
		}
		return t.opReadDirVirtual(afterName), nil
	case fsOpStatFS:
		if !d.done() {
			return nil, errMalformedReq
		}
		files := uint64(len(listDrives()))
		return newFSMsg().u64(0).u64(0).u64(0).u64(files).u64(0), nil
	case fsOpRealpath:
		if !d.done() {
			return nil, errMalformedReq
		}
		return newFSMsg().u8(1).str("/").attr(fsAttr{
			Type:       fsTypeDir,
			mode:       0o555,
			nlink:      2,
			ownerClass: fsOwnerRoot,
			Size:       4096,
			used:       4096,
		}), nil
	default:
		if int(op) < len(virtualRootErr) && virtualRootErr[op] != 0 {
			return nil, fsErrf(virtualRootErr[op], "/: operation not permitted")
		}
		return nil, fsErrf(fsErrNotSup, "unsupported yo-fs op %d", op)
	}
}

func (t *fsTarget) handle(op byte, payload []byte) (fsMsg, error) {
	d := fsDec{b: payload}
	p := d.str()
	if d.err != nil {
		return nil, errMalformedReq
	}
	rp, virtualRoot, err := t.resolve(p)
	if err != nil {
		return nil, err
	}
	if virtualRoot {
		return t.handleVirtualRoot(op, &d)
	}
	var resp fsMsg
	switch op {
	case fsOpStat, fsOpReadlink, fsOpFsync, fsOpStatFS, fsOpRealpath:
		if !d.done() {
			return nil, errMalformedReq
		}
		switch op {
		case fsOpStat:
			return t.attrAt(rp)
		case fsOpReadlink:
			var target string
			if target, err = t.readlink(rp); err == nil {
				if len(target) > 0xffff {
					err = fsErrf(fsErrNameTooLong, "%s: symlink target too long", p)
				} else {
					resp = newFSMsg().str(target)
				}
			}
		case fsOpFsync:
			err = t.opFsync(rp)
		case fsOpStatFS:
			var st fsStatFS
			if st, err = platformStatFS(t, rp); err == nil {
				resp = newFSMsg().u64(st.total).u64(st.free).u64(st.avail).u64(st.files).u64(st.ffree)
			}
		case fsOpRealpath:
			resp, err = t.opRealpath(rp)
		}
	case fsOpReadDir:
		afterName := d.str()
		if !d.done() {
			return nil, errMalformedReq
		}
		resp, err = t.opReadDir(p, rp, afterName)
	case fsOpRead:
		off := d.u64()
		count := min(d.u32(), maxFSIOLen)
		if !d.done() {
			return nil, errMalformedReq
		}
		resp, err = t.opRead(rp, off, count)
	case fsOpWrite:
		off := d.u64()
		durable := d.u8()
		data := d.data()
		if !d.done() || durable > 1 {
			return nil, errMalformedReq
		}
		resp, err = t.opWrite(rp, off, durable == 1, data)
	case fsOpCreate:
		mode := d.u32()
		flags := d.u8()
		if !d.done() || flags&^(fsCreateExcl|fsCreateTrunc|fsCreateUmask) != 0 {
			return nil, errMalformedReq
		}
		resp, err = t.opCreate(rp, mode, flags)
	case fsOpMkdir:
		mode := d.u32()
		if !d.done() {
			return nil, errMalformedReq
		}
		fmode := fsFileMode(mode)
		if err = t.mkdir(rp, fmode); err == nil {
			if err = os.Chmod(rp, fmode); err == nil {
				resp, err = t.attrAt(rp)
			}
		}
	case fsOpSymlink:
		target := d.str()
		if !d.done() {
			return nil, errMalformedReq
		}
		if err = t.symlink(target, rp); err == nil {
			resp, err = t.attrAt(rp)
		}
	case fsOpRemove:
		kind := d.u8()
		if !d.done() || (kind != fsRemoveFile && kind != fsRemoveDir) {
			return nil, errMalformedReq
		}
		err = t.opRemove(rp, kind)
	case fsOpRename:
		toRaw := d.str()
		if !d.done() {
			return nil, errMalformedReq
		}
		to, toVirt, rerr := t.resolve(toRaw)
		if rerr != nil {
			err = rerr
		} else if toVirt {
			err = fsErrf(fsErrPerm, "/: operation not permitted")
		} else {
			err = t.opRename(rp, to)
		}
	case fsOpSetAttr:
		mask := d.u8()
		mode := d.u32()
		size := d.u64()
		atime := d.time()
		mtime := d.time()
		if !d.done() || mask&^(fsSetMode|fsSetSize|fsSetAtime|fsSetMtime) != 0 {
			return nil, errMalformedReq
		}
		resp, err = t.opSetAttr(rp, mask, mode, size, atime, mtime)
	default:
		return nil, fsErrf(fsErrNotSup, "unsupported yo-fs op %d", op)
	}
	if err != nil {
		return nil, err
	}
	return resp, nil
}

type fsDirPager struct {
	m fsMsg
	n uint32
}

func newFSDirPager() fsDirPager {
	return fsDirPager{m: newFSMsg().u32(0)}
}

func (p *fsDirPager) add(name string, a fsAttr) bool {
	need := 2 + len(name) + fsAttrLen + 16
	if len(p.m)+need > maxFSFrameLen {
		return false
	}
	p.m = p.m.str(name).attr(a)
	p.n++
	return true
}

func (p *fsDirPager) finish(more bool) fsMsg {
	binary.BigEndian.PutUint32(p.m[0:4], p.n)
	if more {
		return p.m.u8(1)
	}
	return p.m.u8(0)
}

func readSortedDirNames(f *os.File) ([]string, error) {
	names, err := f.Readdirnames(maxFSReadDirEntries + 1)
	_ = f.Close()
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if len(names) > maxFSReadDirEntries {
		return nil, fsErrf(fsErrInval, "directory exceeds %d entries", maxFSReadDirEntries)
	}
	slices.Sort(names)
	names = slices.Compact(names)
	return names, nil
}

func seekAfterName(names []string, afterName string) int {
	if afterName == "" {
		return 0
	}
	idx, found := slices.BinarySearch(names, afterName)
	if found {
		idx++
	}
	return idx
}

func (t *fsTarget) fillDirPage(rp, hideBase string, virtual bool, names []string, cursor int) (fsDirPager, int) {
	pg := newFSDirPager()
	for cursor < len(names) {
		name := names[cursor]
		var a fsAttr
		if virtual {
			cfi, err := os.Stat(strings.ToUpper(name) + `:\`)
			if err != nil {
				cursor++
				continue
			}
			a, err = fsAttrOf(cfi)
			if err != nil {
				cursor++
				continue
			}
		} else {
			if len(name) > 0xffff || (hideBase != "" && wirepath.IsHiddenExportPath(path.Join(hideBase, name))) {
				cursor++
				continue
			}
			cfi, err := t.lstat(filepath.Join(rp, name))
			if err != nil {
				cursor++
				continue
			}
			a, err = fsAttrOf(cfi)
			if err != nil {
				cursor++
				continue
			}
		}
		if !pg.add(name, a) {
			break
		}
		cursor++
	}
	return pg, cursor
}

func (t *fsTarget) opReadDirVirtual(afterName string) fsMsg {
	names := listDrives()
	start := seekAfterName(names, afterName)
	pg, next := t.fillDirPage("", "", true, names, start)
	return pg.finish(next < len(names))
}

func (t *fsTarget) opReadDir(p, rp, afterName string) (fsMsg, error) {
	f, ofi, err := t.open(rp, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	if !ofi.IsDir() {
		_ = f.Close()
		return nil, fsErrf(fsErrNotDir, "%s: not a directory", p)
	}
	names, err := readSortedDirNames(f)
	if err != nil {
		return nil, err
	}
	start := seekAfterName(names, afterName)
	pg, next := t.fillDirPage(rp, t.hideBase(p, rp), false, names, start)
	return pg.finish(next < len(names)), nil
}

func (t *fsTarget) opRead(rp string, off uint64, count uint32) (fsMsg, error) {
	if off > math.MaxInt64 {
		return nil, fsErrf(fsErrInval, "offset %d overflows int64", off)
	}
	f, fi, err := t.open(rp, os.O_RDONLY, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if fi.IsDir() {
		return nil, fsErrf(fsErrIsDir, "%s: is a directory", rp)
	}
	const dataOff = 1 + fsAttrLen + 4
	want := int(count)
	if fi.Size() >= 0 {
		sz := uint64(fi.Size())
		if off >= sz {
			want = min(want, 4096)
		} else if rem := sz - off; rem < uint64(want) {
			want = min(want, int(max(rem+1, 4096)))
		}
	}
	m := make(fsMsg, dataOff+want)
	n, err := f.ReadAt(m[dataOff:], int64(off))
	eof := errors.Is(err, io.EOF)
	if err != nil && !eof {
		return nil, err
	}
	if eof || n < int(count) || fi.Size() < 0 || off+uint64(n) >= uint64(fi.Size()) {
		fi, err = f.Stat()
		if err != nil {
			return nil, err
		}
	}
	a, err := fsAttrOf(fi)
	if err != nil {
		return nil, err
	}
	if fi.Mode().IsRegular() && ((a.Size > 0 && off+uint64(n) >= a.Size) || (a.Size == 0 && n == 0)) {
		eof = true
	}
	if eof {
		m[0] = 1
	}
	_ = m[:1].attr(a)
	binary.BigEndian.PutUint32(m[1+fsAttrLen:], uint32(n))
	return m[:dataOff+n], nil
}

func (t *fsTarget) opWrite(rp string, off uint64, durable bool, data []byte) (fsMsg, error) {
	if off > math.MaxInt64 {
		return nil, fsErrf(fsErrInval, "offset %d overflows int64", off)
	}
	if len(data) > maxFSIOLen {
		return nil, fsErrf(fsErrInval, "write of %d bytes exceeds %d", len(data), maxFSIOLen)
	}
	f, fi, err := t.open(rp, os.O_WRONLY, 0)
	var cached *createdWriteEntry
	if err != nil {
		if errors.Is(err, os.ErrPermission) {
			if lfi, lerr := t.lstat(rp); lerr == nil {
				if cached = t.createdWrites.acquire(rp, lfi); cached != nil {
					f, fi, err = cached.f, lfi, nil
				}
			}
		}
		if err != nil {
			return nil, err
		}
	}
	if cached != nil {
		defer t.createdWrites.release(cached)
	} else {
		defer f.Close()
	}
	if fi.IsDir() {
		return nil, fsErrf(fsErrIsDir, "%s: is a directory", rp)
	}
	n, err := f.WriteAt(data, int64(off))
	if err != nil {
		return nil, err
	}
	if durable {
		if err := f.Sync(); err != nil {
			return nil, err
		}
	}
	fi, err = f.Stat()
	if err != nil {
		return nil, err
	}
	a, err := fsAttrOf(fi)
	if err != nil {
		return nil, err
	}
	return newFSMsg().u32(uint32(n)).attr(a), nil
}

func (t *fsTarget) openExisting(rp string, trunc bool) (*os.File, os.FileInfo, error) {
	if trunc {
		return t.open(rp, os.O_WRONLY|os.O_TRUNC, 0)
	}
	f, fi, err := t.open(rp, os.O_RDONLY, 0)
	if errors.Is(err, os.ErrPermission) {
		f, fi, err = t.open(rp, os.O_WRONLY, 0)
	}
	return f, fi, err
}

func (t *fsTarget) opRealpath(rp string) (fsMsg, error) {
	real, err := filepath.EvalSymlinks(rp)
	if err == nil {
		if t.isHiddenFullPath(real) {
			return nil, fsErrf(fsErrNoEnt, "%s: no such file or directory", filepath.Base(rp))
		}
		fi, lerr := t.lstat(real)
		if lerr != nil {
			return nil, lerr
		}
		a, aerr := fsAttrOf(fi)
		if aerr != nil {
			return nil, aerr
		}
		wp, ok := wirepath.OSPathToWire(real)
		if !ok || len(wp) > maxFSPath {
			return nil, fsErrf(fsErrInval, "%s: invalid path", filepath.Base(rp))
		}
		return newFSMsg().u8(1).str(wp).attr(a), nil
	}
	if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}

	cur := rp
	for range 16 {
		dir := filepath.Dir(cur)
		base := filepath.Base(cur)
		if realDir, derr := filepath.EvalSymlinks(dir); derr == nil {
			cur = filepath.Join(realDir, base)
		}
		lfi, lerr := t.lstat(cur)
		if lerr != nil {
			if !errors.Is(lerr, os.ErrNotExist) {
				return nil, lerr
			}
			break
		}
		if lfi.Mode()&os.ModeSymlink == 0 {
			break
		}
		target, rerr := os.Readlink(cur)
		if rerr != nil {
			return nil, rerr
		}
		if filepath.IsAbs(target) {
			cur = filepath.Clean(target)
		} else {
			cur = filepath.Join(filepath.Dir(cur), target)
		}
	}
	if t.isHiddenFullPath(cur) {
		return nil, fsErrf(fsErrNoEnt, "%s: no such file or directory", filepath.Base(rp))
	}
	if cerr := t.checkExistingDir(filepath.Dir(cur)); cerr != nil {
		return nil, cerr
	}
	wp, ok := wirepath.OSPathToWire(cur)
	if !ok || len(wp) > maxFSPath {
		return nil, fsErrf(fsErrInval, "%s: invalid path", filepath.Base(rp))
	}
	return newFSMsg().u8(0).str(wp), nil
}

func (t *fsTarget) opCreate(rp string, mode uint32, flags uint8) (fsMsg, error) {
	excl := flags&fsCreateExcl != 0
	trunc := flags&fsCreateTrunc != 0
	applyUmask := flags&fsCreateUmask != 0
	fmode := fsFileMode(mode)

	var (
		f       *os.File
		fi      os.FileInfo
		err     error
		created bool
	)
	if excl {
		f, fi, err = t.open(rp, os.O_CREATE|os.O_EXCL|os.O_RDWR, fmode)
		created = err == nil
	} else {
		f, fi, err = t.openExisting(rp, trunc)
		if errors.Is(err, os.ErrNotExist) {
			lfi, lerr := t.lstat(rp)
			switch {
			case errors.Is(lerr, os.ErrNotExist):
				f, fi, err = t.open(rp, os.O_CREATE|os.O_EXCL|os.O_RDWR, fmode)
				if err == nil {
					created = true
				} else if errors.Is(err, os.ErrExist) {
					f, fi, err = t.openExisting(rp, trunc)
				}
			case lerr != nil:
				err = lerr
			case lfi.Mode()&os.ModeSymlink != 0:
				err = fsErrf(fsErrNoEnt, "%s: dangling symlink", filepath.Base(rp))
			default:
				f, fi, err = t.openExisting(rp, trunc)
			}
		}
	}
	if err != nil {
		return nil, err
	}
	if fi.IsDir() {
		_ = f.Close()
		return nil, fsErrf(fsErrIsDir, "%s: is a directory", rp)
	}
	if created {
		if !applyUmask {
			if err := f.Chmod(fmode); err != nil {
				_ = f.Close()
				return nil, err
			}
		}
		if fi, err = f.Stat(); err != nil {
			_ = f.Close()
			return nil, err
		}
	}
	a, err := fsAttrOf(fi)
	if err != nil {
		_ = f.Close()
		return nil, err
	}
	if created && fmode&0o200 == 0 {
		t.createdWrites.put(rp, f, fi)
		return newFSMsg().attr(a), nil
	}
	if err := f.Close(); err != nil {
		return nil, err
	}
	return newFSMsg().attr(a), nil
}

func (t *fsTarget) opFsync(rp string) error {
	if lfi, lerr := t.lstat(rp); lerr == nil {
		if e := t.createdWrites.acquire(rp, lfi); e != nil {
			defer t.createdWrites.release(e)
			return e.f.Sync()
		}
	}
	return platformFsync(t, rp)
}

func (t *fsTarget) opRemove(rp string, kind uint8) error {
	fi, err := t.lstat(rp)
	if err != nil {
		return err
	}
	if kind == fsRemoveFile {
		if fi.IsDir() {
			return fsErrf(fsErrIsDir, "%s: is a directory", rp)
		}
	} else if !fi.IsDir() {
		return fsErrf(fsErrNotDir, "%s: not a directory", rp)
	}
	t.createdWrites.evict(rp)
	return platformRemove(rp, kind == fsRemoveDir)
}

func (t *fsTarget) opRename(from, to string) error {
	if _, err := t.lstat(from); err != nil {
		return err
	}
	if _, toErr := t.lstat(to); toErr != nil && !errors.Is(toErr, os.ErrNotExist) {
		return toErr
	}
	if err := t.checkExistingDir(filepath.Dir(to)); err != nil {
		return err
	}
	t.createdWrites.evict(from)
	t.createdWrites.evict(to)
	return platformRename(from, to)
}

func (t *fsTarget) opSetAttr(rp string, mask uint8, mode uint32, size uint64, atime, mtime fsTime) (fsMsg, error) {
	fi, err := t.lstat(rp)
	if err != nil {
		return nil, err
	}
	isLink := fi.Mode()&os.ModeSymlink != 0
	if !fi.Mode().IsRegular() && !fi.IsDir() && !isLink {
		return nil, fsErrf(fsErrPerm, "%s: unsupported file type", rp)
	}
	if mask&fsSetSize != 0 {
		if size > math.MaxInt64 {
			return nil, fsErrf(fsErrInval, "size %d overflows int64", size)
		}
		if !fi.Mode().IsRegular() {
			return nil, fsErrf(fsErrInval, "%s: not a regular file", rp)
		}
		f, _, err := t.open(rp, os.O_WRONLY, 0)
		var cached *createdWriteEntry
		if err != nil && errors.Is(err, os.ErrPermission) {
			if cached = t.createdWrites.acquire(rp, fi); cached != nil {
				f, err = cached.f, nil
			}
		}
		if err != nil {
			return nil, err
		}
		err = f.Truncate(int64(size))
		if cached != nil {
			t.createdWrites.release(cached)
		} else if cerr := f.Close(); err == nil {
			err = cerr
		}
		if err != nil {
			return nil, err
		}
	}
	if mask&fsSetMode != 0 && !isLink {
		t.createdWrites.evict(rp)
		if err := os.Chmod(rp, fsFileMode(mode)); err != nil {
			return nil, err
		}
	}
	if mask&(fsSetAtime|fsSetMtime) != 0 && !isLink {
		timeFI := fi
		if mask&fsSetSize != 0 && mask&fsSetMtime == 0 {
			if fresh, serr := t.lstat(rp); serr == nil {
				timeFI = fresh
			}
		}
		fa, fm, _ := platformFileInfoTimes(timeFI)
		at, mt := fa.time(), fm.time()
		if mask&fsSetAtime != 0 {
			at = atime.time()
		}
		if mask&fsSetMtime != 0 {
			mt = mtime.time()
		}
		if err := platformChtimes(rp, at, mt); err != nil {
			return nil, err
		}
	}
	return t.attrAt(rp)
}

type fsStatFS struct {
	total, free, avail, files, ffree uint64
}

type idleTracker struct {
	mu      sync.Mutex
	active  int
	closed  bool
	onClose func()
}

func (it *idleTracker) beginOp() bool {
	it.mu.Lock()
	if it.closed {
		it.mu.Unlock()
		return false
	}
	it.active++
	it.mu.Unlock()
	return true
}

func (it *idleTracker) endOp() {
	it.mu.Lock()
	if it.active > 0 {
		it.active--
	}
	it.mu.Unlock()
}

func (it *idleTracker) tryClose() bool {
	it.mu.Lock()
	idle := !it.closed && it.active == 0
	if idle {
		it.closed = true
	}
	it.mu.Unlock()
	return idle
}

func (it *idleTracker) stop() {
	it.mu.Lock()
	it.closed = true
	it.mu.Unlock()
}

func serveStream(ctx context.Context, conn net.Conn, t *fsTarget, onIdle func(*idleTracker) func()) error {
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	br := bufio.NewReaderSize(conn, 64<<10)

	idle := &idleTracker{onClose: func() { _ = conn.Close() }}
	defer idle.stop()
	if onIdle != nil {
		defer onIdle(idle)()
	}

	replyCh := make(chan fsOutFrame, fsMaxInFlight)
	writerDone := make(chan struct{})
	go func() {
		defer close(writerDone)
		dw := &sys.DeadlineWriter{W: conn, IODeadline: sys.IODeadline{Set: conn.SetWriteDeadline, Timeout: fsIOTimeout}}
		bw := bufio.NewWriterSize(dw, 64<<10)
		for rf := range replyCh {
			written, err := writeFSBatch(bw, nil, rf, replyCh, nil)
			for range written {
				idle.endOp()
			}
			if err != nil {
				_ = conn.Close()
				for range replyCh {
					idle.endOp()
				}
				return
			}
			if len(replyCh) == 0 {
				dw.Clear()
			}
		}
	}()

	var wg sync.WaitGroup
	defer func() {
		wg.Wait()
		t.createdWrites.close()
		close(replyCh)
		<-writerDone
	}()
	sem := make(chan struct{}, fsMaxInFlight)
	for {
		op, tag, payload, err := readFSFrame(br)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if !idle.beginOp() {
			return nil
		}
		sem <- struct{}{}
		wg.Add(1)
		go func(reqOp byte, tag uint32, reqPayload []byte) {
			defer func() {
				<-sem
				wg.Done()
			}()
			resp, err := t.handle(reqOp, reqPayload)
			if err != nil {
				replyCh <- fsOutFrame{op: fsOpError, tag: tag, payload: fsErrorMsg(err)}
				return
			}
			replyCh <- fsOutFrame{op: reqOp, tag: tag, payload: resp}
		}(op, tag, payload)
	}
}
