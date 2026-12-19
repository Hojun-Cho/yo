package cpu

import (
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"unicode/utf8"

	"github.com/Hojun-Cho/yo/internal/sys"
)

type spawnSpec struct {
	Caller   string
	Cwd      string
	Term     string
	Cmd      []string
	ExtraEnv []string
	PTY      bool
	Rows     uint16
	Cols     uint16
}

type resizeMode uint8

const (
	resizeOnly resizeMode = iota
	resizeResume
	resizeAttach
)

func (o *osProc) reap() {
	o.terminate()
	_ = o.close()
	_ = o.wait()
	o.finish()
}

func (o *osProc) pumpAndWait(emit func(typ byte, payload []byte) error) int32 {
	var ioWG sync.WaitGroup
	pumpReader := func(r io.Reader, typ byte) {
		defer ioWG.Done()
		buf := make([]byte, cpuReadChunkSize)
		for {
			n, err := r.Read(buf)
			if n > 0 {
				if emit(typ, buf[:n]) != nil {
					_ = o.close()
					return
				}
			}
			if err != nil {
				return
			}
		}
	}

	stdout, stderr := o.ioReaders()
	if stdout != nil {
		ioWG.Add(1)
		go pumpReader(stdout, cpuFrameStdout)
	}
	if stderr != nil {
		ioWG.Add(1)
		go pumpReader(stderr, cpuFrameStderr)
	}

	ioDone := make(chan struct{})
	go func() {
		ioWG.Wait()
		close(ioDone)
	}()

	defer o.finish()

	code := o.wait()
	<-ioDone
	return code
}

func (o *osProc) handleControlFrame(typ byte, payload []byte) bool {
	switch typ {
	case cpuFrameResize:
		if rows, cols, ok := decodeResize(payload); ok {
			o.resize(rows, cols, resizeOnly)
		}
		return true
	case cpuFrameSignal:
		o.signal(string(payload))
		return true
	}
	return false
}

func validEnvKey(k string) bool {
	if len(k) == 0 {
		return false
	}
	for i := range len(k) {
		c := k[i]
		alpha := (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || c == '_'
		digit := c >= '0' && c <= '9'
		if !alpha && (i == 0 || !digit) {
			return false
		}
	}
	return true
}

func validCPUExtraEnv(kv string) bool {
	if len(kv) == 0 || len(kv) > 512 || !utf8.ValidString(kv) || strings.ContainsAny(kv, "\x00\r\n") {
		return false
	}
	k, _, ok := strings.Cut(kv, "=")
	return ok && validEnvKey(k)
}

func validateExtraEnv(extra []string) error {
	if len(extra) > cpuMaxExtraEnv {
		return fmt.Errorf("too many extra env vars (%d)", len(extra))
	}
	for _, kv := range extra {
		if !validCPUExtraEnv(kv) {
			return fmt.Errorf("invalid extra env var %q", kv)
		}
	}
	return nil
}

func sanitizeTerm(raw string) string {
	term := strings.TrimSpace(raw)
	if term == "" || len(term) > 64 || strings.ContainsAny(term, "\x00\r\n=") {
		return "xterm-256color"
	}
	return term
}

func inheritedBaseEnv() []string {
	raw := os.Environ()
	out := make([]string, 0, len(raw))
	for _, kv := range raw {
		k, v, ok := strings.Cut(kv, "=")
		if !ok {
			continue
		}
		switch strings.ToUpper(k) {
		case "YO_CALLER", "PWD", "OLDPWD", "SHLVL":
			continue
		case "LANG":
			if sys.IsBareUTF8Locale(v) {
				continue
			}
		}
		out = append(out, kv)
	}
	return out
}

func appendCPUCallerEnv(env []string, spec spawnSpec) []string {
	caller := sys.SanitizeEnvValue(strings.TrimSpace(spec.Caller))
	if caller == "" {
		return env
	}
	return sys.MergeEnv(env, []string{"YO_CALLER=" + caller})
}

func resolveWorkDir(targetDir, fallbackHome, defaultRoot string) (string, error) {
	if targetDir != "" {
		fi, err := os.Stat(targetDir)
		if err != nil {
			return "", fmt.Errorf("chdir %s: %w", targetDir, err)
		}
		if !fi.IsDir() {
			return "", fmt.Errorf("chdir %s: not a directory", targetDir)
		}
		return targetDir, nil
	}
	if fallbackHome != "" {
		if fi, err := os.Stat(fallbackHome); err == nil && fi.IsDir() {
			return fallbackHome, nil
		}
	}
	return defaultRoot, nil
}

func prependWinLocalBin(home, pathEnv string) string {
	home = strings.TrimRight(sys.SanitizeEnvValue(strings.TrimSpace(home)), `\/`)
	norm := func(d string) string {
		d = strings.Trim(strings.TrimSpace(d), `"`)
		return strings.TrimRight(d, `\/`)
	}
	var out, prepended []string
	if home != "" {
		for _, rel := range [2]string{`\.local\bin`, `\go\bin`} {
			dir := home + rel
			out = append(out, dir)
			prepended = append(prepended, norm(dir))
		}
	}
	for raw := range strings.SplitSeq(pathEnv, ";") {
		d := sys.SanitizeEnvValue(strings.TrimSpace(raw))
		if d == "" {
			continue
		}
		nd := norm(d)
		dup := false
		for _, p := range prepended {
			if strings.EqualFold(nd, p) {
				dup = true
				break
			}
		}
		if dup {
			continue
		}
		out = append(out, d)
	}
	return strings.Join(out, ";")
}
