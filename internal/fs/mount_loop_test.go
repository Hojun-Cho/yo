//go:build (darwin && !ios) || (linux && !android)

package fs

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
	"github.com/Hojun-Cho/yo/internal/peer/rpctest"
)

func newMountTestServer(t *testing.T) (*Tree, *nfsServer, *rpctest.PipeListener) {
	t.Helper()
	ft := NewTree(nil, &peer.StreamGate{}, t.Logf)
	t.Cleanup(ft.Close)
	ln := rpctest.NewPipeListener()
	srv := newNFSServer(ft, func() []string { return nil }, ln, false, "")
	return ft, srv, ln
}

func TestMountDriverLifecycle(t *testing.T) {
	t.Parallel()

	t.Run("healthy_reuse_and_event_remount", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ft, srv, _ := newMountTestServer(t)
			var healthy atomic.Bool
			healthy.Store(true)
			evCh := make(chan struct{}, 1)
			remounted := make(chan struct{}, 1)
			stop := startMountDriver(mountDriver{
				MountPoint: "/n",
				Server:     srv,
				Logf:       t.Logf,
				IsHealthy:  healthy.Load,
				Mount: func(context.Context) error {
					healthy.Store(true)
					select {
					case remounted <- struct{}{}:
					default:
					}
					return nil
				},
				Watch: func() (<-chan struct{}, func(), error) {
					return evCh, func() {}, nil
				},
			})
			defer stop()
			synctest.Wait()
			if _, mounted := ft.MountRoot(); !mounted {
				t.Fatal("healthy reuse: MountRoot() = false, want true")
			}

			healthy.Store(false)
			evCh <- struct{}{}
			synctest.Wait()
			select {
			case <-remounted:
			default:
				t.Fatal("after unmount event: expected remount")
			}
			if _, mounted := ft.MountRoot(); !mounted {
				t.Fatal("after unmount event: MountRoot() = false, want true")
			}
		})
	})

	t.Run("transient_retry_and_recovery", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ft, srv, _ := newMountTestServer(t)
			var attempts atomic.Int32
			stop := startMountDriver(mountDriver{
				MountPoint: "/n",
				Server:     srv,
				Logf:       t.Logf,
				IsHealthy: func() bool {
					_, ok := ft.MountRoot()
					return ok
				},
				Mount: func(context.Context) error {
					if attempts.Add(1) < 3 {
						return errors.New("transient busy")
					}
					return nil
				},
				Watch: func() (<-chan struct{}, func(), error) {
					return nil, func() {}, nil
				},
			})
			defer stop()

			synctest.Wait()
			if _, mounted := ft.MountRoot(); mounted {
				t.Fatal("after initial failure: MountRoot() = true, want false")
			}

			for range 10 {
				if _, mounted := ft.MountRoot(); mounted {
					break
				}
				time.Sleep(time.Minute)
				synctest.Wait()
			}
			if _, mounted := ft.MountRoot(); !mounted {
				t.Fatal("after transient retries: MountRoot() = false, want true")
			}
		})
	})

	t.Run("persistent_error_stops_and_tears_down", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			ft, srv, ln := newMountTestServer(t)
			var watchStopped atomic.Bool
			stop := startMountDriver(mountDriver{
				MountPoint: "/n",
				Server:     srv,
				Logf:       t.Logf,
				Watch: func() (<-chan struct{}, func(), error) {
					ch := make(chan struct{}, 1)
					return ch, func() { watchStopped.Store(true) }, nil
				},
				IsHealthy: func() bool { return false },
				Mount: func(context.Context) error {
					return fmt.Errorf("/n missing: %w", errPersistentMount)
				},
			})
			synctest.Wait()
			if !watchStopped.Load() {
				t.Error("Watch was not stopped after persistent mount error")
			}
			if _, mounted := ft.MountRoot(); mounted {
				t.Error("MountRoot() = mounted after persistent error")
			}
			if _, err := ln.Accept(); !errors.Is(err, net.ErrClosed) {
				t.Errorf("nfsServer listener not closed after persistent error: %v", err)
			}
			stop()
		})
	})

	t.Run("stop_during_retry_exits_promptly", func(t *testing.T) {
		t.Parallel()
		synctest.Test(t, func(t *testing.T) {
			_, srv, _ := newMountTestServer(t)
			stop := startMountDriver(mountDriver{
				MountPoint: "/n",
				Server:     srv,
				Logf:       t.Logf,
				IsHealthy:  func() bool { return false },
				Mount: func(context.Context) error {
					return errors.New("temporary error")
				},
				Watch: func() (<-chan struct{}, func(), error) {
					return nil, func() {}, nil
				},
			})
			synctest.Wait()
			stop()
		})
	})
}
