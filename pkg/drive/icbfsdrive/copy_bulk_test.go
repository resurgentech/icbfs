package icbfsdrive

import (
	"fmt"
	"testing"

	"github.com/resurgentech/icbfs/internal/icbfs"
	"github.com/resurgentech/icbfs/internal/testutil/miniotest"
	"github.com/resurgentech/icbfs/pkg/drive"
)

// TestMC33_DriveConfirmAll is MC-33 through the drive: after a restart
// (MC-4) nothing is Confirmed; one bulk confirmation, one listing request
// for a filesystem of under a thousand objects, makes a listing and a
// stat under "confirmed" take no store request again.
func TestMC33_DriveConfirmAll(t *testing.T) {
	store := &requestCounter{Store: miniotest.Store(t), n: map[string]int{}}
	ctx := system()
	s := icbfs.Settings{Name: "copybulk", Size: 1 << 30, RootMode: 0o777}
	w := newDrive(t, store, s, "")
	for f := range 5 {
		write(t, ctx, w, fmt.Sprintf("/d/f%d.txt", f), "content", drive.Condition{})
	}
	cfg := Config{Copy: CopyConfig{Dir: t.TempDir(), Store: "minio"}}
	pass := func(d *Drive) {
		t.Helper()
		if _, err := d.List(WithCopyMode(ctx, CopyIfConfirmed), drive.ByPath("/d"), drive.ListOptions{}); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Stat(WithCopyMode(ctx, CopyIfConfirmed), drive.ByPath("/d/f3.txt"), drive.At{}); err != nil {
			t.Fatal(err)
		}
	}
	d1 := newDriveWith(t, store, s, cfg)
	pass(d1) // the copy fills
	d1.Close()
	d := newDriveWith(t, store, s, cfg) // a restart: every row Not confirmed
	store.take()
	res, err := d.ConfirmAll(ctx)
	if err != nil {
		t.Fatal(err)
	}
	if n, by := store.take(); n != 1 || res.Requests != 1 {
		t.Fatalf("bulk confirmation took %d requests (result says %d), want 1:%s", n, res.Requests, by)
	}
	if res.Confirmed == 0 || res.NotConfirmed != 0 {
		t.Fatalf("result %+v: want every held row Confirmed", res)
	}
	pass(d)
	if n, by := store.take(); n != 0 {
		t.Fatalf("after bulk confirmation a listing and a stat took %d requests, want 0:%s", n, by)
	}
}
