//go:build windows

package peer

import (
	"sync"

	"golang.org/x/sys/windows"
)

var (
	winRouteCBOnce   sync.Once
	winRouteCB       uintptr
	winRouteRegMu    sync.Mutex
	winRouteMu       sync.Mutex
	winRouteAddrH    windows.Handle
	winRouteRouteH   windows.Handle
	winRouteSeq      uint64
	winRouteWatchers = make(map[uint64]func())
)

func watchRoutesRaw(_ Logf, trigger func()) (func(), bool) {
	winRouteCBOnce.Do(func() {
		winRouteCB = windows.NewCallback(func(_, _, _ uintptr) uintptr {
			winRouteMu.Lock()
			cbs := make([]func(), 0, len(winRouteWatchers))
			for _, fn := range winRouteWatchers {
				cbs = append(cbs, fn)
			}
			winRouteMu.Unlock()
			for _, fn := range cbs {
				fn()
			}
			return 0
		})
	})

	winRouteRegMu.Lock()
	winRouteMu.Lock()
	needReg := len(winRouteWatchers) == 0
	winRouteMu.Unlock()

	var addrHandle, routeHandle windows.Handle
	if needReg {
		if err := windows.NotifyUnicastIpAddressChange(windows.AF_UNSPEC, winRouteCB, nil, false, &addrHandle); err != nil {
			winRouteRegMu.Unlock()
			return nil, false
		}
		if err := windows.NotifyRouteChange2(windows.AF_UNSPEC, winRouteCB, nil, false, &routeHandle); err != nil {
			winRouteRegMu.Unlock()
			_ = windows.CancelMibChangeNotify2(addrHandle)
			return nil, false
		}
	}

	if needReg {
		winRouteAddrH = addrHandle
		winRouteRouteH = routeHandle
	}
	winRouteMu.Lock()
	winRouteSeq++
	id := winRouteSeq
	winRouteWatchers[id] = trigger
	winRouteMu.Unlock()
	winRouteRegMu.Unlock()

	return func() {
		winRouteRegMu.Lock()
		winRouteMu.Lock()
		delete(winRouteWatchers, id)
		empty := len(winRouteWatchers) == 0
		winRouteMu.Unlock()
		var ah, rh windows.Handle
		if empty {
			ah = winRouteAddrH
			rh = winRouteRouteH
			winRouteAddrH = 0
			winRouteRouteH = 0
		}
		if ah != 0 {
			_ = windows.CancelMibChangeNotify2(ah)
		}
		if rh != 0 {
			_ = windows.CancelMibChangeNotify2(rh)
		}
		winRouteRegMu.Unlock()
	}, true
}
