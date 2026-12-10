package icbfsdrive

import "context"

// Bulk confirmation of one filesystem (T106-5a, rows MC-33 to MC-37,
// interloc's docs/STATES.md section 16): a plain listing of the
// filesystem's keys with their tags (objstore.Object.ETag, empty when
// the store's listing gives none: refused, MC-37), a thousand to a
// request; each page's rows compared and marked in one transaction
// before the next page; a forget or a write under way wins over the
// listing for its object (compare metacopy.Copy.Seq before and after,
// MC-34); a cut keeps the pages done (MC-35); a second call for the same
// filesystem waits for the first and takes its result (MC-36).

// BulkConfirmResult is what one bulk confirmation did.
type BulkConfirmResult struct {
	Listed, Confirmed, NotConfirmed int64
	Requests                        int64
}

// ConfirmAll confirms the filesystem's copy in bulk (MC-33). Until
// built, ErrCopyNotBuilt.
func (d *Drive) ConfirmAll(ctx context.Context) (BulkConfirmResult, error) {
	return BulkConfirmResult{}, ErrCopyNotBuilt
}
