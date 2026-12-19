package sys

import (
	"context"
	"io"
	"sync"
	"time"
)

type IODeadline struct {
	Set     func(time.Time) error
	Timeout time.Duration
	Ctx     context.Context

	mu       sync.Mutex
	deadline time.Time
}

func (d *IODeadline) Arm() error {
	if d.Set == nil {
		return nil
	}
	var (
		now time.Time
		dl  time.Time
	)
	if d.Timeout > 0 {
		now = time.Now()
		dl = now.Add(d.Timeout)
	}
	if d.Ctx != nil {
		if cdl, ok := d.Ctx.Deadline(); ok && (dl.IsZero() || cdl.Before(dl)) {
			dl = cdl
		}
	}
	if dl.IsZero() {
		return nil
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if !d.deadline.IsZero() {
		if dl.Equal(d.deadline) {
			return nil
		}
		if d.Timeout <= 0 {
			if !dl.Before(d.deadline) {
				return nil
			}
		} else if d.deadline.Sub(now) > d.Timeout-d.Timeout/4 && !dl.Before(d.deadline) {
			return nil
		}
	}
	if err := d.Set(dl); err != nil {
		d.deadline = time.Time{}
		return err
	}
	d.deadline = dl
	return nil
}

func (d *IODeadline) Tighten(dur time.Duration) {
	if d.Set == nil || dur <= 0 {
		return
	}
	d.mu.Lock()
	dl := time.Now().Add(dur)
	if d.deadline.IsZero() || dl.Before(d.deadline) {
		if err := d.Set(dl); err == nil {
			d.deadline = dl
		}
	}
	d.mu.Unlock()
}

func (d *IODeadline) Clear() {
	if d.Set == nil {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.deadline.IsZero() {
		return
	}
	_ = d.Set(time.Time{})
	d.deadline = time.Time{}
}

type DeadlineWriter struct {
	W io.Writer
	IODeadline
	MaxChunk int
}

func (w *DeadlineWriter) Write(p []byte) (int, error) {
	if len(p) == 0 {
		return 0, nil
	}
	total := 0
	for len(p) > 0 {
		chunk := p
		if w.MaxChunk > 0 && len(chunk) > w.MaxChunk {
			chunk = chunk[:w.MaxChunk]
		}
		if err := w.Arm(); err != nil {
			return total, err
		}
		n, err := w.W.Write(chunk)
		total += n
		if err != nil {
			w.Clear()
			return total, err
		}
		if n == 0 {
			w.Clear()
			return total, io.ErrShortWrite
		}
		p = p[n:]
	}
	return total, nil
}
