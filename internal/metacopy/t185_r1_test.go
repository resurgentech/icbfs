package metacopy

import (
	"errors"
	"strings"
	"testing"

	"github.com/resurgentech/icbfs/internal/objstore"
)

// R1 (T185, the second reading) with the owner's rule of 2026-12-11 for a
// full disk (MC-9): a write to the copy that fails because the disk is full
// never leaves a row to be answered from. The operation that needed the
// write is ErrDiskFull, and so is every operation after it, with no request
// to the store. The copy's own writes fail here through the test hooks, not
// the disk by max_page_count.
func TestR1_FullDiskRefuses(t *testing.T) {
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
	// refused: the copy refuses, answers no row, and a read, a write, a
	// delete, an erase and a listing are ErrDiskFull without a request,
	// also once the disk has room again.
	refused := func(t *testing.T, c *Copy, s *Store, m *testStore) {
		t.Helper()
		c.failLower, c.failRow, c.failErase, c.failCommit = nil, nil, nil, nil
		if stopped.Load() == 0 {
			t.Fatal("a full disk did not stop the program")
		}
		if !c.DiskFull() {
			t.Fatal("a write that met a full disk left the copy answering")
		}
		if c.Off() {
			t.Fatal("a full disk turned the copy off: reads would go to the store")
		}
		if _, ok := c.Get(k); ok {
			t.Fatal("a refusing copy answered a row")
		}
		m.take()
		for _, mode := range []func() error{
			func() error { _, err := read(t, s, confirmed, k); return err },
			func() error { _, err := read(t, s, check, k); return err },
			func() error { _, err := s.Head(check, k); return err },
			func() error { _, _, _, err := s.GetIfChanged(check, k, "x"); return err },
			func() error { _, err := s.Put(bg, k, strings.NewReader("v3"), nil, ""); return err },
			func() error { _, err := s.PutIfAbsent(bg, k+"2", strings.NewReader("v3"), nil); return err },
			func() error { return s.Delete(bg, k) },
			func() error { return s.Undelete(bg, k) },
			func() error { return s.EraseAll(bg, "fs1-") },
			func() error { return s.ListPages(bg, "fs1-", func([]objstore.Object) error { return nil }) },
			func() error { return c.MoveTerm() },
			func() error { return c.TrustHeld() },
			func() error { _, err := c.ConfirmListed(bg, m, "fs1-"); return err },
		} {
			if err := mode(); !errors.Is(err, ErrDiskFull) {
				t.Fatalf("an operation after the full disk: %v, want ErrDiskFull", err)
			}
		}
		if n := m.take(); n != 0 {
			t.Fatalf("%d requests reached the store from a refusing copy, want 0", n)
		}
	}
	full := func(string) error { return errDiskFull }

	t.Run("a write whose lowering fails is refused before the request", func(t *testing.T) {
		c, s, m := setup(t)
		c.failLower, c.failRow = full, full
		m.take()
		if _, err := s.Put(bg, k, strings.NewReader("v2"), nil, ""); !errors.Is(err, ErrDiskFull) {
			t.Fatalf("the write: %v, want ErrDiskFull", err)
		}
		if n := m.take(); n != 0 {
			t.Fatalf("%d requests for a write refused at its lowering, want 0", n)
		}
		refused(t, c, s, m)
	})
	t.Run("a newly kept row that cannot be written", func(t *testing.T) {
		c, s, m := openCopy(t, t.TempDir())
		m.set(k, []byte("v1"))
		c.failRow = full
		if _, err := read(t, s, check, k); !errors.Is(err, ErrDiskFull) {
			t.Fatalf("the read: %v, want ErrDiskFull", err)
		}
		refused(t, c, s, m)
	})
	t.Run("a changed row that cannot be kept", func(t *testing.T) {
		c, s, m := setup(t)
		m.set(k, []byte("v2"))
		c.failRow = full
		if _, err := read(t, s, check, k); !errors.Is(err, ErrDiskFull) {
			t.Fatalf("the read: %v, want ErrDiskFull", err)
		}
		refused(t, c, s, m)
	})
	t.Run("a forget whose lowering fails", func(t *testing.T) {
		c, s, m := setup(t)
		c.failLower = full
		c.MarkNotConfirmed(k)
		m.set(k, []byte("v2"))
		refused(t, c, s, m)
	})
	t.Run("forget everything whose term move fails", func(t *testing.T) {
		c, s, m := setup(t)
		c.failLower = full
		if err := c.MoveTerm(); !errors.Is(err, ErrDiskFull) {
			t.Fatalf("MoveTerm: %v, want ErrDiskFull", err)
		}
		refused(t, c, s, m)
	})
	t.Run("a failed check whose lowering fails", func(t *testing.T) {
		c, s, m := setup(t)
		c.failLower = full
		m.fail = errCut
		if _, err := read(t, s, check, k); !errors.Is(err, ErrDiskFull) {
			t.Fatalf("the read: %v, want ErrDiskFull", err)
		}
		m.fail = nil
		refused(t, c, s, m)
	})
	t.Run("a bulk comparison whose lowering fails", func(t *testing.T) {
		c, s, m := setup(t)
		m.set(k, []byte("v2"))
		c.failLower = full
		if _, err := c.ConfirmListed(bg, m, "fs1-"); !errors.Is(err, ErrDiskFull) {
			t.Fatalf("ConfirmListed: %v, want ErrDiskFull", err)
		}
		refused(t, c, s, m)
	})
	// The third reading's two causes (2026-12-11).
	t.Run("a bulk page whose commit fails", func(t *testing.T) {
		c, s, m := setup(t)
		m.set(k, []byte("v2"))
		c.failCommit = func() error { return errDiskFull }
		if _, err := c.ConfirmListed(bg, m, "fs1-"); !errors.Is(err, ErrDiskFull) {
			t.Fatalf("ConfirmListed: %v, want ErrDiskFull", err)
		}
		refused(t, c, s, m)
	})
	t.Run("an erase whose delete fails is refused before the request", func(t *testing.T) {
		c, s, m := setup(t)
		c.failErase = full
		m.take()
		if err := s.EraseAll(bg, "fs1-"); !errors.Is(err, ErrDiskFull) {
			t.Fatalf("the erase: %v, want ErrDiskFull", err)
		}
		if n := m.take(); n != 0 {
			t.Fatalf("%d requests for an erase refused at its delete, want 0", n)
		}
		refused(t, c, s, m)
	})
	t.Run("another error of the database still turns the copy off", func(t *testing.T) {
		c, s, m := setup(t)
		c.failLower = func(string) error { return errors.New("broken") }
		c.MarkNotConfirmed(k)
		c.failLower = nil
		if !c.Off() || c.DiskFull() {
			t.Fatalf("off %v full %v; want off, not refusing (MC-8)", c.Off(), c.DiskFull())
		}
		m.set(k, []byte("v2"))
		if got, err := read(t, s, confirmed, k); err != nil || got != "v2" {
			t.Fatalf("a read of a turned-off copy: %q, %v; want the store's v2", got, err)
		}
	})
}
