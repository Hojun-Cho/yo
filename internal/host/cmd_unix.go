//go:build !windows

package host

import (
	"bytes"
	"fmt"
	"os/exec"
	"strings"
)

const maxCmdStderrBytes = 16 << 10

type boundedBuffer struct {
	buf bytes.Buffer
	max int
}

func (b *boundedBuffer) Write(p []byte) (int, error) {
	n := len(p)
	rem := b.max - b.buf.Len()
	if rem <= 0 {
		return n, nil
	}
	if len(p) > rem {
		p = p[:rem]
	}
	_, _ = b.buf.Write(p)
	return n, nil
}

func formatCmdErr(label string, err error, out []byte) error {
	msg := strings.TrimSpace(string(out))
	if msg != "" {
		if label != "" {
			return fmt.Errorf("%s: %w (%s)", label, err, msg)
		}
		return fmt.Errorf("%w (%s)", err, msg)
	}
	if label != "" {
		return fmt.Errorf("%s: %w", label, err)
	}
	return err
}

func runCmdBounded(cmd *exec.Cmd, maxOut, maxErr int) (stdout, stderr []byte, err error) {
	var outBuf, errBuf *boundedBuffer
	if maxOut > 0 {
		outBuf = &boundedBuffer{max: maxOut}
		cmd.Stdout = outBuf
	}
	if maxErr > 0 {
		errBuf = &boundedBuffer{max: maxErr}
		cmd.Stderr = errBuf
	}
	err = cmd.Run()
	if outBuf != nil {
		stdout = outBuf.buf.Bytes()
	}
	if errBuf != nil {
		stderr = errBuf.buf.Bytes()
	}
	return stdout, stderr, err
}
