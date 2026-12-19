package pool

import "testing"

func TestCapacity(t *testing.T) {
	c := NewCapacity(2)
	if !c.TryAcquire() || !c.TryAcquire() {
		t.Fatal("could not take free slots")
	}
	if c.TryAcquire() {
		t.Fatal("took a slot over the cap")
	}
	ch := c.Changed()
	c.Release()
	select {
	case <-ch:
	default:
		t.Fatal("Release did not signal Changed")
	}
	if c.Used() != 1 || !c.TryAcquire() {
		t.Fatal("the released slot is not free")
	}
}
