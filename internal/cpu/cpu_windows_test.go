//go:build windows

package cpu

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/aan"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
)

func TestWindowsPipeExecAndBatchScript(t *testing.T) {
	t.Parallel()
	var gate peer.StreamGate
	t.Cleanup(gate.Close)
	node := rpctest.NewNodeWithGate(t, "box", "100.64.0.2:9419", "mac 127.0.0.1:9419\n", nil, &gate)
	peerRT := &peer.Router{Node: node}
	rpcSrv := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		peerRT.Serve(peer.Peer{Name: "mac"}, w, r)
	})
	t.Cleanup(rpcSrv.Close)

	localRT := &peer.Router{Node: node}
	localRT.Handle(peer.OpCPU, peer.RouteLocal|peer.RouteTarget|peer.RouteResume, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, r *peer.Request) {
		peer.ProxyPeerStream(w, r, rpcSrv.Dial, &gate, rpcSrv.Addr, peer.OpCPU, 0, nil, r.Body, "win")
	})
	sockPath := startLocalRouter(t, localRT)

	srv := NewServer(Config{
		Node: node,
		Gate: &gate,
	})
	srv.RegisterHandlers(peerRT)
	t.Cleanup(srv.Close)

	spacedDir := filepath.Join(t.TempDir(), "dir with spaces")
	if err := os.MkdirAll(spacedDir, 0o755); err != nil {
		t.Fatal(err)
	}
	bat := filepath.Join(spacedDir, "hello script.cmd")
	if err := os.WriteFile(bat, []byte("@echo off\r\necho win-batch-ok %~1\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	var stdout, stderr bytes.Buffer
	res, err := RunClient(context.Background(), ClientOptions{
		SocketPath: sockPath,
		Peer:       "win",
		Caller:     "mac",
		Cmd:        []string{bat, "hello world"},
		Stdin:      bytes.NewReader(nil),
		Stdout:     &stdout,
		Stderr:     &stderr,
	})
	if err != nil {
		t.Fatalf("RunClient(%s): %v (stderr=%q)", bat, err, stderr.String())
	}
	if res.ExitCode != 0 || !strings.Contains(stdout.String(), "win-batch-ok hello world") {
		t.Errorf("RunClient(%s) = (code=%d, stdout=%q), want code 0 and win-batch-ok hello world", bat, res.ExitCode, stdout.String())
	}
}

func TestWindowsConPTYFloodForcedTeardown(t *testing.T) {
	t.Parallel()
	var gate peer.StreamGate
	t.Cleanup(gate.Close)
	node := rpctest.NewNodeWithGate(t, "box", "100.64.0.2:9419", "mac 127.0.0.1:9419\n", nil, &gate)
	peerRT := &peer.Router{Node: node}
	rpcSrv := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		peerRT.Serve(peer.Peer{Name: "mac"}, w, r)
	})
	t.Cleanup(rpcSrv.Close)

	localRT := &peer.Router{Node: node}
	localRT.Handle(peer.OpCPU, peer.RouteLocal|peer.RouteTarget|peer.RouteResume, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, r *peer.Request) {
		peer.ProxyPeerStream(w, r, rpcSrv.Dial, &gate, rpcSrv.Addr, peer.OpCPU, 0, nil, r.Body, "win")
	})
	sockPath := startLocalRouter(t, localRT)

	srv := NewServer(Config{
		Node: node,
		Gate: &gate,
	})
	srv.RegisterHandlers(peerRT)
	t.Cleanup(srv.Close)

	lc := peer.NewLocalClient(sockPath)
	cmd := []string{"cmd.exe", "/c", "for /l %i in (1,1,100000) do @echo flood-%i"}
	hs := mustEncodeHS(t, cpuHandshake{PTY: true, Rows: 24, Cols: 80, Term: "xterm-256color", Cmd: cmd})
	hc, head, err := lc.OpenTargetStream(context.Background(), "win", peer.OpCPU, 0, nil, hs)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	mustDecodeHSResp(t, head.Extra)
	var chunk [64]byte
	_ = hc.SetReadDeadline(time.Now().Add(3 * time.Second))
	_, _ = hc.Read(chunk[:])
	_ = hc.Close()

	start := time.Now()
	closeDone := make(chan struct{})
	go func() {
		srv.Close()
		close(closeDone)
	}()
	select {
	case <-closeDone:
	case <-time.After(5 * time.Second):
		t.Fatalf("ConPTY teardown hung after %v", time.Since(start))
	}
}

func TestWindowsConPTYPasteAndStageDir(t *testing.T) {
	if testing.Short() {
		t.Skip("skipping powershell ConPTY test in -short mode")
	}
	t.Parallel()
	stageRoot := filepath.Join(t.TempDir(), "stage")
	var gate peer.StreamGate
	t.Cleanup(gate.Close)
	node := rpctest.NewNodeWithGate(t, "box", "100.64.0.2:9419", "mac 127.0.0.1:9419\n", nil, &gate)
	rt := &peer.Router{Node: node}
	srv := NewServer(Config{Node: node, Gate: &gate, StageRoot: stageRoot})
	if err := srv.SweepStageRoot(); err != nil {
		t.Fatalf("SweepStageRoot: %v", err)
	}
	srv.RegisterHandlers(rt)
	t.Cleanup(srv.Close)
	sockPath := startLocalRouter(t, rt)
	lc := peer.NewLocalClient(sockPath)

	// Spawn a ConPTY PowerShell script that enables ?2004h, reads raw console key chars until Enter, and prints ESC as <ESC>.
	ps := `[Console]::Write([char]27 + '[?2004hREADY'); $sb = New-Object Text.StringBuilder; while ($true) { $k = [Console]::ReadKey($true); $c = [int]$k.KeyChar; if ($c -eq 13) { break }; if ($c -eq 27) { [void]$sb.Append('<ESC>') } elseif ($c -gt 0) { [void]$sb.Append($k.KeyChar) } }; [Console]::WriteLine('GOT:' + $sb.ToString())`
	hs := mustEncodeHS(t, cpuHandshake{PTY: true, WantStage: true, Rows: 24, Cols: 80, Term: "xterm-256color", Cmd: []string{"powershell.exe", "-NoProfile", "-Command", ps}})
	hc, head, err := lc.OpenStream(context.Background(), peer.OpCPU, 0, nil, hs)
	if err != nil {
		t.Fatalf("OpenStream: %v", err)
	}
	stageDir := mustDecodeHSResp(t, head.Extra).StageDir
	if stageDir == "" || !strings.HasPrefix(stageDir, stageRoot+`\`) {
		t.Fatalf("StageDir = %q, want under %q", stageDir, stageRoot)
	}
	if _, err := os.Stat(stageDir); err != nil {
		t.Fatalf("StageDir stat: %v", err)
	}
	ep := aan.New(aan.Config{})
	defer ep.Close()
	ready := make(chan struct{})
	var readyOnce sync.Once
	var outBuf bytes.Buffer
	var outMu sync.Mutex
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = ep.ServeResume(hc, 0, nil, nil, func(typ byte, payload []byte) aan.FrameAction {
			if typ == cpuFrameStdout {
				outMu.Lock()
				outBuf.Write(payload)
				if strings.Contains(outBuf.String(), "READY") {
					readyOnce.Do(func() { close(ready) })
				}
				outMu.Unlock()
			}
			if typ == cpuFrameExit {
				return aan.FrameStop
			}
			return aan.FrameContinue
		})
	}()
	select {
	case <-ready:
	case <-time.After(10 * time.Second):
		_ = hc.Close()
		t.Fatalf("timed out waiting for ConPTY READY")
	}
	if _, err := ep.SendFrame(cpuFrameStdin, []byte("\x1b[200~win-paste-한\x1b[201~\r")); err != nil {
		t.Fatalf("SendFrame: %v", err)
	}
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		_ = hc.Close()
		t.Fatalf("timed out waiting for ConPTY exit")
	}
	_ = hc.Close()
	outMu.Lock()
	got := outBuf.String()
	outMu.Unlock()
	if strings.Contains(got, "\x1b[?9001h") || strings.Contains(got, "\x1b[?9001l") {
		t.Errorf("ConPTY output leaked ?9001 mode sequence: %q", got)
	}
	if !strings.Contains(got, "<ESC>[200~win-paste-한<ESC>[201~") {
		t.Errorf("ConPTY output missing intact bracketed paste markers: %q", got)
	}
}
