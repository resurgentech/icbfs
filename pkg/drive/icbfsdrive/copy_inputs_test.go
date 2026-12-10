package icbfsdrive

import (
	"context"
	"errors"
	"fmt"
	"testing"

	"github.com/resurgentech/icbfs/internal/icbfs"
	"github.com/resurgentech/icbfs/internal/testutil/miniotest"
	"github.com/resurgentech/icbfs/pkg/drive"
)

// copyDrive is a drive with the copy on (d), over a counted MinIO, and a
// drive of another writer without one (w), as the budget test has them:
// the files are written by w and the copy filled by a listing and a stat
// of each under "confirmed". (A write through the copy fails on MinIO
// today: a finding of the hand-back, not of these rows.)
func copyDrive(t *testing.T, name string, files ...string) (*Drive, *Drive, *requestCounter, context.Context) {
	t.Helper()
	store := &requestCounter{Store: miniotest.Store(t), n: map[string]int{}}
	ctx := system()
	s := icbfs.Settings{Name: name, Size: 1 << 30, RootMode: 0o777}
	w := newDrive(t, store, s, "")
	dirs := map[string]bool{"": true}
	for _, f := range files {
		write(t, ctx, w, f, "content", drive.Condition{})
		for p := parentOf(f); ; p = parentOf(p) {
			dirs[p] = true
			if p == "" {
				break
			}
		}
	}
	d := newDriveWith(t, store, s, Config{Copy: CopyConfig{Dir: t.TempDir(), Store: "minio"}})
	cctx := WithCopyMode(ctx, CopyIfConfirmed)
	for p := range dirs {
		if _, err := d.List(cctx, drive.ByPath("/"+p), drive.ListOptions{}); err != nil {
			t.Fatal(err)
		}
		if p != "" {
			if _, err := d.Stat(cctx, drive.ByPath("/"+p), drive.At{}); err != nil {
				t.Fatal(err)
			}
		}
	}
	for _, f := range files {
		if _, err := d.Stat(cctx, drive.ByPath(f), drive.At{}); err != nil {
			t.Fatal(err)
		}
	}
	store.take()
	return d, w, store, ctx
}

func parentOf(p string) string {
	parts := splitPath(p)
	if len(parts) <= 1 {
		return ""
	}
	out := ""
	for _, s := range parts[:len(parts)-1] {
		out += "/" + s
	}
	return out[1:]
}

// keyOf is p's item key, through the copy as held.
func keyOf(t *testing.T, d *Drive, p string) string {
	t.Helper()
	_, e, whole := d.resolveHeld(d.copy, p)
	if !whole {
		t.Fatalf("%s is not held whole", p)
	}
	return e.UUID
}

func wantMark(t *testing.T, d *Drive, confirmed bool, keys ...string) {
	t.Helper()
	for _, k := range keys {
		r, ok := d.copy.Get(k)
		if !ok {
			if confirmed {
				t.Fatalf("%s is not held", k)
			}
			continue
		}
		if r.Confirmed != confirmed {
			t.Fatalf("%s Confirmed=%v, want %v", k, r.Confirmed, confirmed)
		}
	}
}

func noRequests(t *testing.T, store *requestCounter, what string) {
	t.Helper()
	if n, by := store.take(); n != 0 {
		t.Fatalf("%s took %d store requests, want 0:%s", what, n, by)
	}
}

// TestMC26_ForgetFilePath: "forget this path" of a file leaves its
// .metadata, its content's facts, its dates record and its folder Not
// confirmed, with no store request; a sibling stays Confirmed.
func TestMC26_ForgetFilePath(t *testing.T) {
	d, _, store, ctx := copyDrive(t, "mc26", "/d/f.txt", "/d/g.txt")
	f, g, dir := keyOf(t, d, "/d/f.txt"), keyOf(t, d, "/d/g.txt"), keyOf(t, d, "/d")
	wantMark(t, d, true, f+".metadata", g+".metadata", dir, dir+".metadata")
	if err := d.ForgetPath(ctx, "/d/f.txt"); err != nil {
		t.Fatal(err)
	}
	noRequests(t, store, "forget a file's path")
	wantMark(t, d, false, f+".metadata", f, f+".version", dir, dir+".metadata")
	wantMark(t, d, true, g+".metadata")
}

// TestMC27_ForgetMove: a rename or move (from, to) leaves the two parent
// folders and the moved item's .metadata Not confirmed; nothing under a
// moved folder.
func TestMC27_ForgetMove(t *testing.T) {
	d, w, store, ctx := copyDrive(t, "mc27", "/a/sub/inner.txt", "/b/other.txt", "/c/x.txt")
	a, b, sub, inner, other := keyOf(t, d, "/a"), keyOf(t, d, "/b"), keyOf(t, d, "/a/sub"), keyOf(t, d, "/a/sub/inner.txt"), keyOf(t, d, "/b/other.txt")
	// Another writer moves the folder; the program tells the copy.
	if _, err := w.Move(ctx, drive.ByPath("/a/sub"), "/b/sub", false); err != nil {
		t.Fatal(err)
	}
	store.take()
	wantMark(t, d, true, a, b, sub+".metadata", inner+".metadata")
	if err := d.ForgetMove(ctx, "/a/sub", "/b/sub"); err != nil {
		t.Fatal(err)
	}
	noRequests(t, store, "forget a move")
	wantMark(t, d, false, a, a+".metadata", b, b+".metadata", sub+".metadata")
	wantMark(t, d, true, sub, inner+".metadata", other+".metadata", keyOf(t, d, "/c"))
}

// TestMC28_ForgetFolderPath: "forget this path" of a folder leaves its
// root block, every lower block the copy holds for it and its .metadata
// Not confirmed; not the files or folders under it.
func TestMC28_ForgetFolderPath(t *testing.T) {
	var files []string
	for i := range 140 {
		files = append(files, fmt.Sprintf("/big/f%03d.txt", i))
	}
	files = append(files, "/big/sub/inner.txt")
	d, _, store, ctx := copyDrive(t, "mc28", files...)
	big := keyOf(t, d, "/big")
	blocks := heldBlocks(d.copy, big, nil)
	if len(blocks) < 2 {
		t.Fatalf("the folder has %d blocks, want a split one", len(blocks))
	}
	wantMark(t, d, true, blocks...)
	if err := d.ForgetPath(ctx, "/big"); err != nil {
		t.Fatal(err)
	}
	noRequests(t, store, "forget a folder's path")
	wantMark(t, d, false, append(blocks, big+".metadata")...)
	wantMark(t, d, true, keyOf(t, d, "/big/f007.txt")+".metadata", keyOf(t, d, "/big/sub"), keyOf(t, d, "/big/sub/inner.txt")+".metadata")
}

// TestMC29_ForgetPathNotHeldWhole: a path the copy doesn't hold whole
// forgets the deepest folder held, and nothing else, with no request.
func TestMC29_ForgetPathNotHeldWhole(t *testing.T) {
	d, _, store, ctx := copyDrive(t, "mc29", "/d/f.txt", "/e/g.txt")
	dir, f, e := keyOf(t, d, "/d"), keyOf(t, d, "/d/f.txt"), keyOf(t, d, "/e")
	if err := d.ForgetPath(ctx, "/d/nothere/deeper.txt"); err != nil {
		t.Fatal(err)
	}
	noRequests(t, store, "forget a path not held")
	wantMark(t, d, false, dir, dir+".metadata")
	wantMark(t, d, true, f+".metadata", e, d.rootKey)
}

// TestMC30_ForgetRecordAndEverything: "forget this object" by a record's
// name leaves that one row Not confirmed; "forget everything" moves the
// term and no row is Confirmed.
func TestMC30_ForgetRecordAndEverything(t *testing.T) {
	d, w, store, ctx := copyDrive(t, "mc30", "/d/f.txt")
	for _, n := range []string{"tool.one", "tool.two"} {
		if err := w.SetAppObject(ctx, n, []byte(n)); err != nil {
			t.Fatal(err)
		}
		if _, err := d.AppObject(WithCopyMode(ctx, CopyIfConfirmed), n); err != nil {
			t.Fatal(err)
		}
	}
	one, _ := d.fs.AppObjectKey("tool.one")
	two, _ := d.fs.AppObjectKey("tool.two")
	f := keyOf(t, d, "/d/f.txt")
	store.take()
	wantMark(t, d, true, one, two)
	if err := d.ForgetRecord(ctx, "tool.one"); err != nil {
		t.Fatal(err)
	}
	if err := d.ForgetRecord(ctx, "Bad name"); !errors.Is(err, drive.ErrInvalidName) {
		t.Fatalf("a bad record name: %v, want ErrInvalidName", err)
	}
	noRequests(t, store, "forget a record")
	wantMark(t, d, false, one)
	wantMark(t, d, true, two, f+".metadata")
	now, _ := d.copy.Terms()
	if err := d.ForgetAll(ctx); err != nil {
		t.Fatal(err)
	}
	noRequests(t, store, "forget everything")
	if after, _ := d.copy.Terms(); after != now+1 {
		t.Fatalf("term %d after forget everything, want %d", after, now+1)
	}
	wantMark(t, d, false, two, f+".metadata", f, d.rootKey)
}

// TestCopyInputs_OffIsNoOp: with no place given each input answers nil
// and sends nothing (MC-1).
func TestCopyInputs_OffIsNoOp(t *testing.T) {
	store := &requestCounter{Store: miniotest.Store(t), n: map[string]int{}}
	ctx := system()
	d := newDrive(t, store, icbfs.Settings{Name: "copyoff", Size: 1 << 30, RootMode: 0o777}, "")
	store.take()
	for _, err := range []error{d.ForgetPath(ctx, "/x"), d.ForgetMove(ctx, "/x", "/y"), d.ForgetRecord(ctx, "tool.x"), d.ForgetAll(ctx), d.TrustHeld(ctx)} {
		if err != nil {
			t.Fatal(err)
		}
	}
	noRequests(t, store, "the inputs with the copy Off")
}
