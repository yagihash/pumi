package pool

import "sync"

// Capacity is the cap on runner containers shared by all targets: one slot per container, idle or busy.
type Capacity struct {
	mu      sync.Mutex
	max     int
	used    int
	changed chan struct{}
}

// NewCapacity returns a Capacity of max slots.
func NewCapacity(max int) *Capacity {
	return &Capacity{max: max, changed: make(chan struct{})}
}

// TryAcquire takes a slot if one is free.
func (c *Capacity) TryAcquire() bool {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.used >= c.max {
		return false
	}
	c.used++
	return true
}

// Release gives a slot back and wakes everyone waiting on Changed.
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

// Abandon gives back a slot that TryAcquire took but no runner used (its start failed), without waking anyone. A wake-up
// would make the other targets try at once, and when every start fails for the same cause (the VM is down, GitHub fails)
// their failures would wake each other without end. They try again at their next reconcile.
func (c *Capacity) Abandon() {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.used == 0 {
		panic("pool: Abandon without TryAcquire")
	}
	c.used--
}

// Changed returns a channel that is closed at the next Release.
func (c *Capacity) Changed() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.changed
}

// Used is the number of slots taken.
func (c *Capacity) Used() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.used
}
