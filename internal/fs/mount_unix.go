//go:build (darwin && !ios) || (linux && !android)

package fs

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
)

func (ft *Tree) registerMount(h mountHooks) func() {
	p := &h
	ft.mount.Store(p)
	return func() { ft.mount.CompareAndSwap(p, nil) }
}

func (ft *Tree) mountRootNames() []string {
	var names []string
	var self string
	if ft.b != nil {
		nm := ft.b.Net()
		for _, t := range peer.DialablePeers(nm) {
			names = append(names, t.Name)
		}
		self = peer.SelfHostName(nm)
	}
	if self == "" {
		self = peer.OSShortHostName()
	}
	if self != "" && !slices.Contains(names, self) {
		names = append(names, self)
	}
	slices.Sort(names)
	return names
}

func runMount(ctx context.Context, timeout time.Duration, name string, args ...string) error {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Env = append(os.Environ(), "LC_ALL=C", "LANGUAGE=C")
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	if err == nil {
		return nil
	}
	if msg := strings.TrimSpace(string(out)); msg != "" {
		return fmt.Errorf("%s: %w (%s)", name, err, msg)
	}
	return fmt.Errorf("%s: %w", name, err)
}

// mountDriver configures the background NFS mount lifecycle loop.
type mountDriver struct {
	MountPoint string
	Server     *nfsServer
	Logf       peer.Logf
	IsHealthy  func() bool
	Mount      func(context.Context) error
	Watch      func() (<-chan struct{}, func(), error)
}

// startMountDriver starts the NFS server and supervises its OS mount until the
// returned stop function is called or a persistent mount error occurs.
func startMountDriver(d mountDriver) func() {
	d.Server.Start()
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	fsCh, stopWatch, werr := d.Watch()
	if werr != nil {
		d.Logf("yo: watch mounts: %v", werr)
		fsCh = nil
	}
	initState := mountUnmounted
	if d.IsHealthy() {
		initState = mountMounted
	}
	var teardownOnce sync.Once
	teardown := func() {
		teardownOnce.Do(func() {
			d.Server.setMounted(false)
			if werr == nil {
				stopWatch()
			}
			d.Server.Close()
		})
	}
	go func() {
		defer close(done)
		(&mountLoop{
			mp:         d.MountPoint,
			logf:       d.Logf,
			eventCh:    fsCh,
			onState:    d.Server.setMounted,
			isHealthy:  d.IsHealthy,
			doMount:    d.Mount,
			pseudoDevs: &d.Server.ft.pseudoDevs,
			state:      initState,
		}).run(ctx)
		if ctx.Err() == nil {
			teardown()
		}
	}()

	var stopOnce sync.Once
	return func() {
		stopOnce.Do(func() {
			cancel()
			<-done
			teardown()
		})
	}
}
