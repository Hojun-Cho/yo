package peer

import (
	"sync/atomic"
	"testing"
	"testing/synctest"
)

func TestRouteCoalescerImmediateAndPending(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		c := &routeCoalescer{onChange: func() {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
		}}
		defer c.stop()

		c.trigger()
		<-started
		// Burst of triggers while running must coalesce into one trailing rerun.
		for range 5 {
			c.trigger()
		}
		close(release)
		synctest.Wait()
		if got := calls.Load(); got != 2 {
			t.Fatalf("calls = %d, want 2", got)
		}

		// Subsequent trigger after returning to idle fires immediately again.
		c.trigger()
		synctest.Wait()
		if got := calls.Load(); got != 3 {
			t.Fatalf("calls after idle = %d, want 3", got)
		}
	})
}

func TestRouteCoalescerStop(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		started := make(chan struct{})
		release := make(chan struct{})
		var calls atomic.Int32
		c := &routeCoalescer{onChange: func() {
			if calls.Add(1) == 1 {
				close(started)
				<-release
			}
		}}

		c.trigger()
		<-started
		c.trigger()

		stopped := make(chan struct{})
		go func() {
			c.stop()
			close(stopped)
		}()
		synctest.Wait()
		select {
		case <-stopped:
			t.Fatal("stop returned while onChange was still running")
		default:
		}

		close(release)
		<-stopped
		c.trigger()
		synctest.Wait()
		if got := calls.Load(); got != 1 {
			t.Fatalf("calls after stop = %d, want 1", got)
		}
	})
}
