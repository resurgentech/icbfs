package metacopy

import (
	"context"
	"errors"
	"sync"
	"time"

	"github.com/resurgentech/icbfs/internal/objstore"
)

// Bulk confirmation (T106-5a, rows MC-33 to MC-37): a plain listing of a
// filesystem's keys with their tags, a page (a thousand) to a request,
// each page compared with the rows it covers and marked in one
// transaction before the next page is asked for.

// ErrNoTags is a bulk confirmation of a store whose listing gives no tag
// (MC-37): refused, nothing marked.
var ErrNoTags = errors.New("metacopy: the store's listing gives no tags: bulk confirmation refused")

// BulkResult is what one bulk confirmation did: the keys listed, the
// held rows it marked Confirmed and Not confirmed, and the listing
// requests it sent.
type BulkResult struct {
	Listed, Confirmed, NotConfirmed int64
	Requests                        int64
}

type bulkRun struct {
	done chan struct{}
	res  BulkResult
	err  error
}

var (
	bulkMu   sync.Mutex
	bulkRuns = map[bulkID]*bulkRun{}
)

// bulkJoined, in tests, is told that a call joined a run under way (MC-36).
var bulkJoined func()

type bulkID struct {
	c      *Copy
	prefix string
}

// ConfirmListed confirms in bulk every row the copy holds under prefix
// against s's plain listing of prefix (MC-33). A second call for the
// same copy and prefix while one runs waits for it and takes its result
// (MC-36); a caller whose ctx ends while waiting answers ctx's error and
// leaves the first run alone.
func (c *Copy) ConfirmListed(ctx context.Context, s objstore.Store, prefix string) (BulkResult, error) {
	id := bulkID{c, prefix}
	bulkMu.Lock()
	if r := bulkRuns[id]; r != nil {
		bulkMu.Unlock()
		if bulkJoined != nil {
			bulkJoined()
		}
		select {
		case <-r.done:
			return r.res, r.err
		case <-ctx.Done():
			return BulkResult{}, ctx.Err()
		}
	}
	r := &bulkRun{done: make(chan struct{})}
	bulkRuns[id] = r
	bulkMu.Unlock()
	defer func() {
		bulkMu.Lock()
		delete(bulkRuns, id)
		bulkMu.Unlock()
		close(r.done)
	}()
	r.res, r.err = c.confirmListed(ctx, s, prefix)
	return r.res, r.err
}

// seqSnap is every sequence number as it stood before a page's request:
// a key whose number moved since was forgotten or written while the page
// was on its way, and that wins over the page (MC-34).
type seqSnap struct {
	seq map[string]uint64
	all uint64
}

// beginBulk has every key's sequence number held until the pass is over
// (MC-34, MC-40).
func (c *Copy) beginBulk() struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bulk++
	return struct{}{}
}

func (c *Copy) endBulk(struct{}) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.bulk--
	for k := range c.seq {
		c.settle(k)
	}
}

func (c *Copy) snapSeq() seqSnap {
	c.mu.Lock()
	defer c.mu.Unlock()
	m := make(map[string]uint64, len(c.seq))
	for k, v := range c.seq {
		m[k] = v
	}
	return seqSnap{m, c.seqAll}
}

func (s seqSnap) of(key string) uint64 { return s.seq[key] + s.all<<32 }

// agrees says a held row and a listed entry are the same version: the
// same tag (never an empty one), size and time to the second.
func agrees(r Row, o objstore.Object) bool {
	return !r.Gone && o.ETag != "" && r.ETag == o.ETag && r.Size == o.Size &&
		!r.LastModified.IsZero() &&
		r.LastModified.Truncate(time.Second).Equal(o.LastModified.Truncate(time.Second))
}

func (c *Copy) confirmListed(ctx context.Context, s objstore.Store, prefix string) (BulkResult, error) {
	var res BulkResult
	if c.DiskFull() {
		return res, ErrDiskFull
	}
	if c.Off() {
		return res, ErrNotHeld
	}
	defer c.endBulk(c.beginBulk())
	snap := c.snapSeq()
	lower, first := prefix, true // rows from lower (inclusive on the first page) are this page's
	pages := 0
	err := objstore.ListEach(ctx, s, prefix, func(page []objstore.Object) error {
		pages++
		res.Requests += int64(max(1, (len(page)+int(objstore.HistoryPageSize)-1)/int(objstore.HistoryPageSize)))
		if err := ctx.Err(); err != nil {
			return err // MC-35: this page is not compared
		}
		if first && len(page) > 0 {
			tagged := false
			for _, o := range page {
				if o.ETag != "" {
					tagged = true
					break
				}
			}
			if !tagged {
				return ErrNoTags // MC-37
			}
		}
		upper := lower
		listed := make(map[string]objstore.Object, len(page))
		for _, o := range page {
			listed[o.Key] = o
			if o.Key > upper {
				upper = o.Key
			}
		}
		res.Listed += int64(len(page))
		if err := c.markPage(&res, snap, prefix, lower, upper, first, listed); err != nil {
			return err
		}
		lower, first = upper, false
		snap = c.snapSeq() // before the next page's request
		return nil
	})
	if pages == 0 {
		res.Requests = 1
	}
	if err != nil {
		return res, err
	}
	// The rows after the last listed key: held, not listed.
	if err := c.markPage(&res, snap, prefix, lower, "", first, nil); err != nil {
		return res, err
	}
	return res, nil
}

// markPage compares, in one transaction, the rows held under prefix in
// (lower, upper] ([lower, upper] when first; no upper bound when upper is
// "") with the page's entries: agreeing rows Confirmed, the others Not
// confirmed; a listed key not held is left alone (MC-33). A row whose
// sequence number moved since snap is left as the forget or the write
// left it (MC-34).
func (c *Copy) markPage(res *BulkResult, snap seqSnap, prefix, lower, upper string, first bool, listed map[string]objstore.Object) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.full {
		return ErrDiskFull
	}
	if c.off || c.db == nil {
		return ErrNotHeld
	}
	q := `SELECT key FROM rows WHERE substr(key, 1, ?) = ? AND key `
	if first {
		q += `>= ?`
	} else {
		q += `> ?`
	}
	args := []any{len(prefix), prefix, lower}
	if upper != "" {
		q += ` AND key <= ?`
		args = append(args, upper)
	}
	rows, err := c.db.Query(q, args...)
	if err != nil {
		c.fail(err)
		return c.errOr(err)
	}
	var keys []string
	for rows.Next() {
		var k string
		if err := rows.Scan(&k); err != nil {
			rows.Close()
			c.fail(err)
			return c.errOr(err)
		}
		keys = append(keys, k)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		c.fail(err)
		return c.errOr(err)
	}
	if _, err := c.db.Exec(`BEGIN`); err != nil {
		c.fail(err)
		return c.errOr(err)
	}
	for _, k := range keys {
		if c.seqOf(k) != snap.of(k) || c.inFlight[k] != 0 {
			continue // MC-34: the forget or the write wins
		}
		r, ok := c.get(k)
		if !ok {
			continue
		}
		o, isListed := listed[k]
		if isListed && agrees(r, o) {
			c.put(r, true)
			res.Confirmed++
			continue
		}
		if err := c.lowerRow(k); err != nil {
			c.failLowering(err)
			c.db.Exec(`ROLLBACK`)
			return c.errOr(err)
		}
		res.NotConfirmed++
	}
	if c.full {
		c.db.Exec(`ROLLBACK`)
		return ErrDiskFull
	}
	if c.off {
		c.db.Exec(`ROLLBACK`)
		return ErrNotHeld
	}
	if c.failCommit != nil {
		if err := c.failCommit(); err != nil {
			c.fail(err)
			c.db.Exec(`ROLLBACK`)
			return c.errOr(err)
		}
	}
	if _, err := c.db.Exec(`COMMIT`); err != nil {
		// A full disk shows at the commit: the page's marks are not saved.
		c.fail(err)
		c.db.Exec(`ROLLBACK`)
		return c.errOr(err)
	}
	return nil
}
