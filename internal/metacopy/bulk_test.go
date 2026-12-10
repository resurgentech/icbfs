package metacopy

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"

	"github.com/resurgentech/icbfs/internal/objstore"
)

// listStore is the test's store with a counted, page-at-a-time listing:
// each page is one listing request of the store (S3's ListObjectsV2 of a
// thousand), and the test can act between a page's answer and its
// comparison, fail a page, or blank tags.
type listStore struct {
	*testStore
	pages  int
	during func(page int) // after page's answer, before the copy sees it
	failAt int            // 1-based page to fail instead of answering; 0 none
	noTags bool           // the listing gives no tag at all
	blank  string         // this one key is listed with no tag
}

func (l *listStore) ListPages(ctx context.Context, prefix string, fn func([]objstore.Object) error) error {
	return l.testStore.Store.(objstore.PageLister).ListPages(ctx, prefix, func(page []objstore.Object) error {
		l.pages++
		if l.failAt == l.pages {
			return errCut
		}
		if l.during != nil {
			l.during(l.pages)
		}
		for i := range page {
			if l.noTags || page[i].Key == l.blank {
				page[i].ETag = ""
			}
		}
		return fn(page)
	})
}

func stringsReader(s string) *strings.Reader { return strings.NewReader(s) }

// heldNotConfirmed reads each key through s (kept), then moves the term
// so every row is held and Not confirmed, as after a restart (MC-4).
func heldNotConfirmed(t *testing.T, c *Copy, s *Store, keys ...string) {
	t.Helper()
	for _, k := range keys {
		if _, err := read(t, s, check, k); err != nil {
			t.Fatal(err)
		}
	}
	if err := c.MoveTerm(); err != nil {
		t.Fatal(err)
	}
}

func wantMark(t *testing.T, c *Copy, key string, held, confirmed bool) {
	t.Helper()
	r, ok := c.Get(key)
	if ok != held || (ok && r.Confirmed != confirmed) {
		t.Fatalf("%s: held %v confirmed %v, want held %v confirmed %v", key, ok, r.Confirmed, held, confirmed)
	}
}

func TestMC33_BulkConfirmByListing(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	l := &listStore{testStore: m}
	for _, k := range []string{"fs1-a.metadata", "fs1-b.metadata", "fs1-c.metadata", "fs1-d.metadata", "fs2-x.metadata"} {
		m.set(k, []byte("v1 "+k))
	}
	// A thousand more of the filesystem's objects: the listing is two pages.
	var wg sync.WaitGroup
	sem := make(chan struct{}, 16)
	for i := 0; i < 1000; i++ {
		wg.Add(1)
		sem <- struct{}{}
		go func(i int) {
			defer wg.Done()
			m.set(fmt.Sprintf("fs1-f%04d", i), []byte("x"))
			<-sem
		}(i)
	}
	wg.Wait()
	heldNotConfirmed(t, c, s, "fs1-a.metadata", "fs1-b.metadata", "fs1-c.metadata", "fs2-x.metadata")
	m.set("fs1-b.metadata", []byte("v2, another writer"))        // differs
	if err := m.Store.Delete(bg, "fs1-c.metadata"); err != nil { // not listed
		t.Fatal(err)
	}
	m.take()
	res, err := c.ConfirmListed(bg, l, "fs1-")
	if err != nil {
		t.Fatal(err)
	}
	wantMark(t, c, "fs1-a.metadata", true, true)   // agrees
	wantMark(t, c, "fs1-b.metadata", true, false)  // differs
	wantMark(t, c, "fs1-c.metadata", true, false)  // not listed
	wantMark(t, c, "fs1-d.metadata", false, false) // listed, not held: left alone
	wantMark(t, c, "fs2-x.metadata", true, false)  // another filesystem's: untouched
	if res.Listed != 1003 || res.Confirmed != 1 || res.NotConfirmed != 2 {
		t.Fatalf("result %+v", res)
	}
	// Budget: one request for each thousand objects (1003 objects: two).
	if l.pages != 2 || res.Requests != 2 {
		t.Fatalf("%d listing requests (result says %d), want 2", l.pages, res.Requests)
	}
	wantReqs(t, m, 0, "bulk confirmation's other requests")
}

func TestMC34_ForgetOrWriteWinsOverListing(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	l := &listStore{testStore: m}
	m.set("fs1-a.metadata", []byte("v1"))
	m.set("fs1-b.metadata", []byte("v1"))
	heldNotConfirmed(t, c, s, "fs1-a.metadata", "fs1-b.metadata")
	var newTag string
	l.during = func(int) {
		// While the page is on its way: a write of a, a forget of b.
		o, err := s.Put(bg, "fs1-a.metadata", stringsReader("v2"), nil, "")
		if err != nil {
			t.Error(err)
			return
		}
		newTag = o.ETag
		c.MarkNotConfirmed("fs1-b.metadata")
	}
	if _, err := c.ConfirmListed(bg, l, "fs1-"); err != nil {
		t.Fatal(err)
	}
	r, _ := c.Get("fs1-a.metadata")
	if !r.Confirmed || r.ETag != newTag {
		t.Fatalf("a: %+v, want the write's row (tag %s) Confirmed", r, newTag)
	}
	wantMark(t, c, "fs1-b.metadata", true, false)
}

func TestMC35_CutKeepsPagesDone(t *testing.T) {
	old := objstore.HistoryPageSize
	objstore.HistoryPageSize = 2
	t.Cleanup(func() { objstore.HistoryPageSize = old })
	c, s, m := openCopy(t, t.TempDir())
	keys := []string{"fs1-k0.metadata", "fs1-k1.metadata", "fs1-k2.metadata", "fs1-k3.metadata", "fs1-k4.metadata"}
	for _, k := range keys {
		m.set(k, []byte(k))
	}
	heldNotConfirmed(t, c, s, keys...)
	l := &listStore{testStore: m, failAt: 2}
	_, err := c.ConfirmListed(bg, l, "fs1-")
	if !errors.Is(err, errCut) {
		t.Fatalf("err %v, want the page's error", err)
	}
	wantMark(t, c, keys[0], true, true)
	wantMark(t, c, keys[1], true, true)
	for _, k := range keys[2:] {
		wantMark(t, c, k, true, false)
	}
	if l.pages != 2 {
		t.Fatalf("%d pages asked, want 2: nothing starts again", l.pages)
	}
	// A cut by the caller's context: this page not compared.
	ctx, cancel := context.WithCancel(bg)
	l2 := &listStore{testStore: m, during: func(int) { cancel() }}
	if err := c.MoveTerm(); err != nil {
		t.Fatal(err)
	}
	if _, err := c.ConfirmListed(ctx, l2, "fs1-"); !errors.Is(err, context.Canceled) {
		t.Fatalf("err %v, want canceled", err)
	}
	for _, k := range keys {
		wantMark(t, c, k, true, false)
	}
}

func TestMC36_SecondCallTakesFirstsResult(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("v1"))
	heldNotConfirmed(t, c, s, "fs1-a.metadata")
	joined := make(chan struct{})
	bulkJoined = func() { close(joined) }
	t.Cleanup(func() { bulkJoined = nil })
	l := &listStore{testStore: m}
	type out struct {
		r   BulkResult
		err error
	}
	second := make(chan out, 1)
	l.during = func(int) {
		go func() {
			r, err := c.ConfirmListed(bg, l, "fs1-")
			second <- out{r, err}
		}()
		<-joined // the second call waits on this one
	}
	r1, err := c.ConfirmListed(bg, l, "fs1-")
	if err != nil {
		t.Fatal(err)
	}
	o := <-second
	if o.err != nil || o.r != r1 {
		t.Fatalf("second %+v %v, want the first's %+v", o.r, o.err, r1)
	}
	if l.pages != 1 {
		t.Fatalf("%d listings, want one", l.pages)
	}
	wantMark(t, c, "fs1-a.metadata", true, true)
}

func TestMC37_NoTagsRefused(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	m.set("fs1-a.metadata", []byte("v1"))
	m.set("fs1-b.metadata", []byte("v1"))
	heldNotConfirmed(t, c, s, "fs1-a.metadata", "fs1-b.metadata")
	gone := "fs1-z.metadata"
	m.set(gone, []byte("v1"))
	heldNotConfirmed(t, c, s, gone)
	m.Store.Delete(bg, gone) // held, not listed: would be marked if not refused
	_, err := c.ConfirmListed(bg, &listStore{testStore: m, noTags: true}, "fs1-")
	if !errors.Is(err, ErrNoTags) {
		t.Fatalf("err %v, want ErrNoTags", err)
	}
	wantMark(t, c, "fs1-a.metadata", true, false)
	// Nothing marked: every row keeps the term it had (none was set to 0
	// for the gone key, none to the term now).
	var n int
	now, _ := c.Terms()
	c.db.QueryRow(`SELECT count(*) FROM rows WHERE term = 0 OR term = ?`, now).Scan(&n)
	if n != 0 {
		t.Fatalf("%d rows marked by a refused confirmation", n)
	}
	// One entry without a tag (an Azure entry without Properties) is Not
	// confirmed for that object only.
	res, err := c.ConfirmListed(bg, &listStore{testStore: m, blank: "fs1-b.metadata"}, "fs1-")
	if err != nil {
		t.Fatal(err)
	}
	wantMark(t, c, "fs1-a.metadata", true, true)
	wantMark(t, c, "fs1-b.metadata", true, false)
	if res.Confirmed != 1 || res.NotConfirmed != 2 {
		t.Fatalf("result %+v", res)
	}
}
