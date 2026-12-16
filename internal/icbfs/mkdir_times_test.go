package icbfs

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/resurgentech/icbfs/internal/objstore"
)

// TestMkdirCtimeNotBeforeMtime: a new directory's ctime is never before its
// mtime, as statx's callers expect (xfstests generic/423 checks it). With no
// declared time both are one instant; with one, mtime is the declared time
// and ctime is now.
func TestMkdirCtimeNotBeforeMtime(t *testing.T) {
	f, _ := newTestFilesystem(t)
	ctx := context.Background()
	for i := 0; i < 50; i++ {
		key, attr, err := f.Mkdir(ctx, f.RootKey(), fmt.Sprintf("d%d", i), 0o755, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		if attr.Ctime.Before(attr.Mtime) {
			t.Fatalf("mkdir d%d: ctime %v before mtime %v", i, attr.Ctime, attr.Mtime)
		}
		if !attr.Ctime.Equal(attr.Mtime) {
			t.Fatalf("mkdir d%d: ctime %v and mtime %v, want one instant", i, attr.Ctime, attr.Mtime)
		}
		st, err := f.Stat(ctx, key, TypeDir)
		if err != nil {
			t.Fatal(err)
		}
		if st.Ctime.Before(st.Mtime) {
			t.Fatalf("stat d%d: ctime %v before mtime %v", i, st.Ctime, st.Mtime)
		}
	}

	declared := time.Date(2021, 1, 1, 0, 0, 0, 0, time.UTC)
	_, attr, err := f.Mkdir(objstore.WithDeclaredTime(ctx, declared), f.RootKey(), "dated", 0o755, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	if !attr.Mtime.Equal(declared) || attr.Ctime.Before(attr.Mtime) {
		t.Fatalf("dated mkdir: mtime %v (want %v), ctime %v", attr.Mtime, declared, attr.Ctime)
	}
}
