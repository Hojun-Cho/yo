package main

import (
	"context"
	"flag"
	"fmt"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/Hojun-Cho/yo/internal/cpu"
	"github.com/Hojun-Cho/yo/internal/fs"
	"github.com/Hojun-Cho/yo/internal/fwd"
	"github.com/Hojun-Cho/yo/internal/host"
	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/power"
	"github.com/Hojun-Cho/yo/internal/sys"
)

type daemonNode struct {
	lifeMu sync.Mutex
	node   *peer.Node
	router *peer.Router
	gate   *peer.StreamGate
	fs     *fs.Tree
	cpu    *cpu.Server
	logf   peer.Logf
}

func newDaemonNode(cfg peer.Config) (*daemonNode, error) {
	gate := &peer.StreamGate{}
	cfg.Gate = gate
	n, err := peer.NewNode(cfg)
	if err != nil {
		return nil, err
	}

	ft := fs.NewTree(n, gate, n.Logf())

	fwdSrv := fwd.NewServer(gate)
	cpuSrv := cpu.NewServer(cpu.Config{
		Node: n,
		Gate: gate,
		FS:   ft,
	})
	hostSrv := host.NewServer(host.Config{
		Node: n,
		Gate: gate,
		FS:   ft,
	})

	rt := &peer.Router{Node: n}
	dn := &daemonNode{
		node:   n,
		router: rt,
		gate:   gate,
		fs:     ft,
		cpu:    cpuSrv,
		logf:   n.Logf(),
	}
	rt.Handle(peer.OpPeerSync, peer.RouteLocal, 0, n.ServePeerSync(dn.onPeerSync))
	ft.RegisterHandlers(rt)
	fwdSrv.RegisterHandlers(rt)
	cpuSrv.RegisterHandlers(rt)
	hostSrv.RegisterHandlers(rt)

	return dn, nil
}

func (n *daemonNode) onSubsystemsRouteChangeLocked() {
	n.fs.OnRouteChange()
	n.cpu.OnRouteChange()
}

func (n *daemonNode) onPeerSync() {
	n.lifeMu.Lock()
	defer n.lifeMu.Unlock()
	if !n.gate.Paused() {
		n.onSubsystemsRouteChangeLocked()
	}
}

func (n *daemonNode) onRouteChange() {
	n.lifeMu.Lock()
	defer n.lifeMu.Unlock()
	if n.gate.Paused() {
		return
	}
	n.node.OnRouteChange()
	n.onSubsystemsRouteChangeLocked()
}

func (n *daemonNode) setPaused(paused bool) {
	n.lifeMu.Lock()
	defer n.lifeMu.Unlock()
	if !n.gate.SetPaused(paused) {
		return
	}
	n.fs.OnPowerChange(paused)
	if paused {
		debug.FreeOSMemory()
	} else {
		n.node.OnRouteChange()
		n.onSubsystemsRouteChangeLocked()
	}
}

func (n *daemonNode) onMemoryPressure(lvl power.PressureLevel) {
	if lvl < power.PressureWarn {
		return
	}
	n.lifeMu.Lock()
	defer n.lifeMu.Unlock()
	n.fs.OnMemoryPressure()
	n.cpu.OnMemoryPressure()
	if lvl >= power.PressureCritical {
		debug.FreeOSMemory()
	}
}

func (n *daemonNode) close() {
	n.gate.Close()
	n.cpu.Close()
	n.fs.Close()
	n.node.Close()
}

func runDaemonCore(ctx context.Context, listenAddr string) error {
	stateDir := sys.DefaultStateDir()
	sockPath := sys.DefaultSocketPath()
	node, err := newDaemonNode(peer.Config{
		StateDir:   stateDir,
		ListenAddr: listenAddr,
	})
	if err != nil {
		return err
	}
	defer node.close()

	if _, err := node.node.ListenPeer(); err != nil {
		if peer.IsDeferredListenErr(err) {
			node.logf("yo: peer listener waiting for interface: %v", err)
		} else {
			return fmt.Errorf("listen peer: %w", err)
		}
	}

	ln, err := peer.ListenLocal(sockPath)
	if err != nil {
		return fmt.Errorf("listen local %s: %w", sockPath, err)
	}
	defer ln.Close()

	stopMount := fs.StartMount(node.fs, stateDir, node.logf)
	stopPower := power.Watch(node.logf, node.setPaused)
	stopMemPressure := power.WatchMemoryPressure(node.logf, node.onMemoryPressure)
	stopRoutes := peer.WatchRoutes(node.logf, node.onRouteChange)
	shutdown := sync.OnceFunc(func() {
		stopMount()
		node.gate.Close()
	})
	defer func() {
		shutdown()
		stopRoutes()
		stopMemPressure()
		stopPower()
	}()

	stopShutdown := context.AfterFunc(ctx, shutdown)
	defer stopShutdown()

	return node.node.Serve(ctx, ln, node.router.Serve, nil)
}

func resolveDaemonListenAddr(args []string) (string, error) {
	fs := newFlagSet("daemon")
	listen := fs.String("l", "", "")
	pos, err := parseFlags(fs, args)
	if err != nil {
		return "", err
	}
	if len(pos) > 0 {
		return "", usageErrorf("unexpected arguments: %s", strings.Join(pos, " "))
	}
	var listenSet bool
	fs.Visit(func(f *flag.Flag) { listenSet = listenSet || f.Name == "l" })
	if !listenSet {
		return "", nil
	}
	addr, err := peer.NormalizeListenAddr(*listen)
	if err != nil {
		return "", usageErr(err)
	}
	return addr, nil
}

func runDaemon(ctx context.Context, args []string) error {
	listenAddr, err := resolveDaemonListenAddr(args)
	if err != nil {
		return err
	}
	redirectDaemonStderr()
	return runDaemonCore(ctx, listenAddr)
}
