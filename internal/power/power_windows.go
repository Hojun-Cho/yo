//go:build windows

package power

import (
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	deviceNotifyCallback   = 2
	pbtAPMSuspend          = 4
	pbtAPMResumeAutomatic  = 18
	powerSuspendAckTimeout = 1500 * time.Millisecond
)

var (
	modPowrProf                            = windows.NewLazySystemDLL("powrprof.dll")
	procPowerRegisterSuspendResumeNotify   = modPowrProf.NewProc("PowerRegisterSuspendResumeNotification")
	procPowerUnregisterSuspendResumeNotify = modPowrProf.NewProc("PowerUnregisterSuspendResumeNotification")
)

type deviceNotifySubscribeParameters struct {
	callback uintptr
	context  uintptr
}

type winPowerPending uint8

const (
	winPendNone winPowerPending = iota
	winPendPause
	winPendResume
	winPendBounce
)

type powerWatcher struct {
	mu       sync.Mutex
	pend     winPowerPending
	ack      chan struct{}
	lastSent bool
	closed   bool

	notify chan struct{}
	stop   chan struct{}
	done   chan struct{}
}

func (w *powerWatcher) deliver(paused bool, ack chan struct{}) bool {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return false
	}
	dropAck := w.ack
	w.ack = ack
	if paused {
		w.pend = winPendPause
	} else if !w.lastSent && (w.pend == winPendPause || w.pend == winPendBounce) {
		w.pend = winPendBounce
	} else {
		w.pend = winPendResume
	}
	w.mu.Unlock()
	if dropAck != nil {
		close(dropAck)
	}
	select {
	case w.notify <- struct{}{}:
	default:
	}
	return true
}

func (w *powerWatcher) take() (paused bool, changed bool, ack chan struct{}, ok bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.closed || w.pend == winPendNone {
		return false, false, nil, false
	}
	switch w.pend {
	case winPendBounce:
		w.pend = winPendResume
		paused = true
	case winPendPause:
		w.pend = winPendNone
		ack = w.ack
		w.ack = nil
		paused = true
	case winPendResume:
		w.pend = winPendNone
		ack = w.ack
		w.ack = nil
		paused = false
	}
	if paused != w.lastSent {
		w.lastSent = paused
		changed = true
	}
	return paused, changed, ack, true
}

func (w *powerWatcher) close() {
	w.mu.Lock()
	if w.closed {
		w.mu.Unlock()
		return
	}
	w.closed = true
	ack := w.ack
	w.pend = winPendNone
	w.ack = nil
	close(w.stop)
	w.mu.Unlock()
	if ack != nil {
		close(ack)
	}
}

var (
	powerCBOnce   sync.Once
	powerCB       uintptr
	powerMu       sync.Mutex
	powerWatchSeq uintptr
	powerWatchers = make(map[uintptr]*powerWatcher)
)

// Watch observes Windows suspend and resume notifications.
func Watch(logf func(string, ...any), onChange func(bool)) func() {
	powerCBOnce.Do(func() {
		powerCB = windows.NewCallback(func(ctxID, eventType, _ uintptr) uintptr {
			var paused bool
			switch eventType {
			case pbtAPMSuspend:
				paused = true
			case pbtAPMResumeAutomatic:
				paused = false
			default:
				return 0
			}
			powerMu.Lock()
			w := powerWatchers[ctxID]
			powerMu.Unlock()
			if w == nil {
				return 0
			}
			var ack chan struct{}
			if paused {
				ack = make(chan struct{})
			}
			if !w.deliver(paused, ack) || ack == nil {
				return 0
			}
			timer := time.NewTimer(powerSuspendAckTimeout)
			defer timer.Stop()
			select {
			case <-ack:
			case <-w.stop:
			case <-timer.C:
			}
			return 0
		})
	})

	w := &powerWatcher{
		notify: make(chan struct{}, 1),
		stop:   make(chan struct{}),
		done:   make(chan struct{}),
	}

	if err := procPowerRegisterSuspendResumeNotify.Find(); err != nil {
		logf("yo power: PowerRegisterSuspendResumeNotification unavailable: %v", err)
		return func() {}
	}
	if err := procPowerUnregisterSuspendResumeNotify.Find(); err != nil {
		logf("yo power: PowerUnregisterSuspendResumeNotification unavailable: %v", err)
		return func() {}
	}
	powerMu.Lock()
	powerWatchSeq++
	id := powerWatchSeq
	powerWatchers[id] = w
	powerMu.Unlock()

	params := deviceNotifySubscribeParameters{callback: powerCB, context: id}
	var reg windows.Handle
	r1, _, _ := procPowerRegisterSuspendResumeNotify.Call(
		deviceNotifyCallback,
		uintptr(unsafe.Pointer(&params)),
		uintptr(unsafe.Pointer(&reg)),
	)
	if r1 != 0 {
		powerMu.Lock()
		delete(powerWatchers, id)
		powerMu.Unlock()
		logf("yo power: PowerRegisterSuspendResumeNotification error %d", r1)
		return func() {}
	}

	go func() {
		defer close(w.done)
		for {
			for {
				paused, changed, ack, ok := w.take()
				if !ok {
					break
				}
				if changed {
					onChange(paused)
				}
				if ack != nil {
					close(ack)
				}
			}
			select {
			case <-w.stop:
				return
			case <-w.notify:
			}
		}
	}()

	return sync.OnceFunc(func() {
		powerMu.Lock()
		delete(powerWatchers, id)
		powerMu.Unlock()
		w.close()
		_, _, _ = procPowerUnregisterSuspendResumeNotify.Call(uintptr(reg))
		<-w.done
	})
}
