//go:build !windows

package cpu_test

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/aan"
	"github.com/Hojun-Cho/yo/internal/cpu"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
)

func TestUnixPipeExec(t *testing.T) {
	t.Parallel()
	workDir := t.TempDir()
	realWorkDir, err := filepath.EvalSymlinks(workDir)
	if err != nil {
		realWorkDir = workDir
	}
	selfNode := rpctest.NewNode(t, "box", "100.64.0.2:9419", "", nil)
	_, _, sockPath, _ := startTestCPUServer(t, selfNode, "mac")

	var stdout, stderr bytes.Buffer
	res, err := cpu.RunClient(context.Background(), cpu.ClientOptions{
		SocketPath: sockPath,
		Peer:       "box",
		LocalCwd:   "/n/box" + workDir,
		Cmd: []string{
			"sh", "-c",
			`printf 'pwd=%s caller=%s\n' "$(pwd -P)" "$YO_CALLER"; cat; echo "err-line" >&2; exit 7`,
		},
		Stdin:  strings.NewReader("stdin-line\n"),
		Stdout: &stdout,
		Stderr: &stderr,
	})
	if err != nil || res.ExitCode != 7 || res.Detached {
		t.Fatalf("RunClient = (%+v, %v), want (exit 7, detached=false, nil)", res, err)
	}
	wantOut := "pwd=" + realWorkDir + " caller=mac\nstdin-line\n"
	if stdout.String() != wantOut {
		t.Errorf("stdout = %q, want %q", stdout.String(), wantOut)
	}
	if stderr.String() != "err-line\n" {
		t.Errorf("stderr = %q, want %q", stderr.String(), "err-line\n")
	}

	// Relative slash command resolves inside LocalCwd.
	script := filepath.Join(workDir, "run.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\necho rel-ok:$0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	res, err = cpu.RunClient(context.Background(), cpu.ClientOptions{
		SocketPath: sockPath,
		Peer:       "box",
		LocalCwd:   "/n/box" + workDir,
		Cmd:        []string{"./run.sh"},
		Stdin:      bytes.NewReader(nil),
		Stdout:     &stdout,
		Stderr:     io.Discard,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("RunClient(./run.sh) = (%+v, %v)", res, err)
	}
	if got := strings.TrimSpace(stdout.String()); !strings.HasPrefix(got, "rel-ok:") || !strings.HasSuffix(got, "/run.sh") {
		t.Errorf("stdout = %q, want rel-ok:.../run.sh", got)
	}
}

func TestUnixPTYAndSameSizeRedraw(t *testing.T) {
	t.Parallel()
	_, rpcSrv, _, cpuDone := startTestCPUServer(t, nil, "mac")

	// Basic PTY smoke test.
	hsBody := encodeTestHandshake(1, 24, 80, "", "", "", "xterm-256color", "", []string{"sh", "-c", `test -t 0 && echo "pty-ok"`}, nil)
	hc, head, err := peer.OpenStream(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPU, 0, nil, hsBody, 5*time.Second)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	if len(head.Extra) < 9 || head.Extra[0]&testRespPTY == 0 {
		t.Fatalf("PTY handshake resp = %x", head.Extra)
	}
	ep := aan.New(aan.Config{})
	var out bytes.Buffer
	var exitCode int32 = -1
	_ = ep.ServeResume(hc, 0, nil, nil, func(typ byte, payload []byte) aan.FrameAction {
		switch typ {
		case testFrameStdout:
			out.Write(payload)
		case testFrameExit:
			if len(payload) == 4 {
				exitCode = int32(binary.BigEndian.Uint32(payload))
			}
			return aan.FrameStop
		}
		return aan.FrameContinue
	})
	ep.Close()
	_ = hc.Close()
	<-cpuDone
	if exitCode != 0 || !strings.Contains(out.String(), "pty-ok") {
		t.Fatalf("PTY run = (exit=%d, out=%q), want (0, pty-ok)", exitCode, out.String())
	}

	// Same-size reattach and resume both deliver SIGWINCH to a persistent PTY session.
	// Live PTY resize and INT signal controls reach the child process group.
	winchCmd := []string{"sh", "-c", `trap 'echo "GOT_WINCH:$(stty size)"' WINCH; trap 'echo GOT_INT' INT; echo "READY:$(stty size)"; sleep 60 & p=$!; while kill -0 $p 2>/dev/null; do wait $p || true; done`}
	c1, head1, err := peer.OpenStream(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPU, 0, nil, encodeTestHandshake(1, 24, 80, "winch", "", "", "xterm-256color", "", winchCmd, nil), 5*time.Second)
	if err != nil || len(head1.Extra) < 9 {
		t.Fatalf("OpenStream(winch1) = (%x, %v)", head1.Extra, err)
	}
	ep1 := aan.New(aan.Config{})
	var buf1 bytes.Buffer
	var sentResize, sentInt bool
	_ = ep1.ServeResume(c1, 0, nil, nil, func(typ byte, payload []byte) aan.FrameAction {
		if typ == testFrameStdout {
			buf1.Write(payload)
			s := buf1.String()
			if !sentResize && strings.Contains(s, "READY:24 80") {
				sentResize = true
				var resizePl [4]byte
				binary.BigEndian.PutUint16(resizePl[0:2], 40)
				binary.BigEndian.PutUint16(resizePl[2:4], 120)
				_, _ = ep1.SendControl(testFrameResize, resizePl[:])
			}
			if sentResize && !sentInt && strings.Contains(s, "GOT_WINCH:40 120") {
				sentInt = true
				_, _ = ep1.SendControl(testFrameSignal, []byte("INT"))
			}
			if strings.Contains(s, "GOT_WINCH:40 120") && strings.Contains(s, "GOT_INT") {
				return aan.FrameStop
			}
		}
		return aan.FrameContinue
	})
	ep1.Close()
	_ = c1.Close()
	<-cpuDone
	if s := buf1.String(); !strings.Contains(s, "GOT_WINCH:40 120") || !strings.Contains(s, "GOT_INT") {
		t.Fatalf("live PTY controls got %q, want GOT_WINCH:40 120 and GOT_INT", s)
	}

	c2, head2, err := peer.OpenStream(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPU, 0, nil, encodeTestHandshake(1, 40, 120, "winch", "", "", "xterm-256color", "", nil, nil), 5*time.Second)
	if err != nil || len(head2.Extra) < 9 {
		t.Fatalf("OpenStream(winch2) = (%x, %v)", head2.Extra, err)
	}
	var instID, host string
	if !peer.ReadMetaExact(head2.Extra[9:], &instID, &host) || instID == "" {
		t.Fatalf("missing instID in reattach resp")
	}
	ep2 := aan.New(aan.Config{})
	ep2.SetRecvAndAckMsg(binary.BigEndian.Uint32(head2.Extra[5:9]))
	var buf2 bytes.Buffer
	_ = ep2.ServeResume(c2, 0, nil, nil, func(typ byte, payload []byte) aan.FrameAction {
		if typ == testFrameStdout {
			buf2.Write(payload)
			if strings.Count(buf2.String(), "GOT_WINCH:40 120") >= 2 {
				return aan.FrameStop
			}
		}
		return aan.FrameContinue
	})
	lastAck := ep2.CurrentRecvMsg()
	ep2.Close()
	_ = c2.Close()
	<-cpuDone
	if strings.Count(buf2.String(), "GOT_WINCH:40 120") < 2 {
		t.Fatalf("same-size reattach missed SIGWINCH; got %q", buf2.String())
	}

	resumeHS := encodeTestHandshake(1, 40, 120, "winch", instID, "", "xterm-256color", "", nil, nil)
	binary.BigEndian.PutUint32(resumeHS[6:10], lastAck)
	c3, head3, err := peer.OpenStream(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPU, 0, nil, resumeHS, 5*time.Second)
	if err != nil || len(head3.Extra) < 9 {
		t.Fatalf("OpenStream(winch3) = (%x, %v)", head3.Extra, err)
	}
	ep3 := aan.New(aan.Config{})
	ep3.SetRecvAndAckMsg(lastAck)
	var buf3 bytes.Buffer
	_ = ep3.ServeResume(c3, 0, nil, nil, func(typ byte, payload []byte) aan.FrameAction {
		if typ == testFrameStdout {
			buf3.Write(payload)
			if strings.Contains(buf3.String(), "GOT_WINCH:40 120") {
				return aan.FrameStop
			}
		}
		return aan.FrameContinue
	})
	ep3.Close()
	_ = c3.Close()
	<-cpuDone
	if !strings.Contains(buf3.String(), "GOT_WINCH:40 120") {
		t.Errorf("same-size resume missed SIGWINCH; got %q", buf3.String())
	}
	_, _ = peer.Call(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPUKill, 0, peer.AppendMeta(nil, "winch"), nil, 5*time.Second)
}

func TestUnixPTYBackgroundChildExits(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name     string
		script   string
		wantCode int32
	}{
		{"silent_child", `echo "root-done"; sleep 30 & echo "$!" > "$1"; exit 7`, 7},
		{"noisy_child", `echo "root-done"; (while :; do echo noise; done) & echo "$!" > "$1"; exit 0`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			pidFile := filepath.Join(t.TempDir(), "bg.pid")
			killBG := func() {
				b, err := os.ReadFile(pidFile)
				if err != nil {
					return
				}
				if pid, perr := strconv.Atoi(strings.TrimSpace(string(b))); perr == nil && pid > 1 {
					_ = syscall.Kill(pid, syscall.SIGKILL)
				}
			}
			t.Cleanup(killBG)

			_, rpcSrv, _, _ := startTestCPUServer(t, nil, "mac")
			hs := encodeTestHandshake(1, 24, 80, "", "", "", "xterm-256color", "", []string{"sh", "-c", tc.script, "_", pidFile}, nil)
			hc, head, err := peer.OpenStream(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPU, 0, nil, hs, 5*time.Second)
			if err != nil || len(head.Extra) < 9 || head.Extra[0]&testRespPTY == 0 {
				t.Fatalf("OpenStream = (%x, %v)", head.Extra, err)
			}
			defer hc.Close()

			var outMu sync.Mutex
			var outBuf bytes.Buffer
			var code int32 = -1
			ep := aan.New(aan.Config{})
			defer ep.Close()
			_ = ep.ServeResume(hc, 0, nil, nil, func(typ byte, payload []byte) aan.FrameAction {
				switch typ {
				case testFrameStdout:
					outMu.Lock()
					outBuf.Write(payload)
					outMu.Unlock()
				case testFrameExit:
					if len(payload) == 4 {
						code = int32(binary.BigEndian.Uint32(payload))
					}
					return aan.FrameStop
				}
				return aan.FrameContinue
			})
			killBG()

			got := outBuf.String()
			if !strings.Contains(got, "root-done") || code != tc.wantCode {
				t.Errorf("got (code=%d, out=%q), want (code=%d, root-done)", code, got, tc.wantCode)
			}
		})
	}
}
