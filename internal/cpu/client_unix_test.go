//go:build (darwin && !ios) || (linux && !android)

package cpu

import (
	"bytes"
	"context"
	"errors"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/aan"
	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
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

func runPTYClient(t *testing.T, sockPath, target, term string) (string, ClientResult, error) {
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
	var out bytes.Buffer
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = io.Copy(&out, outMaster)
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
	return out.String(), res, rerr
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

	got, res, err := runPTYClient(t, sockPath, "box", "xterm-256color")
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("RunClient = (%+v, %v), want (exit 0, nil)", res, err)
	}
	if !strings.Contains(got, raw) {
		t.Errorf("PTY output = %q, want untouched %q", got, raw)
	}
}

func TestRunClientNoPTYDisablesAllocation(t *testing.T) {
	t.Parallel()
	var gotPTY atomic.Bool
	rt := &peer.Router{}
	rt.Handle(peer.OpCPU, peer.RouteLocal|peer.RouteTarget|peer.RouteResume, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, r *peer.Request) {
		req, err := decodeHandshakeReq(r.Body)
		if err != nil {
			w.Error(peer.StatusBadRequest, err.Error())
			return
		}
		gotPTY.Store(req.PTY)
		resp, err := encodeHandshakeResp(cpuHandshakeResp{PTY: req.PTY, InstID: "inst-nopty"})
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
			_, _ = ep.SendFrame(cpuFrameExit, []byte{0, 0, 0, 0})
		}()
		_ = ep.ServeResume(hc, 0, nil, nil, func(byte, []byte) aan.FrameAction { return aan.FrameContinue })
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

	res, err := RunClient(context.Background(), ClientOptions{
		SocketPath: sockPath,
		Peer:       "box",
		NoPTY:      true,
		Cmd:        []string{"true"},
		Stdin:      inSlave,
		Stdout:     outSlave,
		Stderr:     outSlave,
	})
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("RunClient(NoPTY) = (%+v, %v), want (exit 0, nil)", res, err)
	}
	if gotPTY.Load() {
		t.Error("RunClient(NoPTY: true) requested PTY over TTY fds, want false")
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

func TestRunClientPTYDropStaging(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("client drop staging is macOS-only")
	}
	t.Parallel()
	dropRoot := t.TempDir()

	srcPNG := filepath.Join(dropRoot, "Screenshot 2026.png")
	wantBytes := []byte("\x89PNG\r\n\x1a\nfake-drop-payload")
	if err := os.WriteFile(srcPNG, wantBytes, 0o600); err != nil {
		t.Fatal(err)
	}

	remoteLN, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = remoteLN.Close() })

	stageRoot := filepath.Join(t.TempDir(), "stage")
	var boxGate peer.StreamGate
	t.Cleanup(boxGate.Close)
	boxNode := rpctest.NewNodeWithGate(t, "box", remoteLN.Addr().String(), "mac 127.0.0.1:9419\n", nil, &boxGate)
	boxFS := fs.NewTree(boxNode, &boxGate, func(string, ...any) {})
	t.Cleanup(boxFS.Close)
	boxCPU := NewServer(Config{Node: boxNode, Gate: &boxGate, StageRoot: stageRoot})
	if err := boxCPU.SweepStageRoot(); err != nil {
		t.Fatalf("SweepStageRoot: %v", err)
	}
	t.Cleanup(boxCPU.Close)
	boxRT := &peer.Router{Node: boxNode}
	boxFS.RegisterHandlers(boxRT)
	boxCPU.RegisterHandlers(boxRT)

	srvCtx, srvCancel := context.WithCancel(context.Background())
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = peer.ServeListener(srvCtx, remoteLN, func(w *peer.Responder, r *peer.Request) {
			boxRT.Serve(peer.Peer{Name: "mac"}, w, r)
		}, 5*time.Second)
	}()
	t.Cleanup(func() {
		srvCancel()
		_ = remoteLN.Close()
		<-srvDone
	})

	var macGate peer.StreamGate
	t.Cleanup(macGate.Close)
	macNode := rpctest.NewNodeWithGate(t, "mac", "127.0.0.1:9419", "box "+remoteLN.Addr().String()+"\n", (&net.Dialer{}).DialContext, &macGate)
	macFS := fs.NewTree(macNode, &macGate, func(string, ...any) {})
	t.Cleanup(macFS.Close)
	macCPU := NewServer(Config{Node: macNode, Gate: &macGate})
	t.Cleanup(macCPU.Close)
	macRT := &peer.Router{Node: macNode}
	macFS.RegisterHandlers(macRT)
	macCPU.RegisterHandlers(macRT)
	macRT.Handle(peer.OpSnarf, peer.RouteLocal, 0, func(_ peer.Peer, w *peer.Responder, _ *peer.Request) {
		w.OK(0, nil, nil)
	})
	sockPath := startUnixTestLocalRouter(t, macRT)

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

	// Phase 1 (?2004 off): staged path arrives unwrapped without ESC[200~/ESC[201~.
	// Phase 2 (?2004h on): staged path arrives wrapped in ESC[200~/ESC[201~.
	// Phase 3 (?2004l off): client re-asserts ?2004h locally and next drop arrives unwrapped.
	remoteScript := `stty -echo
printf 'READY1\n'
IFS= read -r l1
l1=${l1%$(printf '\r')}
printf 'PATH1=%s\n' "$l1"
test -f "$l1" && grep -q 'fake-drop-payload' "$l1" && printf 'DATA1=ok\n'

printf '\033[?2004hREADY2\n'
IFS= read -r l2
l2=${l2%$(printf '\r')}
case "$l2" in
	$(printf '\033[200~')*$(printf '\033[201~')) printf 'WRAPPED2=yes\n' ;;
	*) printf 'WRAPPED2=no\n' ;;
esac
p2=${l2#$(printf '\033[200~')}
p2=${p2%$(printf '\033[201~')}
printf 'PATH2=%s\n' "$p2"
test -f "$p2" && grep -q 'fake-drop-payload' "$p2" && printf 'DATA2=ok\n'

printf '\033[?2004lREADY3\n'
IFS= read -r l3
l3=${l3%$(printf '\r')}
printf 'PATH3=%s\n' "$l3"
test -f "$l3" && grep -q 'fake-drop-payload' "$l3" && printf 'DATA3=ok\n'
`
	ready1Ch := make(chan struct{})
	ready2Ch := make(chan struct{})
	ready3Ch := make(chan struct{})
	var ready1Once, ready2Once, ready3Once sync.Once
	var outMu sync.Mutex
	var outBuf bytes.Buffer
	outDone := make(chan struct{})
	go func() {
		defer close(outDone)
		buf := make([]byte, 4096)
		for {
			n, rerr := outMaster.Read(buf)
			if n > 0 {
				outMu.Lock()
				outBuf.Write(buf[:n])
				s := outBuf.String()
				if strings.Contains(s, "READY1") {
					ready1Once.Do(func() { close(ready1Ch) })
				}
				if strings.Contains(s, "READY2") {
					ready2Once.Do(func() { close(ready2Ch) })
				}
				if strings.Contains(s, "READY3") {
					ready3Once.Do(func() { close(ready3Ch) })
				}
				outMu.Unlock()
			}
			if rerr != nil {
				return
			}
		}
	}()

	clientDone := make(chan struct{})
	var res ClientResult
	var runErr error
	go func() {
		defer close(clientDone)
		res, runErr = RunClient(context.Background(), ClientOptions{
			SocketPath: sockPath,
			Peer:       "box",
			Self:       "mac",
			Term:       "xterm-256color",
			Cmd:        []string{"sh", "-c", remoteScript},
			Stdin:      inSlave,
			Stdout:     outSlave,
			Stderr:     outSlave,
		})
	}()

	dropPayload := bpStart + "'" + srcPNG + "'" + bpEnd + "\r"
	for i, ch := range []chan struct{}{ready1Ch, ready2Ch, ready3Ch} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for remote READY%d", i+1)
		}
		if _, err := inMaster.Write([]byte(dropPayload)); err != nil {
			t.Fatal(err)
		}
	}

	select {
	case <-clientDone:
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for drop session exit")
	}
	_ = outSlave.Close()
	<-outDone

	outMu.Lock()
	gotOut := outBuf.String()
	outMu.Unlock()
	if runErr != nil || res.ExitCode != 0 {
		t.Fatalf("RunClient = (%+v, %v), out=%q", res, runErr, gotOut)
	}
	if !strings.HasPrefix(gotOut, "\x1b[?2004h") {
		t.Errorf("local stdout did not start with ?2004h bridge enable: %q", gotOut[:min(len(gotOut), 32)])
	}
	disableIdx := strings.Index(gotOut, "\x1b[?2004l")
	if disableIdx < 0 || !strings.Contains(gotOut[disableIdx+len("\x1b[?2004l"):], "\x1b[?2004h") {
		t.Errorf("local stdout did not re-assert ?2004h after remote ?2004l: %q", gotOut)
	}
	if !strings.Contains(gotOut, "WRAPPED2=yes") {
		t.Errorf("phase 2 (?2004h on) did not preserve bracketed-paste markers: %q", gotOut)
	}
	var stageDir string
	for _, label := range []string{"PATH1=", "PATH2=", "PATH3="} {
		idx := strings.Index(gotOut, label)
		if idx < 0 {
			t.Fatalf("missing %s in output: %q", label, gotOut)
		}
		stagedPath := strings.TrimSpace(strings.SplitN(gotOut[idx+len(label):], "\n", 2)[0])
		if !strings.HasPrefix(stagedPath, stageRoot+string(filepath.Separator)) || !strings.HasSuffix(stagedPath, ".png") {
			t.Fatalf("%s = %q, want under %q ending in .png (out=%q)", label, stagedPath, stageRoot, gotOut)
		}
		stageDir = filepath.Dir(stagedPath)
	}
	for _, want := range []string{"DATA1=ok", "DATA2=ok", "DATA3=ok"} {
		if !strings.Contains(gotOut, want) {
			t.Errorf("missing %q in output: %q", want, gotOut)
		}
	}
	// StageDir must be cleaned up once the remote command exits.
	if _, err := os.Stat(stageDir); !errors.Is(err, os.ErrNotExist) {
		t.Errorf("stageDir %q still exists after exit: %v", stageDir, err)
	}
}
