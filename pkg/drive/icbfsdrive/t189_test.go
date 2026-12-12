package icbfsdrive

import (
	"context"
	"io"
	"sync"
	"testing"

	"github.com/resurgentech/icbfs/internal/icbfs"
	"github.com/resurgentech/icbfs/internal/objstore"
	"github.com/resurgentech/icbfs/internal/testutil/miniotest"
	"github.com/resurgentech/icbfs/pkg/drive"
)

// overtakingStore is requestCounter whose Gets, while armed, run a hook
// inside the request (as a forget arriving while the read is under way).
type overtakingStore struct {
	*requestCounter
	mu     sync.Mutex
	during func(key string)
}

func (s *overtakingStore) Get(ctx context.Context, key string) (io.ReadCloser, *objstore.Object, error) {
	s.mu.Lock()
	during := s.during
	s.mu.Unlock()
	if during != nil {
		during(key)
	}
	return s.requestCounter.Get(ctx, key)
}

func (s *overtakingStore) arm(fn func(key string)) {
	s.mu.Lock()
	s.during = fn
	s.mu.Unlock()
}

// TestT189_FolderKeptByItsCheck is what interloc's Drives saw (T189,
// MC-41 to MC-43 through a real drive): a folder listed while a forget
// overtakes every read of the listing, so the copy keeps no row of the
// folder's block or .metadata while the drive keeps the folder in memory.
// Listed again "if confirmed", the folder's check (Revalidate) is answered
// "not changed", and its plain read is kept; a third listing makes no
// store request.
func TestT189_FolderKeptByItsCheck(t *testing.T) {
	store := &overtakingStore{requestCounter: &requestCounter{Store: miniotest.Store(t), n: map[string]int{}}}
	ctx := system()
	s := icbfs.Settings{Name: "t189", Size: 1 << 30, RootMode: 0o777}
	w := newDrive(t, store, s, "")
	for _, p := range []string{"/d/f0.txt", "/d/f1.txt"} {
		write(t, ctx, w, p, "content", drive.Condition{})
	}
	d := newDriveWith(t, store, s, Config{Copy: CopyConfig{Dir: t.TempDir(), Store: "minio"}})
	list := func(what string) {
		t.Helper()
		if _, err := d.List(WithCopyMode(ctx, CopyIfConfirmed), drive.ByPath("/d"), drive.ListOptions{}); err != nil {
			t.Fatalf("%s: %v", what, err)
		}
	}
	// The first listing: every read it makes is overtaken by a forget of
	// its key (MC-32), so none is kept.
	store.arm(func(key string) { d.copy.MarkNotConfirmed(key) })
	list("the first listing")
	store.arm(nil)
	store.take()
	list("the second listing")
	_, by := store.take()
	t.Logf("the second listing's requests:%s", by)
	list("the third listing")
	if n, by := store.take(); n != 0 {
		t.Fatalf("the third listing of a folder checked by the second took %d requests, want 0:%s", n, by)
	}
}
