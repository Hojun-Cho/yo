//go:build windows

package cpu

import (
	"cmp"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"unicode/utf16"
	"unicode/utf8"
	"unsafe"

	"golang.org/x/sys/windows"

	"github.com/Hojun-Cho/yo/internal/sys"
)

var (
	procReadConsoleInputW         = sys.ModKernel32.NewProc("ReadConsoleInputW")
	procUpdateProcThreadAttribute = sys.ModKernel32.NewProc("UpdateProcThreadAttribute")
)

func resolveDefaultShell() string {
	for _, sh := range []string{"pwsh.exe", "powershell.exe"} {
		if p, err := exec.LookPath(sh); err == nil && p != "" {
			return p
		}
	}
	return cmp.Or(os.Getenv("COMSPEC"), `C:\Windows\System32\cmd.exe`)
}

func quoteBatchArg(s string) (string, error) {
	if strings.ContainsAny(s, "\r\n\x00\"%") {
		return "", fmt.Errorf("batch argument %q contains unsupported cmd.exe metacharacter", s)
	}
	return `"` + s + `"`, nil
}

func buildBatchCmdLine(comspec, script string, args []string) (string, error) {
	var inner strings.Builder
	qs, err := quoteBatchArg(script)
	if err != nil {
		return "", err
	}
	inner.WriteString(qs)
	for _, a := range args {
		qa, err := quoteBatchArg(a)
		if err != nil {
			return "", err
		}
		inner.WriteByte(' ')
		inner.WriteString(qa)
	}
	return syscall.EscapeArg(comspec) + ` /d /c "` + inner.String() + `"`, nil
}

func buildCmdLine(prog string, args []string) string {
	var b strings.Builder
	b.WriteString(syscall.EscapeArg(prog))
	for _, a := range args {
		b.WriteByte(' ')
		b.WriteString(syscall.EscapeArg(a))
	}
	return b.String()
}

func newKillOnCloseJob() (windows.Handle, error) {
	job, err := windows.CreateJobObject(nil, nil)
	if err != nil {
		return 0, err
	}
	var info windows.JOBOBJECT_EXTENDED_LIMIT_INFORMATION
	info.BasicLimitInformation.LimitFlags = windows.JOB_OBJECT_LIMIT_KILL_ON_JOB_CLOSE
	if _, err := windows.SetInformationJobObject(
		job,
		windows.JobObjectExtendedLimitInformation,
		uintptr(unsafe.Pointer(&info)),
		uint32(unsafe.Sizeof(info)),
	); err != nil {
		_ = windows.CloseHandle(job)
		return 0, err
	}
	return job, nil
}

func encodeEnvBlock(env []string) []uint16 {
	var b []uint16
	for _, s := range env {
		if strings.IndexByte(s, 0) >= 0 {
			continue
		}
		b = append(b, utf16.Encode([]rune(s))...)
		b = append(b, 0)
	}
	if len(b) == 0 {
		b = append(b, 0)
	}
	b = append(b, 0)
	return b
}

type winStartSpec struct {
	exe     string
	args    []string
	cmdLine string
	workDir string
	env     []string
	std     [3]*os.File
	hpc     windows.Handle
	flags   uint32
}

type winInheritedHandles struct {
	std       [3]windows.Handle
	list      []windows.Handle
	closeDups []windows.Handle
}

func (h *winInheritedHandles) cleanup() {
	for _, ch := range h.closeDups {
		_ = windows.CloseHandle(ch)
	}
	h.closeDups = nil
}

func prepareInheritedHandles(std [3]*os.File) (*winInheritedHandles, error) {
	curProc := windows.CurrentProcess()
	h := &winInheritedHandles{}
	for i, f := range std {
		var dup windows.Handle
		if err := windows.DuplicateHandle(curProc, windows.Handle(f.Fd()), curProc, &dup, 0, true, windows.DUPLICATE_SAME_ACCESS); err != nil {
			h.cleanup()
			return nil, fmt.Errorf("DuplicateHandle stdio[%d]: %w", i, err)
		}
		h.closeDups = append(h.closeDups, dup)
		h.std[i] = dup
		h.list = append(h.list, dup)
	}
	return h, nil
}

func startSuspendedInJob(spec winStartSpec, job windows.Handle) (windows.Handle, error) {
	if job == 0 {
		return 0, errors.New("missing job object")
	}
	exe16, err := windows.UTF16PtrFromString(spec.exe)
	if err != nil {
		return 0, err
	}
	rawCmdLine := spec.cmdLine
	if rawCmdLine == "" {
		rawCmdLine = buildCmdLine(spec.exe, spec.args)
	}
	cmdLine16, err := windows.UTF16PtrFromString(rawCmdLine)
	if err != nil {
		return 0, err
	}
	var workDir16 *uint16
	if spec.workDir != "" {
		workDir16, err = windows.UTF16PtrFromString(spec.workDir)
		if err != nil {
			return 0, err
		}
	}
	envUTF16 := encodeEnvBlock(spec.env)

	createSuspended := func() (windows.ProcessInformation, error) {
		syscall.ForkLock.Lock()
		defer syscall.ForkLock.Unlock()

		var pinner runtime.Pinner
		defer pinner.Unpin()
		pinner.Pin(exe16)
		pinner.Pin(cmdLine16)
		if workDir16 != nil {
			pinner.Pin(workDir16)
		}
		envBlock := &envUTF16[0]
		pinner.Pin(envBlock)

		var siEx windows.StartupInfoEx
		siEx.StartupInfo.Cb = uint32(unsafe.Sizeof(siEx))

		al, aerr := windows.NewProcThreadAttributeList(1)
		if aerr != nil {
			return windows.ProcessInformation{}, aerr
		}
		defer al.Delete()

		inherit := false
		if spec.hpc != 0 {
			r1, _, callErr := procUpdateProcThreadAttribute.Call(
				uintptr(unsafe.Pointer(al.List())),
				0,
				windows.PROC_THREAD_ATTRIBUTE_PSEUDOCONSOLE,
				uintptr(spec.hpc),
				unsafe.Sizeof(spec.hpc),
				0,
				0,
			)
			if r1 == 0 {
				return windows.ProcessInformation{}, fmt.Errorf("UpdateProcThreadAttribute: %w", callErr)
			}
		} else {
			handles, herr := prepareInheritedHandles(spec.std)
			if herr != nil {
				return windows.ProcessInformation{}, herr
			}
			defer handles.cleanup()
			siEx.StartupInfo.Flags = windows.STARTF_USESTDHANDLES
			siEx.StartupInfo.StdInput = handles.std[0]
			siEx.StartupInfo.StdOutput = handles.std[1]
			siEx.StartupInfo.StdErr = handles.std[2]
			pinner.Pin(&handles.list[0])
			if err := al.Update(windows.PROC_THREAD_ATTRIBUTE_HANDLE_LIST, unsafe.Pointer(&handles.list[0]), uintptr(len(handles.list))*unsafe.Sizeof(handles.list[0])); err != nil {
				return windows.ProcessInformation{}, fmt.Errorf("UpdateProcThreadAttribute: %w", err)
			}
			inherit = true
		}
		siEx.ProcThreadAttributeList = al.List()

		flags := spec.flags | windows.CREATE_SUSPENDED | windows.EXTENDED_STARTUPINFO_PRESENT | windows.CREATE_UNICODE_ENVIRONMENT
		var pi windows.ProcessInformation
		if err := windows.CreateProcess(exe16, cmdLine16, nil, nil, inherit, flags, envBlock, workDir16, &siEx.StartupInfo, &pi); err != nil {
			return windows.ProcessInformation{}, err
		}
		return pi, nil
	}

	pi, err := createSuspended()
	if err != nil {
		return 0, err
	}

	cleanupFailed := func(cerr error) (windows.Handle, error) {
		_ = windows.TerminateProcess(pi.Process, 1)
		_ = windows.CloseHandle(pi.Thread)
		_ = windows.CloseHandle(pi.Process)
		return 0, cerr
	}
	if err := windows.AssignProcessToJobObject(job, pi.Process); err != nil {
		return cleanupFailed(fmt.Errorf("AssignProcessToJobObject: %w", err))
	}
	if _, err := windows.ResumeThread(pi.Thread); err != nil {
		return cleanupFailed(fmt.Errorf("ResumeThread: %w", err))
	}
	_ = windows.CloseHandle(pi.Thread)
	return pi.Process, nil
}

func lookupUserEnv(env []string, key string) string {
	for _, entry := range env {
		k, v, ok := strings.Cut(entry, "=")
		if ok && strings.EqualFold(k, key) {
			return v
		}
	}
	return ""
}

const (
	winConsoleKeyEvent        = 0x0001
	winConsoleWindowSizeEvent = 0x0004
)

type winInputRecord struct {
	EventType uint16
	_pad      uint16
	Data      [16]byte
}

var _ [20]struct{} = [unsafe.Sizeof(winInputRecord{})]struct{}{}

func decodeWinConsoleRecords(recs []winInputRecord, pendingSurr *uint16) (text []byte, resized bool) {
	for i := range recs {
		rec := &recs[i]
		switch rec.EventType {
		case winConsoleKeyEvent:
			if binary.LittleEndian.Uint32(rec.Data[0:4]) == 0 {
				continue
			}
			ch := binary.LittleEndian.Uint16(rec.Data[10:12])
			rep := max(int(binary.LittleEndian.Uint16(rec.Data[4:6])), 1)
			if ch == 0 {
				const (
					winCtrlMask = 0x0004 | 0x0008
					vkSpace     = 0x20
					vkKey2      = 0x32
				)
				vk := binary.LittleEndian.Uint16(rec.Data[6:8])
				ctrl := binary.LittleEndian.Uint32(rec.Data[12:16]) & winCtrlMask
				if ctrl == 0 || (vk != vkSpace && vk != vkKey2) {
					continue
				}
				for range rep {
					text = append(text, 0)
				}
				continue
			}
			for range rep {
				if *pendingSurr != 0 {
					hi := *pendingSurr
					*pendingSurr = 0
					if ch >= 0xDC00 && ch <= 0xDFFF {
						text = utf8.AppendRune(text, utf16.DecodeRune(rune(hi), rune(ch)))
						continue
					}
					text = utf8.AppendRune(text, utf8.RuneError)
				}
				if ch >= 0xD800 && ch <= 0xDBFF {
					*pendingSurr = ch
					continue
				}
				if ch >= 0xDC00 && ch <= 0xDFFF {
					text = utf8.AppendRune(text, utf8.RuneError)
					continue
				}
				text = utf8.AppendRune(text, rune(ch))
			}
		case winConsoleWindowSizeEvent:
			resized = true
		}
	}
	return text, resized
}

type winConsoleReader struct {
	conin       windows.Handle
	stopEv      windows.Handle
	stdoutFD    int
	onResize    func(rows, cols uint16)
	lastRows    uint16
	lastCols    uint16
	pendingSurr uint16
	buf         []byte
	recs        [128]winInputRecord

	mu     sync.Mutex
	closed bool
	active int
}

func (r *winConsoleReader) acquireStopEv() (windows.Handle, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.closed || r.stopEv == 0 {
		return 0, false
	}
	r.active++
	return r.stopEv, true
}

func (r *winConsoleReader) releaseStopEv() {
	r.mu.Lock()
	r.active--
	var closeEv windows.Handle
	if r.closed && r.active == 0 && r.stopEv != 0 {
		closeEv = r.stopEv
		r.stopEv = 0
	}
	r.mu.Unlock()
	if closeEv != 0 {
		_ = windows.CloseHandle(closeEv)
	}
}

func (r *winConsoleReader) stop() {
	r.mu.Lock()
	if r.closed {
		r.mu.Unlock()
		return
	}
	r.closed = true
	ev := r.stopEv
	if ev != 0 {
		_ = windows.SetEvent(ev)
	}
	var closeEv windows.Handle
	if r.active == 0 && ev != 0 {
		closeEv = ev
		r.stopEv = 0
	}
	r.mu.Unlock()
	if closeEv != 0 {
		_ = windows.CloseHandle(closeEv)
	}
}

func (r *winConsoleReader) readBatch(stopEv windows.Handle, recs []winInputRecord) ([]byte, error) {
	hdls := [2]windows.Handle{stopEv, r.conin}
	for {
		w, err := windows.WaitForMultipleObjects(hdls[:], false, windows.INFINITE)
		if w != windows.WAIT_OBJECT_0+1 {
			if err != nil && w == windows.WAIT_FAILED {
				return nil, err
			}
			return nil, io.EOF
		}
		var nRead uint32
		r1, _, rerr := procReadConsoleInputW.Call(
			uintptr(r.conin),
			uintptr(unsafe.Pointer(&recs[0])),
			uintptr(len(recs)),
			uintptr(unsafe.Pointer(&nRead)),
		)
		if r1 == 0 {
			return nil, rerr
		}
		if nRead == 0 {
			continue
		}
		text, resized := decodeWinConsoleRecords(recs[:min(int(nRead), len(recs))], &r.pendingSurr)
		if resized && r.onResize != nil && r.stdoutFD >= 0 {
			if rows, cols, ok := sys.GetTerminalSize(r.stdoutFD); ok && rows > 0 && cols > 0 && (rows != r.lastRows || cols != r.lastCols) {
				r.lastRows, r.lastCols = rows, cols
				r.onResize(rows, cols)
			}
		}
		if len(text) > 0 {
			return text, nil
		}
	}
}

func (r *winConsoleReader) Read(p []byte) (int, error) {
	if len(r.buf) > 0 {
		n := copy(p, r.buf)
		r.buf = r.buf[n:]
		if len(r.buf) == 0 {
			r.buf = r.buf[:0]
		}
		return n, nil
	}
	if len(p) == 0 {
		return 0, nil
	}
	stopEv, ok := r.acquireStopEv()
	if !ok {
		return 0, io.EOF
	}
	defer r.releaseStopEv()

	text, err := r.readBatch(stopEv, r.recs[:])
	if err != nil {
		return 0, err
	}
	n := copy(p, text)
	if n < len(text) {
		r.buf = append(r.buf[:0], text[n:]...)
	}
	return n, nil
}

func watchTerminalResize(enabled bool, stdin io.Reader, stdinFD, stdoutFD int, stdinTTY bool, onResize func(rows, cols uint16)) (io.Reader, func() bool) {
	noop := func() bool { return false }
	if !enabled || !stdinTTY || stdinFD < 0 {
		return stdin, noop
	}
	conin := windows.Handle(stdinFD)
	var mode uint32
	if windows.GetConsoleMode(conin, &mode) != nil {
		return stdin, noop
	}
	stopEv, err := windows.CreateEvent(nil, 1, 0, nil)
	if err != nil {
		return stdin, noop
	}
	var lastRows, lastCols uint16
	if stdoutFD >= 0 {
		lastRows, lastCols, _ = sys.GetTerminalSize(stdoutFD)
	}
	r := &winConsoleReader{
		conin:    conin,
		stopEv:   stopEv,
		stdoutFD: stdoutFD,
		onResize: onResize,
		lastRows: lastRows,
		lastCols: lastCols,
	}
	stopOnce := sync.OnceFunc(r.stop)
	return r, func() bool {
		stopOnce()
		return true
	}
}

func detachSignals() []os.Signal {
	return []os.Signal{syscall.SIGTERM}
}

func forwardSignals(rawOK bool, onSignal func(name string), cancel func()) func() {
	sigs := []os.Signal{syscall.SIGTERM, os.Interrupt}
	graceSigs := []os.Signal{syscall.SIGTERM}
	if rawOK {
		graceSigs = sigs
	}
	return forwardSignalsLoop(sigs, graceSigs, func(sig os.Signal) string {
		if sig == os.Interrupt {
			return "INT"
		}
		return "TERM"
	}, onSignal, cancel)
}
