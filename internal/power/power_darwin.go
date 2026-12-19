//go:build darwin && !ios

package power

/*
#cgo LDFLAGS: -framework IOKit
#include <IOKit/IOKitLib.h>
#include <IOKit/IOMessage.h>
#include <IOKit/pwr_mgt/IOPM.h>
#include <IOKit/pwr_mgt/IOPMLib.h>
#include <dispatch/dispatch.h>
#include <errno.h>
#include <fcntl.h>
#include <poll.h>
#include <stdint.h>
#include <stdlib.h>
#include <time.h>
#include <unistd.h>

typedef enum {
	YoPowerAwake = 0,
	YoPowerSleeping
} yoPowerState;

typedef struct yoPowerWatcher {
	io_connect_t          rootPort;
	IONotificationPortRef notifyPort;
	io_object_t           notifier;
	dispatch_queue_t      q;
	yoPowerState          state;
	int                   evtWriteFD;
	int                   ackReadFD;
	uint8_t               sleepSeq;
} yoPowerWatcher;

static void yoPowerNoop(void *ctx) {
	(void)ctx;
}

static int yoPowerSendSleep(int evtWriteFD, int ackReadFD, uint8_t *sleepSeq, int timeoutMs) {
	(*sleepSeq)++;
	if (*sleepSeq == 0) {
		*sleepSeq = 1;
	}
	uint8_t want = *sleepSeq;
	uint8_t msg[2] = { 'S', want };
	uint8_t buf[16];
	for (;;) {
		ssize_t dn = read(ackReadFD, buf, sizeof(buf));
		if (dn > 0) {
			continue;
		}
		if (dn < 0 && errno == EINTR) {
			continue;
		}
		break;
	}
	ssize_t wn;
	do {
		wn = write(evtWriteFD, msg, 2);
	} while (wn < 0 && errno == EINTR);
	if (wn != 2) {
		return 0;
	}
	struct timespec start, now;
	clock_gettime(CLOCK_MONOTONIC, &start);
	for (;;) {
		clock_gettime(CLOCK_MONOTONIC, &now);
		long elapsed = (now.tv_sec - start.tv_sec) * 1000 + (now.tv_nsec - start.tv_nsec) / 1000000;
		if (elapsed < 0) {
			elapsed = 0;
		}
		if (elapsed >= timeoutMs) {
			return 1;
		}
		struct pollfd pfd = { .fd = ackReadFD, .events = POLLIN };
		int pr = poll(&pfd, 1, (int)(timeoutMs - elapsed));
		if (pr < 0 && errno == EINTR) {
			continue;
		}
		if (pr <= 0 || (pfd.revents & (POLLERR | POLLNVAL)) || !(pfd.revents & (POLLIN | POLLHUP))) {
			return 1;
		}
		for (;;) {
			ssize_t n = read(ackReadFD, buf, sizeof(buf));
			if (n > 0) {
				for (ssize_t i = 0; i < n; i++) {
					if (buf[i] == want) {
						return 1;
					}
				}
				continue;
			}
			if (n == 0) {
				return 1;
			}
			if (errno == EINTR) {
				continue;
			}
			if (errno == EAGAIN || errno == EWOULDBLOCK) {
				if (pfd.revents & POLLHUP) {
					return 1;
				}
				break;
			}
			return 1;
		}
	}
}

static void yoPowerCallback(void *refcon, io_service_t service, natural_t msgType, void *msgArg) {
	(void)service;
	yoPowerWatcher *w = (yoPowerWatcher *)refcon;
	switch (msgType) {
	case kIOMessageCanSystemSleep:
		IOAllowPowerChange(w->rootPort, (intptr_t)msgArg);
		break;
	case kIOMessageSystemWillSleep:
		if (w->state == YoPowerAwake) {
			if (yoPowerSendSleep(w->evtWriteFD, w->ackReadFD, &w->sleepSeq, 2000)) {
				w->state = YoPowerSleeping;
			}
		}
		IOAllowPowerChange(w->rootPort, (intptr_t)msgArg);
		break;
	case kIOMessageSystemWillNotSleep:
	case kIOMessageSystemHasPoweredOn:
		if (w->state != YoPowerAwake) {
			uint8_t wake[2] = { 'W', 0 };
			ssize_t wn;
			do {
				wn = write(w->evtWriteFD, wake, 2);
			} while (wn < 0 && errno == EINTR);
			if (wn == 2) {
				w->state = YoPowerAwake;
			}
		}
		break;
	default:
		break;
	}
}

static void yoSetNonBlock(int fd) {
	int flags = fcntl(fd, F_GETFL, 0);
	if (flags >= 0) {
		(void)fcntl(fd, F_SETFL, flags | O_NONBLOCK);
	}
}

static yoPowerWatcher *yoPowerStart(int evtWriteFD, int ackReadFD) {
	yoSetNonBlock(evtWriteFD);
	(void)fcntl(evtWriteFD, F_SETNOSIGPIPE, 1);
	yoSetNonBlock(ackReadFD);

	yoPowerWatcher *w = (yoPowerWatcher *)calloc(1, sizeof(yoPowerWatcher));
	if (w == NULL) {
		return NULL;
	}
	w->evtWriteFD = evtWriteFD;
	w->ackReadFD = ackReadFD;
	w->q = dispatch_queue_create("com.yo.power", DISPATCH_QUEUE_SERIAL);
	if (w->q == NULL) {
		free(w);
		return NULL;
	}

	w->rootPort = IORegisterForSystemPower(w, &w->notifyPort, yoPowerCallback, &w->notifier);
	if (w->rootPort == IO_OBJECT_NULL) {
		if (w->notifyPort != NULL) {
			IONotificationPortDestroy(w->notifyPort);
		}
		dispatch_release(w->q);
		free(w);
		return NULL;
	}
	IONotificationPortSetDispatchQueue(w->notifyPort, w->q);
	return w;
}

static void yoPowerStop(yoPowerWatcher *w) {
	if (w->notifier != IO_OBJECT_NULL) {
		IODeregisterForSystemPower(&w->notifier);
	}
	if (w->notifyPort != NULL) {
		IONotificationPortDestroy(w->notifyPort);
		w->notifyPort = NULL;
	}
	// Caller closes evtR/ackW first so any in-flight sleep poll returns immediately.
	dispatch_sync_f(w->q, NULL, yoPowerNoop);
	if (w->rootPort != IO_OBJECT_NULL) {
		IOServiceClose(w->rootPort);
		w->rootPort = IO_OBJECT_NULL;
	}
	dispatch_release(w->q);
	close(w->evtWriteFD);
	close(w->ackReadFD);
	free(w);
}

typedef struct yoMemPressure {
	dispatch_queue_t     q;
	dispatch_source_t    src;
	dispatch_semaphore_t doneSem;
	int                  evtWriteFD;
} yoMemPressure;

static void yoMemPressureEvent(void *ctx) {
	yoMemPressure *w = (yoMemPressure *)ctx;
	unsigned long flags = dispatch_source_get_data(w->src);
	uint8_t b;
	if (flags & DISPATCH_MEMORYPRESSURE_CRITICAL) {
		b = 'C';
	} else if (flags & DISPATCH_MEMORYPRESSURE_WARN) {
		b = 'W';
	} else {
		return;
	}
	ssize_t n;
	do {
		n = write(w->evtWriteFD, &b, 1);
	} while (n < 0 && errno == EINTR);
}

static void yoMemPressureCancel(void *ctx) {
	yoMemPressure *w = (yoMemPressure *)ctx;
	if (w->evtWriteFD >= 0) {
		close(w->evtWriteFD);
		w->evtWriteFD = -1;
	}
	dispatch_semaphore_signal(w->doneSem);
}

static yoMemPressure *yoMemPressureStart(int evtWriteFD) {
	yoSetNonBlock(evtWriteFD);
	(void)fcntl(evtWriteFD, F_SETNOSIGPIPE, 1);

	yoMemPressure *w = (yoMemPressure *)calloc(1, sizeof(yoMemPressure));
	if (w == NULL) {
		return NULL;
	}
	w->evtWriteFD = evtWriteFD;
	w->q = dispatch_queue_create("com.yo.mempressure", DISPATCH_QUEUE_SERIAL);
	w->doneSem = dispatch_semaphore_create(0);
	if (w->q == NULL || w->doneSem == NULL) {
		goto fail;
	}
	w->src = dispatch_source_create(
		DISPATCH_SOURCE_TYPE_MEMORYPRESSURE,
		0,
		DISPATCH_MEMORYPRESSURE_WARN | DISPATCH_MEMORYPRESSURE_CRITICAL,
		w->q
	);
	if (w->src == NULL) {
		goto fail;
	}
	dispatch_set_context(w->src, w);
	dispatch_source_set_event_handler_f(w->src, yoMemPressureEvent);
	dispatch_source_set_cancel_handler_f(w->src, yoMemPressureCancel);
	dispatch_resume(w->src);
	return w;

fail:
	if (w->doneSem != NULL) {
		dispatch_release(w->doneSem);
	}
	if (w->q != NULL) {
		dispatch_release(w->q);
	}
	free(w);
	return NULL;
}

static void yoMemPressureStop(yoMemPressure *w) {
	dispatch_source_cancel(w->src);
	dispatch_semaphore_wait(w->doneSem, DISPATCH_TIME_FOREVER);
	dispatch_sync_f(w->q, NULL, yoPowerNoop);
	dispatch_release(w->src);
	dispatch_release(w->doneSem);
	dispatch_release(w->q);
	free(w);
}

*/
import "C"

import (
	"io"
	"os"
	"sync"

	"golang.org/x/sys/unix"
)

func newCloexecPipe(dupWrite bool) (*os.File, int, error) {
	r, w, err := os.Pipe()
	if err != nil {
		return nil, -1, err
	}
	keep, pass := r, w
	if !dupWrite {
		keep, pass = w, r
	}
	fd, err := unix.FcntlInt(pass.Fd(), unix.F_DUPFD_CLOEXEC, 0)
	_ = pass.Close()
	if err != nil {
		_ = keep.Close()
		return nil, -1, err
	}
	return keep, fd, nil
}

// Watch starts an IOKit sleep/wake observer and invokes onChange on transitions.
func Watch(logf func(string, ...any), onChange func(bool)) func() {
	evtR, dupEvtW, err := newCloexecPipe(true)
	if err != nil {
		logf("yo power: pipe: %v", err)
		return func() {}
	}
	ackW, dupAckR, err := newCloexecPipe(false)
	if err != nil {
		_ = unix.Close(dupEvtW)
		_ = evtR.Close()
		logf("yo power: ack pipe: %v", err)
		return func() {}
	}

	w := C.yoPowerStart(C.int(dupEvtW), C.int(dupAckR))
	if w == nil {
		_ = unix.Close(dupEvtW)
		_ = unix.Close(dupAckR)
		_ = evtR.Close()
		_ = ackW.Close()
		logf("yo power: IORegisterForSystemPower failed")
		return func() {}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		var buf [2]byte
		for {
			if _, err := io.ReadFull(evtR, buf[:]); err != nil {
				return
			}
			switch buf[0] {
			case 'S':
				onChange(true)
				_, _ = ackW.Write(buf[1:2])
			case 'W':
				onChange(false)
			}
		}
	}()

	return sync.OnceFunc(func() {
		evtR.Close()
		ackW.Close()
		C.yoPowerStop(w)
		<-done
	})
}

// WatchMemoryPressure starts a dispatch memory-pressure observer on macOS.
func WatchMemoryPressure(logf func(string, ...any), onChange func(PressureLevel)) func() {
	evtR, dupEvtW, err := newCloexecPipe(true)
	if err != nil {
		logf("yo power: memory pressure pipe: %v", err)
		return func() {}
	}
	w := C.yoMemPressureStart(C.int(dupEvtW))
	if w == nil {
		_ = unix.Close(dupEvtW)
		_ = evtR.Close()
		logf("yo power: DISPATCH_SOURCE_TYPE_MEMORYPRESSURE failed")
		return func() {}
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		var buf [16]byte
		for {
			n, rerr := evtR.Read(buf[:])
			var lvl PressureLevel
			for _, b := range buf[:n] {
				switch b {
				case 'W':
					if lvl < PressureWarn {
						lvl = PressureWarn
					}
				case 'C':
					lvl = PressureCritical
				}
			}
			if lvl != 0 {
				onChange(lvl)
			}
			if rerr != nil {
				return
			}
		}
	}()

	return sync.OnceFunc(func() {
		C.yoMemPressureStop(w)
		evtR.Close()
		<-done
	})
}
