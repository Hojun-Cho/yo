//go:build (darwin && !ios) || (linux && !android)

package fs

import (
	"context"
	"errors"
	"time"

	"github.com/Hojun-Cho/yo/internal/peer"
)

const maxMountBackoff = 60 * time.Second

// errPersistentMount marks a mount prerequisite failure that stops retry backoff.
var errPersistentMount = errors.New("persistent mount error")

type mountState uint8

const (
	mountUnmounted mountState = iota
	mountMounted
	mountRetrying
)

type mountLoop struct {
	mp         string
	logf       peer.Logf
	eventCh    <-chan struct{}
	onState    func(mounted bool)
	isHealthy  func() bool
	doMount    func(context.Context) error
	pseudoDevs *pseudoDevCache
	state      mountState

	lastErr string
	retry   *time.Timer
	backoff time.Duration
}

func (l *mountLoop) stopRetry() {
	if l.retry != nil {
		l.retry.Stop()
		l.retry = nil
	}
}

func (l *mountLoop) setMounted() {
	l.state = mountMounted
	l.backoff = time.Second
	l.stopRetry()
	l.onState(true)
}

func (l *mountLoop) scheduleRetry() {
	l.state = mountRetrying
	l.onState(false)
	l.stopRetry()
	if l.backoff <= 0 {
		l.backoff = time.Second
	}
	l.retry = time.NewTimer(l.backoff)
	l.backoff = min(l.backoff*2, maxMountBackoff)
}

func (l *mountLoop) tryMount(ctx context.Context) bool {
	err := l.doMount(ctx)
	if err == nil {
		l.lastErr = ""
		l.setMounted()
		return true
	}
	if ctx.Err() == nil {
		if msg := err.Error(); msg != l.lastErr {
			l.lastErr = msg
			l.logf("yo: mount %s: %v", l.mp, err)
		}
	}
	if errors.Is(err, errPersistentMount) {
		l.backoff = time.Second
		l.stopRetry()
		l.state = mountUnmounted
		l.onState(false)
		return false
	}
	l.scheduleRetry()
	return true
}

func (l *mountLoop) run(ctx context.Context) {
	defer l.stopRetry()

	l.onState(l.state == mountMounted)
	if l.state == mountUnmounted {
		if !l.tryMount(ctx) {
			return
		}
	}
	for {
		var retryC <-chan time.Time
		if l.retry != nil {
			retryC = l.retry.C
		}
		select {
		case <-ctx.Done():
			return
		case <-l.eventCh:
			l.pseudoDevs.bump()
			if l.isHealthy() {
				l.setMounted()
			} else if l.state == mountMounted {
				if !l.tryMount(ctx) {
					return
				}
			}
		case <-retryC:
			l.retry = nil
			if l.isHealthy() {
				l.setMounted()
			} else if !l.tryMount(ctx) {
				return
			}
		}
	}
}
