package cpu

import (
	"bytes"
	"cmp"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Hojun-Cho/yo/internal/aan"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

type ClientOptions struct {
	SocketPath string
	Peer       string
	Self       string
	Session    string
	Caller     string
	Cmd        []string
	LocalCwd   string
	RequireCwd bool
	NoPTY      bool
	Term       string
	Stdin      io.Reader
	Stdout     io.Writer
	Stderr     io.Writer
}

type ClientResult struct {
	ExitCode int
	Peer     string
	Detached bool
}

func resolveCPUPTY(hasCmd bool, stdinFD, stdoutFD int, stderr io.Writer) (usePTY, stdinTTY bool) {
	stdinTTY = stdinFD >= 0 && sys.IsTerminal(stdinFD)
	stdoutTTY := stdoutFD >= 0 && sys.IsTerminal(stdoutFD)
	stderrFD := fileDescriptor(stderr)
	stderrTTY := stderrFD >= 0 && sys.IsTerminal(stderrFD)
	return stdinTTY && stdoutTTY && (!hasCmd || stderrTTY), stdinTTY
}

var defaultCPUForwardEnvKeys = []string{"COLORTERM", "TZ", "LANG"}

func defaultCPUExtraEnv(getenv func(string) string) []string {
	var out []string
	for _, k := range defaultCPUForwardEnvKeys {
		v := strings.TrimSpace(getenv(k))
		if v == "" {
			continue
		}
		if k == "LANG" && sys.IsBareUTF8Locale(v) {
			continue
		}
		if kv := k + "=" + v; validCPUExtraEnv(kv) {
			out = append(out, kv)
		}
	}
	return out
}

// RunClient connects to a local or remote CPU session over aan and proxies I/O until exit or detach.
func RunClient(ctx context.Context, opts ClientOptions) (ClientResult, error) {
	if opts.Session != "" && !proto.ValidSessionName(opts.Session) {
		return ClientResult{ExitCode: 2}, fmt.Errorf("invalid session name %q", opts.Session)
	}

	stdin := cmp.Or[io.Reader](opts.Stdin, os.Stdin)
	stdout := cmp.Or[io.Writer](opts.Stdout, os.Stdout)
	stderr := cmp.Or[io.Writer](opts.Stderr, os.Stderr)
	stdinFD := fileDescriptor(stdin)
	stdoutFD := fileDescriptor(stdout)
	usePTY, stdinTTY := resolveCPUPTY(len(opts.Cmd) > 0, stdinFD, stdoutFD, stderr)
	if opts.NoPTY {
		usePTY = false
	}

	cwd := opts.LocalCwd
	if cwd == "" {
		cwd, _ = os.Getwd()
	}
	rawCwd := wirepath.NormalizeNetNPath(cwd)
	if cwd != "" {
		if _, _, kind := wirepath.SplitNetNPath(cwd); kind != wirepath.MountNone {
			if kind == wirepath.MountInvalid {
				return ClientResult{ExitCode: 2}, fmt.Errorf("invalid mount path %q", cwd)
			}
		} else if realCwd, err := filepath.EvalSymlinks(cwd); err == nil {
			cwd = realCwd
		}
		cwd = wirepath.NormalizeNetNPath(cwd)
	}

	c := &cpuClient{
		lc:       peer.NewLocalClient(opts.SocketPath),
		peer:     opts.Peer,
		self:     strings.TrimSpace(opts.Self),
		rawCwd:   rawCwd,
		stdin:    stdin,
		stdout:   stdout,
		stderr:   stderr,
		stdinFD:  stdinFD,
		stdoutFD: stdoutFD,
		stdinTTY: stdinTTY,
	}

	var rows, cols uint16
	if usePTY {
		rows, cols, _ = c.terminalSize()
		rows = cmp.Or(rows, uint16(24))
		cols = cmp.Or(cols, uint16(80))
	}

	term := cmp.Or(opts.Term, os.Getenv("TERM"), "xterm-256color")
	hs := cpuHandshake{
		Session:    opts.Session,
		Cmd:        opts.Cmd,
		Cwd:        cwd,
		Term:       term,
		Caller:     strings.TrimSpace(opts.Caller),
		PTY:        usePTY,
		RequireCwd: opts.RequireCwd,
		WantStage:  wantStageDir(usePTY, opts.Peer, opts.Self, term),
		Rows:       rows,
		Cols:       cols,
		ExtraEnv:   defaultCPUExtraEnv(os.Getenv),
	}
	return c.run(ctx, hs)
}

const (
	cpuEscapeHelp        = "\r\n~.  detach/disconnect\r\n~~  send literal ~\r\n~?  this help\r\n"
	maxPasteInspectBytes = 16 << 10
)

type escState uint8

const (
	escLineStart escState = iota
	escMidLine
	escPendingTilde
	escPasteHold
	escPasteStream
)

type stdinItem struct {
	data  []byte
	paste bool
}

type cpuEscapeFilter struct {
	state           escState
	pasteEnabled    bool
	wrapPaste       func() bool
	pasteStreamWrap bool
	pasteBuf        []byte
	startMatch      uint8
	endMatch        uint8
}

func (f *cpuEscapeFilter) flush(items []stdinItem) []stdinItem {
	items = items[:0]
	if f.startMatch > 0 {
		items = appendRawStdinItem(items, bpStartBytes[:f.startMatch]...)
		f.startMatch = 0
		f.state = escMidLine
	}
	switch f.state {
	case escPasteHold:
		if f.wrapPaste == nil || f.wrapPaste() {
			items = appendRawStdinItem(items, bpStartBytes...)
		}
		items = appendRawStdinItem(items, f.pasteBuf...)
		if f.endMatch > 0 {
			items = appendRawStdinItem(items, bpEndBytes[:f.endMatch]...)
		}
		f.pasteBuf = f.pasteBuf[:0]
		f.endMatch = 0
		f.state = escMidLine
	case escPasteStream:
		if f.endMatch > 0 {
			items = appendRawStdinItem(items, bpEndBytes[:f.endMatch]...)
			f.endMatch = 0
		}
		f.state = escMidLine
	case escPendingTilde:
		items = appendRawStdinItem(items, '~')
		f.state = escMidLine
	}
	return items
}

func appendRawStdinItem(items []stdinItem, b ...byte) []stdinItem {
	if len(b) == 0 {
		return items
	}
	if n := len(items); n > 0 && !items[n-1].paste {
		items[n-1].data = append(items[n-1].data, b...)
		return items
	}
	return append(items, stdinItem{data: append([]byte(nil), b...)})
}

func (f *cpuEscapeFilter) spillPasteToStream(items []stdinItem) []stdinItem {
	f.pasteStreamWrap = f.wrapPaste == nil || f.wrapPaste()
	if f.pasteStreamWrap {
		items = appendRawStdinItem(items, bpStartBytes...)
	}
	items = appendRawStdinItem(items, f.pasteBuf...)
	f.pasteBuf = f.pasteBuf[:0]
	f.state = escPasteStream
	return items
}

func (f *cpuEscapeFilter) processItems(in []byte, items []stdinItem) (outItems []stdinItem, detach, showHelp bool) {
	items = items[:0]
	for i := 0; i < len(in); {
		switch f.state {
		case escPasteHold:
			b := in[i]
			if b == bpEnd[f.endMatch] {
				f.endMatch++
				i++
				if int(f.endMatch) == len(bpEnd) {
					items = append(items, stdinItem{data: bytes.Clone(f.pasteBuf), paste: true})
					f.pasteBuf = f.pasteBuf[:0]
					f.endMatch = 0
					f.state = escMidLine
				}
				continue
			}
			if f.endMatch > 0 {
				matched := int(f.endMatch)
				f.endMatch = 0
				if len(f.pasteBuf)+matched > maxPasteInspectBytes {
					items = f.spillPasteToStream(items)
					items = appendRawStdinItem(items, bpEndBytes[:matched]...)
					continue
				}
				f.pasteBuf = append(f.pasteBuf, bpEndBytes[:matched]...)
				continue
			}
			if b == '\r' || b == '\n' || b == 0 || len(f.pasteBuf) >= maxPasteInspectBytes {
				items = f.spillPasteToStream(items)
				continue
			}
			f.pasteBuf = append(f.pasteBuf, b)
			i++
		case escPasteStream:
			b := in[i]
			if b == bpEnd[f.endMatch] {
				f.endMatch++
				i++
				if int(f.endMatch) == len(bpEnd) {
					if f.pasteStreamWrap {
						items = appendRawStdinItem(items, bpEndBytes...)
					}
					f.endMatch = 0
					f.state = escMidLine
				}
				continue
			}
			if f.endMatch > 0 {
				items = appendRawStdinItem(items, bpEndBytes[:f.endMatch]...)
				f.endMatch = 0
				continue
			}
			items = appendRawStdinItem(items, b)
			i++
		default:
			if f.startMatch > 0 {
				if in[i] == bpStart[f.startMatch] {
					f.startMatch++
					i++
					if int(f.startMatch) == len(bpStart) {
						f.startMatch = 0
						f.state = escPasteHold
						f.pasteBuf = f.pasteBuf[:0]
						f.endMatch = 0
					}
					continue
				}
				m := f.startMatch
				f.startMatch = 0
				items = appendRawStdinItem(items, bpStartBytes[:m]...)
				f.state = escMidLine
				continue
			}
			if f.pasteEnabled {
				if bytes.HasPrefix(in[i:], bpStartBytes) {
					if f.state == escPendingTilde {
						items = appendRawStdinItem(items, '~')
					}
					f.state = escPasteHold
					f.pasteBuf = f.pasteBuf[:0]
					f.endMatch = 0
					i += len(bpStartBytes)
					continue
				}
				if rem := len(in) - i; rem >= 3 && rem < len(bpStartBytes) && bytes.Equal(in[i:], bpStartBytes[:rem]) {
					if f.state == escPendingTilde {
						items = appendRawStdinItem(items, '~')
						f.state = escMidLine
					}
					f.startMatch = uint8(rem)
					i = len(in)
					continue
				}
			}
			b := in[i]
			i++
			switch f.state {
			case escPendingTilde:
				switch b {
				case '.':
					f.state = escMidLine
					return items, true, false
				case '~':
					items = appendRawStdinItem(items, '~')
					f.state = escMidLine
				case '?':
					showHelp = true
					f.state = escLineStart
				default:
					items = appendRawStdinItem(items, '~', b)
					if b == '\r' || b == '\n' {
						f.state = escLineStart
					} else {
						f.state = escMidLine
					}
				}
			case escLineStart:
				if b == '~' {
					f.state = escPendingTilde
					continue
				}
				items = appendRawStdinItem(items, b)
				if b != '\r' && b != '\n' {
					f.state = escMidLine
				}
			default:
				items = appendRawStdinItem(items, b)
				if b == '\r' || b == '\n' {
					f.state = escLineStart
				}
			}
		}
	}
	return items, false, showHelp
}

func fileDescriptor(v any) int {
	f, ok := v.(*os.File)
	if !ok || f == nil {
		return -1
	}
	raw, err := f.SyscallConn()
	if err != nil {
		return -1
	}
	fd := -1
	if raw.Control(func(u uintptr) { fd = int(u) }) != nil {
		return -1
	}
	return fd
}

type clientStop uint32

const (
	stopNone clientStop = iota
	stopRemoteExit
	stopOutputErr
	stopEscape
	stopHangup
)

var (
	errRouteAborted = errors.New("route changed")
	errSessionLost  = errors.New("session lost")
)

type cpuClient struct {
	lc       *peer.LocalClient
	dialed   bool
	peer     string
	peerOS   string
	self     string
	rawCwd   string
	stdin    io.Reader
	stdout   io.Writer
	stderr   io.Writer
	stdinFD  int
	stdoutFD int
	stdinTTY bool

	stderrMu sync.Mutex
	stop     atomic.Uint32
}

func terminalSize(stdoutFD, stdinFD int) (rows, cols uint16, ok bool) {
	if stdoutFD >= 0 {
		rows, cols, ok = sys.GetTerminalSize(stdoutFD)
	}
	if (!ok || rows == 0 || cols == 0) && stdinFD >= 0 && stdinFD != stdoutFD {
		rows, cols, ok = sys.GetTerminalSize(stdinFD)
	}
	return rows, cols, ok && rows > 0 && cols > 0
}

func (c *cpuClient) terminalSize() (rows, cols uint16, ok bool) {
	return terminalSize(c.stdoutFD, c.stdinFD)
}

func (c *cpuClient) openCPU(ctx context.Context, hs cpuHandshake) (net.Conn, cpuHandshakeResp, error) {
	body, err := encodeHandshakeReq(hs)
	if err != nil {
		return nil, cpuHandshakeResp{}, err
	}
	var flags uint8
	if c.dialed {
		flags |= peer.FlagResume
	}
	conn, head, err := c.lc.OpenTargetStream(ctx, c.peer, peer.OpCPU, flags, nil, body)
	if err != nil {
		return nil, cpuHandshakeResp{}, err
	}
	resp, err := decodeHandshakeResp(head.Extra)
	if err != nil {
		_ = conn.Close()
		return nil, cpuHandshakeResp{}, err
	}
	if !c.dialed {
		c.dialed = true
		if c.self == "" {
			if head.Self != "" {
				c.self = head.Self
			} else if strings.EqualFold(c.peer, "self") && head.Peer != "" {
				c.self = head.Peer
			}
		}
		if head.Peer != "" {
			c.peer = head.Peer
		}
		c.peerOS = head.PeerOS
	}
	return conn, resp, nil
}

func (c *cpuClient) stopReason() clientStop { return clientStop(c.stop.Load()) }
func (c *cpuClient) setStop(r clientStop)   { c.stop.Store(uint32(r)) }

const (
	cpuScreenReset = "\x1b[?1049l\x1b7\x1b[r\x1b8\x1b[?25h\x1b[0m"
	cpuInputReset  = "\x1b[?1l\x1b>\x1b[?1004l\x1b[?2004l\x1b[?9001l\x1b[?1000l\x1b[?1002l\x1b[?1003l\x1b[?1006l"
)

func (c *cpuClient) writeStderr(s string) {
	c.stderrMu.Lock()
	_, _ = io.WriteString(c.stderr, s)
	c.stderrMu.Unlock()
}

func (c *cpuClient) setupTTY(pty bool) (restore func(), rawOK bool) {
	if pty && c.stdinTTY {
		if r, err := sys.MakeRaw(c.stdinFD); err == nil {
			return r, true
		}
	}
	return func() {}, false
}

func (c *cpuClient) writeOut(stdout io.Writer, typ byte, payload []byte) error {
	if typ == cpuFrameStdout {
		_, err := stdout.Write(payload)
		return err
	}
	c.stderrMu.Lock()
	_, err := c.stderr.Write(payload)
	c.stderrMu.Unlock()
	return err
}

type stdinQState uint8

const (
	stdinQOpen stdinQState = iota
	stdinQClosing
	stdinQDone
)

const maxClientStdinQueue = 256 << 10

// stdinQueue decouples ~. escape scanning from aan.SendFrame blocking on a full window.
type stdinQueue struct {
	mu         sync.Mutex
	items      []stdinItem
	totalBytes int
	state      stdinQState
	dropped    bool
	notify     chan struct{}
}

func newStdinQueue() *stdinQueue {
	return &stdinQueue{notify: make(chan struct{}, 1)}
}

func (q *stdinQueue) signal() {
	select {
	case q.notify <- struct{}{}:
	default:
	}
}

func (q *stdinQueue) enqueueItem(it stdinItem) (warnDrop bool) {
	if !it.paste && len(it.data) == 0 {
		return false
	}
	q.mu.Lock()
	if q.state != stdinQOpen {
		q.mu.Unlock()
		return false
	}
	room := maxClientStdinQueue - q.totalBytes
	if it.paste {
		need := len(bpStartBytes) + len(it.data) + len(bpEndBytes)
		if need > room {
			warnDrop = !q.dropped
			q.dropped = true
			q.mu.Unlock()
			return warnDrop
		}
		q.items = append(q.items, stdinItem{data: bytes.Clone(it.data), paste: true})
		q.totalBytes += need
		q.mu.Unlock()
		q.signal()
		return false
	}
	if room > 0 {
		take := it.data[:min(len(it.data), room)]
		if n := len(q.items); n > 0 && !q.items[n-1].paste {
			q.items[n-1].data = append(q.items[n-1].data, take...)
		} else {
			q.items = append(q.items, stdinItem{data: bytes.Clone(take)})
		}
		q.totalBytes += len(take)
	}
	warnDrop = len(it.data) > room && !q.dropped
	if warnDrop {
		q.dropped = true
	}
	q.mu.Unlock()
	q.signal()
	return warnDrop
}

func (q *stdinQueue) close() {
	q.mu.Lock()
	if q.state == stdinQOpen {
		q.state = stdinQClosing
	}
	q.mu.Unlock()
	q.signal()
}

func (q *stdinQueue) nextItem(ctx context.Context) (stdinItem, bool) {
	q.mu.Lock()
	for len(q.items) == 0 && q.state == stdinQOpen {
		q.mu.Unlock()
		select {
		case <-ctx.Done():
			return stdinItem{}, false
		case <-q.notify:
		}
		q.mu.Lock()
	}
	if ctx.Err() != nil || len(q.items) == 0 {
		q.mu.Unlock()
		return stdinItem{}, false
	}
	it := q.items[0]
	q.items[0] = stdinItem{}
	q.items = q.items[1:]
	if len(q.items) == 0 {
		if cap(q.items) > 64 {
			q.items = nil
		} else {
			q.items = q.items[:0]
		}
	}
	if it.paste {
		q.totalBytes -= len(bpStartBytes) + len(it.data) + len(bpEndBytes)
	} else {
		q.totalBytes -= len(it.data)
	}
	q.dropped = false
	q.mu.Unlock()
	return it, true
}

func (q *stdinQueue) dropPendingPastes() {
	q.mu.Lock()
	n := 0
	for _, it := range q.items {
		if it.paste {
			q.totalBytes -= len(bpStartBytes) + len(it.data) + len(bpEndBytes)
			continue
		}
		q.items[n] = it
		n++
	}
	if n < len(q.items) {
		q.dropped = false
	}
	clear(q.items[n:])
	q.items = q.items[:n]
	q.mu.Unlock()
}

func (q *stdinQueue) drainCleanup() {
	q.mu.Lock()
	q.state = stdinQDone
	clear(q.items)
	q.items = nil
	q.totalBytes = 0
	q.mu.Unlock()
}

type stdinReadGate struct {
	mu      sync.Mutex
	inRead  bool
	stopped bool
}

func (g *stdinReadGate) beginRead(ctx context.Context) bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.stopped || ctx.Err() != nil {
		return false
	}
	g.inRead = true
	return true
}

func (g *stdinReadGate) endRead(ctx context.Context) bool {
	g.mu.Lock()
	g.inRead = false
	stopped := g.stopped
	g.mu.Unlock()
	return !stopped && ctx.Err() == nil
}

func (g *stdinReadGate) markStopped() (reading bool) {
	g.mu.Lock()
	g.stopped = true
	reading = g.inRead
	g.mu.Unlock()
	return reading
}

func sendChunked(p []byte, send func([]byte) error) error {
	for len(p) > 0 {
		step := min(len(p), cpuReadChunkSize)
		if err := send(p[:step]); err != nil {
			return err
		}
		p = p[step:]
	}
	return nil
}

type dropCanceler struct {
	mu       sync.Mutex
	cancel   context.CancelFunc
	canceled bool
}

func (d *dropCanceler) start(parent context.Context) context.Context {
	ctx, cancel := context.WithCancel(parent)
	d.mu.Lock()
	d.cancel = cancel
	d.canceled = false
	d.mu.Unlock()
	return ctx
}

func (d *dropCanceler) finish() bool {
	d.mu.Lock()
	cancel := d.cancel
	canceled := d.canceled
	d.cancel = nil
	d.canceled = false
	d.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	return canceled
}

func (d *dropCanceler) trigger(onCancel func()) bool {
	d.mu.Lock()
	cancel := d.cancel
	if cancel == nil {
		d.mu.Unlock()
		return false
	}
	d.cancel = nil
	d.canceled = true
	if onCancel != nil {
		onCancel()
	}
	d.mu.Unlock()
	cancel()
	return true
}

func (d *dropCanceler) active() bool {
	d.mu.Lock()
	ok := d.cancel != nil
	d.mu.Unlock()
	return ok
}

var kittyCtrlC = []byte("\x1b[99;5u")

func stripDropCancel(payload []byte) ([]byte, bool) {
	idxRaw := bytes.IndexByte(payload, 0x03)
	idxKitty := bytes.Index(payload, kittyCtrlC)
	idx, tokLen := -1, 0
	if idxRaw >= 0 {
		idx, tokLen = idxRaw, 1
	}
	if idxKitty >= 0 && (idx < 0 || idxKitty < idx) {
		idx, tokLen = idxKitty, len(kittyCtrlC)
	}
	if idx < 0 {
		return payload, false
	}
	rest := make([]byte, 0, len(payload)-tokLen)
	rest = append(rest, payload[:idx]...)
	rest = append(rest, payload[idx+tokLen:]...)
	return rest, true
}

func (c *cpuClient) runStdinLoop(ctx context.Context, cancel context.CancelFunc, stdin io.Reader, readGate *stdinReadGate, useEscape, rawOK bool, remote2004 *atomic.Bool, handlePaste func(context.Context, []byte) []byte, drainDone chan struct{}, send func([]byte) error, onEOF func(wrote bool)) {
	if ctx.Err() != nil {
		close(drainDone)
		return
	}
	buf := make([]byte, cpuReadChunkSize)
	var items []stdinItem
	filter := cpuEscapeFilter{pasteEnabled: handlePaste != nil}
	if remote2004 != nil {
		filter.wrapPaste = remote2004.Load
	}

	var q *stdinQueue
	var activeDrop dropCanceler
	if !useEscape {
		close(drainDone)
	} else {
		q = newStdinQueue()
		defer q.close()
		go func() {
			defer close(drainDone)
			defer q.drainCleanup()
			for {
				it, ok := q.nextItem(ctx)
				if !ok {
					return
				}
				chunk := it.data
				if it.paste {
					dropCtx := activeDrop.start(ctx)
					chunk = handlePaste(dropCtx, it.data)
					canceled := activeDrop.finish()
					if ctx.Err() != nil {
						return
					}
					if canceled || len(chunk) == 0 {
						continue
					}
				}
				if err := sendChunked(chunk, send); err != nil {
					return
				}
			}
		}()
	}

	wrote := false
	for {
		if !readGate.beginRead(ctx) {
			return
		}
		n, err := stdin.Read(buf)
		if !readGate.endRead(ctx) {
			return
		}
		if n > 0 {
			payload := buf[:n]
			if handlePaste != nil && activeDrop.active() {
				if rest, ok := stripDropCancel(payload); ok && activeDrop.trigger(q.dropPendingPastes) {
					c.writeStderr("\r\nyo: drop canceled\r\n")
					if len(rest) == 0 {
						continue
					}
					payload = rest
				}
			}
			var detach, showHelp bool
			if useEscape {
				items, detach, showHelp = filter.processItems(payload, items)
			}
			if detach {
				if rawOK {
					c.writeStderr("\r\n")
				}
				c.stop.CompareAndSwap(uint32(stopNone), uint32(stopEscape))
				cancel()
				return
			}
			if useEscape {
				for _, it := range items {
					if q.enqueueItem(it) {
						if rawOK {
							c.writeStderr("\r\nyo: input dropped\r\n")
						} else {
							c.writeStderr("\nyo: input dropped\n")
						}
					}
					wrote = true
				}
			} else if len(payload) > 0 {
				if werr := send(payload); werr != nil {
					return
				}
				wrote = true
			}
			if showHelp {
				if rawOK {
					c.writeStderr(cpuEscapeHelp)
				} else {
					c.writeStderr(strings.ReplaceAll(cpuEscapeHelp, "\r\n", "\n"))
				}
			}
		}
		if err != nil {
			if rawOK || (c.stdinTTY && !errors.Is(err, io.EOF)) {
				c.stop.CompareAndSwap(uint32(stopNone), uint32(stopHangup))
				cancel()
				return
			}
			if q != nil {
				for _, it := range filter.flush(items) {
					_ = q.enqueueItem(it)
					wrote = true
				}
				q.close()
				<-drainDone
			}
			if onEOF != nil {
				onEOF(wrote)
			}
			return
		}
	}
}

func (c *cpuClient) reconnectOnce(
	ctx context.Context,
	ep *aan.Endpoint,
	hs cpuHandshake,
	pty bool,
	routeWake <-chan struct{},
) (net.Conn, cpuHandshakeResp, error) {
	attemptCtx, attemptCancel := context.WithCancel(ctx)
	routeStop := make(chan struct{})
	routeDone := make(chan struct{})
	var aborted atomic.Bool
	go func() {
		defer close(routeDone)
		select {
		case <-routeWake:
			aborted.Store(true)
			attemptCancel()
		case <-routeStop:
		case <-attemptCtx.Done():
		}
	}()
	finish := func(conn net.Conn, resp cpuHandshakeResp, err error) (net.Conn, cpuHandshakeResp, error) {
		close(routeStop)
		attemptCancel()
		<-routeDone
		if err != nil && aborted.Load() && !errors.Is(err, errSessionLost) {
			if re, ok := errors.AsType[*peer.RPCError](err); !ok || !re.Permanent() {
				return nil, cpuHandshakeResp{}, errRouteAborted
			}
		}
		return conn, resp, err
	}

	resumeHS := cpuHandshake{
		Session: hs.Session,
		InstID:  hs.InstID,
		Acked:   ep.CurrentRecvMsg(),
		Caller:  hs.Caller,
		PTY:     pty,
		Rows:    hs.Rows,
		Cols:    hs.Cols,
	}
	if pty {
		if r, cols, ok := c.terminalSize(); ok {
			resumeHS.Rows, resumeHS.Cols = r, cols
		}
	}
	nextConn, rresp, err := c.openCPU(attemptCtx, resumeHS)
	if err != nil {
		if re, ok := errors.AsType[*peer.RPCError](err); ok && (re.Status == peer.StatusNotFound || re.Status == peer.StatusConflict) {
			return finish(nil, cpuHandshakeResp{}, fmt.Errorf("%s: %w", re.Error(), errSessionLost))
		}
		return finish(nil, cpuHandshakeResp{}, err)
	}
	return finish(nextConn, rresp, nil)
}

func (c *cpuClient) restoreTTY(term string, rawOK bool, restore func()) {
	if rawOK && !strings.EqualFold(term, "dumb") {
		reset := cpuInputReset
		if c.stopReason() != stopRemoteExit {
			reset = cpuScreenReset + cpuInputReset
		}
		if c.stdoutFD >= 0 && sys.IsTerminal(c.stdoutFD) {
			_, _ = io.WriteString(c.stdout, reset)
		} else {
			c.writeStderr(reset)
		}
	}
	restore()
}

func (c *cpuClient) startStdinPump(ctx context.Context, cancel context.CancelFunc, ep *aan.Endpoint, resp cpuHandshakeResp, persistent, rawOK bool, remote2004 *atomic.Bool) func() {
	stdin, stopWinch := watchTerminalResize(resp.PTY && (c.stdoutFD >= 0 || c.stdinFD >= 0), c.stdin, c.stdinFD, c.stdoutFD, c.stdinTTY, func(rows, cols uint16) {
		_, _ = ep.SendControl(cpuFrameResize, encodeResize(rows, cols))
	})

	var readGate stdinReadGate
	drainDone := make(chan struct{})
	loopDone := make(chan struct{})
	if ctx.Err() != nil {
		close(drainDone)
		close(loopDone)
	} else {
		go func() {
			defer close(loopDone)
			useEscape := (resp.PTY || persistent) && c.stdinTTY
			var handlePaste func(context.Context, []byte) []byte
			if remote2004 != nil && useEscape {
				handlePaste = c.newDropHandler(resp.StageDir, remote2004)
			}
			c.runStdinLoop(ctx, cancel, stdin, &readGate, useEscape, rawOK, remote2004, handlePaste, drainDone, func(payload []byte) error {
				_, err := ep.SendFrame(cpuFrameStdin, payload)
				return err
			}, func(wrote bool) {
				if !resp.PTY && ctx.Err() == nil && (!resp.Resumed || wrote) {
					_, _ = ep.SendFrame(cpuFrameStdin, nil)
				}
			})
		}()
	}
	return func() {
		cancel()
		unblocked := stopWinch()
		ep.Close()
		<-drainDone
		if !readGate.markStopped() || unblocked {
			<-loopDone
			return
		}
		if dl, ok := stdin.(interface{ SetReadDeadline(time.Time) error }); ok && dl.SetReadDeadline(time.Now()) == nil {
			<-loopDone
			_ = dl.SetReadDeadline(time.Time{})
		}
	}
}

func (c *cpuClient) serveConnOnce(
	ctx context.Context,
	ep *aan.Endpoint,
	conn net.Conn,
	remoteAcked uint32,
	onFrame func(byte, []byte) aan.FrameAction,
) {
	stopCtx := context.AfterFunc(ctx, func() {
		_ = conn.Close()
	})
	_ = ep.ServeResume(conn, remoteAcked, nil, nil, onFrame)
	stopCtx()
	_ = conn.Close()
}

func (c *cpuClient) finishResult(ctx context.Context, persistent bool, exitCode int, exitErr error) (ClientResult, error) {
	switch c.stopReason() {
	case stopRemoteExit:
		return ClientResult{ExitCode: exitCode, Peer: c.peer}, exitErr
	case stopOutputErr:
		return ClientResult{ExitCode: exitCode, Peer: c.peer, Detached: persistent}, exitErr
	case stopEscape:
		return ClientResult{ExitCode: 0, Peer: c.peer, Detached: persistent}, nil
	case stopHangup:
		return ClientResult{ExitCode: 129, Peer: c.peer, Detached: persistent}, nil
	}
	if persistent {
		return ClientResult{ExitCode: 130, Peer: c.peer, Detached: true}, nil
	}
	return ClientResult{ExitCode: 130, Peer: c.peer}, ctx.Err()
}

func (c *cpuClient) reconnectLoop(
	ctx context.Context,
	ep *aan.Endpoint,
	hs cpuHandshake,
	pty bool,
	delay time.Duration,
	routeWake <-chan struct{},
) (net.Conn, cpuHandshakeResp, time.Duration, *ClientResult, error) {
	reconnStart := time.Now()
	announced := false
	notifyTTY := pty && fileDescriptor(c.stderr) >= 0 && sys.IsTerminal(fileDescriptor(c.stderr))
	for {
		if notifyTTY && !announced && time.Since(reconnStart) >= time.Second {
			announced = true
			c.writeStderr(fmt.Sprintf("\r\nyo: reconnecting to %s...", c.peer))
		}
		if delay > 0 {
			t := time.NewTimer(delay)
			select {
			case <-ctx.Done():
				t.Stop()
				return nil, cpuHandshakeResp{}, delay, nil, ctx.Err()
			case <-routeWake:
				t.Stop()
				delay = proto.RedialMin
			case <-t.C:
				delay = min(delay*2, proto.RedialMax)
			}
		} else {
			delay = proto.RedialMin
		}

		nextConn, rresp, rerr := c.reconnectOnce(ctx, ep, hs, pty, routeWake)
		if rerr != nil {
			if c.stopReason() != stopNone || ctx.Err() != nil {
				return nil, cpuHandshakeResp{}, delay, nil, rerr
			}
			if errors.Is(rerr, errRouteAborted) {
				delay = 0
				continue
			}
			if errors.Is(rerr, errSessionLost) {
				return nil, cpuHandshakeResp{}, delay, &ClientResult{ExitCode: 1, Peer: c.peer}, rerr
			}
			if re, ok := errors.AsType[*peer.RPCError](rerr); ok && re.Permanent() {
				return nil, cpuHandshakeResp{}, delay, &ClientResult{ExitCode: 1, Peer: c.peer, Detached: true}, rerr
			}
			continue
		}
		if announced {
			c.writeStderr("\r\nyo: reconnected\r\n")
		}
		return nextConn, rresp, delay, nil, nil
	}
}

func (c *cpuClient) run(ctx context.Context, hs cpuHandshake) (ClientResult, error) {
	persistent := hs.Session != ""
	ep := aan.New(aan.Config{AckTimeout: aan.DefaultAckTimeout})
	defer ep.Close()

	runBase := ctx
	if persistent {
		var stopBase context.CancelFunc
		runBase, stopBase = signal.NotifyContext(ctx, detachSignals()...)
		defer stopBase()
	}
	runCtx, cancel := context.WithCancel(runBase)
	defer cancel()

	initSigs := []os.Signal{os.Interrupt}
	if !persistent {
		initSigs = append(initSigs, detachSignals()...)
	}
	initCtx, stopInit := signal.NotifyContext(runCtx, initSigs...)
	defer stopInit()

	hc, resp, err := c.openCPU(initCtx, hs)
	if err != nil {
		return ClientResult{ExitCode: 1, Peer: c.peer}, err
	}
	if initCtx.Err() != nil {
		_ = hc.Close()
		if persistent {
			return ClientResult{ExitCode: 130, Peer: c.peer, Detached: true}, nil
		}
		return ClientResult{ExitCode: 130, Peer: c.peer}, cmp.Or(runCtx.Err(), initCtx.Err())
	}

	restore, rawOK := c.setupTTY(resp.PTY)
	defer c.restoreTTY(hs.Term, rawOK, restore)

	dropBridge := wantStageDir(resp.PTY, c.peer, c.self, hs.Term) && rawOK && c.stdoutFD >= 0 && sys.IsTerminal(c.stdoutFD)
	var (
		modeTrack   *decModeTracker
		remote2004  atomic.Bool
		remote2004P *atomic.Bool
	)
	if dropBridge {
		_, _ = io.WriteString(c.stdout, "\x1b[?2004h")
		modeTrack = &decModeTracker{}
		remote2004P = &remote2004
	}

	var (
		filter  *cwdFilter
		oscBuf  []byte
		modeBuf []byte
	)
	if resp.PTY && c.stdoutFD >= 0 && sys.IsTerminal(c.stdoutFD) && runtime.GOOS != "windows" {
		peerName := strings.ToLower(c.peer)
		if peerName != "" && !strings.EqualFold(peerName, c.self) && wirepath.ValidPeerName(peerName) {
			localHost, _ := os.Hostname()
			filter = &cwdFilter{
				peer:     peerName,
				peerHost: resp.Host,
				self:     c.self,
				peerOS:   c.peerOS,
				host:     localHost,
				selfHome: sys.UserHomeDir(),
			}
			defer func() {
				if tail := filter.end(nil, c.rawCwd); len(tail) > 0 && c.stopReason() != stopOutputErr {
					_, _ = c.stdout.Write(tail)
				}
			}()
		}
	}

	if persistent {
		stopAfter := context.AfterFunc(initCtx, cancel)
		defer stopAfter()
	} else {
		stopSig := forwardSignals(rawOK, func(name string) {
			_, _ = ep.SendControl(cpuFrameSignal, []byte(name))
		}, cancel)
		defer stopSig()
		stopInit()
	}

	hs.InstID = resp.InstID
	if resp.Resumed || resp.BaseMsg > 0 {
		ep.SetRecvAndAckMsg(resp.BaseMsg)
	}
	var routeWake chan struct{}
	if persistent {
		routeWake = make(chan struct{}, 1)
		stopRoutes := peer.WatchRoutes(func(string, ...any) {}, func() {
			ep.Probe()
			select {
			case routeWake <- struct{}{}:
			default:
			}
		})
		defer stopRoutes()
	}

	defer c.startStdinPump(runCtx, cancel, ep, resp, persistent, rawOK, remote2004P)()

	var (
		exitCode int
		exitErr  error
	)
	onFrame := func(typ byte, payload []byte) aan.FrameAction {
		if c.stopReason() != stopNone {
			return aan.FrameContinue
		}
		switch typ {
		case cpuFrameStdout, cpuFrameStderr:
			if typ == cpuFrameStdout {
				if filter != nil {
					oscBuf = filter.process(payload, oscBuf)
					if len(oscBuf) == 0 {
						return aan.FrameContinue
					}
					payload = oscBuf
				}
				if modeTrack != nil {
					var active bool
					payload, modeBuf, active = modeTrack.rewriteKeep2004(payload, modeBuf)
					remote2004.Store(active)
				}
			}
			if err := c.writeOut(c.stdout, typ, payload); err != nil {
				exitCode, exitErr = 1, err
				if sys.IsBrokenPipeErr(err) {
					exitCode = 141
				}
				c.setStop(stopOutputErr)
				return aan.FrameStop
			}
		case cpuFrameExit:
			code, ok := decodeExit(payload)
			if !ok {
				exitCode, exitErr = 1, errors.New("malformed exit frame")
			} else {
				exitCode = code
			}
			c.setStop(stopRemoteExit)
			return aan.FrameStop
		}
		return aan.FrameContinue
	}

	curConn := hc
	remoteAcked := resp.Acked
	delay := proto.RedialMin

	for {
		select {
		case <-routeWake:
		default:
		}
		connStart := time.Now()
		c.serveConnOnce(runCtx, ep, curConn, remoteAcked, onFrame)
		if c.stopReason() != stopNone || runCtx.Err() != nil {
			return c.finishResult(runCtx, persistent, exitCode, exitErr)
		}
		if !persistent {
			return ClientResult{ExitCode: 1, Peer: c.peer}, errors.New("connection lost")
		}

		if time.Since(connStart) >= proto.DialTimeout {
			delay = proto.RedialMin
		} else {
			delay = min(delay, proto.DialTimeout)
		}
		var (
			nextConn net.Conn
			rresp    cpuHandshakeResp
			termRes  *ClientResult
			rerr     error
		)
		nextConn, rresp, delay, termRes, rerr = c.reconnectLoop(runCtx, ep, hs, resp.PTY, delay, routeWake)
		if rerr != nil {
			if termRes != nil {
				return *termRes, rerr
			}
			return c.finishResult(runCtx, persistent, exitCode, exitErr)
		}
		if aan.SeqGT(rresp.BaseMsg, ep.CurrentRecvMsg()) {
			ep.SetRecvAndAckMsg(rresp.BaseMsg)
		}
		curConn = nextConn
		remoteAcked = rresp.Acked
	}
}

type PeerSessions struct {
	Peer  string
	Lines []string
	Err   error
}

func KillSession(ctx context.Context, lc *peer.LocalClient, peerName, session string) error {
	if !proto.ValidSessionTarget(session) {
		return proto.BadInputf("invalid session name %q", session)
	}
	_, err := lc.CallTarget(ctx, peerName, peer.OpCPUKill, 0, peer.AppendMeta(nil, session), nil)
	return err
}

func ListSessions(ctx context.Context, lc *peer.LocalClient, peerName string) ([]PeerSessions, error) {
	if peerName != "" {
		rep, err := lc.CallTarget(ctx, peerName, peer.OpCPUList, 0, nil, nil)
		if err != nil {
			return nil, err
		}
		return []PeerSessions{{Peer: peerName, Lines: proto.SplitTSVLines(rep.Body)}}, nil
	}
	rep, err := lc.Call(ctx, peer.OpCPUList, 0, nil, nil)
	if err != nil {
		return nil, err
	}
	return decodePeerSessions(rep.Body)
}

const signalGraceTimeout = 2 * time.Second

func forwardSignalsLoop(sigs, graceSigs []os.Signal, sigName func(os.Signal) string, onSignal func(string), cancel func()) func() {
	ch := make(chan os.Signal, 4)
	signal.Notify(ch, sigs...)
	stopCh := make(chan struct{})
	exited := make(chan struct{})
	stopOnce := sync.OnceFunc(func() { signal.Stop(ch) })
	go func() {
		defer close(exited)
		defer stopOnce()
		var timer *time.Timer
		var grace <-chan time.Time
		defer func() {
			if timer != nil {
				timer.Stop()
			}
		}()
		forwarded := false
		for {
			select {
			case <-stopCh:
				return
			case <-grace:
				cancel()
				return
			case sig := <-ch:
				if forwarded {
					cancel()
					return
				}
				forwarded = true
				if name := sigName(sig); name != "" {
					onSignal(name)
				}
				if slices.Contains(graceSigs, sig) {
					timer = time.NewTimer(signalGraceTimeout)
					grace = timer.C
				}
			}
		}
	}()
	return sync.OnceFunc(func() {
		stopOnce()
		close(stopCh)
		<-exited
	})
}
