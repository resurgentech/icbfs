package icbfsdrive

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sort"
	"sync"
	"testing"

	"github.com/resurgentech/icbfs/internal/icbfs"
	"github.com/resurgentech/icbfs/internal/objstore"
	"github.com/resurgentech/icbfs/internal/testutil/miniotest"
	"github.com/resurgentech/icbfs/pkg/drive"
)

// keyLog records each key read through it, so a test can name a
// folder's blocks without knowing how they are keyed.
type keyLog struct {
	objstore.Store
	mu   sync.Mutex
	keys map[string]bool
}

func (k *keyLog) note(key string) {
	k.mu.Lock()
	k.keys[key] = true
	k.mu.Unlock()
}

func (k *keyLog) all() []string {
	k.mu.Lock()
	defer k.mu.Unlock()
	out := make([]string, 0, len(k.keys))
	for key := range k.keys {
		out = append(out, key)
	}
	sort.Strings(out)
	return out
}

func (k *keyLog) Get(ctx context.Context, key string) (io.ReadCloser, *objstore.Object, error) {
	k.note(key)
	return k.Store.Get(ctx, key)
}

func (k *keyLog) GetIfChanged(ctx context.Context, key, etag string) (io.ReadCloser, *objstore.Object, bool, error) {
	k.note(key)
	return k.Store.GetIfChanged(ctx, key, etag)
}

func (k *keyLog) Head(ctx context.Context, key string) (*objstore.Object, error) {
	k.note(key)
	return k.Store.Head(ctx, key)
}

func listNames(t *testing.T, d *Drive, ctx context.Context, p string) map[string]bool {
	t.Helper()
	l, err := d.List(ctx, drive.ByPath(p), drive.ListOptions{})
	if err != nil {
		t.Fatalf("list %s: %v", p, err)
	}
	out := map[string]bool{}
	for _, it := range l.Items {
		out[it.Name] = true
	}
	return out
}

// TestMC38_WrongMarkCountedAndTold: a row held Confirmed whose object
// changed behind the copy is found by an "always check" listing; the
// caller gets the right answer, the count rises and the program's hook
// is told the key.
func TestMC38_WrongMarkCountedAndTold(t *testing.T) {
	base := miniotest.Store(t)
	ctx := system()
	s := icbfs.Settings{Name: "wrongmarks", Size: 1 << 30, RootMode: 0o777}
	w := newDrive(t, base, s, "")
	write(t, ctx, w, "/d/a.txt", "a", drive.Condition{})
	d := newDriveWith(t, base, s, Config{Copy: CopyConfig{Dir: t.TempDir(), Store: "minio"}})
	var mu sync.Mutex
	var told []WrongMark
	d.OnWrongMark(func(m WrongMark) {
		mu.Lock()
		told = append(told, m)
		mu.Unlock()
	})
	listNames(t, d, ctx, "/d") // the copy fills: every block checked, Confirmed
	listNames(t, d, ctx, "/d")
	if n := d.WrongMarks(); n != 0 {
		t.Fatalf("wrong marks before any change: %d", n)
	}
	write(t, ctx, w, "/d/b.txt", "b", drive.Condition{}) // behind the copy
	got := listNames(t, d, ctx, "/d")
	if !got["b.txt"] {
		t.Fatalf("an always-check listing after a change behind the copy: %v", got)
	}
	if n := d.WrongMarks(); n < 1 {
		t.Fatalf("wrong marks after a Confirmed row changed: %d, want at least 1", n)
	}
	mu.Lock()
	defer mu.Unlock()
	if len(told) != int(d.WrongMarks()) {
		t.Fatalf("hook told %d times, count %d", len(told), d.WrongMarks())
	}
	for _, m := range told {
		if m.Key == "" {
			t.Fatalf("a wrong mark told with no key: %+v", m)
		}
	}
}

// TestMC39_StopCutsTheCheckWithItsCall: a stop (the call's context cut)
// cuts a listing's checks with the call; the copy starts nothing of its
// own, so nothing reaches the store after the call returns.
func TestMC39_StopCutsTheCheckWithItsCall(t *testing.T) {
	store := &requestCounter{Store: miniotest.Store(t), n: map[string]int{}}
	ctx := system()
	s := icbfs.Settings{Name: "stopcuts", Size: 1 << 30, RootMode: 0o777}
	w := newDrive(t, store, s, "")
	write(t, ctx, w, "/d/a.txt", "a", drive.Condition{})
	d := newDriveWith(t, store, s, Config{Copy: CopyConfig{Dir: t.TempDir(), Store: "minio"}})
	listNames(t, d, ctx, "/d")
	write(t, ctx, w, "/d/b.txt", "b", drive.Condition{})
	cut, cancel := context.WithCancel(ctx)
	cancel()
	store.take()
	_, err := d.List(cut, drive.ByPath("/d"), drive.ListOptions{})
	if err == nil {
		// A listing may be answered whole from what is held only under
		// "confirmed"; an always-check listing has to ask, and a cut
		// call cannot.
		t.Fatal("an always-check listing with its call cut answered")
	}
	if !errors.Is(err, context.Canceled) {
		t.Logf("cut listing: %v", err)
	}
	before, _ := store.take()
	// Nothing of the copy's own goes on after the call.
	for range 3 {
		listNames(t, d, WithCopyMode(ctx, CopyWhatYouHold), "/d")
	}
	if n, by := store.take(); n != 0 {
		t.Fatalf("after a cut call the copy sent %d requests of its own:%s (the cut call sent %d)", n, by, before)
	}
}

// TestMC20_LowerBlocksAtTheDrive: a folder of more than 128 entries has
// lower blocks; a change to one of them behind the copy is seen by an
// always-check listing and by a "confirmed" listing when its blocks are
// Not confirmed, and a listing of a folder whose blocks are all
// Confirmed takes no request.
func TestMC20_LowerBlocksAtTheDrive(t *testing.T) {
	base := miniotest.Store(t)
	ctx := system()
	s := icbfs.Settings{Name: "lowerblocks", Size: 1 << 30, RootMode: 0o777}
	w := newDrive(t, base, s, "")
	const n = 140
	for i := range n {
		write(t, ctx, w, fmt.Sprintf("/big/f%03d.txt", i), "x", drive.Condition{})
	}
	log := &keyLog{Store: base, keys: map[string]bool{}}
	counted := &requestCounter{Store: log, n: map[string]int{}}
	d := newDriveWith(t, counted, s, Config{Copy: CopyConfig{Dir: t.TempDir(), Store: "minio"}})
	if got := listNames(t, d, ctx, "/big"); len(got) != n {
		t.Fatalf("first listing: %d entries, want %d", len(got), n)
	}

	// (a) one lower block changed behind the copy: an always-check
	// listing shows it.
	write(t, ctx, w, "/big/f070b.txt", "y", drive.Condition{})
	if got := listNames(t, d, ctx, "/big"); !got["f070b.txt"] || len(got) != n+1 {
		t.Fatalf("(a) always-check listing after a lower block changed: %d entries, f070b %v", len(got), got["f070b.txt"])
	}

	// (b) another change behind the copy; the folder's blocks marked Not
	// confirmed: a "confirmed" listing checks them and shows it.
	if err := w.Delete(ctx, drive.ByPath("/big/f100.txt"), false, drive.Condition{}); err != nil {
		t.Fatalf("delete: %v", err)
	}
	d.copy.MarkNotConfirmed(log.all()...)
	if got := listNames(t, d, WithCopyMode(ctx, CopyIfConfirmed), "/big"); got["f100.txt"] || len(got) != n {
		t.Fatalf("(b) confirmed listing with the blocks Not confirmed: %d entries, f100 still there %v", len(got), got["f100.txt"])
	}

	// (c) every block Confirmed and nothing changed: no request.
	listNames(t, d, WithCopyMode(ctx, CopyIfConfirmed), "/big")
	counted.take()
	if got := listNames(t, d, WithCopyMode(ctx, CopyIfConfirmed), "/big"); len(got) != n {
		t.Fatalf("(c) %d entries, want %d", len(got), n)
	}
	if k, by := counted.take(); k != 0 {
		t.Fatalf("(c) a confirmed listing of Confirmed blocks took %d requests, want 0:%s", k, by)
	}
}

// TestMC38_CountIsTheFilesystemsAcrossDrives: two drives of one
// filesystem in one process share its copy (MC-5) and so its count; a
// drive closed leaves the other counting and told.
func TestMC38_CountIsTheFilesystemsAcrossDrives(t *testing.T) {
	base := miniotest.Store(t)
	ctx := system()
	s := icbfs.Settings{Name: "wrongmarks2", Size: 1 << 30, RootMode: 0o777}
	w := newDrive(t, base, s, "")
	write(t, ctx, w, "/d/a.txt", "a", drive.Condition{})
	dir := t.TempDir()
	d1 := newDriveWith(t, base, s, Config{Copy: CopyConfig{Dir: dir, Store: "minio"}})
	d2 := newDriveWith(t, base, s, Config{Root: "/d", Copy: CopyConfig{Dir: dir, Store: "minio"}})
	if d1.copy == nil || d1.copy != d2.copy {
		t.Fatal("two drives of one filesystem do not share its copy")
	}
	var told2 int
	d2.OnWrongMark(func(WrongMark) { told2++ })
	listNames(t, d1, ctx, "/d")
	d1.Close()
	write(t, ctx, w, "/d/b.txt", "b", drive.Condition{})
	if got := listNames(t, d2, ctx, "/"); !got["b.txt"] {
		t.Fatalf("listing after a change: %v", got)
	}
	if d2.WrongMarks() < 1 || told2 != int(d2.WrongMarks()) {
		t.Fatalf("after the first drive closed: count %d, told %d", d2.WrongMarks(), told2)
	}
}
