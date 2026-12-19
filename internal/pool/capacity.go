package pool

import "sync"

type Capacity struct {
	mu      sync.Mutex
	max     int
	used    int
	changed chan struct{}
}

func NewCapacity(max int) *Capacity {
	return &Capacity{max: max, changed: make(chan struct{})}
}

func (c *Capacity) TryAcquire() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.used >= c.max {
		return false
	}
	c.used++
	return true
}

func (c *Capacity) Release() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.used == 0 {
		panic("pool: Release without TryAcquire")
	}
	c.used--
	close(c.changed)
	c.changed = make(chan struct{})
}

func (c *Capacity) Abandon() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.used == 0 {
		panic("pool: Abandon without TryAcquire")
	}
	c.used--
}

func (c *Capacity) Changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.changed
}

func (c *Capacity) Used() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}

func (c *Capacity) Max() int {
	return c.max
}
