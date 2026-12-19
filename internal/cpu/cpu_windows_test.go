//go:build windows

package cpu_test

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Hojun-Cho/yo/internal/cpu"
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

	srv := cpu.NewServer(cpu.Config{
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
	res, err := cpu.RunClient(context.Background(), cpu.ClientOptions{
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

	srv := cpu.NewServer(cpu.Config{
		Node: node,
		Gate: &gate,
	})
	srv.RegisterHandlers(peerRT)
	t.Cleanup(srv.Close)

	lc := peer.NewLocalClient(sockPath)
	cmd := []string{"cmd.exe", "/c", "for /l %i in (1,1,100000) do @echo flood-%i"}
	hs := encodeTestHandshake(1, 24, 80, "", "", "", "xterm-256color", "", cmd, nil)
	hc, head, err := lc.OpenTargetStream(context.Background(), "win", peer.OpCPU, 0, nil, hs)
	if err != nil || len(head.Extra) < 9 {
		t.Fatalf("OpenStream = (%x, %v)", head.Extra, err)
	}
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
