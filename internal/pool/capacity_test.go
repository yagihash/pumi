package pool

import "testing"

func TestCapacity(t *testing.T) {
	c := NewCapacity(2)
	for range 2 {
		if !c.TryAcquire() {
			t.Fatal("could not take a free slot")
		}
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

	ch = c.Changed()
	c.Abandon()
	select {
	case <-ch:
		t.Fatal("Abandon signalled Changed")
	default:
	}
	if c.Used() != 1 {
		t.Fatalf("used=%d after Abandon, want 1", c.Used())
	}
}
