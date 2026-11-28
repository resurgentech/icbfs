package icbfsdrive

// Owner mode (SetOwner, ForgetTrusted): a Mirror daemon's drive of its own
// mirror trusts the folders it read while it holds the mirror's lease
// (interloc docs/STATES.md section 10, rows OW-*).

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resurgentech/icbfs/internal/icbfs"
	"github.com/resurgentech/icbfs/internal/testutil/miniotest"
	"github.com/resurgentech/icbfs/pkg/drive"
)

// testOwner is an Owner a test moves: its term and whether it is held.
type testOwner struct {
	term atomic.Uint64
	held atomic.Bool
}

func (o *testOwner) Owned() (uint64, bool) { return o.term.Load(), o.held.Load() }

func heldOwner() *testOwner {
	o := &testOwner{}
	o.term.Store(1)
	o.held.Store(true)
	return o
}

// ownerWorld is a filesystem, the owner's drive of it (Owner mode on), and
// another drive of it, a second writer (which by the owner's definition a
// mirror has not: the tests use it to see what is trusted).
type ownerWorld struct {
	store *requestCounter
	own   *Drive
	other *Drive
	o     *testOwner
}

func newOwnerWorld(t *testing.T, name string) *ownerWorld {
	t.Helper()
	store := &requestCounter{Store: miniotest.Store(t), n: map[string]int{}}
	s := icbfs.Settings{Name: name, Size: 1 << 30, RootMode: 0o777}
	w := &ownerWorld{store: store, o: heldOwner()}
	w.own = newDriveWith(t, store, s, Config{NoLocking: true})
	w.other = newDriveWith(t, store, s, Config{})
	w.own.SetOwner(w.o)
	return w
}

// sees is whether d finds p now.
func sees(t *testing.T, d *Drive, p string) bool {
	t.Helper()
	_, err := d.Stat(system(), drive.ByPath(p), drive.At{})
	if err != nil && !errors.Is(err, drive.ErrNotFound) {
		t.Fatal(err)
	}
	return err == nil
}

// TestOW3_ATrustedFolderIsNotAskedAgain (OW-3): a stat of a file four
// folders down, a second time, the owner holding: no folder of its path is
// asked about again: the file's own two requests, as a drive trusting for
// a time (requestCeilings); a drive with no owner asks two conditional
// reads a folder more. And another writer's new file in that folder is not seen: the
// folder is trusted (OW-20: a write from outside is a fault).
func TestOW3_ATrustedFolderIsNotAskedAgain(t *testing.T) {
	w := newOwnerWorld(t, "ow3")
	ctx := system()
	const p = "/a/b/c/d/f.txt"
	write(t, ctx, w.own, p, "f", drive.Condition{})
	w.own.Stat(ctx, drive.ByPath(p), drive.At{})
	w.store.take()
	if _, err := w.own.Stat(ctx, drive.ByPath(p), drive.At{}); err != nil {
		t.Fatal(err)
	}
	n, by := w.store.take()
	if n > 2 {
		t.Fatalf("a second stat four folders down made %d requests, want at most the file's own (2, as a trusting drive's: requestCeilings):%s", n, by)
	}
	write(t, ctx, w.other, "/a/b/c/d/g.txt", "g", drive.Condition{})
	if sees(t, w.own, "/a/b/c/d/g.txt") {
		t.Fatal("the owner's drive saw another writer's file in a folder it trusts: it asked the store")
	}
}

// TestOW4_TheOwnersOwnWriteIsSeenAtOnce (OW-4): the owner's own write into
// a trusted folder is seen at once by the owner's drive, and the folder's
// block written rests on the write's own read (the other drive's file,
// written first, is kept, not lost).
func TestOW4_TheOwnersOwnWriteIsSeenAtOnce(t *testing.T) {
	w := newOwnerWorld(t, "ow4")
	ctx := system()
	write(t, ctx, w.own, "/a/one.txt", "1", drive.Condition{})
	sees(t, w.own, "/a/one.txt")
	write(t, ctx, w.other, "/a/two.txt", "2", drive.Condition{})
	write(t, ctx, w.own, "/a/three.txt", "3", drive.Condition{})
	if !sees(t, w.own, "/a/three.txt") {
		t.Fatal("the owner's drive does not see its own new file")
	}
	if !sees(t, w.other, "/a/two.txt") || !sees(t, w.other, "/a/three.txt") {
		t.Fatal("the owner's write into a trusted folder lost a file of the folder: it wrote from the trusted block")
	}
}

// TestOW5_AWriteOfUnknownOutcomeDropsAllTrust (OW-5, OW-6): a write
// through the owner's drive that fails with no answer (a store error) has
// every folder checked again: another writer's file, unseen while trusted,
// is seen after it. A write refused because the object changed (412) does
// not drop the rest.
func TestOW5_AWriteOfUnknownOutcomeDropsAllTrust(t *testing.T) {
	w := newOwnerWorld(t, "ow5")
	ctx := system()
	write(t, ctx, w.own, "/a/one.txt", "1", drive.Condition{})
	sees(t, w.own, "/a/one.txt")
	write(t, ctx, w.other, "/a/two.txt", "2", drive.Condition{})
	if sees(t, w.own, "/a/two.txt") {
		t.Fatal("set up: the folder is not trusted")
	}
	// A refused conditional write: known outcome, nothing more dropped.
	if _, err := w.own.Write(ctx, "/b/x.txt", stringsReader("x"), drive.Condition{IfMatch: "no-such-version"}, drive.WriteOptions{Parents: true}); err == nil {
		t.Fatal("a write on a version that is not there was made")
	}
	if sees(t, w.own, "/a/two.txt") {
		t.Fatal("a refused write (412) dropped the trust of another folder")
	}
	// A write whose outcome is not known.
	w.own.dirs.wrote("some-key", errors.New("connection reset (test)"))
	if !sees(t, w.own, "/a/two.txt") {
		t.Fatal("after a write of unknown outcome the owner's drive still trusts the folder")
	}
}

func stringsReader(s string) *stringReader { return &stringReader{s: s} }

type stringReader struct{ s string }

func (r *stringReader) Read(p []byte) (int, error) {
	if r.s == "" {
		return 0, errEOF
	}
	n := copy(p, r.s)
	r.s = r.s[n:]
	return n, nil
}

var errEOF = errors.New("EOF")

// TestOW7_AFailedReadOfAFolderIsNeverKept (OW-7): a folder whose check
// fails is not kept: the stat answers the error, never "not there", and
// the next stat reads the folder again.
func TestOW7_AFailedReadOfAFolderIsNeverKept(t *testing.T) {
	w := newOwnerWorld(t, "ow7")
	ctx := system()
	write(t, ctx, w.own, "/a/one.txt", "1", drive.Condition{})
	w.own.dirs.drop(w.own.rootKey)
	// The root's check fails once.
	_, err := w.own.dirAttr(cancelled(), w.own.fs, w.own.rootKey)
	if err == nil {
		t.Fatal("a check with a cancelled context succeeded")
	}
	if _, ok := w.own.dirs.get(w.own.rootKey); ok {
		t.Fatal("a folder whose check failed was kept")
	}
	if !sees(t, w.own, "/a/one.txt") {
		t.Fatal("after a failed check the file is not found")
	}
}

func cancelled() context.Context {
	ctx, cancel := context.WithCancel(system())
	cancel()
	return ctx
}

// TestOW9_OW10_ANewTermOrNotHeldTrustsNothingFromBefore (OW-2, OW-9,
// OW-10, OW-11, OW-13): while the owner is not held (the lease not renewed
// in time, lost, sync stopped) every folder is checked as with no owner;
// when it is held again in a new term, nothing checked in the old term is
// trusted.
func TestOW9_OW10_ANewTermOrNotHeldTrustsNothingFromBefore(t *testing.T) {
	w := newOwnerWorld(t, "ow9")
	ctx := system()
	write(t, ctx, w.own, "/a/one.txt", "1", drive.Condition{})
	sees(t, w.own, "/a/one.txt")
	write(t, ctx, w.other, "/a/two.txt", "2", drive.Condition{})
	if sees(t, w.own, "/a/two.txt") {
		t.Fatal("set up: the folder is not trusted")
	}
	w.o.held.Store(false)
	if !sees(t, w.own, "/a/two.txt") {
		t.Fatal("not held, the owner's drive trusted a folder")
	}
	w.o.held.Store(true)
	write(t, ctx, w.other, "/a/three.txt", "3", drive.Condition{})
	// /a was checked while not held: not trusted in the term now held.
	if !sees(t, w.own, "/a/three.txt") {
		t.Fatal("a folder checked while not held was trusted after")
	}
	write(t, ctx, w.other, "/a/four.txt", "4", drive.Condition{})
	if sees(t, w.own, "/a/four.txt") {
		t.Fatal("held again, a folder checked in this term is not trusted")
	}
	w.o.term.Add(1) // a new term: taken again, renewed late, sync started
	if !sees(t, w.own, "/a/four.txt") {
		t.Fatal("in a new term the owner's drive trusted a folder checked in the old one")
	}
}

// TestOW14_OW15_ForgetTrustedChecksEveryFolderAgain (OW-14, OW-15): after
// ForgetTrusted (the mirror's id not the one recorded; before the held
// table's walk) every folder is checked again at its next use.
func TestOW14_OW15_ForgetTrustedChecksEveryFolderAgain(t *testing.T) {
	w := newOwnerWorld(t, "ow14")
	ctx := system()
	write(t, ctx, w.own, "/a/one.txt", "1", drive.Condition{})
	sees(t, w.own, "/a/one.txt")
	write(t, ctx, w.other, "/a/two.txt", "2", drive.Condition{})
	if sees(t, w.own, "/a/two.txt") {
		t.Fatal("set up: the folder is not trusted")
	}
	w.own.ForgetTrusted()
	if !sees(t, w.own, "/a/two.txt") {
		t.Fatal("after ForgetTrusted the owner's drive still trusts the folder")
	}
}

// TestOW17_AViewOfThePastIsNeverAnsweredFromTheTrustedFolders (OW-17): a
// stat as of a time after another writer's file landed sees it, though the
// present's folder is trusted and lacks it.
func TestOW17_AViewOfThePastIsNeverAnsweredFromTheTrustedFolders(t *testing.T) {
	w := newOwnerWorld(t, "ow17")
	ctx := system()
	write(t, ctx, w.own, "/a/one.txt", "1", drive.Condition{})
	sees(t, w.own, "/a/one.txt")
	write(t, ctx, w.other, "/a/two.txt", "2", drive.Condition{})
	time.Sleep(1100 * time.Millisecond) // the store dates to the second: a moment after the write
	at := time.Now()
	time.Sleep(1100 * time.Millisecond)
	if _, err := w.own.Stat(ctx, drive.ByPath("/a/two.txt"), drive.At{Time: at}); err != nil {
		t.Fatalf("a view of the past did not see the file: %v (answered from the present's trusted folder?)", err)
	}
}

// TestOW18_TheBoundEvictsAndAnEvictedFolderIsCheckedAgain (OW-18): with a
// bound of one folder, a folder evicted is checked again at its next use:
// another writer's file in it is seen.
func TestOW18_TheBoundEvictsAndAnEvictedFolderIsCheckedAgain(t *testing.T) {
	store := &requestCounter{Store: miniotest.Store(t), n: map[string]int{}}
	s := icbfs.Settings{Name: "ow18", Size: 1 << 30, RootMode: 0o777}
	own := newDriveWith(t, store, s, Config{NoLocking: true, DirCacheBytes: 1})
	other := newDriveWith(t, store, s, Config{})
	own.SetOwner(heldOwner())
	ctx := system()
	write(t, ctx, own, "/a/one.txt", "1", drive.Condition{})
	write(t, ctx, own, "/b/one.txt", "1", drive.Condition{})
	sees(t, own, "/a/one.txt")
	write(t, ctx, other, "/a/two.txt", "2", drive.Condition{})
	sees(t, own, "/b/one.txt") // /a is evicted by the bound
	if !sees(t, own, "/a/two.txt") {
		t.Fatal("a folder evicted by the bound was trusted at its next use")
	}
	if n, bytes := own.dirs.stats(); bytes > 1 && n > 1 {
		t.Fatalf("the cache holds %d folders, %d bytes, over its bound", n, bytes)
	}
}

// TestOW19_ADriveWithNoOwnerIsAsBefore (OW-19): a drive that never asks
// for Owner mode sees another writer's file at once, as before.
func TestOW19_ADriveWithNoOwnerIsAsBefore(t *testing.T) {
	store := &requestCounter{Store: miniotest.Store(t), n: map[string]int{}}
	s := icbfs.Settings{Name: "ow19", Size: 1 << 30, RootMode: 0o777}
	plain := newDriveWith(t, store, s, Config{})
	other := newDriveWith(t, store, s, Config{})
	ctx := system()
	write(t, ctx, plain, "/a/one.txt", "1", drive.Condition{})
	sees(t, plain, "/a/one.txt")
	write(t, ctx, other, "/a/two.txt", "2", drive.Condition{})
	if !sees(t, plain, "/a/two.txt") {
		t.Fatal("a drive with no owner did not see another writer's file at once")
	}
}
