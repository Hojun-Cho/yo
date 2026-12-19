//go:build linux && !android

package power

import (
	"bufio"
	"context"
	"encoding/binary"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"golang.org/x/sys/unix"

	"github.com/Hojun-Cho/yo/internal/sys"
)

func encodeTestPrepareForSleepAt(serial uint32, path string, asleep bool) []byte {
	var v uint32
	if asleep {
		v = 1
	}
	return sys.EncodeDBusMsg(sys.DBusMsg{
		Type:      sys.DBusMsgSignal,
		Flags:     sys.DBusFlagNoReply,
		Serial:    serial,
		Path:      path,
		Iface:     "org.freedesktop.login1.Manager",
		Member:    "PrepareForSleep",
		Signature: "b",
		Body:      binary.LittleEndian.AppendUint32(nil, v),
	})
}

func TestWatchDBusPrepareForSleep(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		for _, permErr := range []error{os.ErrNotExist, os.ErrPermission, syscall.EINVAL, syscall.ENOTSOCK} {
			stop := watchDBus("/perm.sock", func(context.Context, string) (net.Conn, error) {
				return nil, permErr
			}, t.Logf, func(bool) {
				t.Errorf("unexpected onChange for %v", permErr)
			})
			synctest.Wait()
			time.Sleep(10 * time.Second)
			synctest.Wait()
			stop()
		}

		cliConn, srvConn := net.Pipe()
		srvErr := make(chan error, 1)
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			defer srvConn.Close()
			br := bufio.NewReader(srvConn)
			nul, e1 := br.ReadByte()
			authLine, _, e2 := br.ReadLine()
			if e1 != nil || nul != 0 || e2 != nil || !strings.HasPrefix(string(authLine), "AUTH EXTERNAL ") {
				srvErr <- io.ErrUnexpectedEOF
				return
			}
			_, _ = io.WriteString(srvConn, "OK 0123456789abcdef\r\n")
			if line, _, err := br.ReadLine(); err != nil || string(line) != "BEGIN" {
				srvErr <- io.ErrUnexpectedEOF
				return
			}
			for _, wantMember := range []string{"Hello", "AddMatch"} {
				msg, rerr := sys.ReadDBusMsg(br)
				if rerr != nil || msg.Member != wantMember {
					srvErr <- io.ErrUnexpectedEOF
					return
				}
				_, _ = srvConn.Write(sys.EncodeDBusMsg(sys.DBusMsg{
					Type:        sys.DBusMsgReturn,
					Flags:       sys.DBusFlagNoReply,
					Serial:      msg.Serial + 100,
					ReplySerial: msg.Serial,
				}))
			}
			_, _ = srvConn.Write(encodeTestPrepareForSleepAt(199, "/org/freedesktop/login1", false))
			_, _ = srvConn.Write(encodeTestPrepareForSleepAt(200, "/org/freedesktop/other", true))
			_, _ = srvConn.Write(sys.EncodeDBusMsg(sys.DBusMsg{
				Type:      sys.DBusMsgSignal,
				Flags:     sys.DBusFlagNoReply,
				Serial:    200,
				Path:      "/org/freedesktop/login1",
				Iface:     "org.freedesktop.login1.Manager",
				Member:    "PrepareForSleep",
				Signature: "b",
				Body:      binary.LittleEndian.AppendUint32(nil, 2),
			}))
			for i, asleep := range []bool{true, true, false, false, true} {
				_, _ = srvConn.Write(encodeTestPrepareForSleepAt(uint32(201+i), "/org/freedesktop/login1", asleep))
			}
			srvErr <- nil
		}()

		var attempts atomic.Int32
		events := make(chan bool, 6)
		stop := watchDBus("/bus.sock", func(context.Context, string) (net.Conn, error) {
			switch attempts.Add(1) {
			case 1:
				return nil, syscall.ECONNREFUSED
			case 2:
				return cliConn, nil
			case 3:
				p1, p2 := net.Pipe()
				_ = p2.Close()
				return p1, nil
			default:
				return nil, syscall.ECONNREFUSED
			}
		}, t.Logf, func(asleep bool) { events <- asleep })
		defer stop()

		synctest.Wait()
		time.Sleep(time.Second)
		synctest.Wait()

		if err := <-srvErr; err != nil {
			t.Fatalf("fake dbus server: %v", err)
		}
		synctest.Wait()
		for i, want := range []bool{true, false, true, false} {
			select {
			case got := <-events:
				if got != want {
					t.Errorf("event[%d] = %v, want %v", i, got, want)
				}
			default:
				t.Errorf("missing event[%d] (%v)", i, want)
			}
		}
		stop()
		stop()
		<-srvDone
		if n := len(events); n != 0 {
			t.Errorf("extra events after dedup = %d, want 0", n)
		}
	})
}

func TestDelayInhibitTransientRetryVsPermanentDisable(t *testing.T) {
	t.Parallel()

	// Over a real Unix socket fake bus: a transient NoReply on first Inhibit
	// does NOT permanently disable delay lock, so a subsequent wake retries and
	// succeeds; AccessDenied disables permanently while sleep/wake events keep firing.
	runCase := func(t *testing.T, firstErr string, expectRetry bool) {
		t.Helper()
		sock := filepath.Join(t.TempDir(), "bus.sock")
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: sock, Net: "unix"})
		if err != nil {
			t.Fatalf("ListenUnix: %v", err)
		}
		defer ln.Close()

		pr, pw, err := os.Pipe()
		if err != nil {
			t.Fatalf("os.Pipe: %v", err)
		}
		defer pr.Close()
		defer pw.Close()

		var inhibitCalls atomic.Int32
		inhibitDone := make(chan struct{}, 4)
		watchReady := make(chan *net.UnixConn, 1)
		srvCtx, srvCancel := context.WithCancel(context.Background())
		defer srvCancel()
		go func() {
			for {
				uc, aerr := ln.AcceptUnix()
				if aerr != nil {
					return
				}
				go func(c *net.UnixConn) {
					defer c.Close()
					br := bufio.NewReader(c)
					if b, err := br.ReadByte(); err != nil || b != 0 {
						return
					}
					if _, err := br.ReadString('\n'); err != nil {
						return
					}
					_, _ = io.WriteString(c, "OK deadbeef\r\n")
					var fdMode bool
					for {
						line, err := br.ReadString('\n')
						if err != nil {
							return
						}
						switch strings.TrimSpace(line) {
						case "NEGOTIATE_UNIX_FD":
							fdMode = true
							_, _ = io.WriteString(c, "AGREE_UNIX_FD\r\n")
						case "BEGIN":
							goto msgs
						}
					}
				msgs:
					hello, err := sys.ReadDBusMsg(br)
					if err != nil {
						return
					}
					_, _ = c.Write(sys.EncodeDBusMsg(sys.DBusMsg{
						Type:        sys.DBusMsgReturn,
						Serial:      1,
						ReplySerial: hello.Serial,
					}))
					call, err := sys.ReadDBusMsg(br)
					if err != nil {
						return
					}
					if !fdMode {
						_, _ = c.Write(sys.EncodeDBusMsg(sys.DBusMsg{
							Type:        sys.DBusMsgReturn,
							Serial:      2,
							ReplySerial: call.Serial,
						}))
						watchReady <- c
						<-srvCtx.Done()
						return
					}
					n := inhibitCalls.Add(1)
					if n == 1 {
						_, _ = c.Write(sys.EncodeDBusMsg(sys.DBusMsg{
							Type:        sys.DBusMsgError,
							Serial:      2,
							ReplySerial: call.Serial,
							ErrorName:   firstErr,
						}))
					} else {
						var body [4]byte
						reply := sys.EncodeDBusMsg(sys.DBusMsg{
							Type:        sys.DBusMsgReturn,
							Serial:      2,
							ReplySerial: call.Serial,
							Signature:   "h",
							Body:        body[:],
						})
						_, _, _ = c.WriteMsgUnix(reply, unix.UnixRights(int(pr.Fd())), nil)
					}
					inhibitDone <- struct{}{}
				}(uc)
			}
		}()

		events := make(chan bool, 4)
		stop := watchDBus(sock, func(ctx context.Context, path string) (net.Conn, error) {
			var d net.Dialer
			return d.DialContext(ctx, "unix", path)
		}, t.Logf, func(asleep bool) { events <- asleep })
		defer stop()

		watchConn := <-watchReady
		<-inhibitDone // initial armDelay finished

		_, _ = watchConn.Write(encodeTestPrepareForSleepAt(10, "/org/freedesktop/login1", true))
		<-events
		_, _ = watchConn.Write(encodeTestPrepareForSleepAt(11, "/org/freedesktop/login1", false))
		<-events

		if expectRetry {
			<-inhibitDone
		} else {
			// Trigger another round-trip on the watch connection to ensure wake handling completed.
			_, _ = watchConn.Write(encodeTestPrepareForSleepAt(12, "/org/freedesktop/login1", true))
			<-events
			select {
			case <-inhibitDone:
				t.Errorf("firstErr=%s unexpectedly retried Inhibit after permanent error", firstErr)
			default:
			}
		}
	}

	t.Run("transient_NoReply_retries", func(t *testing.T) {
		t.Parallel()
		runCase(t, "org.freedesktop.DBus.Error.NoReply", true)
	})
	t.Run("permanent_AccessDenied_disables", func(t *testing.T) {
		t.Parallel()
		runCase(t, "org.freedesktop.DBus.Error.AccessDenied", false)
	})
}

func TestWatchDBusRecoversAfterManyTransientFailures(t *testing.T) {
	t.Parallel()
	synctest.Test(t, func(t *testing.T) {
		cliConn, srvConn := net.Pipe()
		srvDone := make(chan struct{})
		go func() {
			defer close(srvDone)
			defer srvConn.Close()
			br := bufio.NewReader(srvConn)
			if b, err := br.ReadByte(); err != nil || b != 0 {
				return
			}
			if _, _, err := br.ReadLine(); err != nil {
				return
			}
			_, _ = io.WriteString(srvConn, "OK 0123456789abcdef\r\n")
			if line, _, err := br.ReadLine(); err != nil || string(line) != "BEGIN" {
				return
			}
			for range 2 {
				msg, err := sys.ReadDBusMsg(br)
				if err != nil {
					return
				}
				_, _ = srvConn.Write(sys.EncodeDBusMsg(sys.DBusMsg{
					Type:        sys.DBusMsgReturn,
					Flags:       sys.DBusFlagNoReply,
					Serial:      msg.Serial + 100,
					ReplySerial: msg.Serial,
				}))
			}
			_, _ = srvConn.Write(encodeTestPrepareForSleepAt(300, "/org/freedesktop/login1", true))
		}()

		var attempts atomic.Int32
		events := make(chan bool, 2)
		stop := watchDBus("/bus.sock", func(context.Context, string) (net.Conn, error) {
			if attempts.Add(1) <= 7 {
				return nil, syscall.ECONNREFUSED
			}
			return cliConn, nil
		}, t.Logf, func(asleep bool) { events <- asleep })
		defer stop()

		// Advance past 7 capped-backoff retries: 1+2+4+8+16+32+60 = 123s.
		synctest.Wait()
		time.Sleep(130 * time.Second)
		synctest.Wait()

		select {
		case got := <-events:
			if !got {
				t.Errorf("first event after reconnect = %v, want true", got)
			}
		default:
			t.Fatalf("watchDBus did not recover after %d transient dial failures", attempts.Load())
		}
		stop()
		<-srvDone
	})
}
