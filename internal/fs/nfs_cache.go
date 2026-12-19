//go:build !windows

package fs

import (
	"bytes"
	"cmp"
	"context"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Hojun-Cho/yo/internal/sys"
)

const (
	nfsMaxSpecHandles      = 131072
	nfsMaxLiveHandles      = 262144
	nfsMaxHandleID         = uint64(1) << 62
	nfsMaxHandlesFileBytes = 4 << 20
	nfsHandlesFile         = "nfs-handles"
	nfsAccessCacheTTL      = 3 * time.Second
	nfsMaxCachedDirs       = 512
	nfsMaxCachedDirEntries = 262144
)

type nfsKey struct {
	peer string
	path string
}

type nfsKind uint8

const (
	nfsKindRoot nfsKind = iota + 1
	nfsKindPeerRoot
	nfsKindNeverIndex
	nfsKindRemote
)

func nfsKindOf(k nfsKey) nfsKind {
	switch {
	case k.peer == "" && k.path == "/":
		return nfsKindRoot
	case runtime.GOOS == "darwin" && k.path == "/"+nfsNeverIndex:
		return nfsKindNeverIndex
	case k.path == "/":
		return nfsKindPeerRoot
	default:
		return nfsKindRemote
	}
}

// nfsNodeTier separates handle lifetimes: pinned roots never evict; spec
// handles minted by READDIRPLUS evict separately from live handles so large
// directory scans cannot push active filehandles out to ESTALE.
type nfsNodeTier uint8

const (
	nodePinned nfsNodeTier = iota
	nodeSpec
	nodeLive
)

type nfsNode struct {
	elem        *lruElem[*nfsNode]
	tier        nfsNodeTier
	key         nfsKey
	mapPath     string
	id          uint64
	fid         uint64
	fileType    uint8
	dirGen      uint64
	cookies     map[string]uint64
	nextCook    uint64
	accessMode  uint32
	accessOwner uint8
	accessAt    time.Time
	accessGen   uint64
}

func (n *nfsNode) mapKey() nfsKey      { return nfsKey{peer: n.key.peer, path: n.mapPath} }
func (n *nfsNode) fileID() uint64      { return n.fid }
func (n *nfsNode) isKnownNonDir() bool { return n.fileType != 0 && n.fileType != fsTypeDir }

func nfsFileID(k nfsKey) uint64 {
	if k.peer == "" && (k.path == "" || k.path == "/") {
		return 1
	}
	h := fnv.New64a()
	_, _ = h.Write([]byte(k.peer))
	_, _ = h.Write([]byte{0})
	_, _ = h.Write([]byte(k.path))
	id := h.Sum64()
	if id <= 1 {
		id += 2
	}
	return id
}

func pathUnder(p, root string) bool {
	return root == "/" || p == root || strings.HasPrefix(p, strings.TrimSuffix(root, "/")+"/")
}

func rewriteRenamedWirePath(p, from, to, fallback string, win bool) string {
	if from == "/" {
		if p == "/" {
			return to
		}
		if strings.HasPrefix(p, "/") {
			return path.Join(to, strings.TrimPrefix(p, "/"))
		}
		return fallback
	}
	if !strings.HasPrefix(p, "/") || !strings.HasPrefix(from, "/") {
		return fallback
	}
	targetSlashes := strings.Count(from, "/") + 1
	cut := -1
	seen := 0
	for i := range len(p) {
		if p[i] == '/' {
			seen++
			if seen == targetSlashes {
				cut = i
				break
			}
		}
	}
	if cut < 0 {
		if seen == targetSlashes-1 {
			cut = len(p)
		} else {
			return fallback
		}
	}
	head := p[:cut]
	if head == from || (win && strings.EqualFold(head, from)) {
		if cut == len(p) {
			return to
		}
		return to + p[cut:]
	}
	return fallback
}

type nfsDirEnt struct {
	fsDirEntry
	cookie uint64
}

type nfsDirSnap struct {
	ents          []nfsDirEnt
	at            time.Time
	gen           uint64
	fetchGen      uint64
	dirAttr       fsAttr
	hasFinderMeta bool
}

type nfsDirEntry struct {
	elem *lruElem[*nfsDirEntry]
	id   uint64
	snap nfsDirSnap
}

type dirFlight struct {
	done           chan struct{}
	snap           nfsDirSnap
	st             uint32
	leaderCanceled bool
}

type nfsDirCache struct {
	cur       map[uint64]*nfsDirEntry
	lru       lruList[*nfsDirEntry]
	totalEnts int
	flights   map[uint64]*dirFlight
}

func newNFSDirCache() nfsDirCache {
	return nfsDirCache{
		cur:     map[uint64]*nfsDirEntry{},
		flights: map[uint64]*dirFlight{},
	}
}

func (dc *nfsDirCache) clear() {
	clear(dc.cur)
	dc.lru.clear()
	dc.totalEnts = 0
	clear(dc.flights)
}

func (dc *nfsDirCache) dropCur(id uint64) {
	if e, ok := dc.cur[id]; ok {
		dc.lru.remove(e.elem)
		e.elem = nil
		dc.totalEnts -= len(e.snap.ents)
		delete(dc.cur, id)
	}
}

func (dc *nfsDirCache) drop(id uint64) {
	dc.dropCur(id)
	delete(dc.flights, id)
}

func (dc *nfsDirCache) get(id uint64) (nfsDirSnap, bool) {
	e := dc.cur[id]
	if e == nil {
		return nfsDirSnap{}, false
	}
	dc.lru.moveToFront(e.elem)
	return e.snap, true
}

func (dc *nfsDirCache) put(id uint64, snap nfsDirSnap) {
	dc.dropCur(id)
	for dc.lru.tail != nil && (len(dc.cur) >= nfsMaxCachedDirs || dc.totalEnts+len(snap.ents) > nfsMaxCachedDirEntries) {
		dc.dropCur(dc.lru.tail.val.id)
	}
	e := &nfsDirEntry{id: id, snap: snap}
	e.elem = dc.lru.pushFront(e)
	dc.cur[id] = e
	dc.totalEnts += len(snap.ents)
}

func (s *nfsServer) isWinPeer(peer string) bool {
	if peer == "" || s.ft.b == nil {
		return false
	}
	osName, ok := s.ft.b.PeerOS(peer)
	return ok && osName == "windows"
}

func normKey(k nfsKey, win bool) nfsKey {
	if win && k.peer != "" {
		k.path = strings.ToLower(k.path)
	}
	return k
}

func (s *nfsServer) touchLiveLocked(n *nfsNode) {
	switch n.tier {
	case nodePinned:
		return
	case nodeSpec:
		s.specNodes.remove(n.elem)
		n.tier = nodeLive
		n.elem = s.liveNodes.pushFront(n)
		for s.liveNodes.n > nfsMaxLiveHandles {
			s.dropNode(s.liveNodes.tail.val)
		}
	case nodeLive:
		s.liveNodes.moveToFront(n.elem)
	}
}

func (s *nfsServer) node(fh []byte) (nfsKey, uint64, uint64, uint32) {
	if len(fh) != 16 {
		return nfsKey{}, 0, 0, nfs3ErrBadHandle
	}
	id := binary.BigEndian.Uint64(fh[8:])
	if id != 1 && [8]byte(fh[:8]) != s.boot {
		return nfsKey{}, 0, 0, nfs3ErrStale
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	n := s.byID[id]
	if n == nil {
		return nfsKey{}, 0, 0, nfs3ErrStale
	}
	s.touchLiveLocked(n)
	return n.key, id, n.fileID(), nfs3OK
}

func (s *nfsServer) handleFor(k nfsKey) uint64 {
	win := s.isWinPeer(k.peer)
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.handleForLocked(k, win)
}

func (s *nfsServer) newNodeLocked(k, mk nfsKey, tier nfsNodeTier) *nfsNode {
	n := &nfsNode{key: k, mapPath: mk.path, id: s.nextID, fid: nfsFileID(mk), tier: tier}
	s.nextID++
	s.byID[n.id] = n
	s.byKey[mk] = n
	switch tier {
	case nodeLive:
		n.elem = s.liveNodes.pushFront(n)
		for s.liveNodes.n > nfsMaxLiveHandles {
			s.dropNode(s.liveNodes.tail.val)
		}
	case nodeSpec:
		n.elem = s.specNodes.pushFront(n)
		for s.specNodes.n > nfsMaxSpecHandles {
			s.dropNode(s.specNodes.tail.val)
		}
	}
	return n
}

func (s *nfsServer) handleForLocked(k nfsKey, win bool) uint64 {
	mk := normKey(k, win)
	if n := s.byKey[mk]; n != nil {
		s.touchLiveLocked(n)
		return n.id
	}
	tier := nodeLive
	if kind := nfsKindOf(k); kind == nfsKindRoot || kind == nfsKindPeerRoot {
		tier = nodePinned
	}
	return s.newNodeLocked(k, mk, tier).id
}

func (s *nfsServer) handleForSpecLocked(k nfsKey, win bool) uint64 {
	mk := normKey(k, win)
	if n := s.byKey[mk]; n != nil {
		if n.tier == nodeSpec {
			s.specNodes.moveToFront(n.elem)
		}
		return n.id
	}
	tier := nodeSpec
	if kind := nfsKindOf(k); kind == nfsKindRoot || kind == nfsKindPeerRoot {
		tier = nodePinned
	}
	return s.newNodeLocked(k, mk, tier).id
}

func (s *nfsServer) curMutGen() uint64 {
	s.mu.Lock()
	gen := s.mutGen
	s.mu.Unlock()
	return gen
}

func (s *nfsServer) noteAccessLocked(n *nfsNode, fa fsAttr, at time.Time, gen uint64) {
	if fa.Type != 0 {
		n.fileType = fa.Type
	}
	if gen != s.mutGen || fa.Type == 0 {
		return
	}
	if n.accessGen == gen && at.Before(n.accessAt) {
		return
	}
	n.accessMode = fa.mode
	n.accessOwner = fa.ownerClass
	n.accessAt = at
	n.accessGen = gen
}

func (s *nfsServer) recordAccess(id uint64, fa fsAttr, at time.Time, gen uint64) {
	if id == 0 {
		return
	}
	s.mu.Lock()
	if n := s.byID[id]; n != nil {
		s.noteAccessLocked(n, fa, at, gen)
	}
	s.mu.Unlock()
}

func (s *nfsServer) handleForAttr(k nfsKey, fa fsAttr, at time.Time, gen uint64) (id, fid uint64) {
	win := s.isWinPeer(k.peer)
	s.mu.Lock()
	id = s.handleForLocked(k, win)
	n := s.byID[id]
	s.noteAccessLocked(n, fa, at, gen)
	fid = n.fileID()
	s.mu.Unlock()
	return id, fid
}

func (s *nfsServer) dropNode(n *nfsNode) {
	if n == nil || n.tier == nodePinned {
		return
	}
	if n.elem != nil {
		switch n.tier {
		case nodeSpec:
			s.specNodes.remove(n.elem)
		case nodeLive:
			s.liveNodes.remove(n.elem)
		}
		n.elem = nil
	}
	delete(s.byID, n.id)
	delete(s.byKey, n.mapKey())
	s.dc.drop(n.id)
}

func (s *nfsServer) collectSubtree(root nfsKey) []*nfsNode {
	var out []*nfsNode
	if root.peer == "" && root.path == "/" {
		for _, n := range s.byKey {
			out = append(out, n)
		}
		return out
	}
	for mk, n := range s.byKey {
		if mk.peer == root.peer && pathUnder(mk.path, root.path) {
			out = append(out, n)
		}
	}
	return out
}

func (s *nfsServer) forgetLocked(peer, p string, win bool) {
	root := normKey(nfsKey{peer: peer, path: path.Clean("/" + p)}, win)
	for _, n := range s.collectSubtree(root) {
		s.dropNode(n)
	}
}

func (s *nfsServer) renameKeys(peer, from, to string, win bool) {
	fromKey := nfsKey{peer: peer, path: from}
	toKey := nfsKey{peer: peer, path: to}
	fromMK := normKey(fromKey, win)
	toMK := normKey(toKey, win)
	fromNode := s.byKey[fromMK]
	fromIsNonDir := fromNode != nil && fromNode.isKnownNonDir()
	if fromMK == toMK {
		if fromIsNonDir {
			fromNode.key.path = to
			return
		}
		for _, n := range s.collectSubtree(fromMK) {
			n.key.path = rewriteRenamedWirePath(n.key.path, from, to, n.mapPath, win)
		}
		return
	}
	if fromIsNonDir {
		toNode := s.byKey[toMK]
		if toNode == nil || toNode.isKnownNonDir() {
			s.dropNode(toNode)
			delete(s.byKey, fromMK)
			fromNode.mapPath = toMK.path
			fromNode.key.path = to
			s.byKey[toMK] = fromNode
			return
		}
	}
	moved := s.collectSubtree(fromMK)
	for _, n := range s.collectSubtree(toMK) {
		if !pathUnder(n.mapKey().path, fromMK.path) {
			s.dropNode(n)
		}
	}
	for _, n := range moved {
		delete(s.byKey, n.mapKey())
	}
	for _, n := range moved {
		mk := n.mapKey()
		mk.path = toMK.path + strings.TrimPrefix(mk.path, fromMK.path)
		n.mapPath = mk.path
		n.key.path = rewriteRenamedWirePath(n.key.path, from, to, mk.path, win)
		s.byKey[mk] = n
	}
}

func (s *nfsServer) flushCaches(reclaim bool) {
	s.mu.Lock()
	if !s.closed {
		s.dc.clear()
		if reclaim {
			for _, n := range s.byID {
				if n.cookies != nil {
					n.cookies = nil
					n.nextCook = 0
					n.dirGen++
				}
			}
		}
		s.mutGen++
	}
	s.mu.Unlock()
}

func (s *nfsServer) synthDir(k nfsKey) nfsAttr {
	return nfsAttr{ftype: nf3Dir, mode: 0o755, nlink: 2, uid: s.opUID, gid: s.opGID, size: 4096, used: 4096, fileid: nfsFileID(k), atime: s.started, mtime: s.started, ctime: s.started}
}

func (s *nfsServer) peerList() []string {
	if s.peers == nil {
		return nil
	}
	return s.peers()
}

func (s *nfsServer) rootDirState() (nfsAttr, []string, uint64) {
	peers := slices.Clone(s.peerList())
	slices.Sort(peers)
	s.mu.Lock()
	if !slices.Equal(peers, s.rootPeers) {
		s.rootPeers = peers
		s.rootGen++
		now := time.Now()
		mt := fsTime{sec: now.Unix(), nsec: uint32(now.Nanosecond())}
		if mt.sec < s.rootMtime.sec || (mt.sec == s.rootMtime.sec && mt.nsec <= s.rootMtime.nsec) {
			s.rootMtime.nsec++
			if s.rootMtime.nsec >= 1_000_000_000 {
				s.rootMtime.sec++
				s.rootMtime.nsec = 0
			}
		} else {
			s.rootMtime = mt
		}
	}
	mt := s.rootMtime
	gen := s.rootGen
	outPeers := s.rootPeers
	s.mu.Unlock()
	a := s.synthDir(nfsKey{path: "/"})
	a.atime, a.mtime, a.ctime = mt, mt, mt
	return a, outPeers, gen
}

func (s *nfsServer) remoteAttr(a fsAttr, fileid uint64) nfsAttr {
	na := nfsAttr{mode: a.mode, nlink: a.nlink, size: a.Size, used: a.used, fileid: fileid, atime: a.atime, mtime: a.mtime, ctime: a.ctime}
	switch a.Type {
	case fsTypeDir:
		na.ftype = nf3Dir
	case fsTypeLink:
		na.ftype = nf3Lnk
	default:
		na.ftype = nf3Reg
	}
	switch a.ownerClass & 3 {
	case fsOwnerSelf:
		na.uid, na.gid = s.opUID, s.opGID
	case fsOwnerRoot:
		na.uid, na.gid = 0, 0
	default:
		na.uid, na.gid = nfsNobody, nfsNobody
	}
	if a.ownerClass&fsOwnerInGroup != 0 {
		na.gid = s.opGID
	}
	return na
}

func (s *nfsServer) synthPostAttr(k nfsKey) *nfsAttr {
	switch nfsKindOf(k) {
	case nfsKindRoot:
		a, _, _ := s.rootDirState()
		return &a
	case nfsKindPeerRoot:
		a := s.synthDir(k)
		return &a
	case nfsKindNeverIndex:
		a := nfsAttr{ftype: nf3Reg, mode: 0o444, nlink: 1, uid: s.opUID, gid: s.opGID, fileid: nfsFileID(k), atime: s.started, mtime: s.started, ctime: s.started}
		return &a
	}
	return nil
}

func (s *nfsServer) attrOfIDs(ctx context.Context, k nfsKey, id, fid uint64) (nfsAttr, uint32) {
	kind := nfsKindOf(k)
	if kind == nfsKindRemote && s.ft.isPaused() {
		return nfsAttr{}, nfs3ErrJukebox
	}
	if a := s.synthPostAttr(k); a != nil {
		return *a, nfs3OK
	}
	at := time.Now()
	gen := s.curMutGen()
	a, err := s.ft.stat(ctx, k.peer, k.path)
	if err != nil {
		return nfsAttr{}, s.status(err)
	}
	s.recordAccess(id, a, at, gen)
	return s.remoteAttr(a, fid), nfs3OK
}

func (s *nfsServer) saveHandles() {
	if s.handlePath == "" {
		return
	}
	var (
		buf  bytes.Buffer
		line []byte
	)
	s.mu.Lock()
	fmt.Fprintf(&buf, "%s\t%d\n", hex.EncodeToString(s.boot[:]), s.nextID)
	appendNode := func(n *nfsNode) bool {
		line = line[:0]
		line = strconv.AppendUint(line, n.id, 10)
		line = append(line, '\t')
		line = strconv.AppendUint(line, n.fid, 10)
		line = append(line, '\t')
		line = strconv.AppendUint(line, uint64(n.fileType), 10)
		line = append(line, '\t')
		line = append(line, n.key.peer...)
		line = append(line, '\t')
		line = strconv.AppendQuote(line, n.key.path)
		if n.mapPath != n.key.path {
			line = append(line, '\t')
			line = strconv.AppendQuote(line, n.mapPath)
		}
		line = append(line, '\n')
		if buf.Len()+len(line) > nfsMaxHandlesFileBytes {
			return false
		}
		buf.Write(line)
		return true
	}
	var pinned []*nfsNode
	for _, n := range s.byID {
		if n.tier == nodePinned && n.id != 1 {
			pinned = append(pinned, n)
		}
	}
	slices.SortFunc(pinned, func(a, b *nfsNode) int { return cmp.Compare(a.id, b.id) })
	ok := true
	for _, n := range pinned {
		if !appendNode(n) {
			ok = false
			break
		}
	}
	for e := s.liveNodes.head; ok && e != nil; e = e.next {
		if !appendNode(e.val) {
			ok = false
		}
	}
	for e := s.specNodes.head; ok && e != nil; e = e.next {
		if !appendNode(e.val) {
			ok = false
		}
	}
	s.mu.Unlock()

	if err := os.MkdirAll(filepath.Dir(s.handlePath), 0o700); err != nil {
		s.ft.logf("yo: save nfs handles: %v", err)
		return
	}
	if err := sys.WriteFileAtomic(s.handlePath, buf.Bytes(), 0o600); err != nil {
		s.ft.logf("yo: save nfs handles: %v", err)
	}
}

func validPersistedNFSPath(p string) bool {
	return len(p) > 0 && len(p) <= maxFSPath && strings.HasPrefix(p, "/") &&
		!strings.ContainsRune(p, 0) && path.Clean(p) == p
}

func (s *nfsServer) loadHandles() {
	if s.handlePath == "" {
		return
	}
	f, err := os.Open(s.handlePath)
	if err != nil {
		if !errors.Is(err, os.ErrNotExist) {
			s.ft.logf("yo: load nfs handles: %v", err)
		}
		return
	}
	data, rerr := io.ReadAll(io.LimitReader(f, nfsMaxHandlesFileBytes+1))
	_ = f.Close()
	// Consume-once checkpoint: remove before adopting s.boot so an unclean exit
	// rotates s.boot (ESTALE) instead of aliasing handles across files.
	if err := os.Remove(s.handlePath); err != nil && !errors.Is(err, os.ErrNotExist) {
		s.ft.logf("yo: remove nfs handles: %v", err)
		return
	}
	if rerr != nil {
		s.ft.logf("yo: load nfs handles: %v", rerr)
		return
	}
	if !s.loadHandlesData(data) {
		s.ft.logf("yo: load nfs handles: ignored invalid checkpoint")
	}
}

func (s *nfsServer) loadHandlesData(data []byte) bool {
	if len(data) == 0 || len(data) > nfsMaxHandlesFileBytes {
		return false
	}
	first, rest, _ := strings.Cut(string(data), "\n")
	hdr := strings.Split(strings.TrimSuffix(first, "\r"), "\t")
	if len(hdr) != 2 || len(hdr[0]) != 16 {
		return false
	}
	bootBytes, err := hex.DecodeString(hdr[0])
	if err != nil || len(bootBytes) != 8 {
		return false
	}
	nextID, err := strconv.ParseUint(hdr[1], 10, 64)
	if err != nil || nextID < 2 || nextID >= nfsMaxHandleID {
		return false
	}

	var (
		pinned  []*nfsNode
		live    []*nfsNode
		seenID         = map[uint64]struct{}{1: {}}
		seenKey        = map[nfsKey]struct{}{{path: "/"}: {}}
		maxID   uint64 = 1
	)
	for raw := range strings.SplitSeq(rest, "\n") {
		line := strings.TrimSuffix(raw, "\r")
		if line == "" {
			continue
		}
		cols := strings.Split(line, "\t")
		if len(cols) != 5 && len(cols) != 6 {
			continue
		}
		id, err1 := strconv.ParseUint(cols[0], 10, 64)
		fid, err2 := strconv.ParseUint(cols[1], 10, 64)
		ft, err3 := strconv.ParseUint(cols[2], 10, 8)
		p, err4 := strconv.Unquote(cols[4])
		mp := p
		var err5 error
		if len(cols) == 6 {
			mp, err5 = strconv.Unquote(cols[5])
		}
		peerName := cols[3]
		if err1 != nil || err2 != nil || err3 != nil || err4 != nil || err5 != nil ||
			id < 2 || id >= nfsMaxHandleID || fid <= 1 || uint8(ft) > fsTypeLink ||
			strings.ContainsAny(peerName, "/\x00") ||
			!validPersistedNFSPath(p) || !validPersistedNFSPath(mp) ||
			(mp != p && mp != strings.ToLower(p)) {
			continue
		}
		key := nfsKey{peer: peerName, path: p}
		kind := nfsKindOf(key)
		if kind == nfsKindRoot || (peerName == "" && kind != nfsKindNeverIndex) {
			continue
		}
		mk := nfsKey{peer: peerName, path: mp}
		if _, dup := seenID[id]; dup {
			continue
		}
		if _, dup := seenKey[mk]; dup {
			continue
		}
		tier := nodeLive
		if kind == nfsKindPeerRoot {
			tier = nodePinned
		}
		if tier == nodeLive && len(live) >= nfsMaxLiveHandles {
			continue
		}
		seenID[id] = struct{}{}
		seenKey[mk] = struct{}{}
		if id > maxID {
			maxID = id
		}
		n := &nfsNode{
			tier:     tier,
			key:      key,
			mapPath:  mp,
			id:       id,
			fid:      fid,
			fileType: uint8(ft),
		}
		if tier == nodePinned {
			pinned = append(pinned, n)
		} else {
			live = append(live, n)
		}
	}

	copy(s.boot[:], bootBytes)
	s.nextID = max(nextID, maxID+1)
	for _, n := range pinned {
		s.byID[n.id] = n
		s.byKey[n.mapKey()] = n
	}
	// Push in reverse so the first saved entry stays at liveNodes.head (MRU).
	for i := len(live) - 1; i >= 0; i-- {
		n := live[i]
		n.elem = s.liveNodes.pushFront(n)
		s.byID[n.id] = n
		s.byKey[n.mapKey()] = n
	}
	return true
}
