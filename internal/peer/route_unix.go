//go:build darwin || linux

package peer

import (
	"errors"
	"os"

	"golang.org/x/sys/unix"
)

func watchRouteFD(fd int, name string, bufSize int, parse func([]byte) bool, logf Logf, trigger func()) (func(), bool) {
	f := os.NewFile(uintptr(fd), name)
	done := make(chan struct{})
	go func() {
		defer close(done)
		buf := make([]byte, bufSize)
		for {
			n, rerr := f.Read(buf)
			if rerr != nil {
				if errors.Is(rerr, unix.ENOBUFS) {
					trigger()
					continue
				}
				if !errors.Is(rerr, os.ErrClosed) {
					logf("yo: route watch %s stopped: %v", name, rerr)
				}
				return
			}
			if n > 0 && (n == len(buf) || parse(buf[:n])) {
				trigger()
			}
		}
	}()
	return func() {
		_ = f.Close()
		<-done
	}, true
}

func trackIfUp[K comparable](ifFlags map[K]uint32, idx K, up uint32) bool {
	if up == 0 {
		if _, seen := ifFlags[idx]; seen {
			delete(ifFlags, idx)
			return true
		}
		return false
	}
	if prev, seen := ifFlags[idx]; !seen || prev != up {
		ifFlags[idx] = up
		return true
	}
	return false
}
