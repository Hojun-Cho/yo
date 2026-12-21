//go:build windows

package cpu

import (
	"cmp"
	"fmt"
	"io"
	"math"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/Hojun-Cho/yo/internal/sys"
)

type winProcState uint8

const (
	winProcRunning winProcState = iota
	winProcClosing
	winProcReaped
	winProcClosed
)

func (s winProcState) reaped() bool { return s == winProcReaped || s == winProcClosed }
func (s winProcState) closed() bool { return s == winProcClosing || s == winProcClosed }

type ptyResizeState uint8

const (
	ptyResizeIdle ptyResizeState = iota
	ptyResizeRunning
	ptyResizeRedrawPending
)

type osProc struct {
	mu      sync.Mutex
	writeMu sync.Mutex
	procH   windows.Handle
	job     windows.Handle
	state   winProcState
	hasPTY  bool
	stdinW  *os.File
	stdoutR *os.File
	stderrR *os.File
	intWG   sync.WaitGroup

	ptyMu       sync.Mutex
	hpc         windows.Handle
	ptySize     windows.Coord
	wantSize    windows.Coord
	resizeState ptyResizeState
	ptyWG       sync.WaitGroup

	decFlags atomic.Uint32
	pasteEnc w32PasteEncoder
}

func (o *osProc) resetInput() {
	if !o.hasPTY {
		return
	}
	o.mu.Lock()
	f := o.stdinW
	if o.state.closed() {
		f = nil
	}
	o.mu.Unlock()
	o.writeMu.Lock()
	var emit func([]byte) error
	if f != nil {
		emit = func(p []byte) error {
			_, err := f.Write(p)
			return err
		}
	}
	active := o.decFlags.Load() == (decMode2004 | decMode9001)
	o.pasteEnc.reset(active, emit)
	o.writeMu.Unlock()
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
	if o.state.closed() {
		f = nil
	}
	o.mu.Unlock()
	if f == nil {
		return
	}
	o.writeMu.Lock()
	var err error
	if pty && o.hasPTY {
		active := o.decFlags.Load() == (decMode2004 | decMode9001)
		err = o.pasteEnc.write(b, active, func(p []byte) error {
			_, werr := f.Write(p)
			return werr
		})
	} else {
		_, err = f.Write(b)
	}
	o.writeMu.Unlock()
	if err != nil && !pty {
		o.closeStdin()
	}
}

func (o *osProc) ioReaders() (stdout, stderr io.Reader) {
	if o.stdoutR != nil {
		if o.hasPTY {
			stdout = &decModeReader{r: o.stdoutR, flags: &o.decFlags}
		} else {
			stdout = o.stdoutR
		}
	}
	if !o.hasPTY && o.stderrR != nil {
		stderr = o.stderrR
	}
	return stdout, stderr
}

func (o *osProc) resize(rows, cols uint16, mode resizeMode) {
	if mode == resizeOnly && (rows == 0 || cols == 0) {
		return
	}
	var coord windows.Coord
	if rows > 0 && cols > 0 {
		coord = winCoord(rows, cols)
	}
	o.queuePTYResize(coord, mode == resizeAttach)
}

func closeFileNow(f *os.File) {
	if f != nil {
		_ = f.SetDeadline(time.Now())
		_ = f.Close()
	}
}

var winPipeSecurityDescriptor = sync.OnceValues(func() (*windows.SECURITY_DESCRIPTOR, error) {
	sddl, err := sys.CurrentUserSDDL()
	if err != nil {
		return nil, err
	}
	return windows.SecurityDescriptorFromString(sddl)
})

func newOverlappedPipe(readOverlapped bool) (r, w *os.File, err error) {
	sd, err := winPipeSecurityDescriptor()
	if err != nil {
		return nil, nil, err
	}
	pipeName := `\\.\pipe\yo-io-` + sys.RandHex()
	name16, err := windows.UTF16PtrFromString(pipeName)
	if err != nil {
		return nil, nil, err
	}
	sa := &windows.SecurityAttributes{
		Length:             uint32(unsafe.Sizeof(windows.SecurityAttributes{})),
		SecurityDescriptor: sd,
	}
	var openMode, clientAccess uint32
	if readOverlapped {
		openMode = windows.PIPE_ACCESS_INBOUND | windows.FILE_FLAG_FIRST_PIPE_INSTANCE | windows.FILE_FLAG_OVERLAPPED
		clientAccess = windows.GENERIC_WRITE
	} else {
		openMode = windows.PIPE_ACCESS_OUTBOUND | windows.FILE_FLAG_FIRST_PIPE_INSTANCE | windows.FILE_FLAG_OVERLAPPED
		clientAccess = windows.GENERIC_READ
	}
	srvH, err := windows.CreateNamedPipe(
		name16,
		openMode,
		windows.PIPE_TYPE_BYTE|windows.PIPE_READMODE_BYTE|windows.PIPE_WAIT|windows.PIPE_REJECT_REMOTE_CLIENTS,
		1,
		64<<10,
		64<<10,
		0,
		sa,
	)
	runtime.KeepAlive(sd)
	if err != nil {
		return nil, nil, fmt.Errorf("CreateNamedPipe: %w", err)
	}
	cliH, err := windows.CreateFile(name16, clientAccess, 0, nil, windows.OPEN_EXISTING, 0, 0)
	if err != nil {
		_ = windows.CloseHandle(srvH)
		return nil, nil, fmt.Errorf("CreateFile pipe: %w", err)
	}
	srvF := os.NewFile(uintptr(srvH), pipeName)
	cliF := os.NewFile(uintptr(cliH), pipeName)
	if readOverlapped {
		return srvF, cliF, nil
	}
	return cliF, srvF, nil
}

func (o *osProc) closeStdin() {
	o.mu.Lock()
	w := o.stdinW
	if !o.hasPTY {
		o.stdinW = nil
	}
	o.mu.Unlock()
	if !o.hasPTY {
		closeFileNow(w)
	}
}

func (o *osProc) closeJobLocked() {
	if o.job != 0 {
		_ = windows.CloseHandle(o.job)
		o.job = 0
	}
}

func (o *osProc) closePTY() {
	o.ptyMu.Lock()
	hpc := o.hpc
	o.hpc = 0
	o.ptyMu.Unlock()
	o.ptyWG.Wait()
	if hpc != 0 {
		windows.ClosePseudoConsole(hpc)
	}
}

func (o *osProc) close() error {
	o.mu.Lock()
	if o.state.closed() {
		o.mu.Unlock()
		return nil
	}
	if o.state == winProcReaped {
		o.state = winProcClosed
	} else {
		o.state = winProcClosing
	}
	inW, outR, errR := o.stdinW, o.stdoutR, o.stderrR
	o.stdinW, o.stdoutR, o.stderrR = nil, nil, nil
	o.mu.Unlock()

	closeFileNow(inW)
	o.intWG.Wait()
	closeFileNow(outR)
	closeFileNow(errR)
	o.closePTY()
	return nil
}

func winCoord(rows, cols uint16) windows.Coord {
	return windows.Coord{
		X: int16(min(cols, math.MaxInt16)),
		Y: int16(min(rows, math.MaxInt16)),
	}
}

func (o *osProc) queuePTYResize(coord windows.Coord, redraw bool) {
	if !o.hasPTY {
		return
	}
	o.mu.Lock()
	reaped := o.state.reaped()
	o.mu.Unlock()
	if reaped {
		return
	}
	o.ptyMu.Lock()
	if o.hpc == 0 {
		o.ptyMu.Unlock()
		return
	}
	if coord.X > 0 && coord.Y > 0 {
		o.wantSize = coord
	}
	if o.resizeState == ptyResizeIdle {
		if redraw {
			o.resizeState = ptyResizeRedrawPending
			o.ptyWG.Add(1)
			go o.runPTYResize()
		} else if o.wantSize != o.ptySize {
			o.resizeState = ptyResizeRunning
			o.ptyWG.Add(1)
			go o.runPTYResize()
		}
	} else if redraw {
		o.resizeState = ptyResizeRedrawPending
	}
	o.ptyMu.Unlock()
}

func (o *osProc) runPTYResize() {
	defer o.ptyWG.Done()
	for {
		o.ptyMu.Lock()
		hpc := o.hpc
		if hpc == 0 || (o.wantSize == o.ptySize && o.resizeState != ptyResizeRedrawPending) {
			o.resizeState = ptyResizeIdle
			o.ptyMu.Unlock()
			return
		}
		cur := o.ptySize
		want := o.wantSize
		redraw := o.resizeState == ptyResizeRedrawPending
		o.resizeState = ptyResizeRunning
		o.ptyMu.Unlock()

		if want != cur {
			if err := windows.ResizePseudoConsole(hpc, want); err != nil {
				o.ptyMu.Lock()
				o.resizeState = ptyResizeIdle
				o.ptyMu.Unlock()
				return
			}
			o.ptyMu.Lock()
			o.ptySize = want
			o.ptyMu.Unlock()
			continue
		}
		if redraw && cur.X > 0 && cur.Y > 0 {
			alt := cur
			if alt.X > 1 {
				alt.X--
			} else {
				alt.X = 2
			}
			if err := windows.ResizePseudoConsole(hpc, alt); err != nil {
				o.ptyMu.Lock()
				o.resizeState = ptyResizeIdle
				o.ptyMu.Unlock()
				return
			}
			if err := windows.ResizePseudoConsole(hpc, cur); err != nil {
				o.ptyMu.Lock()
				o.resizeState = ptyResizeIdle
				o.ptyMu.Unlock()
				return
			}
		}
	}
}

func (o *osProc) finish() {
	o.closeStdin()
	_ = o.close()
}

func (o *osProc) terminate() {
	o.mu.Lock()
	if o.state.reaped() {
		o.mu.Unlock()
		o.closeStdin()
		_ = o.close()
		return
	}
	if o.job != 0 {
		_ = windows.TerminateJobObject(o.job, 1)
	} else if o.procH != 0 {
		_ = windows.TerminateProcess(o.procH, 1)
	}
	o.mu.Unlock()
	o.closeStdin()
}

func (o *osProc) signal(sigName string) {
	switch strings.ToUpper(strings.TrimSpace(sigName)) {
	case "INT":
		if o.hasPTY {
			o.mu.Lock()
			if o.state.closed() || o.stdinW == nil {
				o.mu.Unlock()
				return
			}
			w := o.stdinW
			o.intWG.Add(1)
			o.mu.Unlock()
			go func() {
				defer o.intWG.Done()
				o.writeMu.Lock()
				active := o.decFlags.Load() == (decMode2004 | decMode9001)
				o.pasteEnc.reset(active, func(p []byte) error {
					_, err := w.Write(p)
					return err
				})
				_, _ = w.Write([]byte{0x03})
				o.writeMu.Unlock()
			}()
		} else {
			o.terminate()
		}
	case "TERM", "HUP", "QUIT":
		o.terminate()
	}
}

func (o *osProc) wait() int32 {
	o.mu.Lock()
	h := o.procH
	o.mu.Unlock()
	if h == 0 {
		return 1
	}

	var exitCode uint32
	if _, err := windows.WaitForSingleObject(h, windows.INFINITE); err != nil {
		exitCode = 1
	} else if err := windows.GetExitCodeProcess(h, &exitCode); err != nil {
		exitCode = 1
	}

	o.mu.Lock()
	if o.state == winProcClosing {
		o.state = winProcClosed
	} else {
		o.state = winProcReaped
	}
	if o.procH == h {
		_ = windows.CloseHandle(h)
		o.procH = 0
	}
	o.closeJobLocked()
	o.mu.Unlock()

	o.closePTY()
	return int32(exitCode)
}

func resolveWinProg(prog, workDir, pathEnv, pathext string) (string, error) {
	exts := strings.Split(cmp.Or(pathext, ".COM;.EXE;.BAT;.CMD"), ";")
	hasExt := false
	if progExt := filepath.Ext(prog); progExt != "" {
		for _, ext := range exts {
			if strings.EqualFold(progExt, strings.TrimSpace(ext)) {
				hasExt = true
				break
			}
		}
	}
	findInDir := func(dir, name string) (string, bool) {
		if hasExt {
			cand := filepath.Join(dir, name)
			if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
				return cand, true
			}
			return "", false
		}
		for _, ext := range exts {
			ext = strings.TrimSpace(ext)
			if ext == "" {
				continue
			}
			cand := filepath.Join(dir, name+ext)
			if fi, err := os.Stat(cand); err == nil && !fi.IsDir() {
				return cand, true
			}
		}
		return "", false
	}

	if strings.ContainsAny(prog, `/\`) {
		p := prog
		if !filepath.IsAbs(p) && workDir != "" {
			p = filepath.Join(workDir, p)
		}
		if cand, ok := findInDir(filepath.Dir(p), filepath.Base(p)); ok {
			return cand, nil
		}
		if fi, err := os.Stat(p); err == nil && !fi.IsDir() {
			return p, nil
		}
		return "", fmt.Errorf("exec %q: %w", prog, os.ErrNotExist)
	}

	for dir := range strings.SplitSeq(pathEnv, ";") {
		dir = strings.Trim(strings.TrimSpace(dir), `"`)
		if !filepath.IsAbs(dir) {
			continue
		}
		if cand, ok := findInDir(dir, prog); ok {
			return cand, nil
		}
	}
	resolved, err := exec.LookPath(prog)
	if err != nil {
		return "", err
	}
	return resolved, nil
}

func resolveWinStart(cwd, home, prog string, progArgs []string, pathEnv, pathext, comspec string) (workDir, resolved string, args []string, rawCmdLine string, err error) {
	workDir, err = resolveWorkDir(cwd, home, `C:\`)
	if err != nil {
		return "", "", nil, "", err
	}
	resolved, err = resolveWinProg(prog, workDir, pathEnv, pathext)
	if err != nil {
		return "", "", nil, "", err
	}
	switch strings.ToLower(filepath.Ext(resolved)) {
	case ".bat", ".cmd":
		cs := cmp.Or(comspec, `C:\Windows\System32\cmd.exe`)
		rawCmdLine, err = buildBatchCmdLine(cs, resolved, progArgs)
		if err != nil {
			return "", "", nil, "", err
		}
		resolved = cs
		progArgs = nil
	}
	return workDir, resolved, progArgs, rawCmdLine, nil
}

func startOSProcess(spec spawnSpec) (*osProc, error) {
	u, err := user.Current()
	if err != nil {
		return nil, err
	}

	baseEnv := inheritedBaseEnv()
	home := cmp.Or(u.HomeDir, lookupUserEnv(baseEnv, "USERPROFILE"), `C:\`)
	overrides := []string{
		"HOME=" + sys.SanitizeEnvValue(home),
		"USER=" + sys.SanitizeEnvValue(u.Username),
		"TERM=" + spec.Term,
		"PATH=" + sys.BuildUserPath(home, []string{".local/bin", "go/bin"}, strings.Split(lookupUserEnv(baseEnv, "PATH"), ";")),
	}
	env := sys.MergeEnv(baseEnv, overrides)
	env = appendCPUCallerEnv(env, spec)
	env = sys.MergeEnv(env, spec.ExtraEnv)

	shell := lookupUserEnv(baseEnv, "SHELL")
	if strings.HasPrefix(shell, "/") {
		shell = ""
	}
	prog := cmp.Or(shell, resolveDefaultShell())
	var progArgs []string
	if len(spec.Cmd) > 0 {
		prog = spec.Cmd[0]
		progArgs = spec.Cmd[1:]
	}

	workDir, resolved, progArgs, rawCmdLine, err := resolveWinStart(
		spec.Cwd,
		home,
		prog,
		progArgs,
		lookupUserEnv(env, "PATH"),
		lookupUserEnv(env, "PATHEXT"),
		lookupUserEnv(env, "COMSPEC"),
	)
	if err != nil {
		return nil, err
	}

	job, err := newKillOnCloseJob()
	if err != nil {
		return nil, err
	}

	if spec.PTY {
		return startWinPTY(resolved, progArgs, rawCmdLine, workDir, env, job, spec.Rows, spec.Cols)
	}
	return startWinPipe(resolved, progArgs, rawCmdLine, workDir, env, job)
}

func startWinPTY(resolved string, progArgs []string, rawCmdLine, workDir string, env []string, job windows.Handle, rows, cols uint16) (*osProc, error) {
	if rows == 0 {
		rows = 24
	}
	if cols == 0 {
		cols = 80
	}
	var inPipeR, inPipeW, outPipeR, outPipeW *os.File
	var hpc windows.Handle
	ok := false
	defer func() {
		if !ok {
			if outPipeR != nil {
				_ = outPipeR.Close()
			}
			if hpc != 0 {
				windows.ClosePseudoConsole(hpc)
			}
			for _, f := range []*os.File{inPipeR, inPipeW, outPipeW} {
				if f != nil {
					_ = f.Close()
				}
			}
			_ = windows.CloseHandle(job)
		}
	}()

	var err error
	if inPipeR, inPipeW, err = newOverlappedPipe(false); err != nil {
		return nil, err
	}
	if outPipeR, outPipeW, err = newOverlappedPipe(true); err != nil {
		return nil, err
	}
	coord := winCoord(rows, cols)
	err = windows.CreatePseudoConsole(coord, windows.Handle(inPipeR.Fd()), windows.Handle(outPipeW.Fd()), 0, &hpc)
	runtime.KeepAlive(inPipeR)
	runtime.KeepAlive(outPipeW)
	if err != nil {
		return nil, fmt.Errorf("CreatePseudoConsole: %w", err)
	}
	_ = inPipeR.Close()
	inPipeR = nil
	_ = outPipeW.Close()
	outPipeW = nil

	procH, err := startSuspendedInJob(winStartSpec{
		exe:     resolved,
		args:    progArgs,
		cmdLine: rawCmdLine,
		workDir: workDir,
		env:     env,
		hpc:     hpc,
	}, job)
	if err != nil {
		return nil, fmt.Errorf("CreateProcess(%s): %w", resolved, err)
	}
	ok = true
	return &osProc{
		procH:    procH,
		job:      job,
		hasPTY:   true,
		hpc:      hpc,
		ptySize:  coord,
		wantSize: coord,
		stdinW:   inPipeW,
		stdoutR:  outPipeR,
	}, nil
}

func startWinPipe(resolved string, progArgs []string, rawCmdLine, workDir string, env []string, job windows.Handle) (*osProc, error) {
	var stdinR, stdinW, stdoutR, stdoutW, stderrR, stderrW *os.File
	ok := false
	defer func() {
		if !ok {
			for _, f := range []*os.File{stdinR, stdinW, stdoutR, stdoutW, stderrR, stderrW} {
				if f != nil {
					_ = f.Close()
				}
			}
			_ = windows.CloseHandle(job)
		}
	}()

	var err error
	if stdinR, stdinW, err = newOverlappedPipe(false); err != nil {
		return nil, err
	}
	if stdoutR, stdoutW, err = newOverlappedPipe(true); err != nil {
		return nil, err
	}
	if stderrR, stderrW, err = newOverlappedPipe(true); err != nil {
		return nil, err
	}

	procH, err := startSuspendedInJob(winStartSpec{
		exe:     resolved,
		args:    progArgs,
		cmdLine: rawCmdLine,
		workDir: workDir,
		env:     env,
		std:     [3]*os.File{stdinR, stdoutW, stderrW},
		flags:   windows.CREATE_NO_WINDOW,
	}, job)
	for _, f := range []*os.File{stdinR, stdoutW, stderrW} {
		_ = f.Close()
	}
	stdinR, stdoutW, stderrW = nil, nil, nil
	if err != nil {
		return nil, fmt.Errorf("CreateProcess(%s): %w", resolved, err)
	}
	ok = true
	return &osProc{
		procH:   procH,
		job:     job,
		stdinW:  stdinW,
		stdoutR: stdoutR,
		stderrR: stderrR,
	}, nil
}
