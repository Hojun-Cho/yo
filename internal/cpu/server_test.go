package cpu_test

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/binary"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Hojun-Cho/yo/internal/aan"
	"github.com/Hojun-Cho/yo/internal/cpu"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
)

const (
	testFrameStdin  byte = 1
	testFrameStdout byte = 2
	testFrameStderr byte = 3
	testFrameResize byte = 4
	testFrameSignal byte = 5
	testFrameExit   byte = 6

	testRespResumed uint8 = 1 << 0
	testRespPTY     uint8 = 1 << 1
)

func encodeTestHandshake(flags, rows, cols uint16, session, instID, cwd, term, caller string, cmd, extraEnv []string) []byte {
	body := make([]byte, 10, 128)
	binary.BigEndian.PutUint16(body[0:2], flags)
	binary.BigEndian.PutUint16(body[2:4], rows)
	binary.BigEndian.PutUint16(body[4:6], cols)
	for _, s := range []string{session, instID, cwd, term, caller} {
		body = peer.AppendMeta(body, s)
	}
	body = peer.AppendMetaSlice(body, cmd)
	return peer.AppendMetaSlice(body, extraEnv)
}

func encodeTestHandshakeResp(flags uint8, acked, baseMsg uint32, instID string) []byte {
	body := make([]byte, 9, 64)
	body[0] = flags
	binary.BigEndian.PutUint32(body[1:5], acked)
	binary.BigEndian.PutUint32(body[5:9], baseMsg)
	return peer.AppendMeta(body, instID)
}

func readAANFrame(r io.Reader) (kind uint8, typ byte, payload []byte, err error) {
	var hdr [aan.HdrSize]byte
	if _, err := io.ReadFull(r, hdr[:]); err != nil {
		return 0, 0, nil, err
	}
	kind = hdr[0] & 0x03
	typ = hdr[1]
	nb := binary.BigEndian.Uint32(hdr[2:6])
	if kind != 0 || nb == 0 {
		return kind, typ, nil, nil
	}
	payload = make([]byte, nb)
	if _, err := io.ReadFull(r, payload); err != nil {
		return 0, 0, nil, err
	}
	return kind, typ, payload, nil
}

func localCPUTestSock(tb testing.TB) string {
	tb.Helper()
	if runtime.GOOS == "windows" {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			tb.Fatal(err)
		}
		return `\\.\pipe\yo-cpu-test-` + hex.EncodeToString(b[:])
	}
	dir, err := os.MkdirTemp("", "yc")
	if err != nil {
		tb.Fatal(err)
	}
	tb.Cleanup(func() { _ = os.RemoveAll(dir) })
	return filepath.Join(dir, "s")
}

func startLocalRouter(t *testing.T, rt *peer.Router) string {
	t.Helper()
	sockPath := localCPUTestSock(t)
	ln, err := peer.ListenLocal(sockPath)
	if err != nil {
		t.Fatalf("ListenLocal: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = peer.ServeListener(ctx, ln, rpctest.LocalHandler(rt), 5*time.Second)
	}()
	t.Cleanup(func() {
		cancel()
		_ = ln.Close()
		<-done
	})
	return sockPath
}

func startLocalCPUStream(t *testing.T, onCPU func(w *peer.Responder, r *peer.Request)) string {
	t.Helper()
	rt := &peer.Router{}
	rt.Handle(peer.OpCPU, peer.RouteLocal|peer.RouteTarget|peer.RouteResume, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, r *peer.Request) {
		onCPU(w, r)
	})
	return startLocalRouter(t, rt)
}

func echoLineCmd(prefix string) []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd.exe", "/c", fmt.Sprintf(`echo %s& set /p line=& call echo got:%%line%%`, prefix)}
	}
	return []string{"sh", "-c", `printf '%s\n' "$1"; IFS= read -r line; printf 'got:%s\n' "$line"`, "_", prefix}
}

func holdCmd(banner string) []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd.exe", "/c", fmt.Sprintf(`echo %s& findstr ^`, banner)}
	}
	return []string{"sh", "-c", `printf '%s\n' "$1"; exec cat`, "_", banner}
}

func loopCmd() []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd.exe", "/c", `echo boot-line& set /p line=& call echo echo:%line%`}
	}
	return []string{"sh", "-c", `echo boot-line; while IFS= read -r line; do echo "echo:$line"; [ "$line" = quit ] && exit 0; done`}
}

func onceCmd(msg string) []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd.exe", "/c", "echo " + msg}
	}
	return []string{"echo", msg}
}

func quickExitCmd(code int) []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd.exe", "/c", fmt.Sprintf("exit %d", code)}
	}
	if code == 0 {
		return []string{"true"}
	}
	return []string{"sh", "-c", fmt.Sprintf("exit %d", code)}
}

func gatedCmd() []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd.exe", "/c", `echo up& set /p _=`}
	}
	return []string{"sh", "-c", `echo up; IFS= read -r _`}
}

func largeOutputCmd() []string {
	if runtime.GOOS == "windows" {
		return []string{"powershell.exe", "-NoProfile", "-Command", `$b = New-Object byte[] 65536; $s = [Console]::OpenStandardOutput(); for ($i=0; $i -lt 48; $i++) { $s.Write($b,0,$b.Length) }; $t = [Text.Encoding]::ASCII.GetBytes("TAIL_OK` + "`n" + `"); $s.Write($t,0,$t.Length)`}
	}
	return []string{"sh", "-c", `dd if=/dev/zero bs=65536 count=48 2>/dev/null; printf 'TAIL_OK\n'`}
}

func printCallerCmd() []string {
	if runtime.GOOS == "windows" {
		return []string{"cmd.exe", "/c", `echo %YO_CALLER%`}
	}
	return []string{"sh", "-c", `printf '%s\n' "$YO_CALLER"`}
}

func startTestCPUServer(t *testing.T, node *peer.Node, callerName string) (*cpu.Server, *rpctest.Server, string, <-chan struct{}) {
	t.Helper()
	var gate peer.StreamGate
	if node == nil {
		node = rpctest.NewNodeWithGate(t, "box", "100.64.0.2:9419", "mac 127.0.0.1:9419\n", nil, &gate)
	}
	if callerName == "" {
		callerName = "mac"
	}
	peerRT := &peer.Router{Node: node}
	cpuDone := make(chan struct{}, 128)
	rpcSrv := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		if r.Op == peer.OpCPU {
			defer func() {
				select {
				case cpuDone <- struct{}{}:
				default:
				}
			}()
		}
		peerRT.Serve(peer.Peer{Name: callerName}, w, r)
	})
	srv := cpu.NewServer(cpu.Config{Node: node, Gate: &gate})
	srv.RegisterHandlers(peerRT)
	localRT := &peer.Router{Node: node}
	srv.RegisterHandlers(localRT)
	localRT.Handle(peer.OpCPU, peer.RouteLocal|peer.RouteTarget|peer.RouteResume, peer.FlagStream, func(_ peer.Peer, w *peer.Responder, r *peer.Request) {
		peer.ProxyPeerStream(w, r, rpcSrv.Dial, &gate, rpcSrv.Addr, peer.OpCPU, 0, nil, r.Body, "box")
	})
	sockPath := startLocalRouter(t, localRT)
	t.Cleanup(func() {
		gate.Close()
		srv.Close()
		rpcSrv.Close()
	})
	return srv, rpcSrv, sockPath, cpuDone
}

func runToExitedDetached(t *testing.T, rpcSrv *rpctest.Server, cpuDone <-chan struct{}, name string, cmd []string, onStdout func([]byte)) {
	t.Helper()
	hs := encodeTestHandshake(0, 0, 0, name, "", "", "", "", cmd, nil)
	hc, head, err := peer.OpenStream(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPU, 0, nil, hs, 5*time.Second)
	if err != nil || len(head.Extra) < 9 {
		if hc != nil {
			_ = hc.Close()
		}
		t.Fatalf("OpenStream(%s) = (%x, %v)", name, head.Extra, err)
	}
	for {
		kind, typ, payload, err := readAANFrame(hc)
		if err != nil {
			_ = hc.Close()
			t.Fatalf("readAANFrame(%s): %v", name, err)
		}
		if kind != 0 {
			continue
		}
		if typ == testFrameStdout && onStdout != nil {
			onStdout(payload)
		}
		if typ == testFrameExit {
			break
		}
	}
	_ = hc.Close()
	<-cpuDone
}

func TestServerProtocol(t *testing.T) {
	t.Parallel()

	var gate peer.StreamGate
	node := rpctest.NewNodeWithGate(t, "box", "100.64.0.2:9419", "", nil, &gate)
	srv := cpu.NewServer(cpu.Config{Node: node, Gate: &gate})
	rt := &peer.Router{Node: node}
	srv.RegisterHandlers(rt)
	servePeer := func(w *peer.Responder, r *peer.Request) {
		rt.Serve(peer.Peer{Name: "mac"}, w, r)
	}
	t.Cleanup(func() {
		gate.Close()
		srv.Close()
	})

	rep, err := rpctest.Do(servePeer, peer.OpCPUList, 0, nil, nil)
	if err != nil {
		t.Fatalf("OpCPUList: %v", err)
	}
	if len(rep.Body) != 0 {
		t.Errorf("OpCPUList = %q, want empty", rep.Body)
	}

	if _, err := rpctest.Do(servePeer, peer.OpCPUKill, 0, peer.AppendMeta(nil, "missing"), nil); err == nil {
		t.Error("OpCPUKill(missing) succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusNotFound {
		t.Errorf("OpCPUKill(missing) err = %v, want StatusNotFound", err)
	}
}

func TestServerValidationAndClosed(t *testing.T) {
	t.Parallel()

	var gate peer.StreamGate
	node := rpctest.NewNodeWithGate(t, "box", "100.64.0.2:9419", "", nil, &gate)
	srv := cpu.NewServer(cpu.Config{Node: node, Gate: &gate})
	t.Cleanup(func() {
		gate.Close()
		srv.Close()
	})
	rt := &peer.Router{Node: node}
	srv.RegisterHandlers(rt)
	servePeer := func(w *peer.Responder, r *peer.Request) {
		rt.Serve(peer.Peer{Name: "mac"}, w, r)
	}

	if _, err := rpctest.Do(rpctest.LocalHandler(rt), peer.OpCPUKill, peer.FlagTarget, peer.AppendMeta(peer.AppendMeta(nil, "self"), "bad name!"), nil); err == nil {
		t.Error("OpCPUKill accepted bad session name")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
		t.Errorf("OpCPUKill err = %v, want StatusBadRequest", err)
	}
	if _, err := rpctest.Do(rpctest.LocalHandler(rt), peer.OpCPUKill, peer.FlagTarget, peer.AppendMeta(peer.AppendMeta(nil, "self"), "@short"), nil); err == nil {
		t.Error("OpCPUKill accepted short anon id")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
		t.Errorf("OpCPUKill(@short) err = %v, want StatusBadRequest", err)
	}
	if _, err := rpctest.Do(rpctest.LocalHandler(rt), peer.OpCPUKill, peer.FlagTarget, peer.AppendMeta(peer.AppendMeta(nil, "self"), "@deadbeef"), nil); err == nil {
		t.Error("OpCPUKill(@deadbeef) succeeded on missing session")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusNotFound {
		t.Errorf("OpCPUKill(@deadbeef) err = %v, want StatusNotFound", err)
	}

	for _, tc := range []struct {
		name       string
		flags      uint16
		session    string
		instID     string
		cmd        []string
		wantStatus peer.Status
	}{
		{"bad_session_name", 0, "bad name!", "", nil, peer.StatusBadRequest},
		{"resume_anon_rejected", 0, "", "inst1", nil, peer.StatusBadRequest},
		{"resume_missing_named", 0, "work", "inst1", nil, peer.StatusNotFound},
		{"unknown_flag", 1 << 1, "", "inst1", nil, peer.StatusBadRequest},
	} {
		hs := encodeTestHandshake(tc.flags, 0, 0, tc.session, tc.instID, "", "", "", tc.cmd, nil)
		hc, _, done, err := rpctest.OpenStream(context.Background(), servePeer, peer.OpCPU, peer.FlagStream, nil, hs)
		if err == nil {
			_ = hc.Close()
			<-done
			t.Errorf("%s: OpenStream succeeded, want status %v", tc.name, tc.wantStatus)
			continue
		}
		if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != tc.wantStatus {
			t.Errorf("%s: OpenStream err = %v, want status %v", tc.name, err, tc.wantStatus)
		}
	}

	srv.Close()
	sockPath := startLocalRouter(t, rt)
	res, runErr := cpu.RunClient(context.Background(), cpu.ClientOptions{
		SocketPath: sockPath,
		Peer:       "self",
		Cmd:        []string{"true"},
		Stdin:      bytes.NewReader(nil),
		Stdout:     io.Discard,
		Stderr:     io.Discard,
	})
	if runErr == nil || res.ExitCode != 1 {
		t.Fatalf("closed server handshake = (%+v, %v), want (exit 1, err)", res, runErr)
	}
}

func TestServerLocalResumePaused(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		var gate peer.StreamGate
		gate.SetPaused(true)
		node := rpctest.NewNodeWithGate(t, "mac", "100.64.0.1:9419", "box 100.64.0.2:9419\n", nil, &gate)
		srv := cpu.NewServer(cpu.Config{Node: node, Gate: &gate})
		rt := &peer.Router{Node: node}
		srv.RegisterHandlers(rt)
		defer func() {
			gate.Close()
			srv.Close()
		}()

		if _, _, _, err := rpctest.OpenStream(context.Background(), rpctest.LocalHandler(rt), peer.OpCPU, peer.FlagTarget, peer.AppendMeta(nil, "self"), nil); err == nil {
			t.Fatal("non-resume OpCPU succeeded while paused")
		} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusUnavailable {
			t.Fatalf("non-resume OpCPU err = %v, want StatusUnavailable", err)
		}

		// Disconnecting while parked on WaitGate must unblock handler immediately.
		c1, s1 := net.Pipe()
		handlerDone := make(chan struct{})
		go func() {
			defer close(handlerDone)
			peer.ServeConn(context.Background(), s1, rpctest.LocalHandler(rt), 5*time.Second)
		}()
		meta := peer.AppendMeta(nil, "box")
		var hdr [peer.HeadSize]byte
		hdr[0], hdr[1], hdr[2], hdr[3] = 'Y', '3', uint8(peer.OpCPU), peer.FlagStream|peer.FlagResume|peer.FlagTarget
		binary.BigEndian.PutUint16(hdr[4:6], uint16(len(meta)))
		_, _ = c1.Write(hdr[:])
		_, _ = c1.Write(meta)
		synctest.Wait()
		select {
		case <-handlerDone:
			t.Fatal("handler exited before WaitGate disconnect")
		default:
		}
		_ = c1.Close()
		<-handlerDone

		type res struct {
			hc   net.Conn
			done <-chan struct{}
			err  error
		}
		hs := encodeTestHandshake(0, 0, 0, "work", "missing", "", "", "", nil, nil)
		resCh := make(chan res, 1)
		go func() {
			hc, _, done, err := rpctest.OpenStream(context.Background(), rpctest.LocalHandler(rt), peer.OpCPU, peer.FlagTarget|peer.FlagResume, peer.AppendMeta(nil, "self"), hs)
			resCh <- res{hc: hc, done: done, err: err}
		}()
		synctest.Wait()
		select {
		case r := <-resCh:
			t.Fatalf("FlagResume OpCPU returned while paused: err=%v", r.err)
		default:
		}

		gate.SetPaused(false)
		r := <-resCh
		if r.hc != nil {
			_ = r.hc.Close()
			<-r.done
			t.Fatal("FlagResume OpCPU succeeded for missing instID, want StatusNotFound")
		}
		if re, ok := errors.AsType[*peer.RPCError](r.err); !ok || re.Status != peer.StatusNotFound {
			t.Fatalf("FlagResume OpCPU after resume err = %v, want StatusNotFound", r.err)
		}
	})
}

func TestListAndKillSessionsClient(t *testing.T) {
	t.Parallel()

	var killed string
	boxSrv := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		switch r.Op {
		case peer.OpCPUList:
			w.OK(0, peer.AppendMeta(nil, "box"), []byte("build\trunning\tfalse\tfalse\t5\tmake\n"))
		case peer.OpCPUKill:
			var sess string
			if !peer.ReadMetaExact(r.Meta, &sess) {
				w.Error(peer.StatusBadRequest, "bad meta")
				return
			}
			killed = "box:" + sess
			w.OK(0, nil, nil)
		default:
			w.Error(peer.StatusBadRequest, "unexpected op")
		}
	})
	t.Cleanup(boxSrv.Close)

	peersText := "box " + boxSrv.Addr + "\ndown 100.64.0.3:9419\ninbound 100.64.0.4:0\n"
	var gate peer.StreamGate
	t.Cleanup(gate.Close)
	node := rpctest.NewNodeWithGate(t, "mac", "100.64.0.1:9419", peersText, func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr == boxSrv.Addr {
			return boxSrv.Dial(ctx, network, addr)
		}
		return nil, errors.New("unreachable")
	}, &gate)
	srv := cpu.NewServer(cpu.Config{Node: node, Gate: &gate})
	t.Cleanup(srv.Close)
	rt := &peer.Router{Node: node}
	srv.RegisterHandlers(rt)

	lc := peer.NewLocalClient(startLocalRouter(t, rt))

	single, err := cpu.ListSessions(context.Background(), lc, "box")
	if err != nil || len(single) != 1 || single[0].Peer != "box" || len(single[0].Lines) != 1 || !strings.HasPrefix(single[0].Lines[0], "build\t") {
		t.Fatalf("ListSessions(box) = (%+v, %v)", single, err)
	}

	all, err := cpu.ListSessions(context.Background(), lc, "")
	if err != nil {
		t.Fatalf("ListSessions(all): %v", err)
	}
	if len(all) != 3 {
		t.Fatalf("ListSessions(all) len = %d (%+v), want 3 (mac, box, down; skip inbound)", len(all), all)
	}
	if all[0].Peer != "mac" || all[0].Err != nil || len(all[0].Lines) != 0 {
		t.Errorf("all[0] = %+v, want mac ok empty", all[0])
	}
	if all[1].Peer != "box" || all[1].Err != nil || len(all[1].Lines) != 1 {
		t.Errorf("all[1] = %+v, want box ok 1 line", all[1])
	}
	if all[2].Peer != "down" || all[2].Err == nil {
		t.Errorf("all[2] = %+v, want down error", all[2])
	}

	if err := cpu.KillSession(context.Background(), lc, "box", "bad name!"); err == nil {
		t.Error("KillSession accepted invalid session name")
	}
	if err := cpu.KillSession(context.Background(), lc, "box", "@short"); err == nil {
		t.Error("KillSession accepted short anon id")
	}
	if err := cpu.KillSession(context.Background(), lc, "box", "build"); err != nil {
		t.Fatalf("KillSession: %v", err)
	}
	if killed != "box:build" {
		t.Errorf("killed = %q, want box:build", killed)
	}
	if err := cpu.KillSession(context.Background(), lc, "box", "@deadbeef"); err != nil {
		t.Fatalf("KillSession(@deadbeef): %v", err)
	}
	if killed != "box:@deadbeef" {
		t.Errorf("killed = %q, want box:@deadbeef", killed)
	}
}

func TestAnonLifecycleAndDisconnectTeardown(t *testing.T) {
	t.Parallel()

	_, rpcSrv, sockPath, cpuDone := startTestCPUServer(t, nil, "mac")

	// Two concurrent anonymous tabs appear in OpCPUList and clean up on exit.
	tab1InR, tab1InW := io.Pipe()
	tab2InR, tab2InW := io.Pipe()
	tab1Ready, tab2Ready := make(chan struct{}), make(chan struct{})
	tab1W := newWatchWriter("tab1-up", sync.OnceFunc(func() { close(tab1Ready) }))
	tab2W := newWatchWriter("tab2-up", sync.OnceFunc(func() { close(tab2Ready) }))
	var tabWG sync.WaitGroup
	tabWG.Add(2)
	go func() {
		defer tabWG.Done()
		if r, e := cpu.RunClient(context.Background(), cpu.ClientOptions{
			SocketPath: sockPath, Peer: "box", Cmd: echoLineCmd("tab1-up"),
			Stdin: tab1InR, Stdout: tab1W, Stderr: io.Discard,
		}); e != nil || r.ExitCode != 0 {
			t.Errorf("tab1 = (%+v, %v)", r, e)
		}
	}()
	go func() {
		defer tabWG.Done()
		if r, e := cpu.RunClient(context.Background(), cpu.ClientOptions{
			SocketPath: sockPath, Peer: "box", Cmd: echoLineCmd("tab2-up"),
			Stdin: tab2InR, Stdout: tab2W, Stderr: io.Discard,
		}); e != nil || r.ExitCode != 0 {
			t.Errorf("tab2 = (%+v, %v)", r, e)
		}
	}()
	<-tab1Ready
	<-tab2Ready

	listRep, err := peer.Call(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPUList, 0, nil, nil, 5*time.Second)
	if err != nil {
		t.Fatalf("OpCPUList: %v", err)
	}
	lines := strings.Split(strings.TrimSpace(string(listRep.Body)), "\n")
	if len(lines) != 2 {
		t.Errorf("live anon rows = %q (len %d), want 2", listRep.Body, len(lines))
	}
	_, _ = io.WriteString(tab1InW, "alpha\n")
	_, _ = io.WriteString(tab2InW, "beta\n")
	_ = tab1InW.Close()
	_ = tab2InW.Close()
	tabWG.Wait()
	<-cpuDone
	<-cpuDone
	if !strings.Contains(tab1W.String(), "got:alpha") || !strings.Contains(tab2W.String(), "got:beta") {
		t.Errorf("multi-tab outputs: tab1=%q tab2=%q", tab1W.String(), tab2W.String())
	}
	afterRep, err := peer.Call(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPUList, 0, nil, nil, 5*time.Second)
	if err != nil || len(afterRep.Body) != 0 {
		t.Errorf("OpCPUList after clean exit = (%q, %v), want empty", afterRep.Body, err)
	}

	// Clean client cancel closes the connection and removes the anonymous session.
	cInR, cInW := io.Pipe()
	cReady := make(chan struct{})
	cW := newWatchWriter("ready", sync.OnceFunc(func() { close(cReady) }))
	cCtx, cCancel := context.WithCancel(context.Background())
	cDone := make(chan struct{})
	go func() {
		defer close(cDone)
		_, _ = cpu.RunClient(cCtx, cpu.ClientOptions{
			SocketPath: sockPath, Peer: "box", Cmd: holdCmd("ready"),
			Stdin: cInR, Stdout: cW, Stderr: io.Discard,
		})
	}()
	<-cReady
	cCancel()
	_ = cInW.Close()
	<-cDone
	<-cpuDone
	afterRep, err = peer.Call(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPUList, 0, nil, nil, 5*time.Second)
	if err != nil || len(afterRep.Body) != 0 {
		t.Errorf("OpCPUList after cancel = (%q, %v), want empty", afterRep.Body, err)
	}

	// Abrupt raw disconnect tears down the anonymous session immediately with no zombie left behind.
	hs := encodeTestHandshake(0, 0, 0, "", "", "", "", "", holdCmd("ready"), nil)
	hc, head, err := peer.OpenStream(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPU, 0, nil, hs, 5*time.Second)
	if err != nil || len(head.Extra) < 9 {
		t.Fatalf("OpenStream = (%x, %v)", head.Extra, err)
	}
	instID, _, _ := peer.ReadMeta(head.Extra[9:])
	var out bytes.Buffer
	for !strings.Contains(out.String(), "ready") {
		kind, typ, pl, rerr := readAANFrame(hc)
		if rerr != nil {
			t.Fatalf("readAANFrame: %v", rerr)
		}
		if kind == 0 && typ == testFrameStdout {
			out.Write(pl)
		}
	}
	_ = hc.Close()
	<-cpuDone

	afterRep, err = peer.Call(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPUList, 0, nil, nil, 5*time.Second)
	if err != nil || len(afterRep.Body) != 0 {
		t.Fatalf("OpCPUList after raw disconnect = (%q, %v), want empty", afterRep.Body, err)
	}
	if _, _, rerr := peer.OpenStream(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPU, 0, nil, encodeTestHandshake(0, 0, 0, "", instID, "", "", "", nil, nil), 5*time.Second); rerr == nil {
		t.Fatal("anonymous resume succeeded after disconnect, want StatusBadRequest")
	} else if re, ok := errors.AsType[*peer.RPCError](rerr); !ok || re.Status != peer.StatusBadRequest {
		t.Errorf("anonymous resume err = %v, want StatusBadRequest", rerr)
	}
	<-cpuDone
}

func TestNamedSessionLifecycle(t *testing.T) {
	t.Parallel()

	_, rpcSrv, sockPath, cpuDone := startTestCPUServer(t, nil, "mac")

	// Start named session, detach, verify OpCPUList, reattach with scrollback, takeover kicks client 1.
	in1R, in1W := io.Pipe()
	ctx1, cancel1 := context.WithCancel(context.Background())
	ready1 := make(chan struct{})
	w1 := newWatchWriter("boot-line", sync.OnceFunc(func() { close(ready1) }))
	done1 := make(chan struct{})
	var res1 cpu.ClientResult
	var err1 error
	go func() {
		defer close(done1)
		res1, err1 = cpu.RunClient(ctx1, cpu.ClientOptions{
			SocketPath: sockPath, Peer: "box", Session: "build", Cmd: loopCmd(),
			Stdin: in1R, Stdout: w1, Stderr: io.Discard,
		})
	}()
	<-ready1
	cancel1()
	_ = in1W.Close()
	<-done1
	<-cpuDone
	if err1 != nil || res1.ExitCode != 130 || !res1.Detached {
		t.Fatalf("detach = (%+v, %v)", res1, err1)
	}

	rep, err := peer.Call(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPUList, 0, nil, nil, 5*time.Second)
	if err != nil || !strings.Contains(string(rep.Body), "build\trunning\tfalse\tfalse\t") {
		t.Fatalf("OpCPUList = (%q, %v)", rep.Body, err)
	}

	// Reattach client A, then take over with client B; client A gets kicked and client B finishes cleanly.
	inAR, inAW := io.Pipe()
	defer inAW.Close()
	aReady := make(chan struct{})
	wA := newWatchWriter("boot-line", sync.OnceFunc(func() { close(aReady) }))
	aDone := make(chan struct{})
	var aRes cpu.ClientResult
	var aErr error
	go func() {
		defer close(aDone)
		aRes, aErr = cpu.RunClient(context.Background(), cpu.ClientOptions{
			SocketPath: sockPath, Peer: "box", Session: "build",
			Stdin: inAR, Stdout: wA, Stderr: io.Discard,
		})
	}()
	<-aReady

	var bOut bytes.Buffer
	bRes, bErr := cpu.RunClient(context.Background(), cpu.ClientOptions{
		SocketPath: sockPath, Peer: "box", Session: "build",
		Stdin: strings.NewReader("quit\n"), Stdout: &bOut, Stderr: io.Discard,
	})
	if bErr != nil || bRes.ExitCode != 0 {
		t.Fatalf("takeover client B = (%+v, %v)", bRes, bErr)
	}
	if !strings.Contains(bOut.String(), "boot-line") || !strings.Contains(bOut.String(), "echo:quit") {
		t.Errorf("client B output = %q, want boot-line and echo:quit", bOut.String())
	}
	<-aDone
	<-cpuDone
	<-cpuDone
	<-cpuDone
	if aErr == nil || aRes.ExitCode != 1 || aRes.Detached {
		t.Errorf("kicked client A = (%+v, %v), want (exit 1, detached=false, err)", aRes, aErr)
	}

	// Failed replacement spawn preserves exited session; valid replacement succeeds.
	runToExitedDetached(t, rpcSrv, cpuDone, "once", onceCmd("old-log"), nil)
	res, err := cpu.RunClient(context.Background(), cpu.ClientOptions{
		SocketPath: sockPath, Peer: "box", Session: "once", Cmd: []string{filepath.Join(t.TempDir(), "missing-bin")},
		Stdin: bytes.NewReader(nil), Stdout: io.Discard, Stderr: io.Discard,
	})
	<-cpuDone
	if err == nil || res.ExitCode != 1 {
		t.Fatalf("failed replace = (%+v, %v)", res, err)
	}
	rep, err = peer.Call(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPUList, 0, nil, nil, 5*time.Second)
	if err != nil || !strings.Contains(string(rep.Body), "once\texited(0)\t") {
		t.Fatalf("OpCPUList after failed replace = (%q, %v)", rep.Body, err)
	}
	var repOut bytes.Buffer
	res, err = cpu.RunClient(context.Background(), cpu.ClientOptions{
		SocketPath: sockPath, Peer: "box", Session: "once", Cmd: onceCmd("new-run"),
		Stdin: bytes.NewReader(nil), Stdout: &repOut, Stderr: io.Discard,
	})
	<-cpuDone
	if err != nil || res.ExitCode != 0 || strings.TrimSpace(repOut.String()) != "new-run" {
		t.Fatalf("replacement run = (%+v, %q, %v)", res, repOut.String(), err)
	}

	// Exited session takeover consumes it once and removes it from OpCPUList.
	runToExitedDetached(t, rpcSrv, cpuDone, "exited-once", onceCmd("done"), nil)
	var takeOut bytes.Buffer
	res, err = cpu.RunClient(context.Background(), cpu.ClientOptions{
		SocketPath: sockPath, Peer: "box", Session: "exited-once",
		Stdin: bytes.NewReader(nil), Stdout: &takeOut, Stderr: io.Discard,
	})
	<-cpuDone
	if err != nil || res.ExitCode != 0 {
		t.Fatalf("exited takeover = (%+v, %v)", res, err)
	}
	rep, err = peer.Call(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPUList, 0, nil, nil, 5*time.Second)
	if err != nil || strings.Contains(string(rep.Body), "exited-once") {
		t.Errorf("exited-once still listed after takeover: %q", rep.Body)
	}
}

func TestEvictExitedAndMemoryPressure(t *testing.T) {
	t.Parallel()

	srv, rpcSrv, sockPath, cpuDone := startTestCPUServer(t, nil, "mac")

	list := func() string {
		t.Helper()
		rep, err := peer.Call(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPUList, 0, nil, nil, 5*time.Second)
		if err != nil {
			t.Fatalf("OpCPUList: %v", err)
		}
		return string(rep.Body)
	}

	// Start 'long' early so its createdAt is oldest, but let it exit AFTER s00..s20.
	longHC, longHead, err := peer.OpenStream(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPU, 0, nil, encodeTestHandshake(0, 0, 0, "long", "", "", "", "", gatedCmd(), nil), 5*time.Second)
	if err != nil || len(longHead.Extra) < 9 {
		t.Fatalf("OpenStream(long) = (%x, %v)", longHead.Extra, err)
	}
	var longOut bytes.Buffer
	for !strings.Contains(longOut.String(), "up") {
		kind, typ, pl, rerr := readAANFrame(longHC)
		if rerr != nil {
			t.Fatalf("readAANFrame(long): %v", rerr)
		}
		if kind == 0 && typ == testFrameStdout {
			longOut.Write(pl)
		}
	}

	evicted := false
	for i := range 24 {
		runToExitedDetached(t, rpcSrv, cpuDone, fmt.Sprintf("s%02d", i), quickExitCmd(0), nil)
		if i > 0 && !strings.Contains(list(), "s00\t") {
			evicted = true
			break
		}
	}
	if !evicted {
		t.Fatal("earliest exited session s00 was never evicted")
	}

	if err := aan.WriteReplayFrame(longHC, 0, testFrameStdin, []byte("x\n")); err != nil {
		t.Fatalf("release long: %v", err)
	}
	for {
		kind, typ, _, rerr := readAANFrame(longHC)
		if rerr != nil {
			t.Fatalf("wait long exit: %v", rerr)
		}
		if kind == 0 && typ == testFrameExit {
			break
		}
	}
	_ = longHC.Close()
	<-cpuDone
	runToExitedDetached(t, rpcSrv, cpuDone, "after", quickExitCmd(7), nil)

	body := list()
	if !strings.Contains(body, "long\texited(0)\t") || !strings.Contains(body, "after\texited(7)\t") || strings.Contains(body, "s00\t") {
		t.Fatalf("eviction by exitedAt mismatch:\n%s", body)
	}

	// Anonymous sessions are never retained detached after disconnect.
	runToExitedDetached(t, rpcSrv, cpuDone, "", quickExitCmd(0), nil)
	body = list()
	if strings.Contains(body, "@") || !strings.Contains(body, "long\texited(0)\t") {
		t.Fatalf("detached anon leaked or evicted named session, body:\n%s", body)
	}

	// Start a live detached named session, then trigger OnMemoryPressure.
	inR, inW := io.Pipe()
	ctx, cancel := context.WithCancel(context.Background())
	ready := make(chan struct{})
	w := newWatchWriter("live-scrollback-token", sync.OnceFunc(func() { close(ready) }))
	done := make(chan struct{})
	go func() {
		defer close(done)
		_, _ = cpu.RunClient(ctx, cpu.ClientOptions{
			SocketPath: sockPath, Peer: "box", Session: "live-mem", Cmd: holdCmd("live-scrollback-token"),
			Stdin: inR, Stdout: w, Stderr: io.Discard,
		})
	}()
	<-ready
	cancel()
	_ = inW.Close()
	<-done
	<-cpuDone

	srv.OnMemoryPressure()

	body = list()
	if strings.Contains(body, "long\t") || strings.Contains(body, "after\t") || strings.Contains(body, "@") {
		t.Errorf("exited session survived OnMemoryPressure:\n%s", body)
	}
	if !strings.Contains(body, "live-mem\trunning\t") {
		t.Errorf("live-mem missing after OnMemoryPressure:\n%s", body)
	}

	// Reattaching to live-mem still replays scrollback after OnMemoryPressure.
	ctx2, cancel2 := context.WithCancel(context.Background())
	gotScroll := make(chan struct{})
	w2 := newWatchWriter("live-scrollback-token", sync.OnceFunc(func() {
		close(gotScroll)
		cancel2()
	}))
	in2R, in2W := io.Pipe()
	done2 := make(chan struct{})
	go func() {
		defer close(done2)
		_, _ = cpu.RunClient(ctx2, cpu.ClientOptions{
			SocketPath: sockPath, Peer: "box", Session: "live-mem",
			Stdin: in2R, Stdout: w2, Stderr: io.Discard,
		})
	}()
	<-gotScroll
	_ = in2W.Close()
	<-done2
	<-cpuDone
	_, _ = peer.Call(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPUKill, 0, peer.AppendMeta(nil, "live-mem"), nil, 5*time.Second)
}

func TestLargeOutputTailNotTruncated(t *testing.T) {
	t.Parallel()
	const payloadBytes = 3 << 20
	_, _, sockPath, _ := startTestCPUServer(t, nil, "mac")

	pr, pw := io.Pipe()
	var total int64
	var tailBuf []byte
	var readErr error
	readDone := make(chan struct{})
	go func() {
		defer close(readDone)
		chunk := make([]byte, 32<<10)
		for {
			n, err := pr.Read(chunk)
			if n > 0 {
				total += int64(n)
				tailBuf = append(tailBuf, chunk[:n]...)
				if len(tailBuf) > 64 {
					tailBuf = tailBuf[len(tailBuf)-64:]
				}
			}
			if err != nil {
				if err != io.EOF {
					readErr = err
				}
				return
			}
		}
	}()
	res, err := cpu.RunClient(context.Background(), cpu.ClientOptions{
		SocketPath: sockPath, Peer: "box", Cmd: largeOutputCmd(),
		Stdin: bytes.NewReader(nil), Stdout: pw, Stderr: io.Discard,
	})
	_ = pw.Close()
	<-readDone
	const wantBytes = payloadBytes + int64(len("TAIL_OK\n"))
	if err != nil || res.ExitCode != 0 || readErr != nil || total != wantBytes || !bytes.HasSuffix(tailBuf, []byte("TAIL_OK\n")) {
		t.Fatalf("large output = (%+v, err=%v, readErr=%v, total=%d, tail=%q)", res, err, readErr, total, tailBuf)
	}
}

func TestOriginCallerAndControls(t *testing.T) {
	t.Parallel()

	node := rpctest.NewNode(t, "box", "100.64.0.2:9419", "mac 100.64.0.1:9419\nphone 100.64.0.3:0\nrelay 100.64.0.4:9419\n", nil)
	_, rpcSrv, sockPath, cpuDone := startTestCPUServer(t, node, "relay")

	for _, tc := range []struct {
		name       string
		caller     string
		wantCaller string
	}{
		{"dialable_origin", "mac", "mac"},
		{"inbound_only_fallback", "phone", "relay"},
		{"unknown_fallback", "ghost", "relay"},
		{"self_loop", "box", ""},
	} {
		var out bytes.Buffer
		res, err := cpu.RunClient(context.Background(), cpu.ClientOptions{
			SocketPath: sockPath, Peer: "box", Caller: tc.caller, Cmd: printCallerCmd(),
			Stdin: bytes.NewReader(nil), Stdout: &out, Stderr: io.Discard,
		})
		<-cpuDone
		if err != nil || res.ExitCode != 0 || strings.TrimRight(out.String(), "\r\n") != tc.wantCaller {
			t.Errorf("%s: got (%+v, %q, %v), want %q", tc.name, res, out.String(), err, tc.wantCaller)
		}
	}

	// Persistent session supports detach, fresh reattach, resume, and kill.
	c1, head1, err := peer.OpenStream(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPU, 0, nil, encodeTestHandshake(0, 0, 0, "work", "", "", "", "mac", holdCmd("work-up"), nil), 5*time.Second)
	if err != nil || len(head1.Extra) < 9 {
		t.Fatalf("spawn resp = (%x, %v)", head1.Extra, err)
	}
	_ = c1.Close()
	<-cpuDone

	c2, head2, err := peer.OpenStream(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPU, 0, nil, encodeTestHandshake(0, 0, 0, "work", "", "", "", "", nil, nil), 5*time.Second)
	if err != nil || len(head2.Extra) < 9 {
		t.Fatalf("reattach resp = (%x, %v)", head2.Extra, err)
	}
	instID, _, _ := peer.ReadMeta(head2.Extra[9:])
	_ = c2.Close()
	<-cpuDone

	c3, head3, err := peer.OpenStream(context.Background(), rpcSrv.Dial, "tcp", rpcSrv.Addr, peer.OpCPU, 0, nil, encodeTestHandshake(0, 0, 0, "work", instID, "", "", "", nil, nil), 5*time.Second)
	if err != nil || len(head3.Extra) < 9 || head3.Extra[0]&testRespResumed == 0 {
		t.Fatalf("resume resp = (%x, %v)", head3.Extra, err)
	}
	_ = c3.Close()
	<-cpuDone

	lc := peer.NewLocalClient(sockPath)
	if err := cpu.KillSession(context.Background(), lc, "self", "work"); err != nil {
		t.Fatalf("KillSession(work): %v", err)
	}
}

func TestAnonOneShotOverProxyLeavesNoExitedSession(t *testing.T) {
	t.Parallel()
	// Remote peer serves OpCPU over real TCP; local daemon proxies via SpliceHalfClose.
	remoteLN, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("Listen: %v", err)
	}
	defer remoteLN.Close()

	var boxGate peer.StreamGate
	t.Cleanup(boxGate.Close)
	boxNode := rpctest.NewNodeWithGate(t, "box", remoteLN.Addr().String(), "mac 127.0.0.1:9419\n", nil, &boxGate)
	boxCPU := cpu.NewServer(cpu.Config{Node: boxNode, Gate: &boxGate})
	t.Cleanup(boxCPU.Close)
	boxRT := &peer.Router{Node: boxNode}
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
	macCPU := cpu.NewServer(cpu.Config{Node: macNode, Gate: &macGate})
	t.Cleanup(macCPU.Close)
	macRT := &peer.Router{Node: macNode}
	macCPU.RegisterHandlers(macRT)
	sockPath := startLocalRouter(t, macRT)
	lc := peer.NewLocalClient(sockPath)

	for i := range 10 {
		var out bytes.Buffer
		res, rerr := cpu.RunClient(context.Background(), cpu.ClientOptions{
			SocketPath: sockPath,
			Peer:       "box",
			Cmd:        printCallerCmd(),
			Stdin:      strings.NewReader(""),
			Stdout:     &out,
			Stderr:     io.Discard,
		})
		if rerr != nil || res.ExitCode != 0 {
			t.Fatalf("iter %d RunClient = (%+v, %v), want exit 0", i, res, rerr)
		}
		list, lerr := cpu.ListSessions(context.Background(), lc, "box")
		if lerr != nil || len(list) != 1 || list[0].Err != nil {
			t.Fatalf("iter %d ListSessions = (%+v, %v)", i, list, lerr)
		}
		if len(list[0].Lines) != 0 {
			t.Fatalf("iter %d lingering exited anon sessions in yo ps: %v", i, list[0].Lines)
		}
	}
}
