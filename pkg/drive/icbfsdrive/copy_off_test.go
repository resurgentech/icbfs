package icbfsdrive

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/resurgentech/icbfs/internal/icbfs"
	"github.com/resurgentech/icbfs/internal/objstore"
	"github.com/resurgentech/icbfs/internal/testutil/miniotest"
)

// probeStore records whether its paged listings and its abort of a copy
// are reached (the optional interfaces a wrapper of the store must carry).
type probeStore struct {
	objstore.Store
	pages, after, aborts atomic.Int64
}

func (p *probeStore) ListPages(ctx context.Context, prefix string, fn func([]objstore.Object) error) error {
	p.pages.Add(1)
	return objstore.ListEach(ctx, p.Store, prefix, fn)
}

func (p *probeStore) ListPagesAfter(ctx context.Context, prefix, after string, fn func([]objstore.Object) error) error {
	p.after.Add(1)
	return objstore.ListEachAfter(ctx, p.Store, prefix, after, fn)
}

func (p *probeStore) AbortCopy(ctx context.Context, key, id string) error {
	p.aborts.Add(1)
	return nil
}

// TestReading1_StoresOptionalCallsReachTheStore: with the copy Off (MC-1)
// and On, a paged listing, a listing after a key and an abort of a copy
// through the drive's store reach the store's own calls.
func TestReading1_StoresOptionalCallsReachTheStore(t *testing.T) {
	ctx := system()
	for _, on := range []bool{false, true} {
		p := &probeStore{Store: miniotest.Store(t)}
		cfg := Config{}
		if on {
			cfg.Copy = CopyConfig{Dir: t.TempDir(), Store: "minio"}
		}
		d := newDriveWith(t, p, icbfs.Settings{Name: "reading1", Size: 1 << 30, RootMode: 0o777}, cfg)
		fn := func([]objstore.Object) error { return nil }
		if err := objstore.ListEach(ctx, d.fs.Store(), "x", fn); err != nil {
			t.Fatal(err)
		}
		if err := objstore.ListEachAfter(ctx, d.fs.Store(), "x", "a", fn); err != nil {
			t.Fatal(err)
		}
		if err := d.AbortCopy(ctx, "k", "id"); err != nil {
			t.Fatal(err)
		}
		if p.pages.Load() == 0 || p.after.Load() == 0 || p.aborts.Load() != 1 {
			t.Errorf("copy on %v: pages %d, after %d, aborts %d; want each reached", on, p.pages.Load(), p.after.Load(), p.aborts.Load())
		}
	}
}

// TestReading6_AnotherStampWorksAsOff: a second drive of the same
// filesystem in one Dir under another store name opens (as Off for the
// copy), never an error (MC-3, MC-5).
func TestReading6_AnotherStampWorksAsOff(t *testing.T) {
	store := miniotest.Store(t)
	s := icbfs.Settings{Name: "reading6", Size: 1 << 30, RootMode: 0o777}
	dir := t.TempDir()
	var told atomic.Int64
	newDriveWith(t, store, s, Config{Copy: CopyConfig{Dir: dir, Store: "one"}})
	d2, err := New(context.Background(), Config{Store: store, Filesystem: s.Name, Copy: CopyConfig{Dir: dir, Store: "two", Notify: func(string) { told.Add(1) }}})
	if err != nil {
		t.Fatalf("a second opener with another stamp: %v", err)
	}
	defer d2.Close()
	if d2.copy != nil || told.Load() != 1 {
		t.Fatalf("copy %v, told %d; want Off, told once", d2.copy, told.Load())
	}
}
