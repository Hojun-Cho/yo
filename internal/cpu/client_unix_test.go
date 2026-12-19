//go:build (darwin && !ios) || (linux && !android)

package cpu

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/aan"
	"github.com/Hojun-Cho/yo/internal/peer"
)

func startUnixTestLocalRouter(t *testing.T, rt *peer.Router) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "yc")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	sockPath := filepath.Join(dir, "yo.sock")
	ln, err := peer.ListenLocal(sockPath)
	if err != nil {
		t.Fatalf("ListenLocal: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = peer.ServeListener(ctx, ln, func(w *peer.Responder, r *peer.Request) {
			rt.Serve(peer.Peer{Local: true}, w, r)
		}, 5*time.Second)
	}()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		<-done
	})
	return sockPath
}

func runPTYClient(t *testing.T, sockPath, target, term string, onOut func(string)) (string, ClientResult, error) {
	t.Helper()
	inMaster, inSlave, err := platformOpenPTY(24, 80)
	if err != nil {
		t.Fatalf("platformOpenPTY(in): %v", err)
	}
	outMaster, outSlave, err := platformOpenPTY(24, 80)
	if err != nil {
		_ = inMaster.Close()
		_ = inSlave.Close()
		t.Fatalf("platformOpenPTY(out): %v", err)
	}
	var (
		mu   sync.Mutex
		out  bytes.Buffer
		done = make(chan struct{})
	)
	go func() {
		defer close(done)
		buf := make([]byte, 4096)
		for {
			n, rerr := outMaster.Read(buf)
			if n > 0 {
				mu.Lock()
				out.Write(buf[:n])
				cur := out.String()
				mu.Unlock()
				if onOut != nil {
					onOut(cur)
				}
			}
			if rerr != nil {
				return
			}
		}
	}()

	res, rerr := RunClient(context.Background(), ClientOptions{
		SocketPath: sockPath,
		Peer:       target,
		Term:       term,
		Stdin:      inSlave,
		Stdout:     outSlave,
		Stderr:     outSlave,
	})
	_ = outSlave.Close()
	<-done
	_ = outMaster.Close()
	_ = inMaster.Close()
	_ = inSlave.Close()

	mu.Lock()
	got := out.String()
	mu.Unlock()
	return got, res, rerr
}

func TestRunClientPTYPassthrough(t *testing.T) {
	t.Parallel()
	const raw = "\x1b]8;;file:///etc/hosts\x07h\x1b]8;;\x07"
	rt := &peer.Router{}
	rt.Handle(peer.OpCPU, peer.RouteLocal|peer.RouteTarget|peer.RouteResume, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
		resp, err := encodeHandshakeResp(cpuHandshakeResp{PTY: true, InstID: "inst-pass"})
		if err != nil {
			return
		}
		hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", resp))
		if err != nil {
			return
		}
		defer hc.Close()
		ep := aan.New(aan.Config{})
		defer ep.Close()
		go func() {
			_, _ = ep.SendFrame(cpuFrameStdout, []byte(raw))
			_, _ = ep.SendFrame(cpuFrameExit, []byte{0, 0, 0, 0})
		}()
		_ = ep.ServeResume(hc, 0, nil, nil, func(byte, []byte) aan.FrameAction { return aan.FrameContinue })
	})
	sockPath := startUnixTestLocalRouter(t, rt)

	got, res, err := runPTYClient(t, sockPath, "box", "xterm-256color", nil)
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("RunClient = (%+v, %v), want (exit 0, nil)", res, err)
	}
	if !strings.Contains(got, raw) {
		t.Errorf("PTY output = %q, want untouched %q", got, raw)
	}
}

func TestRunClientPTYOSC7RewriteAndRestore(t *testing.T) {
	t.Parallel()
	localHost, _ := os.Hostname()
	base := t.TempDir()
	realDir := filepath.Join(base, "real")
	linkDir := filepath.Join(base, "link")
	if err := os.Mkdir(realDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(realDir, linkDir); err != nil {
		t.Fatal(err)
	}

	makeRouter := func(peerName, peerOS, payload string) string {
		rt := &peer.Router{}
		rt.Handle(peer.OpCPU, peer.RouteLocal|peer.RouteTarget|peer.RouteResume, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
			resp, err := encodeHandshakeResp(cpuHandshakeResp{PTY: true, InstID: "inst-osc7"})
			if err != nil {
				return
			}
			hc, err := w.AcceptStream(peer.PackStreamMeta(peerName, peerOS, resp))
			if err != nil {
				return
			}
			defer hc.Close()
			ep := aan.New(aan.Config{})
			defer ep.Close()
			go func() {
				_, _ = ep.SendFrame(cpuFrameStdout, []byte(payload))
				_, _ = ep.SendFrame(cpuFrameExit, []byte{0, 0, 0, 0})
			}()
			_ = ep.ServeResume(hc, 0, nil, nil, func(byte, []byte) aan.FrameAction { return aan.FrameContinue })
		})
		return startUnixTestLocalRouter(t, rt)
	}

	runWithLocalCwd := func(sockPath, target string) string {
		inMaster, inSlave, err := platformOpenPTY(24, 80)
		if err != nil {
			t.Fatalf("platformOpenPTY(in): %v", err)
		}
		outMaster, outSlave, err := platformOpenPTY(24, 80)
		if err != nil {
			_ = inMaster.Close()
			_ = inSlave.Close()
			t.Fatalf("platformOpenPTY(out): %v", err)
		}
		var out bytes.Buffer
		done := make(chan struct{})
		go func() {
			defer close(done)
			_, _ = io.Copy(&out, outMaster)
		}()
		res, rerr := RunClient(context.Background(), ClientOptions{
			SocketPath: sockPath,
			Peer:       target,
			Self:       "mac",
			LocalCwd:   linkDir,
			Term:       "xterm-256color",
			Stdin:      inSlave,
			Stdout:     outSlave,
			Stderr:     outSlave,
		})
		_ = outSlave.Close()
		<-done
		_ = outMaster.Close()
		_ = inMaster.Close()
		_ = inSlave.Close()
		if rerr != nil || res.ExitCode != 0 {
			t.Fatalf("RunClient(%s) = (%+v, %v), want (exit 0, nil)", target, res, rerr)
		}
		return out.String()
	}

	sockBox := makeRouter("box", "linux", "\x1b]7;file://box/home/me\x07hi")
	gotBox := runWithLocalCwd(sockBox, "box")
	wantRewrite := "\x1b]7;file://" + localHost + "/n/box/home/me\x07"
	wantRestore := "\x1b]7;file://" + localHost + linkDir + "\x1b\\"
	if !strings.Contains(gotBox, wantRewrite) || !strings.Contains(gotBox, wantRestore) {
		t.Errorf("box PTY output = %q, want rewrite %q and raw symlink restore %q", gotBox, wantRewrite, wantRestore)
	}

	// Self peer passes OSC 7 through untouched without /n/mac rewriting.
	const selfOSC = "\x1b]7;file://mac/Users/me\x07"
	sockSelf := makeRouter("mac", "darwin", selfOSC)
	gotSelf := runWithLocalCwd(sockSelf, "mac")
	if !strings.Contains(gotSelf, selfOSC) || strings.Contains(gotSelf, "/n/mac/") {
		t.Errorf("self PTY output = %q, want untouched %q", gotSelf, selfOSC)
	}
}

func TestRunClientPTYStdinAndEscapeDetach(t *testing.T) {
	t.Parallel()
	stdinCh := make(chan []byte, 16)
	readyCh := make(chan struct{})
	rt := &peer.Router{}
	rt.Handle(peer.OpCPU, peer.RouteLocal|peer.RouteTarget|peer.RouteResume, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
		resp, err := encodeHandshakeResp(cpuHandshakeResp{PTY: true, InstID: "inst-esc"})
		if err != nil {
			return
		}
		hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", resp))
		if err != nil {
			return
		}
		defer hc.Close()
		ep := aan.New(aan.Config{})
		defer ep.Close()
		close(readyCh)
		_ = ep.ServeResume(hc, 0, nil, nil, func(typ byte, payload []byte) aan.FrameAction {
			if typ == cpuFrameStdin && len(payload) > 0 {
				stdinCh <- bytes.Clone(payload)
			}
			return aan.FrameContinue
		})
	})
	sockPath := startUnixTestLocalRouter(t, rt)

	inMaster, inSlave, err := platformOpenPTY(24, 80)
	if err != nil {
		t.Fatalf("platformOpenPTY(in): %v", err)
	}
	defer inMaster.Close()
	defer inSlave.Close()
	outMaster, outSlave, err := platformOpenPTY(24, 80)
	if err != nil {
		t.Fatalf("platformOpenPTY(out): %v", err)
	}
	defer outMaster.Close()
	defer outSlave.Close()
	go func() { _, _ = io.Copy(io.Discard, outMaster) }()

	clientDone := make(chan struct{})
	var res ClientResult
	var runErr error
	go func() {
		defer close(clientDone)
		res, runErr = RunClient(context.Background(), ClientOptions{
			SocketPath: sockPath,
			Peer:       "box",
			Session:    "esc",
			Term:       "xterm-256color",
			Stdin:      inSlave,
			Stdout:     outSlave,
			Stderr:     outSlave,
		})
	}()

	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for PTY handshake")
	}

	if _, err := inMaster.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for got.Len() < len("hello\n") {
		select {
		case p := <-stdinCh:
			got.Write(p)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for PTY stdin (got %q)", got.String())
		}
	}
	if got.String() != "hello\n" {
		t.Errorf("PTY stdin = %q, want %q", got.String(), "hello\n")
	}

	if _, err := inMaster.Write([]byte("~.")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-clientDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for ~. detach")
	}
	if runErr != nil || res.ExitCode != 0 || !res.Detached {
		t.Fatalf("RunClient(~.) = (%+v, %v), want (exit 0, detached=true, nil)", res, runErr)
	}
}

func TestRunClientNonPTYPersistentEscapeDetach(t *testing.T) {
	t.Parallel()
	stdinCh := make(chan []byte, 16)
	readyCh := make(chan struct{})
	rt := &peer.Router{}
	rt.Handle(peer.OpCPU, peer.RouteLocal|peer.RouteTarget|peer.RouteResume, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
		resp, err := encodeHandshakeResp(cpuHandshakeResp{PTY: false, InstID: "inst-nopty-esc"})
		if err != nil {
			return
		}
		hc, err := w.AcceptStream(peer.PackStreamMeta("box", "linux", resp))
		if err != nil {
			return
		}
		defer hc.Close()
		ep := aan.New(aan.Config{})
		defer ep.Close()
		close(readyCh)
		_ = ep.ServeResume(hc, 0, nil, nil, func(typ byte, payload []byte) aan.FrameAction {
			if typ == cpuFrameStdin && len(payload) > 0 {
				stdinCh <- bytes.Clone(payload)
			}
			return aan.FrameContinue
		})
	})
	sockPath := startUnixTestLocalRouter(t, rt)

	inMaster, inSlave, err := platformOpenPTY(24, 80)
	if err != nil {
		t.Fatalf("platformOpenPTY(in): %v", err)
	}
	defer inMaster.Close()
	defer inSlave.Close()

	var stdout, stderr bytes.Buffer
	clientDone := make(chan struct{})
	var res ClientResult
	var runErr error
	go func() {
		defer close(clientDone)
		res, runErr = RunClient(context.Background(), ClientOptions{
			SocketPath: sockPath,
			Peer:       "box",
			Session:    "esc-nopty",
			Cmd:        []string{"sh"},
			Stdin:      inSlave,
			Stdout:     &stdout,
			Stderr:     &stderr,
		})
	}()

	select {
	case <-readyCh:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for non-PTY handshake")
	}

	if _, err := inMaster.Write([]byte("hello\n")); err != nil {
		t.Fatal(err)
	}
	var got strings.Builder
	for got.Len() < len("hello\n") {
		select {
		case p := <-stdinCh:
			got.Write(p)
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for non-PTY stdin (got %q)", got.String())
		}
	}
	if got.String() != "hello\n" {
		t.Errorf("non-PTY stdin = %q, want %q", got.String(), "hello\n")
	}

	if _, err := inMaster.Write([]byte("~.\n")); err != nil {
		t.Fatal(err)
	}
	select {
	case <-clientDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for non-PTY ~. detach")
	}
	if runErr != nil || res.ExitCode != 0 || !res.Detached {
		t.Fatalf("RunClient(non-PTY ~.) = (%+v, %v), want (exit 0, detached=true, nil)", res, runErr)
	}
	if stderr.Len() != 0 {
		t.Errorf("redirected stderr on cooked ~. detach = %q, want empty", stderr.String())
	}
}
