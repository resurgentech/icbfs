package icbfsdrive

// The store's own answers to a write reaching the directory cache
// (interloc docs/STATES.md OW-5, OW-6; the third reading of stage 2,
// 2026-11-28, findings 2 and 4): a store below the drive that refuses the
// drive's next write with the answer a test picks, and one whose write
// panics.

import (
	"context"
	"errors"
	"fmt"
	"io"
	"sync"
	"testing"

	"github.com/resurgentech/icbfs/internal/icbfs"
	"github.com/resurgentech/icbfs/internal/objstore"
	"github.com/resurgentech/icbfs/internal/testutil/miniotest"
	"github.com/resurgentech/icbfs/pkg/drive"
)

// answering is a store that answers the next write sent through it (a
// put of any kind, a delete) with next, without making it, once.
type answering struct {
	objstore.Store
	mu   sync.Mutex
	next error
	hit  string // the key the answer was given for
}

func (a *answering) arm(err error) {
	a.mu.Lock()
	a.next, a.hit = err, ""
	a.mu.Unlock()
}

func (a *answering) take(key string) error {
	a.mu.Lock()
	defer a.mu.Unlock()
	err := a.next
	if err != nil {
		a.next, a.hit = nil, key
	}
	return err
}

func (a *answering) Put(ctx context.Context, key string, body io.Reader, md map[string]string, ifMatch string) (*objstore.Object, error) {
	if err := a.take(key); err != nil {
		return nil, err
	}
	return a.Store.Put(ctx, key, body, md, ifMatch)
}

func (a *answering) PutIfAbsent(ctx context.Context, key string, body io.Reader, md map[string]string) (*objstore.Object, error) {
	if err := a.take(key); err != nil {
		return nil, err
	}
	return a.Store.PutIfAbsent(ctx, key, body, md)
}

func (a *answering) PutParts(ctx context.Context, key string, parts []objstore.Part, md map[string]string, ifMatch string) (*objstore.Object, error) {
	if err := a.take(key); err != nil {
		return nil, err
	}
	return a.Store.PutParts(ctx, key, parts, md, ifMatch)
}

func (a *answering) Delete(ctx context.Context, key string) error {
	if err := a.take(key); err != nil {
		return err
	}
	return a.Store.Delete(ctx, key)
}

// TestOW5_OW6_TheStoresAnswerToAWriteReachesTheCache: the owner's drive
// trusts folder /a; its next write is answered by the store itself. A
// refusal (412: changed meanwhile; 404: not there) leaves the object as it
// was: /a stays trusted (another writer's file there is still not seen).
// A server's error (500) or no answer leaves the outcome unknown: all trust
// goes, and the other writer's file is seen. (Red with the exemption of
// 412 and 404 taken out of unknownOutcome, and red with the epoch's move
// taken out.)
func TestOW5_OW6_TheStoresAnswerToAWriteReachesTheCache(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		trust bool
	}{
		{"412", fmt.Errorf("PUT: 412 (test): %w", objstore.ErrPreconditionFailed), true},
		{"404", fmt.Errorf("PUT: 404 (test): %w", objstore.ErrNotFound), true},
		{"500", errors.New("PUT: 500 internal error (test)"), false},
		{"no answer", errors.New("connection reset by peer (test)"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			base := miniotest.Store(t)
			ans := &answering{Store: base}
			s := icbfs.Settings{Name: "ows", Size: 1 << 30, RootMode: 0o777}
			own := newDriveWith(t, ans, s, Config{NoLocking: true})
			other := newDriveWith(t, base, s, Config{})
			own.SetOwner(heldOwner())
			ctx := system()
			write(t, ctx, own, "/a/one.txt", "1", drive.Condition{})
			sees(t, own, "/a/one.txt")
			write(t, ctx, other, "/a/two.txt", "2", drive.Condition{})
			if sees(t, own, "/a/two.txt") {
				t.Fatal("set up: the folder is not trusted")
			}
			ans.arm(tc.err)
			_, werr := own.Write(ctx, "/b/x.txt", stringsReader("x"), drive.Condition{}, drive.WriteOptions{Parents: true})
			if ans.hit == "" {
				t.Fatalf("the store's answer was never asked for (the write: %v)", werr)
			}
			t.Logf("the store answered %q to the write of %s; the drive's write: %v", tc.name, ans.hit, werr)
			if got := !sees(t, own, "/a/two.txt"); got != tc.trust {
				t.Fatalf("after the store answered %s to a write: /a trusted %v, want %v", tc.name, got, tc.trust)
			}
		})
	}
}

// panicking is a store whose puts panic.
type panicking struct{ objstore.Store }

func (p *panicking) Put(context.Context, string, io.Reader, map[string]string, string) (*objstore.Object, error) {
	panic("the store's put panicked (test)")
}

func (p *panicking) PutParts(context.Context, string, []objstore.Part, map[string]string, string) (*objstore.Object, error) {
	panic("the store's put of parts panicked (test)")
}

// TestDropOnWriteDropsWhenTheStorePanics (the third reading, finding 4): a
// drive with no Owner mode keeps a folder; a write of that folder's key
// whose store call panics (recovered above) still drops it, as the
// deferred drop always did.
func TestDropOnWriteDropsWhenTheStorePanics(t *testing.T) {
	d := newDriveWith(t, miniotest.Store(t), icbfs.Settings{Name: "panic", Size: 1 << 30, RootMode: 0o777}, Config{})
	ctx := system()
	write(t, ctx, d, "/a/one.txt", "1", drive.Condition{})
	sees(t, d, "/a/one.txt")
	if _, ok := d.dirs.get(d.rootKey); !ok {
		t.Fatal("set up: the root is not kept")
	}
	s := &dropOnWrite{Store: &panicking{Store: miniotest.Store(t)}, dirs: d.dirs}
	for _, put := range []func(){
		func() { _, _ = s.Put(ctx, d.rootKey, stringsReader("x"), nil, "") },
		func() { _, _ = s.PutParts(ctx, d.rootKey, nil, nil, "") },
	} {
		sees(t, d, "/a/one.txt") // the root kept again
		if _, ok := d.dirs.get(d.rootKey); !ok {
			t.Fatal("set up: the root is not kept")
		}
		func() {
			defer func() { _ = recover() }()
			put()
		}()
		if _, ok := d.dirs.get(d.rootKey); ok {
			t.Fatal("a write whose store call panicked left the folder kept")
		}
	}
}
