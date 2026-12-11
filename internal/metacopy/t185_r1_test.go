package metacopy

import (
	"strings"
	"testing"
)

// R1 (T185, the second reading; MC-8, MC-9): a mark that cannot be lowered
// never leaves a row Confirmed. The mark's own write fails here (failLower),
// not the disk by max_page_count.
func TestR1_LoweringFailsNeverLeavesConfirmed(t *testing.T) {
	const k = "fs1-a.metadata"
	setup := func(t *testing.T) (*Copy, *Store, *testStore) {
		c, s, m := openCopy(t, t.TempDir())
		m.set(k, []byte("v1"))
		if got, _ := read(t, s, check, k); got != "v1" {
			t.Fatal(got)
		}
		if r, _ := c.Get(k); !r.Confirmed {
			t.Fatal("not Confirmed to begin with")
		}
		return c, s, m
	}
	// afterwards: a "confirmed" read must not be answered with v1, no request.
	afterwards := func(t *testing.T, c *Copy, s *Store, m *testStore, want string) {
		t.Helper()
		c.failLower, c.failRow = nil, nil
		if r, ok := c.Get(k); ok && r.Confirmed && string(r.Body) != want {
			t.Fatalf("row %q still Confirmed; the store holds %q", r.Body, want)
		}
		m.take()
		got, err := read(t, s, confirmed, k)
		if err != nil || got != want {
			t.Fatalf("a confirmed read got %q, %v; want %q", got, err, want)
		}
	}
	full := func(string) error { return errDiskFull }

	t.Run("a write whose lowering and keep both fail (the reader's scenario)", func(t *testing.T) {
		c, s, m := setup(t)
		c.failLower, c.failRow = full, full
		if _, err := s.Put(bg, k, strings.NewReader("v2"), nil, ""); err != nil {
			t.Fatal(err)
		}
		afterwards(t, c, s, m, "v2")
		if !c.Off() {
			t.Fatal("a mark that could not be lowered left the copy on")
		}
	})
	t.Run("a keep that fails full whose fallback lowering fails", func(t *testing.T) {
		c, s, m := setup(t)
		m.set(k, []byte("v2"))
		// Only the keep and its fallback fail: a read lowers nothing before
		// its keep.
		c.failRow = func(string) error { c.failLower = full; return errDiskFull }
		if got, err := read(t, s, check, k); err != nil || got != "v2" {
			t.Fatalf("%q %v", got, err)
		}
		afterwards(t, c, s, m, "v2")
		if !c.Off() {
			t.Fatal("a mark that could not be lowered left the copy on")
		}
	})
	t.Run("a forget whose lowering fails", func(t *testing.T) {
		c, s, m := setup(t)
		c.failLower = full
		c.MarkNotConfirmed(k)
		m.set(k, []byte("v2"))
		afterwards(t, c, s, m, "v2")
		if !c.Off() {
			t.Fatal("a mark that could not be lowered left the copy on")
		}
	})
	t.Run("forget everything whose term move fails", func(t *testing.T) {
		c, s, m := setup(t)
		c.failLower = full
		if err := c.MoveTerm(); err == nil {
			t.Fatal("MoveTerm hid its failure")
		}
		m.set(k, []byte("v2"))
		afterwards(t, c, s, m, "v2")
		if !c.Off() {
			t.Fatal("a term that could not be moved left the copy on")
		}
	})
	t.Run("a failed check whose lowering fails", func(t *testing.T) {
		c, s, m := setup(t)
		c.failLower = full
		m.fail = errCut
		if _, err := read(t, s, check, k); err == nil {
			t.Fatal("the cut request answered")
		}
		m.set(k, []byte("v2"))
		afterwards(t, c, s, m, "v2")
		if !c.Off() {
			t.Fatal("a mark that could not be lowered left the copy on")
		}
	})
	t.Run("a bulk comparison whose lowering fails", func(t *testing.T) {
		c, s, m := setup(t)
		m.set(k, []byte("v2"))
		c.failLower = full
		c.ConfirmListed(bg, m, "fs1-")
		afterwards(t, c, s, m, "v2")
		if !c.Off() {
			t.Fatal("a mark that could not be lowered left the copy on")
		}
	})
	t.Run("a row newly kept is only skipped", func(t *testing.T) {
		c, s, m := openCopy(t, t.TempDir())
		m.set(k, []byte("v1"))
		c.failRow = full // a mark with nothing to lower cannot fail
		if got, err := read(t, s, check, k); err != nil || got != "v1" {
			t.Fatalf("%q %v", got, err)
		}
		if c.Off() || c.Failures() != 1 {
			t.Fatalf("off %v failures %d; want on, one row not kept", c.Off(), c.Failures())
		}
	})
}
