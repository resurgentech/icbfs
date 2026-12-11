package metacopy

import (
	"context"
	"errors"

	"github.com/resurgentech/icbfs/internal/objstore"
)

// ListPages, ListPagesAfter and AbortCopy pass the store's through
// (objstore.PageLister, objstore.AfterLister, objstore.CopyAborter), as
// the drive's other wrappers of the store do: a listing reads no object's
// present and is not the copy's (the bulk confirmation lists for itself),
// and an abort of a copy ends an upload, not an object's version.
// Without them a wrapped store lists a prefix whole and never aborts.
func (s *Store) doListPages(ctx context.Context, prefix string, fn func([]objstore.Object) error) error {
	return objstore.ListEach(ctx, s.Store, prefix, fn)
}

func (s *Store) doListPagesAfter(ctx context.Context, prefix, after string, fn func([]objstore.Object) error) error {
	return objstore.ListEachAfter(ctx, s.Store, prefix, after, fn)
}

func (s *Store) doAbortCopy(ctx context.Context, key, id string) error {
	return objstore.AbortCopy(ctx, s.Store, key, id)
}

var (
	_ objstore.PageLister  = (*Store)(nil)
	_ objstore.AfterLister = (*Store)(nil)
	_ objstore.CopyAborter = (*Store)(nil)
)

// ErrOtherStamp is an open in this process of a file another opener
// holds open for another stamp: the opener works as Off (MC-5, MC-3).
var ErrOtherStamp = errors.New("metacopy: the copy's file is open in this process for another stamp")

// sqliteFull is SQLite's "database or disk is full" (SQLITE_FULL), as
// modernc's driver reports it (MC-9).
func sqliteFull(err error) bool {
	var coded interface{ Code() int }
	return errors.As(err, &coded) && coded.Code()&0xff == 13
}
