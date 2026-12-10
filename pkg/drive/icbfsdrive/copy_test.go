package icbfsdrive

import (
	"fmt"
	"testing"

	"github.com/resurgentech/icbfs/internal/icbfs"
	"github.com/resurgentech/icbfs/internal/testutil/miniotest"
	"github.com/resurgentech/icbfs/pkg/drive"
)

// TestCopyBudget_ConfirmedListingAndStat holds the step's budget with a
// place given: a listing of a folder whose objects are all Confirmed,
// and a stat of a Confirmed file, under "confirmed", take no store
// request; "always check" (no mode) takes what it took before.
func TestCopyBudget_ConfirmedListingAndStat(t *testing.T) {
	store := &requestCounter{Store: miniotest.Store(t), n: map[string]int{}}
	ctx := system()
	s := icbfs.Settings{Name: "copybudget", Size: 1 << 30, RootMode: 0o777}
	w := newDrive(t, store, s, "")
	for f := range 5 {
		write(t, ctx, w, fmt.Sprintf("/d/f%d.txt", f), "content", drive.Condition{})
	}
	d := newDriveWith(t, store, s, Config{Copy: CopyConfig{Dir: t.TempDir(), Store: "minio"}})
	pass := func() {
		t.Helper()
		if _, err := d.List(WithCopyMode(ctx, CopyIfConfirmed), drive.ByPath("/d"), drive.ListOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Stat(WithCopyMode(ctx, CopyIfConfirmed), drive.ByPath("/d/f3.txt"), drive.At{}); err != nil {
			t.Fatal(err)
		}
	}
	pass() // the copy fills
	store.take()
	pass()
	if n, by := store.take(); n != 0 {
		t.Fatalf("a listing and a stat of Confirmed objects took %d requests, want 0:%s", n, by)
	}
}
