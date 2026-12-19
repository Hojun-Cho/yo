package peer

import "sync"

type routeState uint8

const (
	routeIdle routeState = iota
	routeRunning
	routePending
	routeStopped
)

type routeCoalescer struct {
	onChange func()

	mu    sync.Mutex
	state routeState
	wg    sync.WaitGroup
}

func (c *routeCoalescer) trigger() {
	c.mu.Lock()
	switch c.state {
	case routeIdle:
		c.state = routeRunning
		c.wg.Add(1)
		c.mu.Unlock()
		go c.run()
		return
	case routeRunning:
		c.state = routePending
	}
	c.mu.Unlock()
}

func (c *routeCoalescer) run() {
	defer c.wg.Done()
	for {
		c.onChange()
		c.mu.Lock()
		switch c.state {
		case routePending:
			c.state = routeRunning
			c.mu.Unlock()
		case routeRunning:
			c.state = routeIdle
			c.mu.Unlock()
			return
		default:
			c.mu.Unlock()
			return
		}
	}
}

func (c *routeCoalescer) stop() {
	c.mu.Lock()
	c.state = routeStopped
	c.mu.Unlock()
	c.wg.Wait()
}

func WatchRoutes(logf Logf, onChange func()) func() {
	c := &routeCoalescer{onChange: onChange}
	stopOS, ok := watchRoutesRaw(logf, c.trigger)
	if !ok {
		return func() {}
	}
	return sync.OnceFunc(func() {
		stopOS()
		c.stop()
	})
}
