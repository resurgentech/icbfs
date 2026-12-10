package icbfsdrive

import (
	"context"
	"errors"

	"github.com/resurgentech/icbfs/internal/metacopy"
)

// CopyConfig is where and how the drive keeps the local copy of its
// filesystem's metadata (T106-1, interloc's docs/STATES.md section 16).
type CopyConfig struct {
	// Dir is the place on this machine's disk: one file a filesystem in
	// it. "" is Off (MC-1).
	Dir string
	// Store names the store in the file's stamp (MC-3): its endpoint and
	// bucket or container, as the program names it.
	Store string
	// BodyLimit is the largest body kept (MC-18); 0 is 1 MiB.
	BodyLimit int64
	// CacheKiB is the database's page cache (MC-40); 0 is 2 MiB.
	CacheKiB int
	// Notify is told, once each, that the copy was refused to this
	// process (MC-6), turned itself off (MC-8) or could not keep a row
	// (MC-9).
	Notify func(msg string)
}

// CopyMode is what a call wants of the copy (section 16, "The three
// modes"). A call that names none checks with the store.
type CopyMode = metacopy.Mode

const (
	// CopyAlwaysCheck checks whatever the mark: the default.
	CopyAlwaysCheck = metacopy.AlwaysCheck
	// CopyIfConfirmed answers from the copy when the object is
	// Confirmed, and checks it first otherwise.
	CopyIfConfirmed = metacopy.IfConfirmed
	// CopyWhatYouHold answers from the copy whatever the mark and never
	// asks the store; an object not held is ErrCopyNotHeld.
	CopyWhatYouHold = metacopy.WhatYouHold
)

// ErrCopyNotHeld is a "what you hold" read of something the copy doesn't
// hold: "could not tell", never "not there" (MC-14).
var ErrCopyNotHeld = metacopy.ErrNotHeld

// WithCopyMode is ctx whose reads want m of the copy.
func WithCopyMode(ctx context.Context, m CopyMode) context.Context {
	return metacopy.WithMode(ctx, m)
}

// openCopy opens the copy the config names for the filesystem whose root
// key is rootKey (its id and name). Off is nil; a file another process
// holds is nil too (MC-6, the program told by Notify).
func openCopy(cfg CopyConfig, rootKey string) (*metacopy.Copy, error) {
	if cfg.Dir == "" {
		return nil, nil
	}
	c, err := metacopy.Open(cfg.Dir, metacopy.Stamp{Store: cfg.Store, Filesystem: rootKey},
		metacopy.Options{BodyLimit: cfg.BodyLimit, CacheKiB: cfg.CacheKiB, Notify: cfg.Notify})
	if errors.Is(err, metacopy.ErrRefused) {
		return nil, nil // told by Open (MC-6)
	}
	if err != nil {
		// Never an error to the opener (MC-3, MC-5): it works as Off,
		// told once.
		if cfg.Notify != nil {
			cfg.Notify("the local copy in " + cfg.Dir + " could not be opened, working without it: " + err.Error())
		}
		return nil, nil
	}
	watchWrongMarks(c) // T106-1d, MC-38
	return c, nil
}

func (d *Drive) closeCopy() {
	if d.copy != nil {
		unwatchWrongMarks(d.copy, d) // T106-1d, MC-38
		d.copy.Close()
		d.copy = nil
	}
}

// RemoveCopy deletes the copy's file: the program's call after it removed
// the filesystem from the store (MC-7). The drive works as Off after it.
func (d *Drive) RemoveCopy() error {
	if d.copy == nil {
		return nil
	}
	c := d.copy
	d.copy = nil
	unwatchWrongMarks(c, d) // T106-1d, MC-38
	return c.Remove()
}
