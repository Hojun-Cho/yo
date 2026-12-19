package fs

import (
	"archive/tar"
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

const (
	tarFlagMode          uint8 = 1 << 0
	tarFlagSkipUnchanged uint8 = 1 << 1
	tarFlagHaveManifest  uint8 = 1 << 2
	tarFlagRawFile       uint8 = 1 << 3

	manifestRecursive uint8 = 1 << 0
	manifestInto      uint8 = 1 << 1

	manifestRespTruncated uint8 = 1 << 0
)

const (
	maxTarSkipManifestEntries = 65536
	maxCPManifestBytes        = 512 << 10
	tarCopyBufSize            = 128 << 10
)

type tarSkipManifest struct {
	msg       fsMsg
	count     int
	truncated bool
}

func (m *tarSkipManifest) Add(name string, size, mtime int64) bool {
	if name == "" || len(name) > 0xffff || size < 0 || mtime == 0 {
		return true
	}
	if m.count >= maxTarSkipManifestEntries {
		m.truncated = true
		return false
	}
	need := 2 + len(name) + 16
	baseLen := len(m.msg)
	if baseLen == 0 {
		baseLen = 4
	}
	if baseLen+need > maxCPManifestBytes {
		m.truncated = true
		return false
	}
	if len(m.msg) == 0 {
		m.msg = make(fsMsg, 4, 256)
	}
	m.msg = m.msg.str(name).u64(uint64(size)).u64(uint64(mtime))
	m.count++
	return true
}

func (m *tarSkipManifest) Bytes() ([]byte, bool) {
	if m.count == 0 {
		return nil, m.truncated
	}
	binary.BigEndian.PutUint32(m.msg[:4], uint32(m.count))
	return m.msg, m.truncated
}

type tarSkipMeta struct {
	Size  int64
	Mtime int64
}

func (m tarSkipMeta) match(size int64, mtime time.Time) bool {
	return m.Mtime != 0 && tarSameFile(size, mtime, m.Size, time.Unix(m.Mtime, 0))
}

func tarSkipFunc(skipMap map[string]tarSkipMeta) func(string, int64, time.Time) bool {
	if len(skipMap) == 0 {
		return nil
	}
	return func(name string, size int64, mtime time.Time) bool {
		ent, ok := skipMap[name]
		return ok && ent.match(size, mtime)
	}
}

func parseTarSkipManifest(d *fsDec, build bool) (map[string]tarSkipMeta, error) {
	count := d.u32()
	if d.err != nil {
		return nil, fsErrf(fsErrInval, "malformed skip manifest")
	}
	if count > maxTarSkipManifestEntries || uint64(count) > uint64(len(d.b))/18 {
		return nil, fsErrf(fsErrInval, "skip manifest too large")
	}
	var out map[string]tarSkipMeta
	if build {
		out = make(map[string]tarSkipMeta, count)
	}
	for range count {
		nameBytes := d.take(int(d.u16()))
		size := int64(d.u64())
		mtime := int64(d.u64())
		if d.err != nil || len(nameBytes) == 0 || size < 0 || mtime == 0 {
			return nil, fsErrf(fsErrInval, "malformed skip manifest")
		}
		if build {
			out[string(nameBytes)] = tarSkipMeta{Size: size, Mtime: mtime}
		}
	}
	return out, nil
}

func parseRawTarSkipManifest(raw []byte, build bool) (map[string]tarSkipMeta, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	if len(raw) > maxCPManifestBytes {
		return nil, fsErrf(fsErrInval, "skip manifest exceeds limit")
	}
	d := fsDec{b: raw}
	m, err := parseTarSkipManifest(&d, build)
	if err != nil {
		return nil, err
	}
	if len(d.b) != 0 {
		return nil, fsErrf(fsErrInval, "trailing bytes in skip manifest")
	}
	return m, nil
}

func decodeTarSkipManifest(raw []byte) (map[string]tarSkipMeta, error) {
	return parseRawTarSkipManifest(raw, true)
}

func validateTarSkipManifest(raw []byte) error {
	_, err := parseRawTarSkipManifest(raw, false)
	return err
}

func (t *fsTarget) walkTarManifest(dir, prefix, hideBase string, recursive bool, m *tarSkipManifest) bool {
	f, ofi, err := t.open(dir, os.O_RDONLY, 0)
	if err != nil {
		return true
	}
	if !ofi.IsDir() {
		_ = f.Close()
		return true
	}
	names, err := readSortedDirNames(f)
	if err != nil {
		return true
	}
	for _, n := range names {
		childHide := ""
		if hideBase != "" {
			childHide = path.Join(hideBase, n)
			if hiddenPath(childHide) {
				continue
			}
		}
		child := filepath.Join(dir, n)
		cfi, err := t.lstat(child)
		if err != nil {
			continue
		}
		entryName := n
		if prefix != "" {
			entryName = prefix + "/" + n
		}
		if cfi.Mode().IsRegular() {
			if !m.Add(entryName, cfi.Size(), cfi.ModTime().Unix()) {
				return false
			}
		} else if recursive && cfi.IsDir() {
			if !t.walkTarManifest(child, entryName, childHide, true, m) {
				return false
			}
		}
	}
	return true
}

func (t *fsTarget) buildTarManifest(rootPath, rootName, defaultRoot, hideBase string, fi os.FileInfo, recursive, into bool) ([]byte, bool) {
	var m tarSkipManifest
	switch {
	case fi.Mode().IsRegular():
		if !into {
			m.Add(cmp.Or(rootName, defaultRoot), fi.Size(), fi.ModTime().Unix())
		}
	case fi.IsDir():
		if rootName != "" {
			childHide := ""
			if hideBase != "" {
				childHide = path.Join(hideBase, rootName)
				if hiddenPath(childHide) {
					break
				}
			}
			child := filepath.Join(rootPath, rootName)
			cfi, err := t.lstat(child)
			if err != nil {
				break
			}
			if cfi.Mode().IsRegular() {
				m.Add(rootName, cfi.Size(), cfi.ModTime().Unix())
			} else if cfi.IsDir() && recursive {
				t.walkTarManifest(child, rootName, childHide, true, &m)
			}
		} else if recursive {
			t.walkTarManifest(rootPath, defaultRoot, hideBase, true, &m)
		} else {
			t.walkTarManifest(rootPath, "", hideBase, false, &m)
		}
	}
	return m.Bytes()
}

func buildLocalTarSkipManifest(localPath, remotePath string, recursive, intoDir bool) ([]byte, bool) {
	wantTop := tarRootName(remotePath)
	if !recursive {
		dstPath := localPath
		if intoDir || strings.HasSuffix(localPath, "/") || strings.HasSuffix(localPath, string(filepath.Separator)) {
			dstPath = filepath.Join(localPath, wantTop)
		} else if fi, err := os.Stat(localPath); err == nil && fi.IsDir() {
			dstPath = filepath.Join(localPath, wantTop)
		}
		fi, err := os.Lstat(dstPath)
		if err != nil || !fi.Mode().IsRegular() {
			return nil, false
		}
		var m tarSkipManifest
		m.Add(wantTop, fi.Size(), fi.ModTime().Unix())
		return m.Bytes()
	}
	localRoot := localPath
	if intoDir {
		localRoot = filepath.Join(localPath, wantTop)
	}
	fi, err := os.Lstat(localRoot)
	if err != nil {
		return nil, false
	}
	t := fsTarget{local: true}
	return t.buildTarManifest(localRoot, "", wantTop, "", fi, true, false)
}

type tarOptions struct {
	SkipUnchanged bool
	SkipSend      func(name string, size int64, mtime time.Time) bool
}

func tarSameFile(sizeA int64, mtimeA time.Time, sizeB int64, mtimeB time.Time) bool {
	return sizeA == sizeB && !mtimeA.IsZero() && !mtimeB.IsZero() && mtimeA.Unix() == mtimeB.Unix()
}

func localTarRootName(rp string) string {
	if len(rp) == 3 && wirepath.IsWinDrivePath(rp) {
		return strings.ToLower(rp[:1])
	}
	name := filepath.Base(rp)
	if name == "/" || name == `\` || name == "." {
		return "root"
	}
	return name
}

func tarRootName(p string) string {
	if p == "~" || strings.HasPrefix(p, "~/") {
		clean := path.Clean("/" + strings.TrimPrefix(p, "~"))
		if clean == "/" {
			return "home"
		}
		return path.Base(clean)
	}
	if strings.HasPrefix(p, "/") {
		b := path.Base(path.Clean(p))
		if b == "/" || b == "." {
			return "root"
		}
		return b
	}
	clean := path.Clean("/" + p)
	if clean == "/" {
		return "home"
	}
	return path.Base(clean)
}

// Tar bulk streams append a zero-byte PAX sentinel record (YO.eof or YO.error)
// so receivers distinguish clean end-of-archive from a mid-stream sender error or drop.
func writeTarEOF(tw *tar.Writer) error {
	return tw.WriteHeader(&tar.Header{
		Name:       "yo-eof",
		Typeflag:   tar.TypeReg,
		Format:     tar.FormatPAX,
		PAXRecords: map[string]string{tarEOFKey: "1"},
	})
}

func writeTarError(tw *tar.Writer, err error) {
	_ = tw.WriteHeader(&tar.Header{
		Name:       "yo-error",
		Typeflag:   tar.TypeReg,
		Format:     tar.FormatPAX,
		PAXRecords: map[string]string{fsTarErrKey: err.Error()},
	})
}

type tarSrc struct {
	rp       string
	name     string
	hideBase string
	fi       os.FileInfo
}

func (t *fsTarget) writeTarBody(tw *tar.Writer, items []tarSrc, opts tarOptions) error {
	copyBuf := make([]byte, tarCopyBufSize)
	for _, it := range items {
		if err := t.tarEntry(tw, it.rp, it.name, it.fi, it.hideBase, copyBuf, opts); err != nil {
			return err
		}
	}
	return nil
}

func (t *fsTarget) writeTarEntries(w io.Writer, items []tarSrc, opts tarOptions) error {
	tw := tar.NewWriter(w)
	err := t.writeTarBody(tw, items, opts)
	if err != nil {
		writeTarError(tw, err)
	} else {
		err = writeTarEOF(tw)
	}
	if cerr := tw.Close(); err == nil {
		err = cerr
	}
	return err
}

type zeroReader struct{}

func (zeroReader) Read(p []byte) (int, error) {
	clear(p)
	return len(p), nil
}

func copyTarRegDataBuf(tw io.Writer, r io.Reader, size int64, rp string, buf []byte) error {
	n, err := io.CopyBuffer(tw, io.LimitReader(r, size), buf)
	if n < size {
		if _, perr := io.CopyBuffer(tw, io.LimitReader(zeroReader{}, size-n), buf); perr != nil && err == nil {
			err = perr
		}
		if err == nil {
			err = fmt.Errorf("%s: shrunk while reading (%d < %d)", rp, n, size)
		}
	}
	return err
}

func (t *fsTarget) tarEntry(tw *tar.Writer, rp, name string, fi os.FileInfo, hideBase string, copyBuf []byte, opts tarOptions) error {
	hdr := &tar.Header{Name: name, Mode: int64(fi.Mode().Perm()), ModTime: fi.ModTime().Truncate(time.Second)}
	switch {
	case fi.Mode().IsRegular():
		if opts.SkipSend != nil && opts.SkipSend(name, fi.Size(), fi.ModTime()) {
			return nil
		}
		f, ofi, err := t.open(rp, os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		defer f.Close()
		if !ofi.Mode().IsRegular() {
			return fsErrf(fsErrIsDir, "%s: is a directory", rp)
		}
		if opts.SkipSend != nil && opts.SkipSend(name, ofi.Size(), ofi.ModTime()) {
			return nil
		}
		hdr.Typeflag = tar.TypeReg
		hdr.Size = ofi.Size()
		hdr.Mode = int64(ofi.Mode().Perm())
		hdr.ModTime = ofi.ModTime().Truncate(time.Second)
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		return copyTarRegDataBuf(tw, f, hdr.Size, rp, copyBuf)
	case fi.Mode()&os.ModeSymlink != 0:
		target, err := t.readlink(rp)
		if err != nil {
			return err
		}
		hdr.Typeflag = tar.TypeSymlink
		hdr.Linkname = target
		return tw.WriteHeader(hdr)
	case fi.IsDir():
		hdr.Typeflag = tar.TypeDir
		hdr.Name = name + "/"
		if err := tw.WriteHeader(hdr); err != nil {
			return err
		}
		f, _, err := t.open(rp, os.O_RDONLY, 0)
		if err != nil {
			return err
		}
		names, err := readSortedDirNames(f)
		if err != nil {
			return err
		}
		for _, n := range names {
			childHide := ""
			if hideBase != "" {
				childHide = path.Join(hideBase, n)
				if hiddenPath(childHide) {
					continue
				}
			}
			child := filepath.Join(rp, n)
			cfi, err := t.lstat(child)
			if err != nil {
				if c := fsErrCode(err); c == fsErrNoEnt || c == fsErrPerm {
					continue
				}
				return err
			}
			if m := cfi.Mode(); !m.IsRegular() && !m.IsDir() && m&os.ModeSymlink == 0 {
				continue
			}
			if err := t.tarEntry(tw, child, name+"/"+n, cfi, childHide, copyBuf, opts); err != nil {
				return err
			}
		}
	}
	return nil
}

func (t *fsTarget) tarDest(rd string, into bool) (base string, strip bool, err error) {
	fi, err := t.stat(rd)
	switch {
	case err == nil && fi.IsDir():
		return rd, false, nil
	case into && errors.Is(err, os.ErrNotExist):
		return rd, false, t.mkdirAll(rd, 0o755)
	case into && err == nil:
		return "", false, fsErrf(fsErrNotDir, "not a directory")
	case err == nil || errors.Is(err, os.ErrNotExist):
		return rd, true, t.mkdirAll(filepath.Dir(rd), 0o755)
	default:
		return "", false, err
	}
}

func cleanTarEntryName(raw string, isWin bool) (string, error) {
	name := path.Clean(raw)
	if path.IsAbs(name) || name == ".." || strings.HasPrefix(name, "../") || (isWin && strings.ContainsAny(raw, `\:`)) {
		return "", fsErrf(fsErrInval, "unsafe archive entry %q", raw)
	}
	if isWin && name != "." {
		if err := wirepath.ValidateWinPathSegs(raw, name); err != nil {
			return "", err
		}
	}
	return name, nil
}

type tarDirFix struct {
	rp    string
	mode  os.FileMode
	mtime time.Time
}

type tarLinkFix struct {
	dst    string
	target string
}

type pendingCommit struct {
	root *os.Root
	tmp  string
	dst  string
}

func removeRootTemp(root *os.Root, p string) {
	if runtime.GOOS == "windows" {
		_ = root.Chmod(p, 0o600)
	}
	_ = root.Remove(p)
}

func (p *pendingCommit) discard() {
	if p.root != nil && p.tmp != "" {
		removeRootTemp(p.root, p.tmp)
		*p = pendingCommit{}
	}
}

func (p *pendingCommit) commit() error {
	if p.root == nil || p.tmp == "" {
		return nil
	}
	cur := *p
	*p = pendingCommit{}
	if runtime.GOOS == "windows" {
		if fi, err := cur.root.Lstat(cur.dst); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			_ = cur.root.Remove(cur.dst)
		}
	}
	if err := renameReplaceRoot(cur.root, cur.tmp, cur.dst); err != nil {
		removeRootTemp(cur.root, cur.tmp)
		return err
	}
	return nil
}

type tarExtractor struct {
	parent      *fsTarget
	root        *os.Root
	dirs        []tarDirFix
	links       []tarLinkFix
	createdDirs map[string]struct{}
	pending     pendingCommit
	leafWritten bool
}

func (ex *tarExtractor) openRoot(dir string) (*os.Root, error) {
	if ex.root != nil {
		return ex.root, nil
	}
	if err := ex.parent.mkdirAll(dir, 0o755); err != nil {
		return nil, err
	}
	if err := ex.parent.checkExistingDir(dir); err != nil {
		return nil, err
	}
	r, err := os.OpenRoot(dir)
	if err != nil {
		return nil, err
	}
	ex.root = r
	return r, nil
}

func (ex *tarExtractor) ensureDir(dir string, perm os.FileMode) error {
	if dir == "." || dir == "" {
		return nil
	}
	if _, ok := ex.createdDirs[dir]; ok {
		return nil
	}
	cur := ""
	for seg := range strings.SplitSeq(dir, "/") {
		if seg == "" || seg == "." {
			continue
		}
		if cur == "" {
			cur = seg
		} else {
			cur += "/" + seg
		}
		if _, ok := ex.createdDirs[cur]; ok {
			continue
		}
		fi, err := ex.root.Lstat(cur)
		switch {
		case err == nil:
			if !fi.IsDir() {
				return fsErrf(fsErrNotDir, "%s: not a directory", cur)
			}
		case errors.Is(err, os.ErrNotExist):
			if err := ex.root.Mkdir(cur, perm); err != nil {
				return err
			}
		default:
			return err
		}
		ex.createdDirs[cur] = struct{}{}
	}
	return nil
}

func (ex *tarExtractor) cleanup() {
	ex.pending.discard()
	if ex.root != nil {
		_ = ex.root.Close()
		ex.root = nil
	}
}

func (ex *tarExtractor) dropLink(rp string, dropDescendants bool) {
	if len(ex.links) == 0 {
		return
	}
	prefix := rp + "/"
	ex.links = slices.DeleteFunc(ex.links, func(l tarLinkFix) bool {
		return l.dst == rp || strings.HasPrefix(rp, l.dst+"/") || (dropDescendants && strings.HasPrefix(l.dst, prefix))
	})
}

func (ex *tarExtractor) flush() error {
	if err := ex.pending.commit(); err != nil {
		return err
	}
	if ex.root != nil {
		for _, l := range ex.links {
			target := l.target
			if runtime.GOOS == "windows" {
				if strings.HasPrefix(target, "/") {
					if winTarget, err := wirepath.WinWireToOS(target); err == nil && winTarget != "/" {
						target = winTarget
					}
				} else if filepath.VolumeName(target) == "" {
					target = strings.ReplaceAll(target, "/", `\`)
				}
			}
			tmp, err := stageRootSymlink(ex.root, target, l.dst)
			if err != nil {
				return err
			}
			pc := pendingCommit{root: ex.root, tmp: tmp, dst: l.dst}
			if err := pc.commit(); err != nil {
				return err
			}
		}
		slices.SortStableFunc(ex.dirs, func(a, b tarDirFix) int {
			da, db := strings.Count(a.rp, "/"), strings.Count(b.rp, "/")
			if a.rp == "." {
				da = -1
			}
			if b.rp == "." {
				db = -1
			}
			return cmp.Compare(db, da)
		})
		for _, d := range ex.dirs {
			if !d.mtime.IsZero() {
				if err := ex.root.Chtimes(d.rp, d.mtime, d.mtime); err != nil {
					return err
				}
			}
			if err := ex.root.Chmod(d.rp, d.mode); err != nil {
				return err
			}
		}
	}
	return nil
}

func drainAfterTarEOF(tr *tar.Reader) error {
	for {
		hdr, err := tr.Next()
		if errors.Is(err, io.EOF) {
			return nil
		}
		if err != nil {
			return err
		}
		if terr := tarError(hdr); terr != nil {
			return terr
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		return fsErrf(fsErrInval, "unexpected trailing tar entry after EOF marker")
	}
}

func nextTarHeader(tr *tar.Reader) (hdr *tar.Header, eofMarker bool, err error) {
	for {
		hdr, err = tr.Next()
		if err != nil {
			return nil, false, err
		}
		if terr := tarError(hdr); terr != nil {
			return nil, false, terr
		}
		if isTarEOF(hdr) {
			if err := drainAfterTarEOF(tr); err != nil {
				return nil, false, err
			}
			return nil, true, nil
		}
		if hdr.Typeflag == tar.TypeXGlobalHeader {
			continue
		}
		return hdr, false, nil
	}
}

var errTarEmptyEOF = errors.New("empty tar stream from peer")

type tarExtractMode uint8

const (
	tarExtractMultiRoot tarExtractMode = iota
	tarExtractIntoDir
	tarExtractRename
	tarExtractSingleIntoDir
	tarExtractSingleRename
)

func (m tarExtractMode) strip() bool {
	return m == tarExtractRename || m == tarExtractSingleRename
}

func (m tarExtractMode) singleFile() bool {
	return m == tarExtractSingleIntoDir || m == tarExtractSingleRename
}

func (t *fsTarget) extractTar(r io.Reader, base string, mode tarExtractMode, wantTop string, opts tarOptions) error {
	copyBuf := make([]byte, tarCopyBufSize)
	strip := mode.strip()
	singleFile := mode.singleFile()
	ex := &tarExtractor{
		parent:      t,
		createdDirs: make(map[string]struct{}),
	}
	defer ex.cleanup()

	multiRoot := mode == tarExtractMultiRoot
	sawEOF := false
	seenTop := ""
	tr := tar.NewReader(r)
	for {
		hdr, eofMarker, err := nextTarHeader(tr)
		if eofMarker {
			sawEOF = true
			break
		}
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return err
		}
		name, err := cleanTarEntryName(hdr.Name, runtime.GOOS == "windows")
		if err != nil {
			return err
		}
		if name == "." {
			continue
		}
		top, rel, hasSlash := strings.Cut(name, "/")
		if singleFile {
			if hdr.Typeflag == tar.TypeDir {
				return fsErrf(fsErrIsDir, "remote path is a directory (use -r)")
			}
			if hasSlash || hdr.Typeflag != tar.TypeReg {
				return fsErrf(fsErrInval, "unexpected tar entry %q (type %c)", hdr.Name, hdr.Typeflag)
			}
		}
		if wantTop != "" && top != wantTop {
			return fsErrf(fsErrInval, "unexpected archive root %q (want %q)", top, wantTop)
		}
		if seenTop == "" {
			seenTop = top
			if !strip && !t.local && t.isHiddenFullPath(filepath.Join(base, top)) {
				return fsErrf(fsErrNoEnt, "%s: no such file or directory", top)
			}
		} else if top != seenTop {
			if !multiRoot {
				return fsErrf(fsErrInval, "multiple archive roots (%q and %q)", seenTop, top)
			}
			ex.leafWritten = false
			seenTop = top
			if !t.local && t.isHiddenFullPath(filepath.Join(base, top)) {
				return fsErrf(fsErrNoEnt, "%s: no such file or directory", top)
			}
		}
		if ex.leafWritten {
			return fsErrf(fsErrInval, "unexpected entry %q after single-file root", hdr.Name)
		}
		if err := ex.pending.commit(); err != nil {
			return err
		}
		switch hdr.Typeflag {
		case tar.TypeDir, tar.TypeReg, tar.TypeSymlink:
		default:
			return fsErrf(fsErrNotSup, "unsupported tar entry type %q for %q", hdr.Typeflag, hdr.Name)
		}

		perm := os.FileMode(hdr.Mode) & 0o777
		var dstPath string
		isLeafRoot := !hasSlash && hdr.Typeflag != tar.TypeDir
		if isLeafRoot {
			ex.leafWritten = true
		}
		if strip {
			if isLeafRoot {
				if ex.root != nil {
					return fsErrf(fsErrInval, "unexpected archive root entry %q", hdr.Name)
				}
				if _, err := ex.openRoot(filepath.Dir(base)); err != nil {
					return err
				}
				dstPath = filepath.Base(base)
			} else {
				if _, err := ex.openRoot(base); err != nil {
					return err
				}
				dstPath = cmp.Or(rel, ".")
			}
		} else {
			if _, err := ex.openRoot(base); err != nil {
				return err
			}
			dstPath = name
		}
		if dstPath != "." {
			if dir := path.Dir(dstPath); dir != "." {
				if err := ex.ensureDir(dir, 0o755); err != nil {
					return err
				}
			}
		}

		switch hdr.Typeflag {
		case tar.TypeDir:
			ex.dropLink(dstPath, false)
			if perm == 0 {
				perm = 0o755
			}
			if dstPath != "." {
				if err := ex.ensureDir(dstPath, 0o700|perm); err != nil {
					return err
				}
			}
			ex.dirs = append(ex.dirs, tarDirFix{rp: dstPath, mode: perm, mtime: hdr.ModTime})
		case tar.TypeReg:
			ex.dropLink(dstPath, true)
			preserveMode := singleFile || (strip && isLeafRoot)
			if opts.SkipUnchanged || preserveMode {
				if fi, lerr := ex.root.Lstat(dstPath); lerr == nil && fi.Mode().IsRegular() {
					if opts.SkipUnchanged && tarSameFile(fi.Size(), fi.ModTime(), hdr.Size, hdr.ModTime) {
						continue
					}
					if preserveMode {
						perm = fi.Mode().Perm()
					}
				}
			}
			if perm == 0 {
				perm = 0o644
			}
			tmp, err := stageRootFile(ex.root, dstPath, tr, perm, hdr.ModTime, copyBuf)
			if err != nil {
				return err
			}
			ex.pending = pendingCommit{root: ex.root, tmp: tmp, dst: dstPath}
		case tar.TypeSymlink:
			if hdr.Linkname == "" {
				return fsErrf(fsErrInval, "empty symlink target for %q", hdr.Name)
			}
			ex.dropLink(dstPath, true)
			ex.links = append(ex.links, tarLinkFix{dst: dstPath, target: hdr.Linkname})
		}
	}
	if !sawEOF {
		return io.ErrUnexpectedEOF
	}
	if seenTop == "" && singleFile && !opts.SkipUnchanged {
		return errTarEmptyEOF
	}
	return ex.flush()
}

func stageRootFile(root *os.Root, rp string, r io.Reader, perm os.FileMode, mtime time.Time, copyBuf []byte) (string, error) {
	tmp := path.Join(path.Dir(rp), ".yo-cp."+sys.RandHex())
	f, err := root.OpenFile(tmp, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return "", err
	}
	cleanup := true
	defer func() {
		if cleanup {
			removeRootTemp(root, tmp)
		}
	}()
	if _, err := io.CopyBuffer(f, r, copyBuf); err != nil {
		_ = f.Close()
		return "", err
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	if !mtime.IsZero() {
		if err := root.Chtimes(tmp, mtime, mtime); err != nil {
			return "", err
		}
	}
	if err := root.Chmod(tmp, perm); err != nil {
		return "", err
	}
	cleanup = false
	return tmp, nil
}

func stageRootSymlink(root *os.Root, target, rp string) (string, error) {
	tmp := path.Join(path.Dir(rp), ".yo-cp."+sys.RandHex())
	if err := root.Symlink(target, tmp); err != nil {
		return "", err
	}
	return tmp, nil
}

func writeLocalTar(w io.Writer, srcs []string, recursive bool, opts tarOptions) error {
	if len(srcs) == 0 {
		return errors.New("empty tar source list")
	}
	s := fsTarget{local: true}
	items := make([]tarSrc, 0, len(srcs))
	seen := make(map[string]struct{}, len(srcs))
	for _, src := range srcs {
		rp, err := s.resolve(src)
		if err != nil {
			return err
		}
		var fi os.FileInfo
		if recursive {
			fi, err = s.lstat(rp)
		} else {
			fi, err = s.stat(rp)
		}
		if err != nil {
			return err
		}
		switch m := fi.Mode(); {
		case !recursive && m.IsDir():
			return fmt.Errorf("%s: is a directory (use -r)", src)
		case !m.IsRegular() && !m.IsDir() && m&os.ModeSymlink == 0:
			return fmt.Errorf("%s: not a regular file", src)
		}
		name := localTarRootName(rp)
		if _, dup := seen[name]; dup {
			return fmt.Errorf("duplicate source name %q", name)
		}
		seen[name] = struct{}{}
		items = append(items, tarSrc{rp: rp, name: name, fi: fi})
	}
	return s.writeTarEntries(w, items, opts)
}

func extractLocalTar(r io.Reader, dst string, intoDir, singleFile bool, wantTop string, opts tarOptions) error {
	s := fsTarget{local: true}
	rd, err := s.resolve(dst)
	if err != nil {
		return err
	}
	base, strip, err := s.tarDest(rd, intoDir)
	if err != nil {
		return err
	}
	mode := tarExtractIntoDir
	switch {
	case singleFile && strip:
		mode = tarExtractSingleRename
	case singleFile:
		mode = tarExtractSingleIntoDir
	case strip:
		mode = tarExtractRename
	}
	return s.extractTar(r, base, mode, wantTop, opts)
}

func extractSingleTarToWriter(r io.Reader, w io.Writer, remotePath string) error {
	tr := tar.NewReader(r)
	hdr, eofMarker, err := nextTarHeader(tr)
	if eofMarker {
		return errTarEmptyEOF
	}
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	if err != nil {
		return err
	}
	if hdr.Typeflag == tar.TypeDir {
		return fmt.Errorf("remote path %s is a directory (use -r)", remotePath)
	}
	if hdr.Typeflag != tar.TypeReg {
		return fmt.Errorf("unexpected tar entry %q (type %c)", hdr.Name, hdr.Typeflag)
	}
	copyBuf := make([]byte, tarCopyBufSize)
	if _, err := io.CopyBuffer(w, tr, copyBuf); err != nil {
		return err
	}
	hdr, eofMarker, err = nextTarHeader(tr)
	if eofMarker {
		return nil
	}
	if errors.Is(err, io.EOF) {
		return io.ErrUnexpectedEOF
	}
	if err != nil {
		return err
	}
	return fsErrf(fsErrInval, "unexpected trailing tar entry %q", hdr.Name)
}

func tarError(hdr *tar.Header) error {
	if msg, ok := hdr.PAXRecords[fsTarErrKey]; ok {
		return errors.New(msg)
	}
	return nil
}

func isTarEOF(hdr *tar.Header) bool {
	return hdr.PAXRecords[tarEOFKey] == "1"
}
