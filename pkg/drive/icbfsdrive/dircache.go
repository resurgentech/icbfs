package icbfsdrive

import (
	"container/list"
	"context"
	"errors"
	"hash/maphash"
	"io"
	"sync"
	"sync/atomic"
	"time"

	"github.com/resurgentech/icbfs/internal/icbfs"
	"github.com/resurgentech/icbfs/internal/metacopy"
	"github.com/resurgentech/icbfs/internal/objstore"
	"github.com/resurgentech/icbfs/pkg/drive"
)

// DefaultDirCacheBytes is Config.DirCacheBytes's default: 4 MiB by
// icbfs.Attr.HeldSize, which measured at 0.6 of the heap a cached
// folder holds, so up to about 7 MiB of heap. T80-1 measured 4 to 11 KB
// of heap a cached folder (its block's entries, its .metadata, both
// objects' descriptions), so it holds the 600 to 1,000 folders a mount
// or a daemon last walked. A path's ancestors, read at every step of
// every resolve, are the most recently used and stay. A rebuild of a
// mirror's map, which reads each file's path from the root, holds that
// much at most, where with no bound in bytes it held every folder of
// the tree (6.2 MiB at 1,500 folders; 30 to 65 MB predicted at the
// full-size mirror's 4,694), against T80's 100 MB for a whole first
// pass.
const DefaultDirCacheBytes = 4 << 20

// dirCache remembers directories as a walk down a path last read them:
// their attributes, which hold the block and .metadata they came from.
// Config.TrustFor says how long one is used without asking; after that,
// or at once when it's 0, it's revalidated (icbfs Revalidate: two
// conditional reads, no bodies if nothing changed).
//
// It's bounded by bytes (maxBytes, by icbfs.Attr.HeldSize): past it,
// the least recently used go, but never the one just put, which a walk
// is about to use. A directory evicted is read again when it's next
// needed; what a caller holds of it stays usable (an Attr is a value).
//
// Every write through the drive's store drops what it wrote (dropOnWrite),
// so the drive sees its own changes at once, whatever TrustFor says. A
// read can't put back what a write it overlapped dropped: each write
// bumps a generation for its key's bucket, and a read caches its result
// only if its bucket's generation hasn't moved since it began.
type dirCache struct {
	trust    time.Duration
	maxBytes int64
	seed     maphash.Seed

	mu    sync.Mutex
	nodes map[string]*list.Element // of *cachedDir, most recently used at the front
	lru   list.List
	bytes int64
	gens  [64]uint64

	// owner is Owner mode's word (SetOwner; nil: off), and epoch moves at
	// each ForgetTrusted: a folder is trusted only at the term and epoch it
	// was checked at.
	owner atomic.Pointer[ownerBox]
	epoch atomic.Uint64
}

type ownerBox struct{ o Owner }

// Owner is a program's word that it holds its filesystem's writer's lease
// and sees every write to the filesystem (they are all its own): a Mirror
// daemon's of its mirror (Owner mode, T101-5a, docs/STATES.md section 10
// in interloc). Owned is the holding's term, and whether it is held now.
// The term moves at every event after which what was read before may no
// longer be trusted: the lease taken (again), renewed late, lost; sync
// stopped and started.
type Owner interface {
	Owned() (term uint64, held bool)
}

// SetOwner turns Owner mode on for the drive (o) or off (nil): while o
// says it is held, a folder of the present the drive checked against the
// store in the same term is used again without asking, for reads and for
// a change's walk alike. Only a filesystem's one writer may set it. The
// drive's own writes drop what they write (dropOnWrite), and a write whose
// outcome is not known drops all trust. A view of the past is never
// answered from it. Everything trusted before is dropped either way. A
// drive that never calls it behaves as before.
func (d *Drive) SetOwner(o Owner) {
	if o == nil {
		d.dirs.owner.Store(nil)
	} else {
		d.dirs.owner.Store(&ownerBox{o})
	}
	d.dirs.epoch.Add(1)
}

// ForgetTrusted has Owner mode trust nothing it checked before now: each
// folder is checked at its next use (a conditional read), then trusted
// again. For a mirror replaced under its daemon, and before a walk that
// is to see what the store holds.
func (d *Drive) ForgetTrusted() { d.dirs.epoch.Add(1) }

// ownership is Owner mode now: the term, the epoch, and whether trusting.
func (c *dirCache) ownership() (term, epoch uint64, owned bool) {
	b := c.owner.Load()
	if b == nil {
		return 0, 0, false
	}
	term, held := b.o.Owned()
	return term, c.epoch.Load(), held
}

// cachedDirSelf is a cachedDir's own bytes besides its Attr's
// HeldSize: its key, its list element and its map slot.
const cachedDirSelf = 160

type cachedDir struct {
	key     string
	attr    icbfs.Attr
	checked time.Time
	size    int64
	// unit and mark are the unit of work whose read checked it, and the
	// unit's mark then (drive.Unit; 0, 0 with none): that unit's reads use
	// it again unchecked while its mark stands (T101-3, docs/STATES.md
	// 9.3 in interloc).
	unit, mark uint64
	// owned: checked under Owner mode, in term at epoch (SetOwner).
	owned       bool
	term, epoch uint64
}

// newDirCache is a cache trusting what it read for trust, of at most
// maxBytes (0: DefaultDirCacheBytes).
func newDirCache(trust time.Duration, maxBytes int64) *dirCache {
	if maxBytes <= 0 {
		maxBytes = DefaultDirCacheBytes
	}
	return &dirCache{trust: trust, maxBytes: maxBytes, seed: maphash.MakeSeed(), nodes: map[string]*list.Element{}}
}

func (c *dirCache) bucket(key string) int {
	return int(maphash.String(c.seed, key) % uint64(len(c.gens)))
}

// gen is key's bucket's generation now, for a put after a read.
func (c *dirCache) gen(key string) uint64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.gens[c.bucket(key)]
}

// get is key's directory, if it's held, now the most recently used.
func (c *dirCache) get(key string) (cachedDir, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	el, ok := c.nodes[key]
	if !ok {
		return cachedDir{}, false
	}
	c.lru.MoveToFront(el)
	return *el.Value.(*cachedDir), true
}

// put keeps attr as key's, checked at checked, unless a write to its
// bucket happened since gen; then drops the least recently used others
// until the cache is within its bound.
func (c *dirCache) put(key string, attr icbfs.Attr, checked time.Time, gen uint64) {
	c.putChecked(key, attr, checked, gen, 0, 0, ownedAt{})
}

// ownedAt is the Owner mode term and epoch a folder was checked at.
type ownedAt struct {
	ok          bool
	term, epoch uint64
}

// putChecked is put, noting the unit of work whose read checked it and
// the unit's mark then (0, 0: none).
func (c *dirCache) putChecked(key string, attr icbfs.Attr, checked time.Time, gen, unit, mark uint64, own ownedAt) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.gens[c.bucket(key)] != gen {
		return
	}
	c.remove(key)
	d := &cachedDir{key: key, attr: attr, checked: checked, size: attr.HeldSize() + cachedDirSelf, unit: unit, mark: mark,
		owned: own.ok, term: own.term, epoch: own.epoch}
	c.nodes[key] = c.lru.PushFront(d)
	c.bytes += d.size
	for c.bytes > c.maxBytes && c.lru.Len() > 1 {
		c.remove(c.lru.Back().Value.(*cachedDir).key)
	}
}

// remove forgets key, if it's held. c.mu is held.
func (c *dirCache) remove(key string) {
	if el, ok := c.nodes[key]; ok {
		c.bytes -= el.Value.(*cachedDir).size
		c.lru.Remove(el)
		delete(c.nodes, key)
	}
}

// drop forgets key, and keeps a read that overlapped the write from
// putting it back.
func (c *dirCache) drop(key string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.gens[c.bucket(key)]++
	c.remove(key)
}

// stats is how many directories the cache holds, and their bytes as
// HeldSize estimates them.
func (c *dirCache) stats() (n int, bytes int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.nodes), c.bytes
}

func (c *dirCache) dropAll() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for i := range c.gens {
		c.gens[i]++
	}
	clear(c.nodes)
	c.lru.Init()
	c.bytes = 0
}

// dirAttr is directory key's attributes for a walk, holding its block:
// from the cache within TrustFor, else revalidated or read, and cached.
// Only the live filesystem's are cached; a view of the past is read.
func (d *Drive) dirAttr(ctx context.Context, fsys *icbfs.Filesystem, key string) (icbfs.Attr, error) {
	if fsys != d.fs {
		return fsys.StatStep(ctx, key, icbfs.TypeDir)
	}
	gen := d.dirs.gen(key)
	cached, ok := d.dirs.get(key)
	now := time.Now()
	if ok && d.dirs.trust > 0 && now.Sub(cached.checked) < d.dirs.trust {
		return cached.attr, nil
	}
	// Owner mode: a folder checked in this term and epoch, for a read or a
	// change's walk alike (docs/STATES.md section 10 in interloc).
	term, epoch, owned := d.dirs.ownership()
	if owned && ok && cached.owned && cached.term == term && cached.epoch == epoch {
		return cached.attr, nil
	}
	// A unit of work's read: a folder it checked while its mark stood is
	// used as checked (UW-17). A change carries no unit (begin), so its
	// walk checks every folder (UW-18).
	u := drive.UnitOf(ctx)
	var before uint64
	if u != nil {
		id, m, live := u.FolderMark()
		if live && ok && cached.unit == id && cached.mark == m {
			return cached.attr, nil
		}
		before = m
	}
	var attr icbfs.Attr
	var err error
	if ok {
		attr, _, err = fsys.Revalidate(ctx, key, cached.attr)
	} else {
		attr, err = fsys.StatStep(ctx, key, icbfs.TypeDir)
	}
	if err != nil {
		d.dirs.drop(key)
		return icbfs.Attr{}, err
	}
	// "What you hold" never asked the store (MC-14): what it read is the copy's
	// word, not a check, so nothing is recorded as checked.
	if metacopy.ModeOf(ctx) == metacopy.WhatYouHold {
		return attr, nil
	}
	// Noted as the unit's only if its mark did not move while the folder
	// was checked (a write or a failed request of the unit meanwhile), and
	// the unit is live now (its first check is what makes it so).
	var unit, mark uint64
	if u != nil {
		if id, m, live := u.FolderMark(); live && m == before {
			unit, mark = id, m
		}
	}
	// Trusted by Owner mode only if it was held across the whole check.
	var own ownedAt
	if owned {
		if t2, e2, o2 := d.dirs.ownership(); o2 && t2 == term && e2 == epoch {
			own = ownedAt{ok: true, term: term, epoch: epoch}
		}
	}
	d.dirs.putChecked(key, attr, now, gen, unit, mark, own)
	return attr, nil
}

// dropOnWrite is the drive's store: every write drops what it wrote from
// the directory cache, once it's done.
type dropOnWrite struct {
	objstore.Store
	dirs *dirCache
}

// done is deferred by each write: the key dropped on every path, a panic
// of the store's call included (recovered or not above), as before Owner
// mode; a panic's outcome is not known (OW-5), and the panic goes on.
func (s *dropOnWrite) done(key string, err *error) {
	if r := recover(); r != nil {
		s.dirs.wrote(key, errWritePanicked)
		panic(r)
	}
	s.dirs.wrote(key, *err)
}

var errWritePanicked = errors.New("the store's write panicked")

func (s *dropOnWrite) Put(ctx context.Context, key string, body io.Reader, md map[string]string, ifMatch string) (o *objstore.Object, err error) {
	defer s.done(objstore.BaseKey(key), &err)
	return s.Store.Put(ctx, key, body, md, ifMatch)
}

func (s *dropOnWrite) PutIfAbsent(ctx context.Context, key string, body io.Reader, md map[string]string) (o *objstore.Object, err error) {
	defer s.done(objstore.BaseKey(key), &err)
	return s.Store.PutIfAbsent(ctx, key, body, md)
}

func (s *dropOnWrite) PutParts(ctx context.Context, key string, parts []objstore.Part, md map[string]string, ifMatch string) (o *objstore.Object, err error) {
	defer s.done(objstore.BaseKey(key), &err)
	return s.Store.PutParts(ctx, key, parts, md, ifMatch)
}

func (s *dropOnWrite) Delete(ctx context.Context, key string) (err error) {
	defer s.done(objstore.BaseKey(key), &err)
	return s.Store.Delete(ctx, key)
}

func (s *dropOnWrite) Undelete(ctx context.Context, key string) (err error) {
	defer s.done(objstore.BaseKey(key), &err)
	return s.Store.Undelete(ctx, key)
}

func (s *dropOnWrite) Erase(ctx context.Context, key, versionID string) (err error) {
	defer s.done(objstore.BaseKey(key), &err)
	return s.Store.Erase(ctx, key, versionID)
}

func (s *dropOnWrite) EraseAll(ctx context.Context, prefix string) (err error) {
	defer func() {
		r := recover()
		s.dirs.dropAll()
		switch {
		case r != nil:
			s.dirs.unknownOutcome(errWritePanicked)
			panic(r)
		case err != nil:
			s.dirs.unknownOutcome(err)
		}
	}()
	return s.Store.EraseAll(ctx, prefix)
}

// wrote drops key after a write of it, as before; and under Owner mode a
// write whose outcome is not known (not an answer, nor the store's "not
// there" or "changed meanwhile", which leave the object as it was) drops
// all trust: what it did to the store is not known.
func (c *dirCache) wrote(key string, err error) {
	c.drop(key)
	if err != nil {
		c.unknownOutcome(err)
	}
}

func (c *dirCache) unknownOutcome(err error) {
	if c.owner.Load() == nil || objstore.IsNotFound(err) || objstore.IsPreconditionFailed(err) {
		return
	}
	c.epoch.Add(1)
}

// AbortCopy passes the store's through (objstore.CopyAborter, T82-10
// round 6).
func (s *dropOnWrite) AbortCopy(ctx context.Context, key, id string) error {
	return objstore.AbortCopy(ctx, s.Store, key, id)
}
