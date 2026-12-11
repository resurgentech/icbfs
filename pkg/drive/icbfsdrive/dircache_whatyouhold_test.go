package icbfsdrive

import (
	"testing"
	"time"

	"github.com/resurgentech/icbfs/internal/icbfs"
	"github.com/resurgentech/icbfs/internal/testutil/miniotest"
	"github.com/resurgentech/icbfs/pkg/drive"
)

// TestN1_WhatYouHoldWalkRecordsNoCheck (T185, N1; MC-14): a walk that asked
// "what you hold" never asked the store, so it checked nothing: the folders
// it walked are not recorded as checked, and a later "always check" read
// within the directory cache's trust asks the store and sees a change made
// meanwhile.
func TestN1_WhatYouHoldWalkRecordsNoCheck(t *testing.T) {
	store := &requestCounter{Store: miniotest.Store(t), n: map[string]int{}}
	ctx := system()
	s := icbfs.Settings{Name: "n1held", Size: 1 << 30, RootMode: 0o777}
	w := newDrive(t, store, s, "")
	write(t, ctx, w, "/d/f.txt", "f", drive.Condition{})
	d := newDriveWith(t, store, s, Config{TrustFor: time.Hour, Copy: CopyConfig{Dir: t.TempDir(), Store: "minio"}})
	if _, err := d.Stat(ctx, drive.ByPath("/d/f.txt"), drive.At{}); err != nil {
		t.Fatal(err) // the copy fills
	}
	d.dirs.dropAll() // no folder is recorded as checked now
	store.take()
	if _, err := d.Stat(WithCopyMode(ctx, CopyWhatYouHold), drive.ByPath("/d/f.txt"), drive.At{}); err != nil {
		t.Fatalf("a \"what you hold\" stat of what the copy holds: %v", err)
	}
	if n, by := store.take(); n != 0 {
		t.Fatalf("a \"what you hold\" stat took %d requests, want 0:%s", n, by)
	}
	write(t, ctx, w, "/d/g.txt", "g", drive.Condition{}) // changed from outside
	if _, err := d.Stat(ctx, drive.ByPath("/d/g.txt"), drive.At{}); err != nil {
		t.Fatalf("an \"always check\" stat after a \"what you hold\" walk was answered from the directory cache, not the store: %v", err)
	}
}
