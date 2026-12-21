//go:build windows

package peer

import (
	"slices"
	"sync"

	"golang.org/x/sys/windows"
)

var (
	winRouteCBOnce   sync.Once
	winRouteCB       uintptr
	winRouteMu       sync.Mutex
	winRouteAddrH    windows.Handle
	winRouteRouteH   windows.Handle
	winRouteTriggers []*func()
)

func watchRoutesRaw(_ Logf, trigger func()) (func(), bool) {
	winRouteCBOnce.Do(func() {
		winRouteCB = windows.NewCallback(func(_, _, _ uintptr) uintptr {
			winRouteMu.Lock()
			cbs := slices.Clone(winRouteTriggers)
			winRouteMu.Unlock()
			for _, fn := range cbs {
				(*fn)()
			}
			return 0
		})
	})

	fn := trigger
	winRouteMu.Lock()
	if len(winRouteTriggers) == 0 {
		var addrH, routeH windows.Handle
		if err := windows.NotifyUnicastIpAddressChange(windows.AF_UNSPEC, winRouteCB, nil, false, &addrH); err != nil {
			winRouteMu.Unlock()
			return nil, false
		}
		if err := windows.NotifyRouteChange2(windows.AF_UNSPEC, winRouteCB, nil, false, &routeH); err != nil {
			winRouteMu.Unlock()
			_ = windows.CancelMibChangeNotify2(addrH)
			return nil, false
		}
		winRouteAddrH = addrH
		winRouteRouteH = routeH
	}
	winRouteTriggers = append(winRouteTriggers, &fn)
	winRouteMu.Unlock()

	return sync.OnceFunc(func() {
		winRouteMu.Lock()
		winRouteTriggers = slices.DeleteFunc(winRouteTriggers, func(p *func()) bool { return p == &fn })
		var addrH, routeH windows.Handle
		if len(winRouteTriggers) == 0 {
			addrH, routeH = winRouteAddrH, winRouteRouteH
			winRouteAddrH, winRouteRouteH = 0, 0
		}
		winRouteMu.Unlock()
		if addrH != 0 {
			_ = windows.CancelMibChangeNotify2(addrH)
		}
		if routeH != 0 {
			_ = windows.CancelMibChangeNotify2(routeH)
		}
	}), true
}
