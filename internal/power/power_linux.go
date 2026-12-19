//go:build linux && !android

package power

import (
	"bufio"
	"context"
	"errors"
	"net"
	"os"
	"sync"
	"syscall"
	"time"

	"github.com/Hojun-Cho/yo/internal/sys"
)

const (
	dbusMatchRule        = "type='signal',sender='org.freedesktop.login1',path='/org/freedesktop/login1',interface='org.freedesktop.login1.Manager',member='PrepareForSleep'"
	dbusHandshakeTimeout = 2 * time.Second
	dbusReconnectMin     = time.Second
	dbusReconnectMax     = 60 * time.Second
)

// Watch observes logind PrepareForSleep signals on the system D-Bus.
func Watch(logf func(string, ...any), onChange func(bool)) func() {
	sockPath := sys.SystemDBusPath()
	if sockPath == "" {
		return func() {}
	}
	dialer := net.Dialer{Timeout: dbusHandshakeTimeout}
	return watchDBus(sockPath, func(ctx context.Context, path string) (net.Conn, error) {
		return dialer.DialContext(ctx, "unix", path)
	}, logf, onChange)
}

func isPermanentDBusDialErr(err error) bool {
	return errors.Is(err, os.ErrNotExist) ||
		errors.Is(err, os.ErrPermission) ||
		errors.Is(err, syscall.EINVAL) ||
		errors.Is(err, syscall.ENOTSOCK) ||
		errors.Is(err, syscall.ENOTDIR) ||
		errors.Is(err, syscall.EAFNOSUPPORT)
}

func isPermanentInhibitDBusErr(name string) bool {
	switch name {
	case "org.freedesktop.DBus.Error.AccessDenied",
		"org.freedesktop.DBus.Error.InteractiveAuthorizationRequired",
		"org.freedesktop.DBus.Error.UnknownMethod",
		"org.freedesktop.DBus.Error.UnknownInterface",
		"org.freedesktop.DBus.Error.UnknownObject",
		"org.freedesktop.DBus.Error.InvalidArgs",
		"org.freedesktop.DBus.Error.NotSupported":
		return true
	}
	return false
}

var errDelayUnsupported = errors.New("sleep delay inhibitor requires unix socket")

func acquireSleepDelayFD(ctx context.Context, sockPath string, dial func(context.Context, string) (net.Conn, error)) (int, error) {
	dctx, cancel := context.WithTimeout(ctx, dbusHandshakeTimeout)
	nc, err := dial(dctx, sockPath)
	cancel()
	if err != nil {
		return -1, err
	}
	uc, ok := nc.(*net.UnixConn)
	if !ok {
		_ = nc.Close()
		return -1, errDelayUnsupported
	}
	defer uc.Close()
	return sys.DBusLogindInhibitFD(ctx, uc, "sleep", "yo", "pause mesh streams", "delay")
}

type delayState uint8

const (
	delayUnarmed delayState = iota
	delayArmed
	delayDisabled
)

type dbusWatchState struct {
	asleep    bool
	connected bool
	delay     delayState
	delayFD   int
}

func (s *dbusWatchState) releaseDelay() {
	if s.delay == delayArmed {
		_ = syscall.Close(s.delayFD)
		s.delay = delayUnarmed
		s.delayFD = -1
	}
}

func (s *dbusWatchState) setAsleep(ctx context.Context, asleep bool, onChange func(bool)) bool {
	if s.asleep == asleep {
		return true
	}
	s.asleep = asleep
	if ctx.Err() != nil {
		return false
	}
	onChange(asleep)
	return true
}

func watchDBus(sockPath string, dial func(context.Context, string) (net.Conn, error), logf func(string, ...any), onChange func(bool)) func() {
	var mu sync.Mutex
	var curConn net.Conn
	ctx, cancel := context.WithCancel(context.Background())
	closeCurConn := func() {
		mu.Lock()
		c := curConn
		curConn = nil
		mu.Unlock()
		if c != nil {
			_ = c.Close()
		}
	}
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer closeCurConn()
		st := dbusWatchState{delayFD: -1}
		defer st.releaseDelay()
		armDelay := func() (noLogind bool) {
			if st.delay != delayUnarmed || ctx.Err() != nil {
				return false
			}
			fd, err := acquireSleepDelayFD(ctx, sockPath, dial)
			if err != nil {
				if errors.Is(err, errDelayUnsupported) {
					st.delay = delayDisabled
				} else if de, dbusErr := errors.AsType[*sys.DBusError](err); dbusErr {
					if de.Name == "org.freedesktop.DBus.Error.ServiceUnknown" || de.Name == "org.freedesktop.DBus.Error.NameHasNoOwner" {
						return true
					}
					if isPermanentInhibitDBusErr(de.Name) {
						st.delay = delayDisabled
						logf("yo power: logind sleep delay inhibitor unavailable: %v", err)
					} else if ctx.Err() == nil {
						logf("yo power: logind sleep delay inhibitor failed: %v", err)
					}
				} else if ctx.Err() == nil {
					logf("yo power: logind sleep delay inhibitor failed: %v", err)
				}
				return false
			}
			if fd >= 0 {
				st.delay = delayArmed
				st.delayFD = fd
			}
			return false
		}
		backoff := dbusReconnectMin
		waitRetry := func() bool {
			t := time.NewTimer(backoff)
			select {
			case <-ctx.Done():
				t.Stop()
				return false
			case <-t.C:
			}
			backoff = min(backoff*2, dbusReconnectMax)
			return ctx.Err() == nil
		}
		for {
			if ctx.Err() != nil {
				return
			}
			nc, derr := dial(ctx, sockPath)
			if derr != nil {
				if ctx.Err() != nil {
					return
				}
				if !st.connected && isPermanentDBusDialErr(derr) {
					logf("yo power: dbus socket %s unavailable (%v); sleep watch disabled", sockPath, derr)
					return
				}
				if !waitRetry() {
					return
				}
				continue
			}
			mu.Lock()
			if ctx.Err() != nil {
				mu.Unlock()
				_ = nc.Close()
				return
			}
			curConn = nc
			mu.Unlock()
			br, ierr := initDBusWatch(nc)
			if ierr != nil {
				closeCurConn()
				if ctx.Err() == nil {
					logf("yo power: dbus setup: %v", ierr)
				}
				if !st.connected {
					if _, permanent := errors.AsType[*sys.DBusError](ierr); permanent {
						return
					}
				}
				if !waitRetry() {
					return
				}
				continue
			}
			firstConnect := !st.connected
			st.connected = true
			_ = nc.SetDeadline(time.Time{})
			backoff = dbusReconnectMin
			if !st.asleep && armDelay() && firstConnect {
				logf("yo power: org.freedesktop.login1 unavailable; sleep watch disabled")
				return
			}
			for {
				msg, rerr := sys.ReadDBusMsg(br)
				if rerr != nil {
					if ctx.Err() != nil {
						return
					}
					logf("yo power: dbus read: %v", rerr)
					break
				}
				asleep, ok := parsePrepareForSleep(msg)
				if !ok || st.asleep == asleep {
					continue
				}
				if !st.setAsleep(ctx, asleep, onChange) {
					return
				}
				if asleep {
					st.releaseDelay()
				} else {
					armDelay()
				}
			}
			closeCurConn()
			st.releaseDelay()
			st.setAsleep(ctx, false, onChange)
			if !waitRetry() {
				return
			}
		}
	}()

	return sync.OnceFunc(func() {
		cancel()
		closeCurConn()
		wg.Wait()
	})
}

func initDBusWatch(conn net.Conn) (*bufio.Reader, error) {
	_ = conn.SetDeadline(time.Now().Add(dbusHandshakeTimeout))
	br, err := sys.DBusHandshake(conn)
	if err != nil {
		return nil, err
	}
	if _, err := sys.DBusCall(conn, br, 2, "org.freedesktop.DBus", "/org/freedesktop/DBus", "org.freedesktop.DBus", "AddMatch", "s", sys.DBusAppendString(nil, dbusMatchRule)); err != nil {
		return nil, err
	}
	return br, nil
}

func parsePrepareForSleep(msg sys.DBusMsg) (bool, bool) {
	if msg.Type != sys.DBusMsgSignal || msg.Path != "/org/freedesktop/login1" || msg.Iface != "org.freedesktop.login1.Manager" || msg.Member != "PrepareForSleep" {
		return false, false
	}
	if msg.Signature != "b" || len(msg.Body) < 4 {
		return false, false
	}
	v := msg.ByteOrder.Uint32(msg.Body[:4])
	if v > 1 {
		return false, false
	}
	return v == 1, true
}
