package icbfsdrive

import (
	"context"

	"github.com/resurgentech/icbfs/internal/metacopy"
)

// Bulk confirmation of one filesystem (T106-5a, rows MC-33 to MC-37,
// interloc's docs/STATES.md section 16): a plain listing of the
// filesystem's keys with their tags (objstore.Object.ETag, empty when
// the store's listing gives none: refused, MC-37), a thousand to a
// request; each page's rows compared and marked in one transaction
// before the next page; a forget or a write under way wins over the
// listing for its object (MC-34); a cut keeps the pages done (MC-35); a
// second call for the same filesystem waits for the first and takes its
// result (MC-36). The work is metacopy.Copy.ConfirmListed.

// BulkConfirmResult is what one bulk confirmation did.
type BulkConfirmResult struct {
	Listed, Confirmed, NotConfirmed int64
	Requests                        int64
}

// ErrBulkNoTags is a bulk confirmation of a store whose listing gives no
// tag (MC-37): refused, nothing marked.
var ErrBulkNoTags = metacopy.ErrNoTags

// ConfirmAll confirms the filesystem's copy in bulk (MC-33): the store's
// plain listing of the filesystem's prefix, one request for each
// thousand objects. With no copy (Off, refused, or turned itself off) it
// is ErrCopyNotHeld and sends nothing.
func (d *Drive) ConfirmAll(ctx context.Context) (BulkConfirmResult, error) {
	if d.CopyDiskFull() {
		return BulkConfirmResult{}, ErrCopyDiskFull
	}
	if d.copy == nil || d.copy.Off() {
		return BulkConfirmResult{}, ErrCopyNotHeld
	}
	r, err := d.copy.ConfirmListed(ctx, d.cfg.Store, d.fs.Prefix())
	return BulkConfirmResult(r), err
}
