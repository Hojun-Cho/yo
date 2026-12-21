package cpu

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/Hojun-Cho/yo/internal/aan"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
)

type stdinKind uint8

const (
	stdinData stdinKind = iota
	stdinEOF
	stdinReset
)

type stdinChunk struct {
	kind stdinKind
	data []byte
}

type queueState uint8

const (
	qOpen queueState = iota
	qEOF
	qClosed
)

type byteQueue struct {
	mu        sync.Mutex
	cond      *sync.Cond
	chunks    []stdinChunk
	head      int
	bytes     int
	detachGen uint64
	state     queueState
}

func (q *byteQueue) init() {
	q.cond = sync.NewCond(&q.mu)
}

func (q *byteQueue) detachCount() uint64 {
	q.mu.Lock()
	gen := q.detachGen
	q.mu.Unlock()
	return gen
}

func (q *byteQueue) noteDetach() {
	q.mu.Lock()
	q.detachGen++
	q.cond.Broadcast()
	q.mu.Unlock()
}

func (q *byteQueue) pushReset() {
	q.mu.Lock()
	if q.state == qOpen {
		q.chunks = append(q.chunks, stdinChunk{kind: stdinReset})
		q.cond.Broadcast()
	}
	q.mu.Unlock()
}

// Snapshot detachGen before hasConn so a concurrent detach bumps gen and
// wakes Wait without needing to hold q.mu across hasConn.
func (q *byteQueue) pushBlocking(data []byte, maxBytes int, hasConn func() bool) bool {
	gen := q.detachCount()
	attached := hasConn()
	q.mu.Lock()
	defer q.mu.Unlock()
	for len(data) > 0 && q.state == qOpen && q.bytes >= maxBytes && attached && q.detachGen == gen {
		q.cond.Wait()
	}
	if len(data) > 0 && q.state == qOpen && q.bytes >= maxBytes {
		return false
	}
	if q.state != qOpen {
		return true
	}
	if len(data) == 0 {
		q.state = qEOF
		q.chunks = append(q.chunks, stdinChunk{kind: stdinEOF})
		q.cond.Broadcast()
		return true
	}
	q.chunks = append(q.chunks, stdinChunk{kind: stdinData, data: data})
	q.bytes += len(data)
	q.cond.Broadcast()
	return true
}

func (q *byteQueue) pop() (stdinChunk, bool) {
	q.mu.Lock()
	for q.state != qClosed && q.head >= len(q.chunks) {
		q.cond.Wait()
	}
	if q.state == qClosed {
		q.mu.Unlock()
		return stdinChunk{}, false
	}
	chunk := q.chunks[q.head]
	q.chunks[q.head] = stdinChunk{}
	q.head++
	if q.head == len(q.chunks) {
		if cap(q.chunks) > 64 {
			q.chunks = nil
		} else {
			q.chunks = q.chunks[:0]
		}
		q.head = 0
	} else if q.head > 64 && q.head*2 >= len(q.chunks) {
		n := copy(q.chunks, q.chunks[q.head:])
		clear(q.chunks[n:])
		q.chunks = q.chunks[:n]
		q.head = 0
	}
	q.bytes -= len(chunk.data)
	q.cond.Broadcast()
	q.mu.Unlock()
	return chunk, true
}

func (q *byteQueue) close() {
	q.mu.Lock()
	q.state = qClosed
	clear(q.chunks)
	q.chunks = nil
	q.head = 0
	q.bytes = 0
	q.cond.Broadcast()
	q.mu.Unlock()
}

type sessState uint8

const (
	sessRunningAttached sessState = iota
	sessRunningDetached
	sessExitedAttached
	sessExitedDetached
	sessClosed
)

func (st sessState) running() bool  { return st == sessRunningAttached || st == sessRunningDetached }
func (st sessState) exited() bool   { return st == sessExitedAttached || st == sessExitedDetached }
func (st sessState) attached() bool { return st == sessRunningAttached || st == sessExitedAttached }

type cpuSession struct {
	key        string
	name       string
	persistent bool
	pty        bool
	stageName  string
	cmdSummary string
	proc       *osProc
	aan        *aan.Endpoint
	scroll     cpuScrollback
	stdin      byteQueue
	done       chan struct{}
	createdAt  time.Time
	sendMu     sync.Mutex
	outModes   decModeTracker
	mode2004   atomic.Bool

	state    sessState
	exitCode int32
	exitedAt time.Time
	instID   string
}

func (d *Server) closeSessionLocked(s *cpuSession) bool {
	if s.state == sessClosed {
		return false
	}
	if d.sessions[s.key] == s {
		delete(d.sessions, s.key)
	}
	s.state = sessClosed
	return true
}

func (d *Server) closeAnonSession(s *cpuSession) {
	d.mu.Lock()
	if s.persistent || !d.closeSessionLocked(s) {
		d.mu.Unlock()
		return
	}
	d.mu.Unlock()
	go d.teardownCPUSession(s)
}

func closeEvicted(evicted []*cpuSession) {
	for _, ev := range evicted {
		ev.aan.Close()
	}
}

func (s *cpuSession) markAttachedLocked() {
	if s.state.exited() {
		s.state = sessExitedAttached
	} else {
		s.state = sessRunningAttached
	}
}

func (d *Server) detachSession(s *cpuSession) {
	var evicted []*cpuSession
	d.mu.Lock()
	switch s.state {
	case sessRunningAttached:
		s.state = sessRunningDetached
	case sessExitedAttached:
		s.state = sessExitedDetached
		evicted = d.evictExitedSessionsLocked(cpuMaxRetainedDone)
	}
	d.mu.Unlock()
	closeEvicted(evicted)
}

func (d *Server) markSessionExited(s *cpuSession, code int32) {
	var evicted []*cpuSession
	d.mu.Lock()
	switch s.state {
	case sessRunningAttached:
		s.exitCode = code
		s.exitedAt = time.Now()
		s.state = sessExitedAttached
	case sessRunningDetached:
		s.exitCode = code
		s.exitedAt = time.Now()
		s.state = sessExitedDetached
		evicted = d.evictExitedSessionsLocked(cpuMaxRetainedDone)
	}
	d.mu.Unlock()
	closeEvicted(evicted)
	d.cleanupStageDir(s)
}

func (s *cpuSession) sendFrame(typ byte, payload []byte) error {
	if typ == cpuFrameExit {
		_, err := s.aan.SendFinal(typ, payload)
		return err
	}
	s.sendMu.Lock()
	defer s.sendMu.Unlock()
	if s.pty && typ == cpuFrameStdout && len(payload) > 0 {
		s.mode2004.Store(s.outModes.update(payload)&decMode2004 != 0)
	}
	seq, err := s.aan.SendFrame(typ, payload)
	if err != nil {
		return err
	}
	if s.persistent && (typ == cpuFrameStdout || typ == cpuFrameStderr) && len(payload) > 0 {
		s.scroll.append(seq, payload)
	}
	return nil
}

func drainStdin(q *byteQueue, proc *osProc, pty bool) {
	for {
		chunk, ok := q.pop()
		if !ok {
			return
		}
		switch chunk.kind {
		case stdinReset:
			proc.resetInput()
		case stdinEOF:
			proc.writeStdin(nil, pty)
		default:
			proc.writeStdin(chunk.data, pty)
		}
	}
}

func startProcessIO(proc *osProc, pty bool, stdin *byteQueue, done chan struct{}, emit func(byte, []byte) error, onDone func(int32)) {
	stdinDone := make(chan struct{})
	go func() {
		defer close(stdinDone)
		drainStdin(stdin, proc, pty)
	}()
	go func() {
		defer close(done)
		code := proc.pumpAndWait(emit)
		stdin.close()
		<-stdinDone
		if onDone != nil {
			onDone(code)
		}
		_ = emit(cpuFrameExit, encodeExit(code))
	}()
}

func aanFrameHandler(ep *aan.Endpoint, q *byteQueue, pty bool) func(byte, []byte) aan.FrameAction {
	return func(typ byte, payload []byte) aan.FrameAction {
		if typ == cpuFrameStdin {
			if pty && len(payload) == 0 {
				return aan.FrameContinue
			}
			if !q.pushBlocking(payload, aan.MaxWindow, ep.HasConn) {
				return aan.FrameReject
			}
		}
		return aan.FrameContinue
	}
}

func writeAANReplayChunks(hc net.Conn, startMsg uint32, chunks [][]byte) error {
	defer hc.SetWriteDeadline(time.Time{})
	msg := startMsg
	for _, data := range chunks {
		_ = hc.SetWriteDeadline(time.Now().Add(aan.DefaultAckTimeout))
		if err := aan.WriteReplayFrame(hc, msg, cpuFrameStdout, data); err != nil {
			return err
		}
		msg++
	}
	return nil
}

func truncateUTF8(s string, maxBytes int) string {
	if len(s) <= maxBytes {
		return s
	}
	n := maxBytes
	for n > 0 && !utf8.RuneStart(s[n]) {
		n--
	}
	return s[:n]
}

const cpuMaxCmdSummary = 256

func formatCPUCmdSummary(cmd []string) string {
	if len(cmd) == 0 {
		return "-"
	}
	s := strings.NewReplacer("\t", " ", "\n", " ", "\r", " ").Replace(strings.TrimSpace(strings.Join(cmd, " ")))
	return cmp.Or(truncateUTF8(s, cpuMaxCmdSummary), "-")
}

func randomInstID() string {
	var b [16]byte
	_, _ = rand.Read(b[:])
	return hex.EncodeToString(b[:])
}

func (d *Server) ensureSessionStageDir(s *cpuSession, wantStage bool) string {
	if !wantStage || !s.pty || d.stageRoot == "" {
		return ""
	}
	d.mu.Lock()
	if !s.state.running() {
		d.mu.Unlock()
		return ""
	}
	if s.stageName != "" {
		full := filepath.Join(d.stageRoot, s.stageName)
		d.mu.Unlock()
		return full
	}
	d.mu.Unlock()

	name := sys.RandHex()
	full := filepath.Join(d.stageRoot, name)
	if err := os.MkdirAll(full, 0o700); err != nil {
		return ""
	}
	d.mu.Lock()
	if !s.state.running() {
		d.mu.Unlock()
		_ = os.RemoveAll(full)
		return ""
	}
	if s.stageName != "" {
		existing := filepath.Join(d.stageRoot, s.stageName)
		d.mu.Unlock()
		_ = os.RemoveAll(full)
		return existing
	}
	s.stageName = name
	d.mu.Unlock()
	return full
}

func (d *Server) cleanupStageDir(s *cpuSession) {
	d.mu.Lock()
	name := s.stageName
	d.mu.Unlock()
	if name == "" || d.stageRoot == "" {
		return
	}
	if err := os.RemoveAll(filepath.Join(d.stageRoot, name)); err == nil || errors.Is(err, os.ErrNotExist) {
		d.mu.Lock()
		if s.stageName == name {
			s.stageName = ""
		}
		d.mu.Unlock()
	}
}

func (d *Server) teardownCPUSession(sess *cpuSession) {
	sess.stdin.close()
	select {
	case <-sess.done:
	default:
		sess.proc.terminate()
	}
	sess.aan.Close()
	d.cleanupStageDir(sess)
}

func (d *Server) removeCPUSession(sess *cpuSession) {
	d.mu.Lock()
	d.closeSessionLocked(sess)
	d.mu.Unlock()
}

func (d *Server) killSession(name string) error {
	if !proto.ValidSessionTarget(name) {
		return proto.BadInputf("invalid session name %q", name)
	}
	d.mu.Lock()
	var sess *cpuSession
	if strings.HasPrefix(name, "@") {
		if exact := d.sessions[name]; exact != nil && !exact.persistent {
			sess = exact
		} else {
			for k, s := range d.sessions {
				if !s.persistent && strings.HasPrefix(k, name) {
					if sess != nil {
						d.mu.Unlock()
						return proto.BadInputf("ambiguous session %q", name)
					}
					sess = s
				}
			}
		}
	} else if s := d.sessions[name]; s != nil && s.persistent {
		sess = s
	}
	if sess == nil {
		d.mu.Unlock()
		return fmt.Errorf("cpu session %q: %w", name, errSessionNotFound)
	}
	d.closeSessionLocked(sess)
	d.mu.Unlock()

	d.teardownCPUSession(sess)
	return nil
}

func (d *Server) closeAllCPUSessions() {
	d.mu.Lock()
	list := make([]*cpuSession, 0, len(d.sessions))
	for _, s := range d.sessions {
		d.closeSessionLocked(s)
		list = append(list, s)
	}
	hasSpawning := len(d.spawning) > 0
	clear(d.spawning)
	d.closed = true
	d.mu.Unlock()

	var waitChs []<-chan struct{}
	for _, s := range list {
		d.teardownCPUSession(s)
		waitChs = append(waitChs, s.done)
	}
	if hasSpawning {
		spawnDone := make(chan struct{})
		go func() {
			d.spawnWG.Wait()
			close(spawnDone)
		}()
		waitChs = append(waitChs, spawnDone)
	}
	if len(waitChs) == 0 {
		return
	}
	timer := time.NewTimer(cpuTermGrace + time.Second)
	defer timer.Stop()
	for _, ch := range waitChs {
		select {
		case <-ch:
		case <-timer.C:
			return
		}
	}
}

func (d *Server) evictExitedSessionsLocked(maxPersistent int) []*cpuSession {
	var exited []*cpuSession
	for _, s := range d.sessions {
		if s.state == sessExitedDetached && s.persistent {
			exited = append(exited, s)
		}
	}
	if len(exited) <= maxPersistent {
		return nil
	}
	slices.SortFunc(exited, func(a, b *cpuSession) int {
		return cmp.Or(a.exitedAt.Compare(b.exitedAt), cmp.Compare(a.key, b.key))
	})
	drop := make([]*cpuSession, 0, len(exited)-maxPersistent)
	for _, s := range exited[:len(exited)-maxPersistent] {
		d.closeSessionLocked(s)
		drop = append(drop, s)
	}
	return drop
}

func (d *Server) formatSessionsTSV() string {
	type row struct {
		name, state, cmd string
		pty, attached    bool
		ageSec           int64
	}
	now := time.Now()
	d.mu.Lock()
	var anonIDs []string
	for _, s := range d.sessions {
		if s.state != sessClosed && !s.persistent {
			anonIDs = append(anonIDs, s.instID)
		}
	}
	uniqueAnonName := func(id string) string {
		n := min(8, len(id))
		for n < len(id) {
			dup := false
			prefix := id[:n]
			for _, other := range anonIDs {
				if other != id && strings.HasPrefix(other, prefix) {
					dup = true
					break
				}
			}
			if !dup {
				break
			}
			n++
		}
		return "@" + id[:n]
	}
	rows := make([]row, 0, len(d.sessions))
	for _, s := range d.sessions {
		if s.state == sessClosed {
			continue
		}
		st := "running"
		if s.state.exited() {
			st = fmt.Sprintf("exited(%d)", s.exitCode)
		}
		name := s.name
		if !s.persistent {
			name = uniqueAnonName(s.instID)
		}
		rows = append(rows, row{
			name:     name,
			state:    st,
			pty:      s.pty,
			attached: s.state.attached(),
			ageSec:   max(int64(now.Sub(s.createdAt)/time.Second), 0),
			cmd:      s.cmdSummary,
		})
	}
	d.mu.Unlock()

	slices.SortFunc(rows, func(a, b row) int { return cmp.Compare(a.name, b.name) })

	var b strings.Builder
	for _, r := range rows {
		fmt.Fprintf(&b, "%s\t%s\t%t\t%t\t%d\t%s\n", r.name, r.state, r.pty, r.attached, r.ageSec, r.cmd)
	}
	return b.String()
}

type cpuCaller struct {
	name       string
	direct     string
	directSelf bool
}

func (d *Server) spawnFromReq(caller cpuCaller, req cpuHandshake) (*osProc, error) {
	spec, err := d.resolveCPUSpawnSpec(caller, req)
	if err != nil {
		return nil, err
	}
	return startOSProcess(spec)
}

func (d *Server) resolveEffectiveCaller(directCaller string, directSelf bool, reqCaller string) cpuCaller {
	nm := d.b.Net()
	name := directCaller
	if directSelf {
		name = ""
	}
	if cand := strings.TrimSpace(reqCaller); cand != "" {
		if peer.IsSelfQuery(nm, cand) {
			name = ""
		} else if p, err := peer.ResolvePeerNode(nm, cand); err == nil {
			name = p.Name
		}
	}
	if name != "" && peer.IsSelfQuery(nm, name) {
		name = ""
	}
	return cpuCaller{name: name, direct: directCaller, directSelf: directSelf}
}

type cpuStreamAccept func(cpuHandshakeResp) (net.Conn, error)

func (d *Server) serveCPUSession(w *peer.Responder, accept cpuStreamAccept, caller string, callerIsSelf bool, req cpuHandshake) {
	persistent := req.Session != ""
	if persistent && !proto.ValidSessionName(req.Session) {
		w.Error(peer.StatusBadRequest, fmt.Sprintf("invalid session name %.64q", req.Session))
		return
	}
	if !persistent && req.InstID != "" {
		w.Error(peer.StatusBadRequest, "resume requires named session")
		return
	}
	eff := d.resolveEffectiveCaller(caller, callerIsSelf, req.Caller)

	var key, instID string
	if persistent {
		key = req.Session
	} else {
		instID = randomInstID()
		key = "@" + instID
	}

	d.mu.Lock()
	if d.closed {
		d.mu.Unlock()
		w.Error(peer.StatusUnavailable, "server closed")
		return
	}
	if d.sessions == nil {
		d.sessions = make(map[string]*cpuSession)
	}
	if d.spawning == nil {
		d.spawning = make(map[string]struct{})
	}
	sess := d.sessions[key]
	_, starting := d.spawning[key]

	if req.InstID != "" {
		d.mu.Unlock()
		if sess == nil || !sess.persistent {
			writeSessionGone(w, true, req.Session, req.InstID)
			return
		}
		d.resumeCPUSession(w, accept, req, sess)
		return
	}
	if starting {
		d.mu.Unlock()
		w.Error(peer.StatusConflict, fmt.Sprintf("session %q starting", req.Session))
		return
	}
	if persistent && sess != nil {
		if len(req.Cmd) == 0 {
			d.mu.Unlock()
			d.attachNamedCPUSession(w, accept, req, sess)
			return
		}
		if sess.state.running() {
			d.mu.Unlock()
			w.Error(peer.StatusConflict, fmt.Sprintf("session %q running", req.Session))
			return
		}
	}

	liveCount := len(d.spawning)
	for _, s := range d.sessions {
		if s.state.running() {
			liveCount++
		}
	}
	if liveCount >= cpuMaxLiveSessions {
		d.mu.Unlock()
		w.Error(peer.StatusTooMany, fmt.Sprintf("maximum live cpu sessions (%d) reached", cpuMaxLiveSessions))
		return
	}
	d.spawning[key] = struct{}{}
	d.spawnWG.Add(1)
	d.mu.Unlock()

	if instID == "" {
		instID = randomInstID()
	}
	d.spawnCPUSession(w, accept, eff, req, key, instID, persistent)
}

func writeSessionGone(w *peer.Responder, persistent bool, name, instID string) {
	if !persistent {
		w.Error(peer.StatusNotFound, "session no longer exists")
		return
	}
	if instID != "" {
		w.Error(peer.StatusNotFound, fmt.Sprintf("session %q (%.64s) no longer exists", name, instID))
		return
	}
	w.Error(peer.StatusNotFound, fmt.Sprintf("session %q no longer exists", name))
}

func writeAttachErr(w *peer.Responder, name string, err error) {
	if errors.Is(err, net.ErrClosed) {
		writeSessionGone(w, name != "", name, "")
		return
	}
	w.Error(peer.StatusBadRequest, err.Error())
}

func (d *Server) resumeCPUSession(w *peer.Responder, accept cpuStreamAccept, req cpuHandshake, sess *cpuSession) {
	checkInst := func() error {
		d.mu.Lock()
		st, inst := sess.state, sess.instID
		d.mu.Unlock()
		if st == sessClosed {
			writeSessionGone(w, sess.persistent, sess.name, req.InstID)
			return errSessionNotFound
		}
		if inst != req.InstID {
			w.Error(peer.StatusConflict, fmt.Sprintf("session %q was attached by another client", sess.name))
			return errors.New("session attached by another client")
		}
		return nil
	}

	err := sess.aan.ServeResume(nil, req.Acked, checkInst, func(serverAcked, baseMsg uint32) (net.Conn, error) {
		d.mu.Lock()
		if sess.state == sessClosed {
			d.mu.Unlock()
			writeSessionGone(w, sess.persistent, sess.name, req.InstID)
			return nil, errSessionNotFound
		}
		sess.markAttachedLocked()
		d.mu.Unlock()

		hc, werr := accept(cpuHandshakeResp{
			InstID:  req.InstID,
			Resumed: true,
			Acked:   serverAcked,
			BaseMsg: baseMsg,
			PTY:     sess.pty,
		})
		if werr != nil {
			return nil, werr
		}
		if sess.pty {
			sess.proc.resize(req.Rows, req.Cols, resizeResume)
		}
		return hc, nil
	}, aanFrameHandler(sess.aan, &sess.stdin, sess.pty))

	if err != nil {
		writeAttachErr(w, sess.name, err)
	}
}

func (d *Server) attachNamedCPUSession(w *peer.Responder, accept cpuStreamAccept, req cpuHandshake, sess *cpuSession) {
	err := sess.aan.ServeFresh(nil, func(baseMsg uint32) (net.Conn, uint32, func() error, error) {
		newInstID := randomInstID()
		d.mu.Lock()
		if sess.state == sessClosed {
			d.mu.Unlock()
			writeSessionGone(w, true, sess.name, "")
			return nil, baseMsg, nil, errSessionNotFound
		}
		prevInst := sess.instID
		sess.instID = newInstID
		sess.markAttachedLocked()
		running := sess.state.running()
		d.mu.Unlock()

		stageDir := d.ensureSessionStageDir(sess, req.WantStage)
		startMsg := baseMsg
		replayChunks := sess.scroll.snapshotBefore(baseMsg, sess.pty)
		if running && sess.pty && sess.mode2004.Load() {
			replayChunks = append([][]byte{[]byte("\x1b[?2004h")}, replayChunks...)
		}
		if len(replayChunks) > 0 {
			startMsg = baseMsg - uint32(len(replayChunks))
		}

		hc, werr := accept(cpuHandshakeResp{
			InstID:   newInstID,
			StageDir: stageDir,
			Resumed:  true,
			Acked:    0,
			BaseMsg:  startMsg,
			PTY:      sess.pty,
		})
		if werr != nil {
			d.mu.Lock()
			if sess.state != sessClosed && sess.instID == newInstID {
				sess.instID = prevInst
			}
			d.mu.Unlock()
			return nil, baseMsg, nil, werr
		}
		if sess.pty {
			sess.stdin.pushReset()
			sess.proc.resize(req.Rows, req.Cols, resizeAttach)
		}

		var replay func() error
		if len(replayChunks) > 0 {
			replay = func() error {
				return writeAANReplayChunks(hc, startMsg, replayChunks)
			}
		}
		return hc, startMsg, replay, nil
	}, aanFrameHandler(sess.aan, &sess.stdin, sess.pty))

	if err != nil {
		writeAttachErr(w, sess.name, err)
	}
}

func (d *Server) spawnCPUSession(w *peer.Responder, accept cpuStreamAccept, caller cpuCaller, req cpuHandshake, key, instID string, persistent bool) {
	finishSpawn := sync.OnceFunc(d.spawnWG.Done)
	defer finishSpawn()

	proc, err := d.spawnFromReq(caller, req)
	if err != nil {
		d.mu.Lock()
		delete(d.spawning, key)
		d.mu.Unlock()
		finishSpawn()
		w.Error(rpcStatus(err), err.Error())
		return
	}

	sess := &cpuSession{
		key:        key,
		name:       req.Session,
		persistent: persistent,
		instID:     instID,
		pty:        req.PTY,
		cmdSummary: formatCPUCmdSummary(req.Cmd),
		proc:       proc,
		done:       make(chan struct{}),
		state:      sessRunningAttached,
		createdAt:  time.Now(),
	}
	stageDir := d.ensureSessionStageDir(sess, req.WantStage)
	sess.stdin.init()

	sess.aan = aan.New(aan.Config{
		DropUnattached: persistent || req.PTY,
		AckTimeout:     aan.DefaultAckTimeout,
		OnControl: func(typ byte, payload []byte) {
			proc.handleControlFrame(typ, payload)
		},
		OnDetach: func(reason aan.DetachReason) {
			sess.stdin.noteDetach()
			if reason == aan.DetachDrop {
				if !sess.persistent {
					d.closeAnonSession(sess)
					return
				}
				d.detachSession(sess)
			}
		},
		OnFinalAcked: func() {
			d.removeCPUSession(sess)
			sess.aan.Close()
		},
	})

	resp := cpuHandshakeResp{
		InstID:   instID,
		StageDir: stageDir,
		PTY:      req.PTY,
	}

	publish := func() error {
		d.mu.Lock()
		delete(d.spawning, key)
		if d.closed {
			d.mu.Unlock()
			sess.aan.Close()
			proc.reap()
			d.cleanupStageDir(sess)
			return errors.New("server closed")
		}
		var replaced *cpuSession
		if persistent {
			replaced = d.sessions[key]
			if replaced != nil {
				d.closeSessionLocked(replaced)
			}
		}
		d.sessions[key] = sess
		sess.state = sessRunningAttached
		d.mu.Unlock()

		startProcessIO(proc, sess.pty, &sess.stdin, sess.done, sess.sendFrame, func(code int32) {
			d.markSessionExited(sess, code)
		})
		finishSpawn()
		if replaced != nil {
			d.teardownCPUSession(replaced)
		}
		return nil
	}

	_ = sess.aan.ServeFresh(nil, func(baseMsg uint32) (net.Conn, uint32, func() error, error) {
		if err := publish(); err != nil {
			w.Error(peer.StatusUnavailable, err.Error())
			return nil, baseMsg, nil, err
		}
		hc, werr := accept(resp)
		if werr != nil {
			d.removeCPUSession(sess)
			d.teardownCPUSession(sess)
			return nil, baseMsg, nil, werr
		}
		return hc, baseMsg, nil, nil
	}, aanFrameHandler(sess.aan, &sess.stdin, sess.pty))
}
