//go:build !windows

package cpu

import (
	"errors"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Hojun-Cho/yo/internal/sys"
)

type procState uint8

const (
	procRunning procState = iota
	procTerminating
	procKilled
	procReaped
	procReapedGrace
	procDone
)

const cpuMaxPostExitDrainBytes = 256 << 10

type osProc struct {
	mu        sync.Mutex
	cmd       *exec.Cmd
	ptyMaster *os.File
	stdinW    *os.File
	stdoutR   *os.File
	stderrR   *os.File
	state     procState
	killRoot  int
	killFG    int
	timer     *time.Timer
}

type unixPTYReader struct {
	o        *osProc
	f        *os.File
	draining bool
	drained  int
}

func (r *unixPTYReader) Read(p []byte) (int, error) {
	if !r.draining {
		n, err := r.f.Read(p)
		if n > 0 || !errors.Is(err, os.ErrDeadlineExceeded) {
			return n, err
		}
		r.o.mu.Lock()
		canDrain := r.o.ptyMaster != nil && r.o.state == procReaped
		r.o.mu.Unlock()
		if !canDrain {
			return 0, err
		}
		r.draining = true
	}
	if r.drained >= cpuMaxPostExitDrainBytes {
		return 0, io.EOF
	}
	r.o.mu.Lock()
	done := r.o.state == procDone || r.o.ptyMaster == nil
	r.o.mu.Unlock()
	if done {
		return 0, io.EOF
	}
	raw, err := r.f.SyscallConn()
	if err != nil {
		return 0, io.EOF
	}
	var (
		n    int
		rerr error
	)
	if cerr := raw.Control(func(fd uintptr) {
		for {
			n, rerr = unix.Read(int(fd), p)
			if rerr != unix.EINTR {
				return
			}
		}
	}); cerr != nil || n <= 0 {
		return 0, io.EOF
	}
	r.drained += n
	if rerr != nil {
		return n, io.EOF
	}
	return n, nil
}

func (o *osProc) writeStdin(b []byte, pty bool) {
	if len(b) == 0 {
		if !pty {
			o.closeStdin()
		}
		return
	}
	o.mu.Lock()
	f := o.stdinW
	if o.ptyMaster != nil {
		f = o.ptyMaster
	}
	o.mu.Unlock()
	if f == nil {
		return
	}
	if _, err := f.Write(b); err != nil && !pty {
		o.closeStdin()
	}
}

func (o *osProc) ioReaders() (stdout, stderr io.Reader) {
	if o.ptyMaster != nil {
		return &unixPTYReader{o: o, f: o.ptyMaster}, nil
	}
	if o.stdoutR != nil {
		stdout = o.stdoutR
	}
	if o.stderrR != nil {
		stderr = o.stderrR
	}
	return stdout, stderr
}

func (o *osProc) closeStdin() {
	o.mu.Lock()
	w := o.stdinW
	o.stdinW = nil
	o.mu.Unlock()
	if w != nil {
		_ = w.Close()
	}
}

func (o *osProc) close() error {
	o.mu.Lock()
	m, inW, outR, errR := o.ptyMaster, o.stdinW, o.stdoutR, o.stderrR
	o.ptyMaster, o.stdinW, o.stdoutR, o.stderrR = nil, nil, nil, nil
	o.mu.Unlock()
	if m != nil {
		_ = m.SetDeadline(time.Now())
		_ = m.Close()
	}
	if inW != nil {
		_ = inW.Close()
	}
	if outR != nil {
		_ = outR.SetReadDeadline(time.Now())
		_ = outR.Close()
	}
	if errR != nil {
		_ = errR.SetReadDeadline(time.Now())
		_ = errR.Close()
	}
	return nil
}

func (o *osProc) stopTimerLocked() bool {
	if o.timer == nil {
		return false
	}
	o.timer.Stop()
	o.timer = nil
	return true
}

func (o *osProc) killTrackedLocked() {
	curFG := o.foregroundPGIDLocked()
	if o.killRoot > 1 && (o.state < procReaped || pgidAlive(o.killRoot)) {
		_ = syscall.Kill(-o.killRoot, syscall.SIGKILL)
	}
	if curFG > 1 && curFG != o.killRoot {
		_ = syscall.Kill(-curFG, syscall.SIGKILL)
	}
	if o.killFG > 1 && o.killFG != o.killRoot && o.killFG != curFG && pgidAlive(o.killFG) {
		_ = syscall.Kill(-o.killFG, syscall.SIGKILL)
	}
}

func (o *osProc) finish() {
	o.mu.Lock()
	if (o.state == procTerminating || o.state == procReapedGrace) && o.stopTimerLocked() {
		o.killTrackedLocked()
	}
	o.state = procDone
	o.mu.Unlock()
	o.closeStdin()
	_ = o.close()
}

func (o *osProc) resize(rows, cols uint16, mode resizeMode) {
	if rows > 0 && cols > 0 {
		o.mu.Lock()
		if o.state < procReaped && o.ptyMaster != nil {
			_ = setWinsize(o.ptyMaster, rows, cols)
		}
		o.mu.Unlock()
	}
	if mode != resizeOnly {
		o.redraw()
	}
}

func (o *osProc) foregroundPGIDLocked() int {
	if o.ptyMaster == nil {
		return 0
	}
	var pgrp int
	if raw, err := o.ptyMaster.SyscallConn(); err == nil {
		_ = raw.Control(func(fd uintptr) {
			if pg, gerr := unix.IoctlGetInt(int(fd), unix.TIOCGPGRP); gerr == nil {
				pgrp = pg
			}
		})
	}
	return pgrp
}

func signalPGIDs(pid, fg int, sig syscall.Signal) {
	if fg > 1 && fg != pid {
		_ = syscall.Kill(-fg, sig)
	}
	if pid > 1 {
		_ = syscall.Kill(-pid, sig)
	}
}

func (o *osProc) redraw() {
	o.mu.Lock()
	defer o.mu.Unlock()
	if o.state >= procReaped || o.ptyMaster == nil {
		return
	}
	pgrp := o.foregroundPGIDLocked()
	if pgrp <= 1 {
		pgrp = o.cmd.Process.Pid
	}
	if pgrp > 1 {
		_ = syscall.Kill(-pgrp, syscall.SIGWINCH)
	}
}

func pgidAlive(pgid int) bool {
	return pgid > 1 && syscall.Kill(-pgid, 0) == nil
}

func (o *osProc) wait() int32 {
	code := exitCodeFromWaitErr(o.cmd.Wait())
	var (
		needClose bool
		wakePTY   *os.File
	)
	o.mu.Lock()
	if o.killRoot > 1 && !pgidAlive(o.killRoot) {
		o.killRoot = 0
	}
	if o.killFG > 1 && !pgidAlive(o.killFG) {
		o.killFG = 0
	}
	curFG := o.foregroundPGIDLocked()
	switch o.state {
	case procRunning:
		o.state = procReaped
		wakePTY = o.ptyMaster
	case procTerminating:
		if o.killRoot == 0 && o.killFG == 0 && (curFG <= 1 || !pgidAlive(curFG)) {
			o.stopTimerLocked()
			o.state = procReaped
			needClose = true
		} else {
			o.state = procReapedGrace
		}
	case procKilled:
		o.state = procReaped
		needClose = true
	case procDone:
	}
	o.mu.Unlock()
	if needClose {
		_ = o.close()
	} else if wakePTY != nil {
		_ = wakePTY.SetReadDeadline(time.Now())
	}
	return code
}

func (o *osProc) signal(sigName string) {
	name := strings.ToUpper(strings.TrimSpace(sigName))
	for _, p := range portableSignals {
		if p.name == name {
			o.mu.Lock()
			if o.state < procReaped {
				signalPGIDs(o.cmd.Process.Pid, o.foregroundPGIDLocked(), p.sig)
			}
			o.mu.Unlock()
			return
		}
	}
}

func (o *osProc) terminate() {
	o.mu.Lock()
	switch o.state {
	case procTerminating, procKilled, procReapedGrace, procDone:
		o.mu.Unlock()
		return
	case procReaped:
		o.killTrackedLocked()
		o.mu.Unlock()
		o.closeStdin()
		_ = o.close()
		return
	case procRunning:
		o.state = procTerminating
		pid := o.killRoot
		fg := o.foregroundPGIDLocked()
		o.killFG = fg
		if o.ptyMaster != nil {
			signalPGIDs(pid, fg, syscall.SIGHUP)
		}
		signalPGIDs(pid, fg, syscall.SIGTERM)
		var t *time.Timer
		t = time.AfterFunc(cpuTermGrace, func() {
			o.mu.Lock()
			if (o.state != procTerminating && o.state != procReapedGrace) || o.timer != t {
				o.mu.Unlock()
				return
			}
			o.timer = nil
			o.killTrackedLocked()
			if o.state == procReapedGrace {
				o.state = procReaped
			} else {
				o.state = procKilled
			}
			o.mu.Unlock()
			_ = o.close()
		})
		o.timer = t
		o.mu.Unlock()
		o.closeStdin()
	}
}

func startOSProcess(spec spawnSpec) (*osProc, error) {
	if spec.PTY {
		master, slave, err := platformOpenPTY(spec.Rows, spec.Cols)
		if err != nil {
			return nil, err
		}
		cmd, err := platformBuildCPUCommand(spec, slave)
		if err != nil {
			_ = slave.Close()
			_ = master.Close()
			return nil, err
		}
		err = cmd.Start()
		_ = slave.Close()
		if err != nil {
			_ = master.Close()
			return nil, err
		}
		return &osProc{
			cmd:       cmd,
			ptyMaster: master,
			killRoot:  cmd.Process.Pid,
		}, nil
	}

	var pipes [6]*os.File
	closeAll := func() {
		for _, f := range pipes {
			if f != nil {
				_ = f.Close()
			}
		}
	}
	var err error
	for i := 0; i < len(pipes); i += 2 {
		if pipes[i], pipes[i+1], err = os.Pipe(); err != nil {
			closeAll()
			return nil, err
		}
	}
	stdinR, stdinW, stdoutR, stdoutW, stderrR, stderrW := pipes[0], pipes[1], pipes[2], pipes[3], pipes[4], pipes[5]
	cmd, err := platformBuildCPUCommand(spec, nil)
	if err != nil {
		closeAll()
		return nil, err
	}
	cmd.Stdin = stdinR
	cmd.Stdout = stdoutW
	cmd.Stderr = stderrW
	err = cmd.Start()
	_ = stdinR.Close()
	_ = stdoutW.Close()
	_ = stderrW.Close()
	if err != nil {
		_ = stdinW.Close()
		_ = stdoutR.Close()
		_ = stderrR.Close()
		return nil, err
	}
	return &osProc{
		cmd:      cmd,
		stdinW:   stdinW,
		stdoutR:  stdoutR,
		stderrR:  stderrR,
		killRoot: cmd.Process.Pid,
	}, nil
}

func buildUnixCPUCommand(spec spawnSpec, homeDir, shell string, baseEnv []string, ptySlave *os.File) (*exec.Cmd, error) {
	loginShell := false
	prog := shell
	var progArgs []string
	if len(spec.Cmd) == 0 {
		loginShell = true
	} else {
		prog = spec.Cmd[0]
		progArgs = spec.Cmd[1:]
	}

	workDir, err := resolveWorkDir(spec.Cwd, homeDir, "/")
	if err != nil {
		return nil, err
	}

	env := sys.MergeEnv(inheritedBaseEnv(), baseEnv)
	env = sys.MergeEnv(env, []string{
		"SHELL=" + sys.SanitizeEnvValue(shell),
		"TERM=" + spec.Term,
		"PWD=" + sys.SanitizeEnvValue(workDir),
	})
	env = appendCPUCallerEnv(env, spec)
	env = sys.MergeEnv(env, spec.ExtraEnv)

	lookupProg := prog
	if strings.ContainsRune(prog, '/') && !filepath.IsAbs(prog) {
		lookupProg = filepath.Join(workDir, prog)
	}
	resolved := sys.LookPathInEnv(lookupProg, env)
	if resolved == "" {
		return nil, &exec.Error{Name: prog, Err: exec.ErrNotFound}
	}
	argv0 := prog
	if loginShell {
		argv0 = "-" + filepath.Base(resolved)
	}
	cmd := exec.Command(resolved, progArgs...)
	cmd.Args[0] = argv0
	cmd.Dir = workDir
	cmd.Env = env
	attr := &syscall.SysProcAttr{Setsid: true}
	if ptySlave != nil {
		cmd.Stdin = ptySlave
		cmd.Stdout = ptySlave
		cmd.Stderr = ptySlave
		attr.Setctty = true
		attr.Ctty = 0
	}
	cmd.SysProcAttr = attr
	return cmd, nil
}

var portableSignals = []struct {
	name string
	sig  syscall.Signal
}{
	{"INT", syscall.SIGINT},
	{"TERM", syscall.SIGTERM},
	{"HUP", syscall.SIGHUP},
	{"QUIT", syscall.SIGQUIT},
}

func exitCodeFromWaitErr(waitErr error) int32 {
	if waitErr == nil {
		return 0
	}
	ee, ok := errors.AsType[*exec.ExitError](waitErr)
	if !ok {
		return 1
	}
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok {
		if ws.Signaled() {
			return int32(128 + int(ws.Signal()))
		}
		return int32(ws.ExitStatus())
	}
	return int32(ee.ExitCode())
}

func setWinsize(f *os.File, rows, cols uint16) error {
	raw, err := f.SyscallConn()
	if err != nil {
		return err
	}
	var ioctlErr error
	if err := raw.Control(func(fd uintptr) {
		ioctlErr = unix.IoctlSetWinsize(int(fd), unix.TIOCSWINSZ, &unix.Winsize{Row: rows, Col: cols})
	}); err != nil {
		return err
	}
	return ioctlErr
}

func watchTerminalResize(enabled bool, stdin io.Reader, stdinFD, stdoutFD int, _ bool, onResize func(rows, cols uint16)) (io.Reader, func() bool) {
	noop := func() bool { return false }
	if !enabled {
		return stdin, noop
	}
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGWINCH)
	stopCh := make(chan struct{})
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stopCh:
				return
			case <-ch:
				if onResize != nil {
					var rows, cols uint16
					var ok bool
					if stdoutFD >= 0 {
						rows, cols, ok = sys.GetTerminalSize(stdoutFD)
					}
					if (!ok || rows == 0 || cols == 0) && stdinFD >= 0 && stdinFD != stdoutFD {
						rows, cols, ok = sys.GetTerminalSize(stdinFD)
					}
					if ok && rows > 0 && cols > 0 {
						onResize(rows, cols)
					}
				}
			}
		}
	}()
	stopOnce := sync.OnceFunc(func() {
		signal.Stop(ch)
		close(stopCh)
		<-done
	})
	return stdin, func() bool {
		stopOnce()
		return false
	}
}

func detachSignals() []os.Signal {
	return []os.Signal{syscall.SIGTERM, syscall.SIGHUP, syscall.SIGQUIT}
}

func forwardSignals(rawOK bool, onSignal func(name string), cancel func()) func() {
	sigs := []os.Signal{syscall.SIGTERM, syscall.SIGHUP, syscall.SIGINT, syscall.SIGQUIT}
	graceSigs := []os.Signal{syscall.SIGTERM, syscall.SIGHUP}
	if rawOK {
		graceSigs = sigs
	}
	name := func(sig os.Signal) string {
		for _, p := range portableSignals {
			if p.sig == sig {
				return p.name
			}
		}
		return ""
	}
	return forwardSignalsLoop(sigs, graceSigs, name, onSignal, cancel)
}
