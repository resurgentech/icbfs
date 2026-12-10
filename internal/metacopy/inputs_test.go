package metacopy

import (
	"errors"
	"testing"
)

// TestMC31_TrustWhatYouHold: rows the last run left Confirmed are Not
// confirmed at an open (MC-4) until the program says "trust what you
// hold"; then they count as Confirmed and a read under "confirmed" takes
// no request. A row forgotten in this open stays Not confirmed, and
// after "forget everything" the call is refused.
func TestMC31_TrustWhatYouHold(t *testing.T) {
	dir := t.TempDir()
	c, s, m := openCopy(t, dir)
	m.set("fs1-a.metadata", []byte("a"))
	m.set("fs1-b.metadata", []byte("b"))
	read(t, s, check, "fs1-a.metadata")
	read(t, s, check, "fs1-b.metadata")
	c.Close()

	c2, err := Open(dir, stampA, Options{})
	if err != nil {
		t.Fatal(err)
	}
	s2 := &Store{Store: m, Copy: c2}
	if r, _ := c2.Get("fs1-a.metadata"); r.Confirmed {
		t.Fatal("Confirmed at the open, before trust (MC-4)")
	}
	c2.MarkNotConfirmed("fs1-b.metadata") // forgotten in this open
	if err := c2.TrustHeld(); err != nil {
		t.Fatal(err)
	}
	if r, _ := c2.Get("fs1-a.metadata"); !r.Confirmed {
		t.Fatal("a row the last run left Confirmed is not Confirmed after trust")
	}
	if r, _ := c2.Get("fs1-b.metadata"); r.Confirmed {
		t.Fatal("a row forgotten in this open came back Confirmed")
	}
	m.take()
	if got, err := read(t, s2, confirmed, "fs1-a.metadata"); err != nil || got != "a" {
		t.Fatal(got, err)
	}
	wantReqs(t, m, 0, "a trusted row under confirmed")
	c2.Close()

	// After "forget everything" in an open, trust is refused.
	c3, err := Open(dir, stampA, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c3.Close()
	if err := c3.MoveTerm(); err != nil {
		t.Fatal(err)
	}
	if err := c3.TrustHeld(); !errors.Is(err, ErrTrustAfterForget) {
		t.Fatalf("trust after forget everything: %v, want ErrTrustAfterForget", err)
	}
	if r, _ := c3.Get("fs1-a.metadata"); r.Confirmed {
		t.Fatal("a row came back Confirmed over forget everything")
	}
}

// TestMC32_ForgetDuringReadWins: a forget of the object arrives while a
// read of it is under way; the read's answer goes to its caller and its
// row is not marked Confirmed.
func TestMC32_ForgetDuringReadWins(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("one"))
	m.during = func() { c.MarkNotConfirmed("fs1-a.metadata") }
	got, err := read(t, s, check, "fs1-a.metadata")
	if err != nil || got != "one" {
		t.Fatalf("the read's answer: %q, %v", got, err)
	}
	if r, ok := c.Get("fs1-a.metadata"); ok && r.Confirmed {
		t.Fatal("a read overtaken by a forget left its row Confirmed")
	}
	// Held and checked, then a forget during the check.
	read(t, s, check, "fs1-a.metadata")
	if r, _ := c.Get("fs1-a.metadata"); !r.Confirmed {
		t.Fatal("not Confirmed after a plain read")
	}
	m.during = func() { c.MarkNotConfirmed("fs1-a.metadata") }
	read(t, s, check, "fs1-a.metadata")
	if r, _ := c.Get("fs1-a.metadata"); r.Confirmed {
		t.Fatal("a check overtaken by a forget left its row Confirmed")
	}
}
