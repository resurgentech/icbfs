package metacopy

import (
	"bytes"
	"errors"
	"strings"
	"testing"
)

// Finding 2: a body whose size the store under-reports is handed back
// whole, and not kept.
func TestReading2_UnderReportedSizeWholeBody(t *testing.T) {
	c, err := Open(t.TempDir(), stampA, Options{BodyLimit: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m := newStore(t)
	s := &Store{Store: m, Copy: c}
	m.set("fs1-big.metadata", bytes.Repeat([]byte("x"), 20))
	m.sizeZero = true
	got, err := read(t, s, check, "fs1-big.metadata")
	if err != nil || len(got) != 20 {
		t.Fatalf("got %d bytes, %v; want 20", len(got), err)
	}
	if r, _ := c.Get("fs1-big.metadata"); r.HasBody {
		t.Fatal("an over-limit body kept")
	}
}

// Finding 3 (MC-21, MC-32): a read whose answer comes after this
// program's write of the same key does not put the older version back.
func TestReading3_OverlappedReadLeavesTheWrite(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("v1"))
	m.afterGet = func() {
		if _, err := s.Put(bg, "fs1-a.metadata", strings.NewReader("v2"), nil, ""); err != nil {
			t.Error(err)
		}
	}
	if got, _ := read(t, s, check, "fs1-a.metadata"); got != "v1" {
		t.Fatalf("the read's caller got %q", got)
	}
	r, _ := c.Get("fs1-a.metadata")
	if string(r.Body) != "v2" || !r.Confirmed {
		t.Fatalf("row %q confirmed %v; want the write's v2, Confirmed", r.Body, r.Confirmed)
	}
}

// Finding 4 (MC-14): "what you hold" never sends a request, through any
// read.
func TestReading4_WhatYouHoldNeverAsks(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("md"))
	m.set("fs1-blk", []byte("block"))
	m.set("fs1-file", []byte("content"))
	read(t, s, check, "fs1-a.metadata")
	m.take()
	if _, _, _, err := s.GetIfChanged(held, "fs1-blk", "e"); err != ErrNotHeld {
		t.Errorf("GetIfChanged of a key not held: %v", err)
	}
	r, _ := c.Get("fs1-a.metadata")
	body, _, changed, err := s.GetIfChanged(held, "fs1-a.metadata", "other-etag")
	if err != nil || !changed || body == nil {
		t.Errorf("GetIfChanged of a held key at another etag: changed %v %v", changed, err)
	}
	if _, _, changed, err := s.GetIfChanged(held, "fs1-a.metadata", r.ETag); err != nil || changed {
		t.Errorf("GetIfChanged at the held etag: changed %v %v", changed, err)
	}
	if _, err := read(t, s, held, "fs1-file"); err != ErrNotHeld {
		t.Errorf("Get of content not held: %v", err)
	}
	wantReqs(t, m, 0, "what you hold")
	c.mu.Lock()
	c.off = true
	c.mu.Unlock()
	if _, _, _, err := s.GetIfChanged(held, "fs1-a.metadata", r.ETag); err != ErrNotHeld {
		t.Errorf("GetIfChanged of a copy turned off: %v", err)
	}
	wantReqs(t, m, 0, "what you hold, copy off")
}

// Finding 5 (MC-25): while an erase is under way its keys are not
// Confirmed.
func TestReading5_EraseIsInFlight(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("a"))
	read(t, s, check, "fs1-a.metadata")
	var during Row
	m.during = func() { during, _ = c.Get("fs1-a.metadata") }
	s.EraseAll(bg, "fs1-")
	if during.Confirmed {
		t.Fatal("Confirmed while its erase was under way")
	}
	if _, ok := c.Get("fs1-a.metadata"); ok {
		t.Fatal("row held after the erase")
	}
}

// Finding 7 (MC-9): SQLite's own "database or disk is full" is a full disk.
// Since 2026-12-11 a full disk refuses: the read fails and the copy is
// neither skipped past nor turned off.
func TestReading7_SQLiteFullIsDiskFull(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	var pages int
	c.db.QueryRow(`PRAGMA page_count`).Scan(&pages)
	if _, err := c.db.Exec(`PRAGMA max_page_count = ` + itoa(pages)); err != nil {
		t.Fatal(err)
	}
	m.set("fs1-a.metadata", bytes.Repeat([]byte("y"), 64<<10))
	if _, err := read(t, s, check, "fs1-a.metadata"); !errors.Is(err, ErrDiskFull) {
		t.Fatalf("the read: %v, want ErrDiskFull", err)
	}
	if c.Off() || !c.DiskFull() || c.Failures() != 1 {
		t.Fatalf("off %v full %v failures %d; want refusing, one failure", c.Off(), c.DiskFull(), c.Failures())
	}
}

func itoa(n int) string {
	var b []byte
	if n == 0 {
		return "0"
	}
	for ; n > 0; n /= 10 {
		b = append([]byte{byte('0' + n%10)}, b...)
	}
	return string(b)
}
