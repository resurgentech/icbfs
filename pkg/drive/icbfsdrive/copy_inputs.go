package icbfsdrive

import (
	"context"
	"errors"

	"github.com/resurgentech/icbfs/internal/block"
	"github.com/resurgentech/icbfs/internal/icbfs"
	"github.com/resurgentech/icbfs/internal/metacopy"
)

// ErrCopyNotBuilt is a call of the local copy's surface not built yet
// (T106-1c, T106-1d, T106-5a fill it in).
var ErrCopyNotBuilt = errors.New("icbfsdrive: the local copy's call is not built yet")

// ErrCopyTrustAfterForget is TrustHeld after ForgetAll in this open: the
// rows the last run left are not trusted over the program's own forget
// (MC-30, MC-31).
var ErrCopyTrustAfterForget = metacopy.ErrTrustAfterForget

// The program's inputs to the local copy (T106-1c, rows MC-26 to MC-32,
// interloc's docs/STATES.md section 16). Each marks rows Not confirmed
// through metacopy.Copy.MarkNotConfirmed (which moves each key's
// sequence number, so a read under way can't confirm it, MC-32) or moves
// the term (metacopy.Copy.MoveTerm). A path is resolved through the
// blocks the copy holds, with no store request. With the copy Off each
// is a no-op answering nil.

// ErrCopyDiskFull is every operation's answer once a write to the local
// copy failed because its disk is full: the operation that needed the
// write and every one after it in this open, with no request to the store.
// The way back is space freed and the program started again.
var ErrCopyDiskFull = metacopy.ErrDiskFull

// CopyDiskFull reports whether the local copy refuses every operation
// (ErrCopyDiskFull). An open that refused is never a clean one: the
// program must not record it as one.
func (d *Drive) CopyDiskFull() bool {
	return d.copy != nil && d.copy.DiskFull()
}

// heldCopy is the drive's copy, nil when Off, refused or turned off.
func (d *Drive) heldCopy() *metacopy.Copy {
	if d.copy == nil || d.copy.Off() {
		return nil
	}
	return d.copy
}

// heldBlock is key's block as the copy holds it.
func heldBlock(c *metacopy.Copy, key string) (*block.Block, bool) {
	r, ok := c.Get(key)
	if !ok || r.Gone || !r.HasBody {
		return nil, false
	}
	b, err := block.Decode(r.Body)
	if err != nil {
		return nil, false
	}
	return b, true
}

// heldBlocks calls fn for each block of the folder at dirKey the copy
// holds: its root block, and the lower blocks and right siblings found
// through the held blocks' links. It returns every key it reached, held
// or not (a link the copy holds names a block of the folder).
func heldBlocks(c *metacopy.Copy, dirKey string, fn func(*block.Block)) []string {
	keys := []string{dirKey}
	seen := map[string]bool{dirKey: true}
	var visit func(string)
	visit = func(k string) {
		b, ok := heldBlock(c, k)
		if !ok {
			return
		}
		if fn != nil {
			fn(b)
		}
		next := make([]string, 0, len(b.Children)+1)
		for _, ch := range b.Children {
			next = append(next, ch.UUID)
		}
		if b.Right != "" {
			next = append(next, b.Right)
		}
		for _, n := range next {
			if n != "" && !seen[n] {
				seen[n] = true
				keys = append(keys, n)
				visit(n)
			}
		}
	}
	visit(dirKey)
	return keys
}

// folderKeys are a folder's rows to forget (MC-28): its root block,
// every lower block the copy holds for it, and its .metadata. Not the
// folders or files under it.
func folderKeys(c *metacopy.Copy, dirKey string) []string {
	return append(heldBlocks(c, dirKey, nil), dirKey+".metadata")
}

// fileKeys are a file's rows to forget (MC-26): its .metadata, its
// content's facts (the item key) and its dates record.
func fileKeys(key string) []string {
	return []string{key + ".metadata", key, key + ".version"}
}

// heldEntry is name in the folder at dirKey as the copy holds it.
func (d *Drive) heldEntry(c *metacopy.Copy, dirKey, name string) (block.Entry, bool) {
	var found block.Entry
	var ok bool
	heldBlocks(c, dirKey, func(b *block.Block) {
		if ok {
			return
		}
		for _, e := range b.Entries {
			if e.Name == name || d.windows && block.CompareFold(e.Name, name) == 0 {
				found, ok = e, true
				return
			}
		}
	})
	return found, ok
}

// resolveHeld walks p (drive-relative) through the blocks the copy holds.
// dir is the folder the last step looked in: p's parent when the whole
// path is held (whole), else the deepest folder held (MC-29). For the
// drive's root, dir and e are the root.
func (d *Drive) resolveHeld(c *metacopy.Copy, p string) (dir string, e block.Entry, whole bool) {
	dir = d.rootKey
	parts := splitPath(cleanPath(p))
	if len(parts) == 0 {
		return dir, block.Entry{UUID: d.rootKey, Type: icbfs.TypeDir}, true
	}
	for i, part := range parts {
		ent, ok := d.heldEntry(c, dir, part)
		if !ok {
			return dir, block.Entry{}, false
		}
		if i == len(parts)-1 {
			return dir, ent, true
		}
		if ent.Type != icbfs.TypeDir {
			return dir, block.Entry{}, false
		}
		dir = ent.UUID
	}
	return dir, block.Entry{}, false
}

// ForgetPath leaves Not confirmed what the copy holds at path: a file's
// .metadata, content facts, dates record and its folder (MC-26); a
// folder's root block, its lower blocks the copy holds and its .metadata
// (MC-28); the deepest folder held when the copy holds only part of the
// path (MC-29). No store request.
func (d *Drive) ForgetPath(ctx context.Context, path string) error {
	if d.CopyDiskFull() {
		return ErrCopyDiskFull
	}
	c := d.heldCopy()
	if c == nil {
		return nil
	}
	dir, e, whole := d.resolveHeld(c, path)
	switch {
	case !whole:
		c.MarkNotConfirmed(folderKeys(c, dir)...)
	case e.Type == icbfs.TypeDir:
		c.MarkNotConfirmed(folderKeys(c, e.UUID)...)
	default:
		c.MarkNotConfirmed(append(fileKeys(e.UUID), folderKeys(c, dir)...)...)
	}
	return nil
}

// ForgetMove is "forget this path" for a rename or a move (from, to):
// the two parent folders and the moved item's own .metadata, nothing
// under a moved folder (MC-27). The item is found at to, else at from;
// a parent the copy doesn't hold whole is its deepest folder held
// (MC-29). No store request.
func (d *Drive) ForgetMove(ctx context.Context, from, to string) error {
	if d.CopyDiskFull() {
		return ErrCopyDiskFull
	}
	c := d.heldCopy()
	if c == nil {
		return nil
	}
	fromDir, fromE, fromWhole := d.resolveHeld(c, from)
	toDir, toE, toWhole := d.resolveHeld(c, to)
	keys := append(folderKeys(c, fromDir), folderKeys(c, toDir)...)
	switch {
	case toWhole && toE.UUID != d.rootKey:
		keys = append(keys, toE.UUID+".metadata")
	case fromWhole && fromE.UUID != d.rootKey:
		keys = append(keys, fromE.UUID+".metadata")
	}
	c.MarkNotConfirmed(keys...)
	return nil
}

// ForgetRecord leaves Not confirmed the one record beside the tree named
// name (an app record, <fsid>-app-<name>) (MC-30). A name no app object
// call would take is refused.
func (d *Drive) ForgetRecord(ctx context.Context, name string) error {
	if d.CopyDiskFull() {
		return ErrCopyDiskFull
	}
	key, err := d.fs.AppObjectKey(name)
	if err != nil {
		return mapErr(err)
	}
	if c := d.heldCopy(); c != nil {
		c.MarkNotConfirmed(key)
	}
	return nil
}

// ForgetAll moves the copy's term: no row is Confirmed after it, in one
// write (MC-30).
func (d *Drive) ForgetAll(ctx context.Context) error {
	if d.CopyDiskFull() {
		return ErrCopyDiskFull
	}
	c := d.heldCopy()
	if c == nil {
		return nil
	}
	return c.MoveTerm()
}

// TrustHeld counts as Confirmed again the rows the last run left
// Confirmed that nothing in this open has touched (MC-31). Only the
// program can know the last run ended clean and nothing else has written
// since. After ForgetAll in this open it is ErrCopyTrustAfterForget.
func (d *Drive) TrustHeld(ctx context.Context) error {
	if d.CopyDiskFull() {
		return ErrCopyDiskFull
	}
	c := d.heldCopy()
	if c == nil {
		return nil
	}
	return c.TrustHeld()
}
