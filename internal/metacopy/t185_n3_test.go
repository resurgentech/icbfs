package metacopy

import (
	"fmt"
	"strings"
	"testing"
)

// seqHeld is how many sequence numbers the copy holds.
func seqHeld(c *Copy) int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.seq)
}

// N3 (T185, MC-40): the map of sequence numbers holds only what is under
// way; many keys written, forgotten, read and erased leave it empty.
func TestN3_SeqMapDoesNotGrow(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	for i := 0; i < 50; i++ {
		k := fmt.Sprintf("fs1-n%d.metadata", i)
		if _, err := s.Put(bg, k, strings.NewReader("x"), nil, ""); err != nil {
			t.Fatal(err)
		}
		c.MarkNotConfirmed(k)
		m.set(k+"2", []byte("y"))
		read(t, s, check, k+"2")
		if err := s.Delete(bg, k); err != nil {
			t.Fatal(err)
		}
		c.erase(k, false)
	}
	c.erase("fs1-n1", true)
	if err := c.MoveTerm(); err != nil {
		t.Fatal(err)
	}
	if n := seqHeld(c); n != 0 {
		t.Fatalf("%d sequence numbers held with nothing under way, want 0", n)
	}
}

// N3: what is under way keeps its entry, and loses it when it is done:
// a read overlapped by a forget is not kept (MC-32), and then the map is
// empty again.
func TestN3_UnderWayKeepsItsEntryUntilDone(t *testing.T) {
	const k = "fs1-a.metadata"
	c, s, m := openCopy(t, t.TempDir())
	m.set(k, []byte("v1"))
	var during int
	m.afterGet = func() {
		c.MarkNotConfirmed(k)
		during = seqHeld(c)
	}
	read(t, s, check, k)
	if during == 0 {
		t.Fatal("a read under way had no sequence number to be overtaken by")
	}
	if _, ok := c.Get(k); ok {
		t.Fatal("a read overtaken by a forget kept its row")
	}
	if n := seqHeld(c); n != 0 {
		t.Fatalf("%d sequence numbers held after the read, want 0", n)
	}
	// A write under way: its entry goes with it.
	m.during = func() { during = seqHeld(c) }
	if _, err := s.Put(bg, k, strings.NewReader("v2"), nil, ""); err != nil {
		t.Fatal(err)
	}
	if during == 0 {
		t.Fatal("a write under way had no sequence number")
	}
	if n := seqHeld(c); n != 0 {
		t.Fatalf("%d sequence numbers held after the write, want 0", n)
	}
}
