package icbfsdrive

import (
	"context"
	"errors"
)

// ErrCopyNotBuilt is a call of the local copy's surface not built yet
// (T106-1c, T106-1d, T106-5a fill it in).
var ErrCopyNotBuilt = errors.New("icbfsdrive: the local copy's call is not built yet")

// The program's inputs to the local copy (T106-1c, rows MC-26 to MC-32,
// interloc's docs/STATES.md section 16). Each marks rows Not confirmed
// through metacopy.Copy.MarkNotConfirmed (which moves each key's
// sequence number, MC-32) or moves the term (metacopy.Copy.MoveTerm);
// a path is resolved through the copy as held, with no store request
// (a read under CopyWhatYouHold). With the copy Off each is a no-op
// answering nil; until built each answers ErrCopyNotBuilt.

// ForgetPath leaves Not confirmed what the copy holds at path: a file's
// .metadata, content facts, dates record and its folder (MC-26); a
// folder's root block, its lower blocks the copy holds and its .metadata
// (MC-28); the deepest folder held when the copy holds only part of the
// path (MC-29).
func (d *Drive) ForgetPath(ctx context.Context, path string) error {
	return ErrCopyNotBuilt
}

// ForgetMove is "forget this path" for a rename or a move (from, to):
// the two parent folders and the moved item's own .metadata, nothing
// under a moved folder (MC-27).
func (d *Drive) ForgetMove(ctx context.Context, from, to string) error {
	return ErrCopyNotBuilt
}

// ForgetRecord leaves Not confirmed the one record beside the tree named
// name (an app record, <fsid>-app-<name>) (MC-30).
func (d *Drive) ForgetRecord(ctx context.Context, name string) error {
	return ErrCopyNotBuilt
}

// ForgetAll moves the copy's term: no row is Confirmed after it, in one
// write (MC-30).
func (d *Drive) ForgetAll(ctx context.Context) error {
	return ErrCopyNotBuilt
}

// TrustHeld counts as Confirmed again the rows the last run left
// Confirmed (those at metacopy.Copy.Terms' previous term), only while
// nothing has been counted Confirmed since the open (MC-31). Only the
// program can know the last run ended clean.
func (d *Drive) TrustHeld(ctx context.Context) error {
	return ErrCopyNotBuilt
}
