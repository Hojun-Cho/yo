package fwd_test

import (
	"bufio"
	"context"
	"crypto/rand"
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
	"time"

	"github.com/Hojun-Cho/yo/internal/fwd"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
	"github.com/Hojun-Cho/yo/internal/proto"
	"github.com/Hojun-Cho/yo/internal/sys"
	"github.com/Hojun-Cho/yo/internal/wirepath"
)

func wireUnixTarget(t *testing.T, osPath string) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		wp, ok := wirepath.OSPathToWire(osPath)
		if !ok {
			t.Fatalf("OSPathToWire(%q) failed", osPath)
		}
		return "unix:" + wp
	}
	return "unix:" + osPath
}

func shortTempDir(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "yf")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	return dir
}

func localTestSockPath(t *testing.T) string {
	t.Helper()
	if runtime.GOOS == "windows" {
		var b [8]byte
		if _, err := rand.Read(b[:]); err != nil {
			t.Fatal(err)
		}
		return `\\.\pipe\yo-fwd-test-` + hex.EncodeToString(b[:])
	}
	return filepath.Join(shortTempDir(t), "yo.sock")
}

func startEchoListener(t *testing.T, ln net.Listener) string {
	t.Helper()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			c, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(conn net.Conn) {
				defer wg.Done()
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
				sys.CloseWrite(conn)
			}(c)
		}
	}()
	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return ln.Addr().String()
}

func startEchoTCP(t *testing.T) string {
	t.Helper()
	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	return startEchoListener(t, ln)
}

func startEchoUnix(t *testing.T) string {
	t.Helper()
	p := filepath.Join(shortTempDir(t), "echo.sock")
	ln, err := net.Listen("unix", p)
	if err != nil {
		t.Fatal(err)
	}
	return startEchoListener(t, ln)
}

type fwdTestEnv struct {
	sockPath   string
	localGate  *peer.StreamGate
	remoteGate *peer.StreamGate
	localRT    *peer.Router
	remoteRT   *peer.Router
}

func startFwdEnv(t *testing.T) *fwdTestEnv {
	t.Helper()
	remoteGate := &peer.StreamGate{}
	remoteNode := rpctest.NewNodeWithGate(t, "remote", "", "", nil, remoteGate)
	remoteSrv := fwd.NewServer(remoteGate)
	remoteRT := &peer.Router{Node: remoteNode}
	remoteSrv.RegisterHandlers(remoteRT)
	remoteRPC := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		remoteRT.Serve(peer.Peer{Name: "local"}, w, r)
	})
	t.Cleanup(remoteRPC.Close)

	localGate := &peer.StreamGate{}
	localNode := rpctest.NewNodeWithGate(t, "local", "", "remote "+remoteRPC.Addr+"\n", remoteRPC.Dial, localGate)
	localSrv := fwd.NewServer(localGate)
	localRT := &peer.Router{Node: localNode}
	localSrv.RegisterHandlers(localRT)

	sockPath := localTestSockPath(t)
	ln, err := peer.ListenLocal(sockPath)
	if err != nil {
		t.Fatalf("ListenLocal(%s): %v", sockPath, err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		_ = peer.ServeListener(ctx, ln, rpctest.LocalHandler(localRT), 5*time.Second)
	}()
	t.Cleanup(func() {
		cancel()
		localGate.Close()
		remoteGate.Close()
		_ = ln.Close()
		<-done
	})

	return &fwdTestEnv{
		sockPath:   sockPath,
		localGate:  localGate,
		remoteGate: remoteGate,
		localRT:    localRT,
		remoteRT:   remoteRT,
	}
}

func echoCheck(network, addr, payload string) error {
	c, err := net.DialTimeout(network, addr, 5*time.Second)
	if err != nil {
		return fmt.Errorf("dial %s %s: %w", network, addr, err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	if _, err := io.WriteString(c, payload); err != nil {
		return fmt.Errorf("write: %w", err)
	}
	sys.CloseWrite(c)
	got, err := io.ReadAll(c)
	if err != nil {
		return fmt.Errorf("read: %w", err)
	}
	if string(got) != payload {
		return fmt.Errorf("echo = %q, want %q", got, payload)
	}
	return nil
}

func TestDialAndServeListener(t *testing.T) {
	t.Parallel()
	env := startFwdEnv(t)
	tcpAddr := startEchoTCP(t)
	unixAddr := startEchoUnix(t)

	lc := peer.NewLocalClient(env.sockPath)
	for _, tc := range []struct {
		name, peerName, target, payload string
	}{
		{"remote_tcp", "remote", tcpAddr, "hello-remote-tcp"},
		{"remote_unix", "remote", wireUnixTarget(t, unixAddr), "hello-remote-unix"},
		{"self_tcp", "self", tcpAddr, "hello-self-tcp"},
	} {
		c, _, err := lc.OpenTargetStream(context.Background(), tc.peerName, peer.OpNetDial, 0, peer.AppendMeta(nil, tc.target), nil)
		if err != nil {
			t.Errorf("%s: OpenStream: %v", tc.name, err)
			continue
		}
		if _, err := io.WriteString(c, tc.payload); err != nil {
			_ = c.Close()
			t.Errorf("%s: write: %v", tc.name, err)
			continue
		}
		sys.CloseWrite(c)
		got, err := io.ReadAll(c)
		_ = c.Close()
		if err != nil {
			t.Errorf("%s: read: %v", tc.name, err)
			continue
		}
		if string(got) != tc.payload {
			t.Errorf("%s: got %q, want %q", tc.name, got, tc.payload)
		}
	}

	ln, err := net.Listen("tcp4", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	srvCtx, srvCancel := context.WithCancel(context.Background())
	t.Cleanup(func() {
		srvCancel()
		_ = ln.Close()
	})
	meta := peer.AppendMeta(nil, tcpAddr)
	srvDone := make(chan error, 1)
	go func() {
		srvDone <- fwd.ServeListener(srvCtx, ln, func(dctx context.Context) (net.Conn, error) {
			c, _, err := lc.OpenTargetStream(dctx, "remote", peer.OpNetDial, 0, meta, nil)
			return c, err
		})
	}()

	var wg sync.WaitGroup
	for i := range 4 {
		wg.Add(1)
		go func(i int) {
			defer wg.Done()
			if err := echoCheck("tcp4", ln.Addr().String(), fmt.Sprintf("concurrent-%d", i)); err != nil {
				t.Errorf("concurrent-%d: %v", i, err)
			}
		}(i)
	}
	wg.Wait()

	held, err := net.DialTimeout("tcp4", ln.Addr().String(), 5*time.Second)
	if err != nil {
		t.Fatalf("dial held: %v", err)
	}
	defer held.Close()
	if _, err := io.WriteString(held, "ping"); err != nil {
		t.Fatalf("write held: %v", err)
	}
	var pingBuf [4]byte
	if _, err := io.ReadFull(held, pingBuf[:]); err != nil {
		t.Fatalf("read held: %v", err)
	}

	srvCancel()
	if err := <-srvDone; err != nil {
		t.Fatalf("ServeListener exit err: %v", err)
	}
}

func TestRunClientsSpecsAndGuards(t *testing.T) {
	t.Parallel()
	env := startFwdEnv(t)
	tcpAddr := startEchoTCP(t)

	if err := fwd.RunClients(context.Background(), env.sockPath, "remote", nil, io.Discard); err == nil {
		t.Error("RunClients(nil) succeeded")
	}
	for _, bad := range []string{
		"",
		"0",
		"65536",
		"8080:0",
		"8080:bad",
		"0.0.0.0:8080:bad",
		"[::1]:8080",
		"unix:relative.sock:8080",
		"unix:/tmp/a.sock",
		"8080:unix:relative.sock",
		"8080:npipe:bad",
		"8080\n:80",
	} {
		err := fwd.RunClients(context.Background(), env.sockPath, "remote", []string{bad}, io.Discard)
		if _, ok := errors.AsType[proto.InputError](err); !ok {
			t.Errorf("RunClients(%q) = %v, want proto.InputError", bad, err)
		}
	}

	dir := shortTempDir(t)
	nonSock := filepath.Join(dir, "regular")
	if err := os.WriteFile(nonSock, []byte("keep"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := fwd.RunClients(context.Background(), env.sockPath, "remote", []string{"unix:" + nonSock + ":" + tcpAddr}, io.Discard); err == nil {
		t.Fatal("RunClients overwrote non-socket file")
	}
	if got, err := os.ReadFile(nonSock); err != nil || string(got) != "keep" {
		t.Fatalf("non-socket file altered: (%q, %v)", got, err)
	}

	liveSock := filepath.Join(dir, "live.sock")
	liveLn, err := net.Listen("unix", liveSock)
	if err != nil {
		t.Fatal(err)
	}
	defer liveLn.Close()
	if err := fwd.RunClients(context.Background(), env.sockPath, "remote", []string{"unix:" + liveSock + ":" + tcpAddr}, io.Discard); err == nil {
		t.Fatal("RunClients took over live unix socket")
	}

	staleSock := filepath.Join(dir, "stale.sock")
	staleLn, err := net.Listen("unix", staleSock)
	if err != nil {
		t.Fatal(err)
	}
	if uln, ok := staleLn.(*net.UnixListener); ok {
		uln.SetUnlinkOnClose(false)
	}
	_ = staleLn.Close()
	if err := fwd.RunClients(context.Background(), env.sockPath, "remote", []string{
		"unix:" + staleSock + ":" + tcpAddr,
		"unix:" + nonSock + ":" + tcpAddr,
	}, io.Discard); err == nil {
		t.Fatal("RunClients with failing second spec succeeded")
	}
	rebound, err := net.Listen("unix", staleSock)
	if err != nil {
		t.Fatalf("staleSock leaked after rollback: %v", err)
	}
	_ = rebound.Close()

	canceled, cancel := context.WithCancel(context.Background())
	cancel()
	for _, good := range []string{
		"8080",
		"8080:9090",
		"127.0.0.1:8080:127.0.0.1:9090",
		"[::1]:8080:9090",
		"unix:" + filepath.Join(dir, "good.sock") + ":" + tcpAddr,
		"unix:" + filepath.Join(dir, "good2.sock") + ":unix:/tmp/remote.sock",
		"unix:" + filepath.Join(dir, "good3.sock") + `:npipe:\\.\pipe\docker_engine`,
	} {
		if err := fwd.RunClients(canceled, env.sockPath, "remote", []string{good}, io.Discard); !errors.Is(err, context.Canceled) {
			t.Errorf("RunClients(canceled, %q) = %v, want context.Canceled", good, err)
		}
	}

	announceSock := filepath.Join(dir, "live-announce.sock")
	rctx, rcancel := context.WithCancel(context.Background())
	errR, errW := io.Pipe()
	done := make(chan error, 1)
	go func() {
		defer errW.Close()
		done <- fwd.RunClients(rctx, env.sockPath, "remote", []string{"unix:" + announceSock + ":" + tcpAddr}, errW)
	}()
	line, lerr := bufio.NewReader(errR).ReadString('\n')
	_ = errR.Close()
	if lerr != nil || !strings.Contains(line, "fwd: "+announceSock+" -> remote:"+tcpAddr) {
		rcancel()
		t.Fatalf("RunClients startup line = (%q, %v)", line, lerr)
	}
	if c, derr := net.Dial("unix", announceSock); derr != nil {
		rcancel()
		t.Fatalf("dial live-announce.sock: %v", derr)
	} else {
		_ = c.Close()
	}
	rcancel()
	if err := <-done; err != nil {
		t.Fatalf("RunClients(live): %v", err)
	}
}

func TestServerWire(t *testing.T) {
	t.Parallel()
	env := startFwdEnv(t)
	ctx := context.Background()
	servePeer := func(w *peer.Responder, r *peer.Request) {
		env.remoteRT.Serve(peer.Peer{Name: "local"}, w, r)
	}

	if _, err := rpctest.Do(servePeer, peer.OpNetDial, 0, peer.AppendMeta(nil, "127.0.0.1:80"), nil); err == nil {
		t.Error("OpNetDial without FlagStream succeeded")
	}
	if _, err := rpctest.Do(rpctest.LocalHandler(env.localRT), peer.OpNetDial, peer.FlagTarget, peer.AppendMeta(peer.AppendMeta(nil, "self"), "127.0.0.1:80"), nil); err == nil {
		t.Error("local OpNetDial without FlagStream succeeded")
	}

	badTargets := []string{
		"",
		"not-a-target",
		"127.0.0.1:0",
		"127.0.0.1:65536",
		"unix:relative.sock",
		"unix:/n/box/a.sock",
		"npipe:bad",
		`npipe:\\.\pipe\bad.`,
		"127.0.0.1:80\n",
	}
	if runtime.GOOS == "windows" {
		badTargets = append(badTargets, "npipe:"+sys.DefaultSocketPath())
	} else {
		badTargets = append(badTargets, `npipe:\\.\pipe\docker_engine`)
	}
	for _, tgt := range badTargets {
		c, _, done, err := rpctest.OpenStream(ctx, servePeer, peer.OpNetDial, 0, peer.AppendMeta(nil, tgt), nil)
		if err == nil {
			_ = c.Close()
			<-done
		}
		if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
			t.Errorf("OpNetDial(%q) = %v, want StatusBadRequest", tgt, err)
		}
	}

	missingSock := filepath.Join(shortTempDir(t), "missing.sock")
	if c, _, done, err := rpctest.OpenStream(ctx, servePeer, peer.OpNetDial, 0, peer.AppendMeta(nil, wireUnixTarget(t, missingSock)), nil); err == nil {
		_ = c.Close()
		<-done
		t.Error("OpNetDial(missing unix) succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusNotFound {
		t.Errorf("OpNetDial(missing unix) = %v, want StatusNotFound", err)
	}

	if c, _, done, err := rpctest.OpenStream(ctx, rpctest.LocalHandler(env.localRT), peer.OpNetDial, peer.FlagTarget, peer.AppendMeta(peer.AppendMeta(nil, "unknown"), "127.0.0.1:80"), nil); err == nil {
		_ = c.Close()
		<-done
		t.Error("local OpNetDial(unknown peer) succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusBadRequest {
		t.Errorf("local OpNetDial(unknown peer) = %v, want StatusBadRequest", err)
	}

	tcpAddr := startEchoTCP(t)
	conn, _, err := peer.NewLocalClient(env.sockPath).OpenTargetStream(
		ctx,
		"self",
		peer.OpNetDial,
		0,
		peer.AppendMeta(nil, tcpAddr),
		nil,
	)
	if err != nil {
		t.Fatalf("OpenStream self: %v", err)
	}
	defer conn.Close()
	if _, err := io.WriteString(conn, "ok"); err != nil {
		t.Fatal(err)
	}
	var buf [2]byte
	if _, err := io.ReadFull(conn, buf[:]); err != nil || string(buf[:]) != "ok" {
		t.Fatalf("echo before pause = (%q, %v)", buf[:], err)
	}

	env.localGate.SetPaused(true)
	env.remoteGate.SetPaused(true)

	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	if _, err := conn.Read(buf[:]); err == nil {
		t.Error("active stream survived StreamGate pause")
	}

	if c, _, done, err := rpctest.OpenStream(ctx, servePeer, peer.OpNetDial, 0, peer.AppendMeta(nil, tcpAddr), nil); err == nil {
		_ = c.Close()
		<-done
		t.Error("paused OpNetDial succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusUnavailable {
		t.Errorf("paused OpNetDial = %v, want StatusUnavailable", err)
	}
	if c, _, done, err := rpctest.OpenStream(ctx, rpctest.LocalHandler(env.localRT), peer.OpNetDial, peer.FlagTarget, peer.AppendMeta(peer.AppendMeta(nil, "self"), tcpAddr), nil); err == nil {
		_ = c.Close()
		<-done
		t.Error("paused local OpNetDial succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusUnavailable {
		t.Errorf("paused local OpNetDial = %v, want StatusUnavailable", err)
	}
}

func freeLoopbackPort(t *testing.T) int {
	t.Helper()
	hasV6 := false
	if probe, err := net.Listen("tcp6", "[::1]:0"); err == nil {
		hasV6 = true
		_ = probe.Close()
	}
	for range 16 {
		ln, err := net.Listen("tcp4", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		port := ln.Addr().(*net.TCPAddr).Port
		if !hasV6 {
			_ = ln.Close()
			return port
		}
		ln6, err6 := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", port))
		_ = ln.Close()
		if err6 == nil {
			_ = ln6.Close()
			return port
		}
	}
	t.Fatal("could not allocate free dual-stack loopback port")
	return 0
}

func TestFwdClosedPortAndDualStackLoopback(t *testing.T) {
	t.Parallel()

	var macGate peer.StreamGate
	macNode := rpctest.NewNodeWithGate(t, "mac", "", "box 100.64.0.2:9419\n", nil, &macGate)
	macRT := &peer.Router{Node: macNode}
	macRPC := rpctest.NewServer(func(w *peer.Responder, r *peer.Request) {
		macRT.Serve(peer.Peer{Name: "box"}, w, r)
	})
	t.Cleanup(func() {
		macGate.Close()
		macRPC.Close()
	})
	fwd.NewServer(&macGate).RegisterHandlers(macRT)

	var boxGate peer.StreamGate
	t.Cleanup(boxGate.Close)
	boxNode := rpctest.NewNodeWithGate(t, "box", "", "mac "+macRPC.Addr+"\n", macRPC.Dial, &boxGate)
	boxRT := &peer.Router{Node: boxNode}
	fwd.NewServer(&boxGate).RegisterHandlers(boxRT)

	sockPath := localTestSockPath(t)
	ln, err := peer.ListenLocal(sockPath)
	if err != nil {
		t.Fatalf("ListenLocal: %v", err)
	}
	srvCtx, srvCancel := context.WithCancel(context.Background())
	srvDone := make(chan struct{})
	go func() {
		defer close(srvDone)
		_ = peer.ServeListener(srvCtx, ln, rpctest.LocalHandler(boxRT), 5*time.Second)
	}()
	t.Cleanup(func() {
		srvCancel()
		_ = ln.Close()
		<-srvDone
	})

	closedPort := freeLoopbackPort(t)
	serveBoxDial := func(w *peer.Responder, r *peer.Request) {
		macRT.Serve(peer.Peer{Name: "box"}, w, r)
	}
	if c, _, done, err := rpctest.OpenStream(context.Background(), serveBoxDial, peer.OpNetDial, 0, peer.AppendMeta(nil, fmt.Sprintf("127.0.0.1:%d", closedPort)), nil); err == nil {
		_ = c.Close()
		<-done
		t.Error("OpNetDial to closed port succeeded")
	} else if re, ok := errors.AsType[*peer.RPCError](err); !ok || re.Status != peer.StatusNotFound {
		t.Errorf("OpNetDial closed port err = %v, want StatusNotFound", err)
	}

	if v6Ln, v6Err := net.Listen("tcp6", "[::1]:0"); v6Err == nil {
		v6Addr := startEchoListener(t, v6Ln)
		_, v6Port, _ := net.SplitHostPort(v6Addr)

		fwdPort := freeLoopbackPort(t)
		fCtx, fCancel := context.WithCancel(context.Background())
		fR, fW := io.Pipe()
		fDone := make(chan error, 1)
		go func() {
			defer fW.Close()
			fDone <- fwd.RunClients(fCtx, sockPath, "mac", []string{fmt.Sprintf("%d:%s", fwdPort, v6Port)}, fW)
		}()
		fLine, flerr := bufio.NewReader(fR).ReadString('\n')
		_ = fR.Close()
		if flerr != nil || !strings.Contains(fLine, fmt.Sprintf("fwd: localhost:%d -> mac:localhost:%s", fwdPort, v6Port)) {
			fCancel()
			t.Fatalf("RunClients dual-stack startup = (%q, %v)", fLine, flerr)
		}
		if err := echoCheck("tcp4", fmt.Sprintf("127.0.0.1:%d", fwdPort), "v4-to-v6"); err != nil {
			fCancel()
			t.Fatalf("fwd tcp4 -> [::1] echo: %v", err)
		}
		if err := echoCheck("tcp6", fmt.Sprintf("[::1]:%d", fwdPort), "v6-to-v6"); err != nil {
			fCancel()
			t.Fatalf("fwd tcp6 -> [::1] echo: %v", err)
		}
		fCancel()
		if err := <-fDone; err != nil {
			t.Fatalf("RunClients dual-stack exit = %v", err)
		}

		// Holding [::1]:p must fail localhost:p bind and roll back 127.0.0.1:p without leaking.
		busyPort := freeLoopbackPort(t)
		busyV6, err := net.Listen("tcp6", fmt.Sprintf("[::1]:%d", busyPort))
		if err != nil {
			t.Fatalf("listen [::1]:%d: %v", busyPort, err)
		}
		defer busyV6.Close()
		if err := fwd.RunClients(context.Background(), sockPath, "mac", []string{fmt.Sprintf("%d:%s", busyPort, v6Port)}, io.Discard); err == nil {
			t.Errorf("RunClients bound localhost:%d while [::1]:%d was busy", busyPort, busyPort)
		}
		if checkV4, err := net.Listen("tcp4", fmt.Sprintf("127.0.0.1:%d", busyPort)); err != nil {
			t.Errorf("127.0.0.1:%d leaked after [::1] bind conflict: %v", busyPort, err)
		} else {
			_ = checkV4.Close()
		}
	}
}

func TestRunClientsRejectsOversizedMeta(t *testing.T) {
	t.Parallel()
	longPath := "/" + strings.Repeat("a", 70000)
	if err := fwd.RunClients(context.Background(), "/nonexistent.sock", "box", []string{"8080:unix:" + longPath}, io.Discard); err == nil {
		t.Error("RunClients accepted >65535 remote path")
	} else if _, ok := errors.AsType[proto.InputError](err); !ok {
		t.Errorf("RunClients oversized remote err = %#v, want proto.InputError", err)
	}
	if err := fwd.RunClients(context.Background(), "/nonexistent.sock", strings.Repeat("p", 70000), []string{"8080"}, io.Discard); err == nil {
		t.Error("RunClients accepted >65535 peerName")
	} else if _, ok := errors.AsType[proto.InputError](err); !ok {
		t.Errorf("RunClients oversized peer err = %#v, want proto.InputError", err)
	}
}
