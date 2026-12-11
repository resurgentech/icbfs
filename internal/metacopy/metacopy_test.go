package metacopy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/resurgentech/icbfs/internal/objstore"
)

var stampA = Stamp{Store: "s3://bucket", Filesystem: "fs1-root-docs"}

// stopped counts the times a full disk stopped the program. In tests the
// process goes on, and what it does after is ErrDiskFull.
var stopped atomic.Int64

func init() { stop = func(string) { stopped.Add(1) } }

func openCopy(t *testing.T, dir string) (*Copy, *Store, *testStore) {
	t.Helper()
	c, err := Open(dir, stampA, Options{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	m := newStore(t)
	return c, &Store{Store: m, Copy: c}, m
}

var (
	bg        = context.Background()
	check     = bg
	confirmed = WithMode(bg, IfConfirmed)
	held      = WithMode(bg, WhatYouHold)
)

// block is a folder's block read, marked as metadata as the filesystem marks it.
func block(ctx context.Context) context.Context { return objstore.CacheContent(ctx) }

func read(t *testing.T, s *Store, ctx context.Context, key string) (string, error) {
	t.Helper()
	body, _, err := s.Get(ctx, key)
	if err != nil {
		return "", err
	}
	b, _ := io.ReadAll(body)
	body.Close()
	return string(b), nil
}

func wantReqs(t *testing.T, m *testStore, n int, what string) {
	t.Helper()
	if got := m.take(); got != n {
		t.Fatalf("%s: %d store requests, want %d", what, got, n)
	}
}

func TestMC01_NoPlaceIsOff(t *testing.T) {
	m := newStore(t)
	m.set("fs1-a.metadata", []byte("md"))
	s := &Store{Store: m} // no copy: Off
	for i := 0; i < 3; i++ {
		if _, err := read(t, s, confirmed, "fs1-a.metadata"); err != nil {
			t.Fatal(err)
		}
	}
	wantReqs(t, m, 3, "three reads with no copy")
}

func TestMC02_NoFileMakesOneStamped(t *testing.T) {
	dir := t.TempDir()
	c, _, _ := openCopy(t, dir)
	if _, err := os.Stat(FileName(dir, stampA)); err != nil {
		t.Fatalf("no file made: %v", err)
	}
	var n int
	c.db.QueryRow(`SELECT count(*) FROM rows`).Scan(&n)
	var st string
	c.db.QueryRow(`SELECT v FROM meta WHERE k='stamp'`).Scan(&st)
	if n != 0 || st != stampA.String() {
		t.Fatalf("rows %d, stamp %q", n, st)
	}
}

func TestMC03_AnotherStampIsSetAside(t *testing.T) {
	dir := t.TempDir()
	path := FileName(dir, stampA)
	for _, junk := range []string{"not a database at all", "still not one"} {
		os.WriteFile(path, []byte(strings.Repeat(junk, 100)), 0o600)
		c, err := Open(dir, stampA, Options{})
		if err != nil {
			t.Fatalf("open over a bad file: %v", err)
		}
		if _, ok := c.Get("k"); ok {
			t.Fatal("a row in a new file")
		}
		c.Close()
	}
	asides, _ := filepath.Glob(path + ".aside*")
	if len(asides) != 1 {
		t.Fatalf("set-aside files %v, want one", asides)
	}
	// Another stamp in a good file: set aside too.
	c, _ := Open(dir, stampA, Options{})
	c.db.Exec(`UPDATE meta SET v='other' WHERE k='stamp'`)
	c.Close()
	c, err := Open(dir, stampA, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	var st string
	c.db.QueryRow(`SELECT v FROM meta WHERE k='stamp'`).Scan(&st)
	if st != stampA.String() {
		t.Fatalf("stamp %q after set-aside", st)
	}
}

func TestMC04_EarlierRunsRowsNotConfirmed(t *testing.T) {
	dir := t.TempDir()
	c, s, m := openCopy(t, dir)
	m.set("fs1-a.metadata", []byte("md"))
	read(t, s, check, "fs1-a.metadata")
	if r, _ := c.Get("fs1-a.metadata"); !r.Confirmed {
		t.Fatal("not Confirmed after a read")
	}
	c.Close()
	c2, err := Open(dir, stampA, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	r, ok := c2.Get("fs1-a.metadata")
	if !ok || r.Confirmed {
		t.Fatalf("held %v confirmed %v after a reopen; want held, not Confirmed", ok, r.Confirmed)
	}
	now, prev := c2.Terms()
	if prev == 0 || now == prev {
		t.Fatalf("terms %d %d", now, prev)
	}
}

func TestMC05_OneCopyPerProcess(t *testing.T) {
	dir := t.TempDir()
	c1, s1, m := openCopy(t, dir)
	c2, err := Open(dir, stampA, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer c2.Close()
	if c1 != c2 {
		t.Fatal("two copies of one filesystem in one process")
	}
	s2 := &Store{Store: m, Copy: c2}
	m.set("fs1-a.metadata", []byte("one"))
	read(t, s1, check, "fs1-a.metadata")
	s2.Put(bg, "fs1-a.metadata", strings.NewReader("two"), nil, "")
	m.take()
	got, _ := read(t, s1, confirmed, "fs1-a.metadata")
	if got != "two" {
		t.Fatalf("read through one after a write through the other: %q", got)
	}
	wantReqs(t, m, 0, "a Confirmed read")
}

func TestMC06_SecondProcessRefused(t *testing.T) {
	dir := t.TempDir()
	// Another process's lock: a lock (flock, or LockFileEx on Windows) on
	// a separate open of the lock file conflicts as another process's would.
	os.MkdirAll(dir, 0o700)
	f, _ := os.OpenFile(FileName(dir, stampA)+".lock", os.O_RDWR|os.O_CREATE, 0o600)
	defer f.Close()
	if err := tryLock(f); err != nil {
		t.Fatal(err)
	}
	var told []string
	c, err := Open(dir, stampA, Options{Notify: func(s string) { told = append(told, s) }})
	if err != ErrRefused || c != nil {
		t.Fatalf("open of a held file: %v %v", c, err)
	}
	if len(told) != 1 {
		t.Fatalf("told %d times", len(told))
	}
}

func TestMC07_RemoveDeletesTheFile(t *testing.T) {
	dir := t.TempDir()
	c, err := Open(dir, stampA, Options{})
	if err != nil {
		t.Fatal(err)
	}
	if err := c.Remove(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(FileName(dir, stampA)); !os.IsNotExist(err) {
		t.Fatalf("file still there: %v", err)
	}
}

func TestMC08_BrokenFileTurnsCopyOff(t *testing.T) {
	dir := t.TempDir()
	var told int
	c, err := Open(dir, stampA, Options{Notify: func(string) { told++ }})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m := newStore(t)
	s := &Store{Store: m, Copy: c}
	m.set("fs1-a.metadata", []byte("md"))
	read(t, s, check, "fs1-a.metadata")
	os.Remove(FileName(dir, stampA))
	m.take()
	for i := 0; i < 2; i++ {
		if got, err := read(t, s, confirmed, "fs1-a.metadata"); err != nil || got != "md" {
			t.Fatalf("read with the file gone: %q %v", got, err)
		}
	}
	wantReqs(t, m, 2, "reads of a copy turned off")
	if !c.Off() || told != 1 {
		t.Fatalf("off %v told %d", c.Off(), told)
	}
	if _, err := read(t, s, held, "fs1-a.metadata"); err != ErrNotHeld {
		t.Fatalf("what-you-hold of an off copy: %v", err)
	}
}

// MC-9, as the owner changed it on 2026-12-11: a full disk refuses. The
// read whose row could not be kept fails, and so does everything after it.
func TestMC09_DiskFullRefuses(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("md"))
	read(t, s, check, "fs1-a.metadata")
	m.set("fs1-a.metadata", []byte("md2"))
	c.failRow = func(string) error { return errDiskFull }
	before := stopped.Load()
	if _, err := read(t, s, check, "fs1-a.metadata"); !errors.Is(err, ErrDiskFull) {
		t.Fatalf("the read whose row could not be kept: %v, want ErrDiskFull", err)
	}
	if stopped.Load() != before+1 {
		t.Fatal("a full disk did not stop the program")
	}
	c.failRow = nil
	if _, ok := c.Get("fs1-a.metadata"); ok {
		t.Fatal("a refusing copy answered a row")
	}
	if c.Failures() != 1 || c.Off() || !c.DiskFull() {
		t.Fatalf("failures %d off %v full %v", c.Failures(), c.Off(), c.DiskFull())
	}
}

func TestMC10_ConfirmedReadNoRequest(t *testing.T) {
	_, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("md"))
	read(t, s, check, "fs1-a.metadata")
	m.take()
	if got, _ := read(t, s, confirmed, "fs1-a.metadata"); got != "md" {
		t.Fatal(got)
	}
	wantReqs(t, m, 0, "a Confirmed read")
}

func TestMC11_NotConfirmedChecksOnce(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("md"))
	read(t, s, check, "fs1-a.metadata")
	c.MarkNotConfirmed("fs1-a.metadata")
	m.take()
	if got, _ := read(t, s, confirmed, "fs1-a.metadata"); got != "md" {
		t.Fatal(got)
	}
	wantReqs(t, m, 1, "unchanged")
	c.MarkNotConfirmed("fs1-a.metadata")
	m.set("fs1-a.metadata", []byte("new"))
	m.take()
	if got, _ := read(t, s, confirmed, "fs1-a.metadata"); got != "new" {
		t.Fatal(got)
	}
	wantReqs(t, m, 1, "changed")
	if r, _ := c.Get("fs1-a.metadata"); !r.Confirmed || string(r.Body) != "new" {
		t.Fatalf("row %+v", r)
	}
}

func TestMC12_NotHeldOnePlainRead(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-b", []byte("block"))
	for _, ctx := range []context.Context{confirmed, check} {
		c.erase("fs1-b", false)
		m.take()
		if got, _ := read(t, s, block(ctx), "fs1-b"); got != "block" {
			t.Fatal(got)
		}
		wantReqs(t, m, 1, "a read not held")
		if r, _ := c.Get("fs1-b"); !r.Confirmed || !r.HasBody {
			t.Fatalf("row %+v", r)
		}
	}
}

func TestMC13_AlwaysCheckChecks(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("md"))
	read(t, s, check, "fs1-a.metadata")
	m.take()
	read(t, s, check, "fs1-a.metadata")
	wantReqs(t, m, 1, "always check of a Confirmed row")
	if r, _ := c.Get("fs1-a.metadata"); !r.Confirmed {
		t.Fatal("not Confirmed")
	}
}

func TestMC14_WhatYouHold(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("md"))
	read(t, s, check, "fs1-a.metadata")
	c.MarkNotConfirmed("fs1-a.metadata")
	m.set("fs1-a.metadata", []byte("newer"))
	m.take()
	if got, _ := read(t, s, held, "fs1-a.metadata"); got != "md" {
		t.Fatal(got)
	}
	if _, err := read(t, s, held, "fs1-x.metadata"); err != ErrNotHeld || objstore.IsNotFound(err) {
		t.Fatalf("not held: %v", err)
	}
	wantReqs(t, m, 0, "what you hold")
}

func TestMC15_StoreFailureLeavesNotConfirmed(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("md"))
	read(t, s, check, "fs1-a.metadata")
	m.fail = errCut
	if _, err := read(t, s, check, "fs1-a.metadata"); err != errCut {
		t.Fatalf("caller got %v", err)
	}
	r, ok := c.Get("fs1-a.metadata")
	if !ok || r.Confirmed || r.Gone {
		t.Fatalf("held %v row %+v", ok, r)
	}
}

func TestMC16_GoneIsKept(t *testing.T) {
	_, s, m := openCopy(t, t.TempDir())
	if _, err := read(t, s, check, "fs1-a.metadata"); !objstore.IsNotFound(err) {
		t.Fatal(err)
	}
	m.take()
	if _, err := read(t, s, confirmed, "fs1-a.metadata"); !objstore.IsNotFound(err) {
		t.Fatal(err)
	}
	wantReqs(t, m, 0, "a Confirmed gone")
}

func TestMC17_FactsOnlyOfContent(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-file", []byte("file content"))
	o, err := s.Head(check, "fs1-file")
	if err != nil || o.Size != 12 {
		t.Fatal(o, err)
	}
	m.take()
	if o, _ := s.Head(confirmed, "fs1-file"); o == nil || o.Size != 12 {
		t.Fatal("facts from the copy")
	}
	wantReqs(t, m, 0, "Confirmed facts")
	read(t, s, check, "fs1-file") // content: never kept
	if r, _ := c.Get("fs1-file"); r.HasBody {
		t.Fatal("a file's content kept")
	}
}

func TestMC18_BodyOverLimit(t *testing.T) {
	c, err := Open(t.TempDir(), stampA, Options{BodyLimit: 8})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	m := newStore(t)
	s := &Store{Store: m, Copy: c}
	m.set("fs1-big.metadata", bytes.Repeat([]byte("x"), 20))
	if got, _ := read(t, s, check, "fs1-big.metadata"); len(got) != 20 {
		t.Fatal(len(got))
	}
	r, _ := c.Get("fs1-big.metadata")
	if r.HasBody || !r.Confirmed || r.Size != 20 {
		t.Fatalf("row %+v", r)
	}
	m.take()
	if got, _ := read(t, s, confirmed, "fs1-big.metadata"); len(got) != 20 {
		t.Fatal(len(got))
	}
	wantReqs(t, m, 1, "a body over the limit")
}

func TestMC19_PastNotFromTheCopy(t *testing.T) {
	// A view of the past reads through objstore.AsOf over the store the
	// drive was given, not through this wrapper; the wrapper has no
	// version or history read of its own: they pass through untouched.
	var _ interface {
		GetVersion(context.Context, string, string) (io.ReadCloser, *objstore.Object, error)
	} = &Store{}
	c, s, _ := openCopy(t, t.TempDir())
	_ = s
	var n int
	c.db.QueryRow(`SELECT count(*) FROM rows`).Scan(&n)
	if n != 0 {
		t.Fatal(n)
	}
}

// MC-20: a folder of more than 128 entries has lower blocks: each is its
// own row with its own mark, and a "confirmed" read of a lower block
// that isn't Confirmed checks it, even when the root block and the
// .metadata are Confirmed.
func TestMC20_LowerBlocksHaveTheirOwnMarks(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-dir", []byte("root block: entries 0..127, lower fs1-low1"))
	m.set("fs1-dir.metadata", []byte("dir md"))
	m.set("fs1-low1", []byte("lower block: entries 128..200"))
	for _, k := range []string{"fs1-dir", "fs1-dir.metadata", "fs1-low1"} {
		read(t, s, block(check), k)
	}
	// Another writer changes the lower block only (the root block and,
	// at best effort, the .metadata don't change); an input forgets it.
	m.set("fs1-low1", []byte("lower block: entries 128..201"))
	c.MarkNotConfirmed("fs1-low1")
	m.take()
	read(t, s, block(confirmed), "fs1-dir")
	read(t, s, block(confirmed), "fs1-dir.metadata")
	wantReqs(t, m, 0, "Confirmed root block and .metadata")
	got, _ := read(t, s, block(confirmed), "fs1-low1")
	if got != "lower block: entries 128..201" {
		t.Fatalf("lower block answered from a Not confirmed row: %q", got)
	}
	wantReqs(t, m, 1, "a Not confirmed lower block")
	// The filesystem's folder check (GetIfChanged of the root block) does
	// not confirm the lower block.
	r, _ := c.Get("fs1-low1")
	if !r.Confirmed {
		t.Fatal("lower block not Confirmed after its check")
	}
}

func TestMC21_WriteInFlightThenConfirmed(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("old"))
	read(t, s, check, "fs1-a.metadata")
	var during Row
	m.during = func() { during, _ = c.Get("fs1-a.metadata") }
	o, err := s.Put(bg, "fs1-a.metadata", strings.NewReader("new"), map[string]string{"k": "v"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if during.Confirmed {
		t.Fatal("Confirmed while the write was in flight")
	}
	r, _ := c.Get("fs1-a.metadata")
	if !r.Confirmed || r.ETag != o.ETag || string(r.Body) != "new" || r.Metadata["k"] != "v" {
		t.Fatalf("row after the write %+v", r)
	}
	// A read that overlapped a write can't put the older version back.
	c.MarkNotConfirmed("fs1-a.metadata")
	m.during = func() { s.Put(bg, "fs1-a.metadata", strings.NewReader("newest"), nil, "") }
	read(t, s, check, "fs1-a.metadata")
	r, _ = c.Get("fs1-a.metadata")
	if string(r.Body) == "new" && r.Confirmed {
		t.Fatal("an overlapping read confirmed the older version")
	}
	// Delete: kept as gone.
	s.Delete(bg, "fs1-a.metadata")
	m.take()
	if _, err := read(t, s, confirmed, "fs1-a.metadata"); !objstore.IsNotFound(err) {
		t.Fatal(err)
	}
	wantReqs(t, m, 0, "a read after this program's delete")
}

func TestMC22_RefusedWriteNotConfirmed(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("old"))
	read(t, s, check, "fs1-a.metadata")
	m.set("fs1-a.metadata", []byte("elsewhere"))
	r0, _ := c.Get("fs1-a.metadata")
	if _, err := s.Put(bg, "fs1-a.metadata", strings.NewReader("mine"), nil, r0.ETag); !objstore.IsPreconditionFailed(err) {
		t.Fatal(err)
	}
	if r, _ := c.Get("fs1-a.metadata"); r.Confirmed {
		t.Fatal("Confirmed after a refused write")
	}
	m.take()
	if got, _ := read(t, s, confirmed, "fs1-a.metadata"); got != "elsewhere" {
		t.Fatal(got)
	}
	wantReqs(t, m, 1, "the next try reads the store")
}

func TestMC23_NoAnswerOrPanicNotConfirmed(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("a"))
	m.set("fs1-b.metadata", []byte("b"))
	read(t, s, check, "fs1-a.metadata")
	read(t, s, check, "fs1-b.metadata")
	m.fail = errCut
	s.Put(bg, "fs1-a.metadata", strings.NewReader("x"), nil, "")
	if r, _ := c.Get("fs1-a.metadata"); r.Confirmed {
		t.Fatal("Confirmed after a cut write")
	}
	m.during = func() { panic("store panicked") }
	func() {
		defer func() { recover() }()
		s.Put(bg, "fs1-b.metadata", strings.NewReader("x"), nil, "")
	}()
	if r, _ := c.Get("fs1-b.metadata"); r.Confirmed {
		t.Fatal("Confirmed after a panicked write")
	}
	c.mu.Lock()
	n := len(c.inFlight)
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("%d writes still in flight", n)
	}
}

func TestMC24_KilledBeforeTheRowNextOpenNotConfirmed(t *testing.T) {
	dir := t.TempDir()
	c, s, m := openCopy(t, dir)
	m.set("fs1-a.metadata", []byte("old"))
	read(t, s, check, "fs1-a.metadata")
	// The store took a write the row never heard of (a kill between).
	m.set("fs1-a.metadata", []byte("new"))
	c.Close()
	c2, _ := Open(dir, stampA, Options{})
	defer c2.Close()
	if r, _ := c2.Get("fs1-a.metadata"); r.Confirmed || string(r.Body) != "old" {
		t.Fatalf("row %+v", r)
	}
	s2 := &Store{Store: m, Copy: c2}
	if got, _ := read(t, s2, confirmed, "fs1-a.metadata"); got != "new" {
		t.Fatal(got)
	}
}

func TestMC25_EraseDeletesRows(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("a"))
	m.set("fs2-b.metadata", []byte("b"))
	read(t, s, check, "fs1-a.metadata")
	read(t, s, check, "fs2-b.metadata")
	s.EraseAll(bg, "fs1-")
	if _, ok := c.Get("fs1-a.metadata"); ok {
		t.Fatal("erased row held")
	}
	if _, ok := c.Get("fs2-b.metadata"); !ok {
		t.Fatal("another prefix's row gone")
	}
}

func TestMC40_OneConnectionSmallCache(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	if got := c.db.Stats().MaxOpenConnections; got != 1 {
		t.Fatalf("connections %d", got)
	}
	var kib int
	c.db.QueryRow(`PRAGMA cache_size`).Scan(&kib)
	if kib != -DefaultCacheKiB {
		t.Fatalf("cache_size %d", kib)
	}
	// One row an object read, no versions.
	m.set("fs1-a.metadata", []byte("a"))
	for i := 0; i < 3; i++ {
		m.set("fs1-a.metadata", []byte{byte('a' + i)})
		read(t, s, check, "fs1-a.metadata")
	}
	var n int
	c.db.QueryRow(`SELECT count(*) FROM rows`).Scan(&n)
	if n != 1 {
		t.Fatalf("%d rows for one object", n)
	}
}
