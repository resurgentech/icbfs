package icbfs

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"google.golang.org/protobuf/types/known/timestamppb"
	"io"
	"log"
	"math/rand/v2"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/resurgentech/icbfs/internal/block"
	"github.com/resurgentech/icbfs/internal/notify"
	"github.com/resurgentech/icbfs/internal/objstore"
	"github.com/resurgentech/icbfs/internal/pb"
	"github.com/resurgentech/icbfs/pkg/readcache"
)

// maxTreeRetries bounds the retry loop of the tree and metadata helpers
// (insertEntry, removeEntry, adjustNlink, updateFileMetadata): on a lost
// race the whole top-down operation is retried, not one node.
const maxTreeRetries = 20

// DefaultDirBlockEntries is how many entries a directory block holds
// before it splits, unless the filesystem was created with another number
// (Settings.DirBlockEntries): it favours reads. Against MinIO, with 2,000
// entries in one directory, 128 against 8 made a listing 16 times faster
// and a lookup 40% faster, and creates and unlinks no slower.
const DefaultDirBlockEntries = 128

// defaultDirBlockEntries is DefaultDirBlockEntries, as a var so this
// package's tests can split directories without thousands of files.
var defaultDirBlockEntries = DefaultDirBlockEntries

// minDirBlockEntries and maxDirBlockEntries bound Settings.DirBlockEntries.
const (
	minDirBlockEntries = 4
	maxDirBlockEntries = 4096
)

// DefaultMaxFileSize is the largest file a filesystem holds unless it was
// created with another limit (SetCreationMaxFileSize): 1 TiB. Writes and
// truncates past a filesystem's limit fail with ErrFileTooLarge.
//
// Content is staged in a local scratch file, not memory, so the limit
// bounds local disk per open file and the size of one upload, not RAM.
const DefaultMaxFileSize = 1 << 40

var errRetry = errors.New("icbfs: lost a race, retry the whole operation")

// retryPause waits before attempt (1 and up) of a retry loop: a random
// pause, up to 5 ms doubling each attempt to at most 200 ms, so writers
// that lost the same race don't all retry at once and collide again.
func retryPause(ctx context.Context, attempt int) {
	if attempt == 0 {
		return
	}
	limit := 5 * time.Millisecond << min(attempt-1, 6)
	if limit > 200*time.Millisecond {
		limit = 200 * time.Millisecond
	}
	t := time.NewTimer(time.Duration(rand.Int64N(int64(limit))))
	defer t.Stop()
	select {
	case <-t.C:
	case <-ctx.Done():
	}
}

// Filesystem is the filesystem logic every access layer shares: object-
// store primitives and directory blocks turned into lookup, create, read,
// write, link, rename and the rest.
//
// Its ID and archived state are known only after Bootstrap (or Attach)
// resolves them against the master block; until then it can't touch the
// store.
type Filesystem struct {
	store              objstore.Store
	fsName             string
	id                 string                // 4-hex-digit prefix, set by Bootstrap
	archived           atomic.Bool           // set by Bootstrap; see ErrArchived
	unnamedLeft        atomic.Int64          // eraseUnnamed's failures; see UnnamedLeft
	pastChanged        func(context.Context) // SetPastChanged's, if set
	sourceTime         atomic.Bool           // the master entry's source_time; see dated
	format             atomic.Uint32         // the master entry's format_version; see raiseFormat
	readOnly           bool                  // set by BootstrapReadOnly; see ErrReadOnly
	primaryWindows     bool                  // set by Bootstrap from the stored master-block value; see PrimaryWindows
	maxFileSize        int64                 // set by Bootstrap from the stored master-block value; see MaxFileSize
	newMaxFileSize     uint64                // the max file size a filesystem gets if Bootstrap creates it; see SetCreationMaxFileSize
	dirBlockEntries    int                   // from the master-block entry; see DefaultDirBlockEntries
	newDirBlockEntries uint32                // what a filesystem gets if Bootstrap creates it; see SetCreationDirBlockEntries
	mountID            string                // this Filesystem's identity in lock holders; see LockHolder
	lockingEnabled     bool                  // off by default; see EnableLocking
	posixACLs          bool                  // new items inherit default ACLs; see EnablePosixACLs
	atime              AtimeMode
	atimeMu            sync.Mutex
	atimeKnown         map[string]time.Time // AtimeHourly: access times this mount knows, by key
	noDirAtime         bool                 // see SetAtime

	// lockNotify is nil unless EnableChangeNotifications was called. It's
	// set once before concurrent use and only read after, as lockingEnabled
	// is.
	lockNotify <-chan notify.Signal

	// cache is the shared, LRU-bounded local disk cache every OpenFile
	// session seeds its own private scratch file from — set by New's own default, overridable via
	// SetCacheOptions before Bootstrap.
	cache *diskCache
	// ownCache: cache is this Filesystem's own, in a temp directory it
	// makes and Close removes (not a caller's, not a shared one).
	ownCache bool

	// opens is this process's open files; see openSessions.
	openMu sync.Mutex
	opens  openSessions

	// usage remembers DiskUsage's answer on a read-only filesystem.
	usageMu    sync.Mutex
	usage      int64
	usageKnown bool
}

// New builds a Filesystem for the named filesystem. Call Bootstrap
// before using it for anything else — New itself does no I/O and
// doesn't know the filesystem's ID yet.
func New(store objstore.Store, fsName string) *Filesystem {
	// Every OpenFile goes through the cache, so there's always one. A fresh
	// temp directory each, so Filesystems in one process (tests) don't
	// share one; made by the first open that needs it, removed by Close
	// (cachedir.go). The first New of a process removes the directories
	// processes that died left.
	sweepDeadCacheDirsOnce()
	mountID, err := NewUUIDv7()
	if err != nil {
		mountID = fmt.Sprintf("mount-%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	// The store records what's written under a declared time (RecordDates).
	f := &Filesystem{store: objstore.Recording(store), fsName: fsName, cache: newOwnedDiskCache(defaultCacheMaxBytes), ownCache: true, mountID: mountID}
	objstore.DateAll(f.store, f.dated)
	return f
}

// LockHolder names a lock holder of this Filesystem's: local (a FUSE lock
// owner, an open's escalation identity) qualified by this mount's own
// identity, so holders on different machines never share a name.
func (f *Filesystem) LockHolder(local string) string { return f.mountID + "/" + local }

// ownHolder reports whether holder is one of this Filesystem's.
func (f *Filesystem) ownHolder(holder string) bool {
	return strings.HasPrefix(holder, f.mountID+"/")
}

// SetCacheOptions sets the local disk cache's directory and size budget
// (the mounts' -cache-dir and -cache-size). Without it, New's default is a
// fresh temp directory and 512 MiB. It affects only files opened afterward.
//
// The directory keeps its entries across restarts (pkg/readcache): Close
// lets go of this process's part of it and leaves the entries.
func (f *Filesystem) SetCacheOptions(dir string, maxBytes int64) {
	if f.ownCache {
		_ = f.cache.close() // nothing was opened yet: nothing to remove
	}
	f.cache, f.ownCache = newDiskCache(dir, maxBytes), true
}

// SetReadCache makes rc, a cache the caller opened and closes, this
// Filesystem's read cache: several Filesystems (the drives of one
// program) share one directory and one bound. It affects only files
// opened afterward; Close leaves rc open.
func (f *Filesystem) SetReadCache(rc *readcache.Cache) {
	if f.ownCache {
		_ = f.cache.close()
	}
	f.cache, f.ownCache = &diskCache{dir: rc.Dir(), maxBytes: rc.MaxBytes(), rc: rc}, false
}

// EnableLocking turns locking on for this Filesystem; it's off by default
// here, and on by default in icbfs mount. It's a per-mount choice, not a
// stored setting: it costs a read of the file's .lock object per flush,
// and the lock operations' own round trips, which a client that never
// takes locks (the drive API, icbfs-sync) needn't pay. It can be called
// any time after New.
func (f *Filesystem) EnableLocking(enabled bool) {
	f.lockingEnabled = enabled
}

// EnableChangeNotifications lets a blocking lock acquire (AcquireLockRange)
// retry as soon as a signal names the lock's object, instead of waiting out
// its backoff. Without it (nil), acquiring just polls; the signals only
// ever cut latency, never decide correctness.
//
// signals must be this Filesystem's own subscription (for example from
// notify.Broadcaster.Subscribe), not a channel another consumer also reads,
// or the two would steal signals from each other.
func (f *Filesystem) EnableChangeNotifications(signals <-chan notify.Signal) {
	f.lockNotify = signals
}

// PrimaryWindows reports whether this filesystem was created
// primary-Windows (true) or primary-POSIX (false). It's fixed at creation,
// and known after Bootstrap.
func (f *Filesystem) PrimaryWindows() bool { return f.primaryWindows }

// partSize is the part size of a multipart content write (see
// OpenFile.uploadLocked): the smallest power-of-two MiB, at least 8 MiB
// and the store's minimum, that fits a file of this filesystem's max size
// in the store's most parts. On S3 (10,000 parts) that's 8 MiB for an
// 8 GiB limit and 128 MiB for the 1 TiB default; on Azure (50,000 blocks),
// 32 MiB for the default. A file no bigger than one part is written with a
// single Put.
func (f *Filesystem) partSize() int64 {
	lim := f.store.PartLimits()
	need := (f.maxFileSize + lim.Count - 1) / lim.Count
	p := max(int64(8<<20), lim.Min)
	for p < need {
		p <<= 1
	}
	return min(p, lim.Max)
}

// SetCreationMaxFileSize sets the largest file a new filesystem will
// hold, if Bootstrap is the one that creates it — like Bootstrap's size
// and primary mode, it's fixed at creation and ignored for a filesystem
// that already exists. 0, or never calling this, means
// DefaultMaxFileSize. Call before Bootstrap.
func (f *Filesystem) SetCreationMaxFileSize(n uint64) { f.newMaxFileSize = n }

// SetCreationDirBlockEntries sets how many entries a new filesystem's
// directory blocks hold before they split, if Bootstrap creates it; 0 means
// DefaultDirBlockEntries. Call before Bootstrap.
func (f *Filesystem) SetCreationDirBlockEntries(n uint32) { f.newDirBlockEntries = n }

// MaxFileSize is the largest file this filesystem holds, in bytes. Only
// meaningful after Bootstrap.
func (f *Filesystem) MaxFileSize() int64 { return f.maxFileSize }

// Store is the object store the filesystem is on (an as-of view, for a
// read-only past filesystem).
func (f *Filesystem) Store() objstore.Store { return f.store }

// RootKey is the key of this filesystem's root block, "<id>-root-<name>":
// derived, never stored. Known after Bootstrap.
func (f *Filesystem) RootKey() string { return f.id + "-root-" + f.fsName }

// newKey mints a key for a new object: this filesystem's ID prefix and a
// new UUIDv7, at the time of the change ctx makes (see changeTime), which
// is the item's creation time. Every object the filesystem creates gets
// its key here, so one prefix listing finds all of them.
func (f *Filesystem) newKey(ctx context.Context) (string, error) {
	raw, err := newUUIDv7At(changeTime(ctx))
	if err != nil {
		return "", err
	}
	key := f.id + "-" + raw
	objstore.NoteNew(ctx, key)
	return key, nil
}

// prefix returns the ID-prefix every object this filesystem owns is
// stored under (root included) — what ListByPrefix is scoped to for
// du/df and Prune.
func (f *Filesystem) prefix() string { return f.id + "-" }

// Prefix is the key prefix of every object this filesystem owns, for
// callers that scope to it, such as the MinIO notification adapter's
// server-side filter.
func (f *Filesystem) Prefix() string { return f.prefix() }

// checkWritable is called at the top of every mutating operation. It checks
// the archived state Bootstrap read, not the master block: an archive made
// after this Filesystem was opened takes effect at its next Bootstrap (the
// next mount).
func (f *Filesystem) checkWritable() error {
	if f.readOnly {
		return ErrReadOnly
	}
	if f.archived.Load() {
		return ErrArchived
	}
	return nil
}

// Bootstrap is create-or-attach in one call, for tests and tools that want
// a filesystem whatever state the bucket is in. Mounts never use it: they
// Attach, and filesystems are created explicitly (CreateFilesystem).
//
// It resolves the filesystem's ID and archived state against the master
// block, registering the name with the given size and primary mode if it's
// new, and creates an empty root with mode, uid and gid if there is none.
// For a filesystem that already exists, size, primary mode, mode, uid and
// gid are all ignored.
func (f *Filesystem) Bootstrap(ctx context.Context, size uint64, mode, uid, gid uint32, primaryWindows bool) error {
	id, entry, _, err := registerFilesystem(ctx, f.store, &pb.FilesystemEntry{
		Name: f.fsName, Size: size, PrimaryWindows: primaryWindows, MaxFileSize: f.newMaxFileSize,
		DirBlockEntries: f.newDirBlockEntries, Created: timestamppb.Now()})
	if err != nil {
		return err
	}
	if err := f.applyEntry(id, entry); err != nil {
		return err
	}
	if _, err := f.store.Head(ctx, f.RootKey()); err == nil {
		return nil
	}
	return f.createRoot(ctx, Attr{Mode: mode, Uid: uid, Gid: gid})
}

// applyEntry takes this filesystem's identity and fixed settings from
// its master-block entry, refusing a filesystem in any format but this
// build's (ErrNewerFormat for a newer one).
func (f *Filesystem) applyEntry(id string, entry *pb.FilesystemEntry) error {
	// FormatVersion (1) and formatVersionRefs (2: it may hold stubs) are
	// both read; new filesystems are created at FormatVersion.
	if entry.FormatVersion < FormatVersion || entry.FormatVersion > openFormatVersion {
		err := ErrUnknownFormat
		if entry.FormatVersion > openFormatVersion {
			err = ErrNewerFormat
		}
		return fmt.Errorf("filesystem %q is format %d, this build reads %d to %d: %w", entry.Name, entry.FormatVersion, FormatVersion, openFormatVersion, err)
	}
	f.id = id
	f.format.Store(entry.FormatVersion)
	f.archived.Store(entry.Archived)
	f.sourceTime.Store(entry.SourceTime)
	f.primaryWindows = entry.PrimaryWindows
	f.maxFileSize = DefaultMaxFileSize
	if entry.MaxFileSize != 0 && entry.MaxFileSize <= DefaultMaxFileSize {
		f.maxFileSize = int64(entry.MaxFileSize)
	}
	f.dirBlockEntries = dirBlockEntries(entry)
	return nil
}

// dirBlockEntries is entry's directory block size, or the default.
func dirBlockEntries(entry *pb.FilesystemEntry) int {
	if n := entry.DirBlockEntries; n >= minDirBlockEntries && n <= maxDirBlockEntries {
		return int(n)
	}
	return defaultDirBlockEntries
}

// BootstrapReadOnly opens an existing filesystem without writing
// anything, for a store that refuses writes: an objstore.AsOf view of a
// past time. Every mutating operation then fails with ErrReadOnly, and
// reads don't record access times. It fails with ErrNotFound if the
// filesystem doesn't exist in the store — for an AsOf view, if it hadn't
// been created yet at that time.
func (f *Filesystem) BootstrapReadOnly(ctx context.Context) error {
	// The master block is the bucket's, shared by its filesystems and
	// dated by the store, while a filesystem's own history can start
	// before the master was written (Settings.Created). A view reads the
	// entry as it is now, whose settings are fixed at creation; whether
	// the filesystem existed at the view's time is its root's to say.
	masterStore := f.store
	if v, ok := objstore.Unwrap(f.store).(*objstore.AsOf); ok {
		masterStore = v.Live()
	}
	mb, _, err := readMaster(ctx, masterStore)
	if err != nil {
		return fmt.Errorf("filesystem %q: %w", f.fsName, mapNotFound(err))
	}
	found := false
	for i, e := range mb.Filesystems {
		if e.Name == f.fsName {
			if err := f.applyEntry(fsID(i), e); err != nil {
				return err
			}
			found = true
			break
		}
	}
	if !found {
		return fmt.Errorf("filesystem %q: %w", f.fsName, ErrNotFound)
	}
	if _, err := f.store.Head(ctx, f.RootKey()); err != nil {
		return fmt.Errorf("filesystem %q root: %w", f.fsName, mapNotFound(err))
	}
	f.readOnly = true
	return nil
}

// BootstrapViewOf is BootstrapReadOnly for a view of live, a filesystem
// already attached: its settings are live's, with no read of the master.
func (f *Filesystem) BootstrapViewOf(ctx context.Context, live *Filesystem) error {
	f.fsName = live.fsName
	f.id, f.primaryWindows = live.id, live.primaryWindows
	f.archived.Store(live.archived.Load())
	f.sourceTime.Store(live.sourceTime.Load())
	f.maxFileSize, f.dirBlockEntries = live.maxFileSize, live.dirBlockEntries
	// A view reads through the live Filesystem's disk cache (entries are
	// by key and store version id, so a past version is never taken for
	// the present one): views make no cache directory of their own, and the live
	// one's Close removes the one there is (T82-16).
	if f.cache != live.cache {
		if f.ownCache {
			_ = f.cache.close()
		}
		f.cache, f.ownCache = live.cache, false
	}
	if _, err := f.store.Head(ctx, f.RootKey()); err != nil {
		return fmt.Errorf("filesystem %q root: %w", f.fsName, mapNotFound(err))
	}
	f.readOnly = true
	return nil
}

// ReadOnly reports whether this filesystem was opened with
// BootstrapReadOnly.
func (f *Filesystem) ReadOnly() bool { return f.readOnly }

// DiskUsage sums the size of every object under this filesystem's prefix:
// one prefix listing, not a tree walk.
//
// On a read-only filesystem (an as-of view of the past) the answer can't
// change, and computing it means listing the filesystem's whole version
// history, so it's computed once and remembered.
func (f *Filesystem) DiskUsage(ctx context.Context) (int64, error) {
	if f.readOnly {
		f.usageMu.Lock()
		defer f.usageMu.Unlock()
		if !f.usageKnown {
			u, err := f.diskUsage(ctx)
			if err != nil {
				return 0, err // not remembered: the next call tries again
			}
			f.usage, f.usageKnown = u, true
		}
		return f.usage, nil
	}
	return f.diskUsage(ctx)
}

// diskUsage sums the listing a page at a time (objstore.ListEach): a
// filesystem of any size costs one page of memory, not its whole listing.
func (f *Filesystem) diskUsage(ctx context.Context) (int64, error) {
	var total int64
	err := objstore.ListEach(ctx, f.store, f.prefix(), func(page []objstore.Object) error {
		for _, o := range page {
			total += o.Size
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	return total, nil
}

// StatFS returns this filesystem's declared capacity ("Total", from the
// master block) and usage ("Used", DiskUsage: every object it owns, roots
// and .metadata included, which is what Prune would delete).
func (f *Filesystem) StatFS(ctx context.Context) (total, used uint64, err error) {
	mb, _, err := readMaster(ctx, f.store)
	if err != nil {
		return 0, 0, mapNotFound(err)
	}
	found := false
	for _, e := range mb.Filesystems {
		if e.Name == f.fsName {
			total = e.Size
			found = true
			break
		}
	}
	if !found {
		return 0, 0, ErrNotFound
	}
	usedSigned, err := f.DiskUsage(ctx)
	if err != nil {
		return 0, 0, err
	}
	return total, uint64(usedSigned), nil
}

// readBlock fetches and decodes the directory block at key, along with its
// own object metadata (needed so callers can preserve it, and CAS against
// its ETag, across a read-modify-write).
func (f *Filesystem) readBlock(ctx context.Context, key string) (*block.Block, *objstore.Object, error) {
	if held, ok := ctx.Value(heldBlockKey{}).(*heldBlock); ok && held.key == key {
		return held.blk, held.obj, nil
	}
	body, obj, err := f.store.Get(objstore.CacheContent(ctx), key)
	if err != nil {
		return nil, nil, mapNotFound(err)
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil {
		return nil, nil, err
	}
	blk, err := block.Decode(data)
	if err != nil {
		return nil, nil, err
	}
	blk.Collation = f.collation()
	return blk, obj, nil
}

// collation is the order every directory in this filesystem keeps its
// entries in: case-insensitive first for primary-Windows filesystems, so
// LookupFold can seek instead of scanning, and plain byte order
// otherwise. It's fixed when the filesystem is created, like
// primaryWindows itself; existing directories are never re-sorted.
func (f *Filesystem) collation() block.Collation {
	if f.primaryWindows {
		return block.Folded
	}
	return block.Exact
}

// combineFileAttr assembles a file/symlink's Attr from its two parts,
// already fetched by the caller: metaData is .metadata's raw body,
// metaLastModified is .metadata's own version timestamp, and contentObj
// is the content object's Head/Get result.
func combineFileAttr(key string, metaData []byte, metaLastModified time.Time, contentObj *objstore.Object) (Attr, error) {
	attr, err := decodeFileMetadata(metaData)
	if err != nil {
		return Attr{}, err
	}
	// ctime is the stored status-change time (see the ctime field in
	// metadata.proto), which a read's atime update deliberately leaves
	// alone, so .metadata's own LastModified is only the fallback for a
	// record with none.
	ctime := attr.Ctime
	if ctime.IsZero() {
		ctime = metaLastModified
	}
	// A stub's size is its target's: the file's real size (ContentSize).
	size, err := ContentSize(contentObj)
	if err != nil {
		return Attr{}, err
	}
	attr.Size = size
	attr.contentETag = contentObj.ETag
	attr.content = objstore.Object{Key: contentObj.Key, VersionID: contentObj.VersionID, ETag: contentObj.ETag,
		Size: size, LastModified: contentObj.LastModified}
	// attr.Mtime and attr.Btime from decodeFileMetadata are only explicit
	// overrides (SetAttr); real content writes never set them. Without an
	// override, mtime is the content's last write and btime the time in the
	// UUIDv7 key.
	keyBtime := Btime(key)
	if attr.Btime.IsZero() {
		attr.Btime = keyBtime
	}
	// An explicit override only holds while the content is still the
	// version it was set against; any real write since has changed the
	// ETag, and mtime follows the content again.
	if !attr.Mtime.IsZero() && attr.mtimeOverrideETag != contentObj.ETag {
		attr.Mtime = time.Time{}
	}
	attr.mtimeOverrideETag = ""
	if attr.Mtime.IsZero() {
		attr.Mtime = contentObj.LastModified
		// S3's Last-Modified has 1-second resolution and is floored, so a
		// write just after creation can report an mtime before the key's
		// (millisecond) creation time. Content can't change before it
		// exists, so its creation is the lower bound: the end of the
		// millisecond the key records, which the creation is somewhere
		// in, so the bound is never before it (a client that read the
		// clock just before creating, in the same millisecond, sees an
		// mtime after that, as winfsp-tests' getfileinfo_test checks).
		// This corrects only the derived mtime, never an explicit
		// override, and uses the key's time, not a btime override.
		if created := createdBound(keyBtime); created.After(attr.Mtime) {
			attr.Mtime = created
		}
	}
	// A content write is a status change too, and it doesn't touch
	// .metadata: the content's own write time counts (bounded the same
	// way as the derived mtime above).
	written := contentObj.LastModified
	if created := createdBound(keyBtime); created.After(written) {
		written = created
	}
	if written.After(ctime) {
		ctime = written
	}
	attr.Ctime = ctime
	return attr, nil
}

// createdBound is the latest instant an item whose key records btime
// (floored to the millisecond) can have been created at: the end of that
// millisecond. Zero stays zero.
func createdBound(btime time.Time) time.Time {
	if btime.IsZero() {
		return btime
	}
	return btime.Add(time.Millisecond - time.Nanosecond)
}

// combineDirAttr assembles a directory's Attr from its .metadata body and
// its root block object. Unlike a file's, a directory's mtime is always
// explicit (set at creation and by SetAttr), since its root block need
// not change when its entries do; the block's own timestamp is only a
// fallback.
func combineDirAttr(key string, metaData []byte, metaLastModified time.Time, blockObj *objstore.Object) (Attr, error) {
	attr, err := decodeFileMetadata(metaData)
	if err != nil {
		return Attr{}, err
	}
	attr.mtimeOverrideETag = ""
	attr.Size = blockObj.Size
	attr.content = objstore.Object{Key: blockObj.Key, VersionID: blockObj.VersionID, ETag: blockObj.ETag,
		Size: blockObj.Size, LastModified: blockObj.LastModified}
	if attr.Mtime.IsZero() {
		attr.Mtime = blockObj.LastModified
	}
	if attr.Btime.IsZero() {
		attr.Btime = Btime(key)
	}
	// Stored ctime as for a file (see combineFileAttr); entry changes
	// set it explicitly (touchDir), since in a multi-level directory they
	// needn't rewrite the root block. Only a directory with none stored
	// takes its objects' times instead. A stored ctime is
	// this machine's clock and the block's Last-Modified the store's, in
	// whole seconds, so letting the block's override it made a fresh
	// directory's ctime a second past its mtime whenever the block was
	// written just after a second ticked over at the store (pjdfstest
	// link/00.t on S3, whose clock runs ahead of a VM's).
	if attr.Ctime.IsZero() {
		attr.Ctime = metaLastModified
		if blockObj.LastModified.After(attr.Ctime) {
			attr.Ctime = blockObj.LastModified
		}
	}
	return attr, nil
}

// statDir fetches a directory's root block and .metadata concurrently, as
// statFile does for a file.
func (f *Filesystem) statDir(ctx context.Context, key string) (Attr, error) {
	return f.statDirWith(ctx, key, false)
}

// statDirWith is statDir; with withBlock it reads the block itself, not
// only its description, and the attributes hold it for a Step into the
// directory.

func (f *Filesystem) statDirWith(ctx context.Context, key string, withBlock bool) (Attr, error) {
	var metaData []byte
	var metaLastModified time.Time
	var blockObj *objstore.Object
	var blk *block.Block
	var metaObj *objstore.Object
	var metaErr, blockErr error

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		body, obj, err := f.store.Get(objstore.CacheContent(ctx), metadataObjectKey(key))
		if err != nil {
			metaErr = mapNotFound(err)
			return
		}
		defer body.Close()
		metaData, metaErr = io.ReadAll(body)
		metaLastModified, metaObj = obj.LastModified, obj
	}()
	go func() {
		defer wg.Done()
		if withBlock {
			blk, blockObj, blockErr = f.readBlock(ctx, key)
			return
		}
		blockObj, blockErr = f.store.Head(ctx, key)
		blockErr = mapNotFound(blockErr)
	}()
	wg.Wait()

	if blockErr != nil {
		return Attr{}, blockErr
	}
	if metaErr != nil {
		return Attr{}, metaErr
	}
	attr, err := combineDirAttr(key, metaData, metaLastModified, blockObj)
	if err == nil && metaObj != nil {
		attr.metaVersion = metaObj.VersionID
	}
	if err == nil && blk != nil {
		attr.held = &heldBlock{key: key, blk: blk, obj: blockObj, meta: metaData, metaObj: metaObj}
	}
	return attr, err
}

// statFile fetches a file/symlink's two objects concurrently — per
// docs/architecture.md, this is two requests either way, so the latency cost
// is max() of the two, not the sum.
func (f *Filesystem) statFile(ctx context.Context, key string) (Attr, error) {
	if isStreamKey(key) {
		return f.statStream(ctx, key)
	}
	var metaData []byte
	var metaLastModified time.Time
	var contentObj *objstore.Object
	var metaErr, contentErr error

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		body, obj, err := f.store.Get(objstore.CacheContent(ctx), metadataObjectKey(key))
		if err != nil {
			metaErr = mapNotFound(err)
			return
		}
		defer body.Close()
		metaData, metaErr = io.ReadAll(body)
		metaLastModified = obj.LastModified
	}()
	go func() {
		defer wg.Done()
		contentObj, contentErr = f.store.Head(ctx, key)
		contentErr = mapNotFound(contentErr)
	}()
	wg.Wait()

	if metaErr != nil {
		return Attr{}, metaErr
	}
	if contentErr != nil {
		return Attr{}, contentErr
	}
	return combineFileAttr(key, metaData, metaLastModified, contentObj)
}

// Stat returns the attributes of the node at key (an item's key, or the
// root key). typ must be the node's type: a directory's attributes are read
// differently from a file's.
func (f *Filesystem) Stat(ctx context.Context, key string, typ EntryType) (Attr, error) {
	return f.stat(ctx, key, typ, false)
}

// StatStep is Stat for a walk down a path: a directory's block is read
// whole (a GET where Stat makes a HEAD; one request either way), and the
// attributes hold it, so a FindStep in the directory doesn't read it
// again.
func (f *Filesystem) StatStep(ctx context.Context, key string, typ EntryType) (Attr, error) {
	return f.stat(ctx, key, typ, true)
}

func (f *Filesystem) stat(ctx context.Context, key string, typ EntryType, withBlock bool) (Attr, error) {
	if typ == TypeDir {
		return f.statDirWith(ctx, key, withBlock)
	}
	a, err := f.statFile(ctx, key)
	if err != nil {
		return Attr{}, err
	}
	return f.localOverlay(key, a), nil
}

// --- Directory tree traversal (median-key B-tree; see internal/block) ---

type pathStep struct {
	key string
	blk *block.Block
	obj *objstore.Object
}

// descendForWrite walks from rootKey down to the leaf that would contain
// name, returning every node visited along the way (root-to-leaf order).
// Each step carries the ETag needed to CAS-protect a write to it.
func (f *Filesystem) descendForWrite(ctx context.Context, rootKey, name string) ([]pathStep, error) {
	path, _, err := f.descendForWritePassing(ctx, rootKey, name)
	return path, err
}

// descendForWritePassing is descendForWrite, also returning every block
// it read: the path's and those it moved right past.
func (f *Filesystem) descendForWritePassing(ctx context.Context, rootKey, name string) ([]pathStep, []pathStep, error) {
	var path, read []pathStep
	key := rootKey
	for {
		blk, obj, err := f.readBlock(ctx, key)
		if err != nil {
			return nil, nil, err
		}
		read = append(read, pathStep{key, blk, obj})
		for blk.Past(name) {
			key = blk.Right
			if blk, obj, err = f.readBlock(ctx, key); err != nil {
				return nil, nil, err
			}
			read = append(read, pathStep{key, blk, obj})
		}
		path = append(path, pathStep{key, blk, obj})
		if blk.Kind == block.Leaf {
			return path, read, nil
		}
		key = blk.ChildFor(name).UUID
	}
}

// noteRead tells ctx's recorder of every block a change read on its way
// to the block it changes (objstore.NoteOver): one a killed write left
// and never dated is dated with the change.
func noteRead(wctx context.Context, read []pathStep) {
	for _, st := range read {
		objstore.NoteOver(wctx, st.key, st.obj, blockLinks(st.blk))
	}
}

// findInTree locates name within the (possibly multi-level) shard tree
// rooted at rootKey, without any intent to mutate it.
func (f *Filesystem) findInTree(ctx context.Context, rootKey, name string) (block.Entry, bool, error) {
	key := rootKey
	for {
		blk, _, err := f.readBlock(ctx, key)
		if err != nil {
			return block.Entry{}, false, err
		}
		for blk.Past(name) {
			if blk, _, err = f.readBlock(ctx, blk.Right); err != nil {
				return block.Entry{}, false, err
			}
		}
		if blk.Kind == block.Leaf {
			e, ok := blk.Find(name)
			return e, ok, nil
		}
		key = blk.ChildFor(name).UUID
	}
}

// findFoldInTree finds name case-insensitively in the Folded shard tree
// rooted at rootKey: the entry named exactly name if there is one,
// otherwise the first (in sorted order) whose name matches it
// case-insensitively.
func (f *Filesystem) findFoldInTree(ctx context.Context, rootKey, name string) (block.Entry, bool, error) {
	var match block.Entry
	found := false
	_, err := f.scanFold(ctx, rootKey, name, func(e block.Entry) bool {
		if !found || e.Name == name {
			match, found = e, true
		}
		return e.Name == name
	})
	return match, found, err
}

// scanFold visits, in sorted order, every entry of the Folded shard tree
// at key whose name matches name case-insensitively, until visit returns
// true. Those entries are one contiguous run, so this reads only the
// blocks on the way down to where the run starts, plus any the run
// spills into, following right links as walkChain does.
func (f *Filesystem) scanFold(ctx context.Context, key, name string, visit func(block.Entry) bool) (bool, error) {
	return f.scanFoldChain(ctx, key, "", name, visit)
}

// scanFoldChain is scanFold over the block at key and the right siblings
// that cover names below upper ("" for no bound). It returns true once
// the run is known to be over.
func (f *Filesystem) scanFoldChain(ctx context.Context, key, upper, name string, visit func(block.Entry) bool) (bool, error) {
	for {
		blk, _, err := f.readBlock(ctx, key)
		if err != nil {
			return false, err
		}
		if blk.Kind == block.Leaf {
			for _, e := range blk.Entries[blk.SeekFold(name):] {
				if block.CompareFold(e.Name, name) != 0 || visit(e) {
					return true, nil
				}
			}
		} else {
			start := blk.ChildIndexFold(name)
			for i := start; i < len(blk.Children); i++ {
				// A later child's MinKey bounds everything in it from
				// below: once that sorts past name, so does the rest.
				if i > start && block.CompareFold(blk.Children[i].MinKey, name) > 0 {
					return true, nil
				}
				done, err := f.scanFoldChain(ctx, blk.Children[i].UUID, childUpper(blk, i, upper), name, visit)
				if err != nil || done {
					return done, err
				}
			}
		}
		if !followRight(blk, upper) {
			return false, nil
		}
		if block.CompareFold(blk.HighKey, name) > 0 {
			return true, nil // the next block starts past the run
		}
		key = blk.Right
	}
}

// walkChain calls leaf for every leaf of the shard tree at key, in order:
// the block at key, every block under it, and the right siblings that
// cover names below upper ("" for no bound), which a parent may not list
// yet after a split. leaf returning true stops the walk.
func (f *Filesystem) walkChain(ctx context.Context, key, upper string, leaf func(*block.Block) bool) (bool, error) {
	for {
		blk, _, err := f.readBlock(ctx, key)
		if err != nil {
			return false, err
		}
		if blk.Kind == block.Leaf {
			if leaf(blk) {
				return true, nil
			}
		} else {
			for i, c := range blk.Children {
				stop, err := f.walkChain(ctx, c.UUID, childUpper(blk, i, upper), leaf)
				if err != nil || stop {
					return stop, err
				}
			}
		}
		if !followRight(blk, upper) {
			return false, nil
		}
		key = blk.Right
	}
}

// childUpper is the bound below which child i of blk covers names: the
// next child's MinKey, or for the last child, blk's own bound.
func childUpper(blk *block.Block, i int, upper string) string {
	if i+1 < len(blk.Children) {
		return blk.Children[i+1].MinKey
	}
	if blk.HighKey != "" {
		return blk.HighKey
	}
	return upper
}

// followRight reports whether a walk bounded by upper goes on to blk's
// right sibling: there is one, and it starts below upper, so the parent
// doesn't already lead to it.
func followRight(blk *block.Block, upper string) bool {
	if blk.Right == "" || blk.HighKey == "" {
		return false
	}
	return upper == "" || blk.Collation.Compare(blk.HighKey, upper) < 0
}

// collectEntries gathers every entry in the shard tree rooted at rootKey,
// across however many levels it currently has.
func (f *Filesystem) collectEntries(ctx context.Context, rootKey string) ([]block.Entry, error) {
	var all []block.Entry
	_, err := f.walkChain(ctx, rootKey, "", func(blk *block.Block) bool {
		all = append(all, blk.Entries...)
		return false
	})
	return all, err
}

// insertEntry adds name -> uuid to the directory rooted at rootKey,
// splitting nodes top-down as needed. A lost race anywhere along the path
// retries the whole operation; split halves written by the abandoned
// attempt are left unreferenced, which is harmless.
func (f *Filesystem) insertEntry(ctx context.Context, rootKey, name, uuid string, typ EntryType) error {
	for attempt := 0; attempt < maxTreeRetries; attempt++ {
		retryPause(ctx, attempt)
		err := f.tryInsert(ctx, rootKey, name, uuid, typ)
		if err == nil {
			return nil
		}
		if !errors.Is(err, errRetry) {
			return err
		}
	}
	return fmt.Errorf("insert %q into %s: exceeded %d retries", name, rootKey, maxTreeRetries)
}

func (f *Filesystem) tryInsert(ctx context.Context, rootKey, name, uuid string, typ EntryType) error {
	// The directory's blocks are written at wctx's date: the change's own,
	// or the directory's newest state's if the change is behind it
	// (lateDating). The change is noted at its own.
	path, read, err := f.descendForWritePassing(ctx, rootKey, name)
	if err != nil {
		return err
	}
	wctx, err := f.lateDating(ctx, rootKey, rootOf(path, rootKey))
	if err != nil {
		return err
	}
	noteRead(wctx, read) // dated with the change, those no table lists
	leaf := path[len(path)-1]
	if err := leaf.blk.Insert(block.Entry{Name: name, UUID: uuid, Type: typ}); err != nil {
		if errors.Is(err, block.ErrExists) {
			return ErrExists
		}
		return err
	}
	if err := f.writeBack(wctx, rootKey, path[len(path)-1], leaf.blk); err != nil {
		return err
	}
	noteDirChange(ctx, rootKey, ChangeAdd, name, uuid, typ)
	return nil
}

// DirRecord is directory key's .metadata as stored (its own record and
// times), read as the filesystem reads (a view's: as of its time).
func (f *Filesystem) DirRecord(ctx context.Context, key string) ([]byte, error) {
	body, _, err := f.store.Get(objstore.CacheContent(ctx), metadataObjectKey(key))
	if err != nil {
		return nil, mapNotFound(err)
	}
	defer body.Close()
	return io.ReadAll(body)
}

// blockLinks is the keys blk points to: its children and its right
// sibling.
func blockLinks(blk *block.Block) []string {
	if blk == nil {
		return nil
	}
	var out []string
	for _, c := range blk.Children {
		out = append(out, c.UUID)
	}
	if blk.Right != "" {
		out = append(out, blk.Right)
	}
	return out
}

// rootOf is the version of the directory's root block path read, if it
// read it.
func rootOf(path []pathStep, rootKey string) *objstore.Object {
	if len(path) > 0 && path[0].key == rootKey {
		return path[0].obj
	}
	return nil
}

// writeBack writes step's block back as blk (now one entry or child
// larger), conditional on the version read, splitting it if it overflows.
//
// A split is a B-link split: the right half goes to a new key first, then
// one conditional write turns the block into its left half, bounded at the
// separator and linked to the right half. That write commits the split:
// from then on a lookup for a name in the right half moves right to it.
// Pointing the parent at the right half (linkChild) only shortens that
// path, and can be retried on its own. The directory's own key (rootKey)
// can't move, so it splits into two new blocks and becomes an internal
// node over them.
func (f *Filesystem) writeBack(ctx context.Context, rootKey string, step pathStep, blk *block.Block) error {
	overflowing := (blk.Kind == block.Leaf && len(blk.Entries) > f.dirBlockEntries) ||
		(blk.Kind == block.Internal && len(blk.Children) > f.dirBlockEntries)
	if !overflowing {
		err := f.putBlock(objstore.OverLinks(objstore.Over(ctx, step.obj), blockLinks(step.blk)), rootKey, step.key, blk, step.obj.Metadata, step.obj.ETag)
		if objstore.IsPreconditionFailed(err) {
			return errRetry
		}
		return err
	}

	var left, right *block.Block
	var sep string
	if blk.Kind == block.Leaf {
		left, right, sep = blk.SplitLeaf()
	} else {
		left, right, sep = blk.SplitInternal()
	}
	rightKey, err := f.newKey(ctx)
	if err != nil {
		return err
	}
	if err := f.putBlock(ctx, rootKey, rightKey, right, step.obj.Metadata, ""); err != nil {
		return err
	}
	left.Right = rightKey

	if step.key == rootKey {
		leftKey, err := f.newKey(ctx)
		if err != nil {
			return err
		}
		if err := f.putBlock(ctx, rootKey, leftKey, left, step.obj.Metadata, ""); err != nil {
			return err
		}
		top := &block.Block{Kind: block.Internal, Collation: blk.Collation, Children: []block.Child{
			{MinKey: "", UUID: leftKey},
			{MinKey: sep, UUID: rightKey},
		}}
		err = f.putBlock(objstore.OverLinks(objstore.Over(ctx, step.obj), blockLinks(step.blk)), rootKey, rootKey, top, step.obj.Metadata, step.obj.ETag)
		if objstore.IsPreconditionFailed(err) {
			return errRetry
		}
		return err
	}

	err = f.putBlock(objstore.OverLinks(objstore.Over(ctx, step.obj), blockLinks(step.blk)), rootKey, step.key, left, step.obj.Metadata, step.obj.ETag)
	if objstore.IsPreconditionFailed(err) {
		return errRetry // the right half is left unreferenced, which is harmless
	}
	if err != nil {
		return err
	}
	if linkParents {
		f.linkChild(ctx, rootKey, step.key, block.Child{MinKey: sep, UUID: rightKey})
	}
	return nil
}

// linkParents is false only in tests that check blocks reachable through
// right links alone.
var linkParents = true

// linkChild points the parent of block leftKey at its new right sibling
// c, after a split. Best effort: the sibling is already reachable through
// leftKey's right link, so giving up costs only a longer path.
func (f *Filesystem) linkChild(ctx context.Context, rootKey, leftKey string, c block.Child) {
	for attempt := 0; attempt < maxTreeRetries; attempt++ {
		retryPause(ctx, attempt)
		if err := f.tryLinkChild(ctx, rootKey, leftKey, c); !errors.Is(err, errRetry) {
			return
		}
	}
}

// tryLinkChild descends toward c.MinKey to the internal node that leads to
// leftKey for it, and adds c there (splitting that node if it overflows).
func (f *Filesystem) tryLinkChild(ctx context.Context, rootKey, leftKey string, c block.Child) error {
	key := rootKey
	for {
		blk, obj, err := f.readBlock(ctx, key)
		if err != nil {
			return err
		}
		for blk.Past(c.MinKey) {
			key = blk.Right
			if blk, obj, err = f.readBlock(ctx, key); err != nil {
				return err
			}
		}
		if blk.Kind == block.Leaf {
			return nil // no parent leads to leftKey: reachable through right links only
		}
		next := blk.ChildFor(c.MinKey)
		switch next.UUID {
		case c.UUID:
			return nil // already linked
		case leftKey:
			blk.InsertChild(c)
			return f.writeBack(ctx, rootKey, pathStep{key, blk, obj}, blk)
		}
		key = next.UUID
	}
}

func (f *Filesystem) putBlock(ctx context.Context, dirKey, key string, blk *block.Block, metadata map[string]string, ifMatch string) error {
	data, err := blk.Encode()
	if err != nil {
		return err
	}
	_, err = f.store.Put(objstore.AsBlock(ctx, dirKey), key, bytes.NewReader(data), metadata, ifMatch)
	return err
}

// removeEntry deletes name from the directory rooted at rootKey. Merging
// underfull nodes back together is not implemented (see the block
// package doc) — this only ever shrinks the leaf that held name.
func (f *Filesystem) removeEntry(ctx context.Context, rootKey, name string) (block.Entry, error) {
	return f.removeEntryIf(ctx, rootKey, name, nil)
}

// removeEntryIf is removeEntry that first passes the entry to check, if
// set, and removes it only if check returns nil; otherwise it returns
// check's error. The check is on the entry the removal itself found, so a
// caller needn't look the name up first: that walk is saved, and nothing
// can replace the entry between the check and the removal.
func (f *Filesystem) removeEntryIf(ctx context.Context, rootKey, name string, check func(block.Entry) error) (block.Entry, error) {
	for attempt := 0; attempt < maxTreeRetries; attempt++ {
		retryPause(ctx, attempt)
		removed, err := f.tryRemove(ctx, rootKey, name, check)
		if err == nil {
			return removed, nil
		}
		if !errors.Is(err, errRetry) {
			return block.Entry{}, err
		}
	}
	return block.Entry{}, fmt.Errorf("remove %q from %s: exceeded %d retries", name, rootKey, maxTreeRetries)
}

func (f *Filesystem) tryRemove(ctx context.Context, rootKey, name string, check func(block.Entry) error) (block.Entry, error) {
	path, read, err := f.descendForWritePassing(ctx, rootKey, name)
	if err != nil {
		return block.Entry{}, err
	}
	wctx, err := f.lateDating(ctx, rootKey, rootOf(path, rootKey)) // as tryInsert's
	if err != nil {
		return block.Entry{}, err
	}
	noteRead(wctx, read)
	leaf := path[len(path)-1]
	removed, err := leaf.blk.Remove(name)
	if err != nil {
		if errors.Is(err, block.ErrNotFound) {
			return block.Entry{}, ErrNotFound
		}
		return block.Entry{}, err
	}
	if check != nil {
		if err := check(removed); err != nil {
			return block.Entry{}, err // nothing written: the removal was only in this copy
		}
	}
	data, err := leaf.blk.Encode()
	if err != nil {
		return block.Entry{}, err
	}
	_, err = f.store.Put(objstore.OverLinks(objstore.Over(objstore.AsBlock(wctx, rootKey), leaf.obj), blockLinks(leaf.blk)), leaf.key, bytes.NewReader(data), leaf.obj.Metadata, leaf.obj.ETag)
	if objstore.IsPreconditionFailed(err) {
		return block.Entry{}, errRetry
	}
	if err != nil {
		return block.Entry{}, err
	}
	noteDirChange(ctx, rootKey, ChangeRemove, name, removed.UUID, removed.Type)
	return removed, nil
}

// --- Filesystem operations ---

// Lookup finds name within the directory at dirKey.
func (f *Filesystem) Lookup(ctx context.Context, dirKey, name string) (block.Entry, Attr, error) {
	return f.lookup(ctx, dirKey, name, false)
}

// FindStep is a lookup for a walk down a path, without the stat: the
// entry named name in dirKey (case-insensitively, with fold, as
// LookupFold finds it), starting from the block dir holds (StatStep's,
// or Revalidate's) instead of reading it again. The walk stats what it
// finds, a directory with StatStep for the next step: a step down to a
// directory is two requests, its .metadata and its block, and none for
// the directory it came from.
func (f *Filesystem) FindStep(ctx context.Context, dirKey string, dir Attr, name string, fold bool) (block.Entry, error) {
	return f.find(withHeld(ctx, dirKey, dir), dirKey, name, fold)
}

// heldBlock is a directory's root block and .metadata as a stat read
// them (StatStep): a FindStep in the directory reads the block from here
// instead of the store (readBlock finds it in the context), and
// Revalidate checks both against the store. The block and the attributes
// are of one moment, as a lookup's own read just after the stat would be.
type heldBlock struct {
	key     string
	blk     *block.Block
	obj     *objstore.Object
	meta    []byte
	metaObj *objstore.Object
}

// HeldSize estimates the bytes a's memory takes, the directory block
// and .metadata it holds (StatStep) included: for a cache bounded by
// bytes. It counts as Go allocates: each string's and byte slice's
// bytes rounded up to an allocation size class, each map's groups of
// eight slots, each slice's capacity. It's an estimate; what a cached
// directory frees when it goes was measured at about this (T80-2's
// TestDirCacheBound).
func (a Attr) HeldSize() int64 {
	const attrSelf = 448 // the Attr itself: its times, headers, fields
	n := int64(attrSelf)
	n += mapSize(len(a.Xattrs), a.Xattrs != nil, strHeader+sliceHeader)
	for k, v := range a.Xattrs {
		n += allocSize(len(k)) + allocSize(cap(v))
	}
	n += mapSize(len(a.App), a.App != nil, strHeader+sliceHeader)
	for k, v := range a.App {
		n += allocSize(len(k)) + allocSize(cap(v))
	}
	n += mapSize(len(a.Checksums), a.Checksums != nil, strHeader+2*sliceHeader)
	for k, v := range a.Checksums {
		n += allocSize(len(k)) + allocSize(cap(v.MD5)) + allocSize(cap(v.SHA256))
	}
	n += mapSize(len(a.Refs), a.Refs != nil, strHeader+2*strHeader+8)
	for k, v := range a.Refs {
		n += allocSize(len(k)) + allocSize(len(v.Key)) + allocSize(len(v.VersionID))
	}
	n += mapSize(len(a.Streams), a.Streams != nil, strHeader+8)
	for k := range a.Streams {
		n += allocSize(len(k))
	}
	for _, b := range [][]byte{a.WindowsSDDL, a.Reparse, a.PosixACLAccess, a.PosixACLDefault} {
		n += allocSize(cap(b))
	}
	n += objectSize(&a.content) - objectSelf + allocSize(len(a.contentETag))
	if h := a.held; h != nil {
		n += 64 + allocSize(len(h.key)) + allocSize(cap(h.meta)) + objectSize(h.obj) + objectSize(h.metaObj)
		if b := h.blk; b != nil {
			const entrySelf, childSelf = 2*strHeader + 8, 2 * strHeader
			n += 96 + allocSize(len(b.HighKey)) + allocSize(len(b.Right))
			n += allocSize(cap(b.Entries)*entrySelf) + allocSize(cap(b.Children)*childSelf)
			for _, e := range b.Entries {
				n += allocSize(len(e.Name)) + allocSize(len(e.UUID))
			}
			for _, c := range b.Children {
				n += allocSize(len(c.MinKey)) + allocSize(len(c.UUID))
			}
		}
	}
	return n
}

const (
	strHeader   = 16
	sliceHeader = 24
	objectSelf  = 144 // an objstore.Object's own fields
)

// objectSize is HeldSize's estimate for an object's description, itself
// included.
func objectSize(o *objstore.Object) int64 {
	if o == nil {
		return 0
	}
	n := int64(objectSelf) + allocSize(len(o.Key)) + allocSize(len(o.VersionID)) + allocSize(len(o.ETag))
	n += mapSize(len(o.Metadata), o.Metadata != nil, 2*strHeader)
	for k, v := range o.Metadata {
		n += allocSize(len(k)) + allocSize(len(v))
	}
	return n
}

// mapSize is a map's own memory with n entries of slot bytes each: its
// header and its groups of eight slots and their control word.
func mapSize(n int, made bool, slot int) int64 {
	if !made {
		return 0
	}
	groups := (n + 7) / 8
	return 48 + int64(groups)*(8+8*int64(slot))
}

// allocSize is n bytes as Go allocates them: rounded up to a size class
// (16-byte steps to 128 bytes, then about an eighth), 0 for none.
func allocSize(n int) int64 {
	switch {
	case n <= 0:
		return 0
	case n <= 8:
		return 8
	case n <= 128:
		return int64(n+15) &^ 15
	}
	step := int64(1)
	for step*8 < int64(n) {
		step *= 2
	}
	return (int64(n) + step - 1) / step * step
}

type heldBlockKey struct{}

// withHeld is ctx with dir's block for readBlock, if it holds dirKey's.
func withHeld(ctx context.Context, dirKey string, dir Attr) context.Context {
	if dir.held != nil && dir.held.key == dirKey {
		return context.WithValue(ctx, heldBlockKey{}, dir.held)
	}
	return ctx
}

// Revalidate is StatStep for a directory whose attributes prev (from
// StatStep or Revalidate) the caller holds: its .metadata and its
// block are each read only if they changed since (Store.GetIfChanged,
// both at once), so a directory that hasn't changed costs two requests
// with no bodies. changed reports whether either had.
func (f *Filesystem) Revalidate(ctx context.Context, key string, prev Attr) (attr Attr, changed bool, err error) {
	held := prev.held
	if held == nil || held.key != key || held.metaObj == nil {
		attr, err := f.StatStep(ctx, key, TypeDir)
		return attr, true, err
	}
	next := *held
	var metaChanged, blockChanged bool
	var metaErr, blockErr error
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		var body io.ReadCloser
		var obj *objstore.Object
		body, obj, metaChanged, metaErr = f.store.GetIfChanged(ctx, metadataObjectKey(key), held.metaObj.ETag)
		if metaErr != nil || !metaChanged {
			metaErr = mapNotFound(metaErr)
			return
		}
		defer body.Close()
		next.metaObj = obj
		next.meta, metaErr = io.ReadAll(body)
	}()
	go func() {
		defer wg.Done()
		var body io.ReadCloser
		var obj *objstore.Object
		body, obj, blockChanged, blockErr = f.store.GetIfChanged(ctx, key, held.obj.ETag)
		if blockErr != nil || !blockChanged {
			blockErr = mapNotFound(blockErr)
			return
		}
		defer body.Close()
		data, err := io.ReadAll(body)
		if err != nil {
			blockErr = err
			return
		}
		blk, err := block.Decode(data)
		if err != nil {
			blockErr = err
			return
		}
		blk.Collation = f.collation()
		next.blk, next.obj = blk, obj
	}()
	wg.Wait()
	if blockErr != nil {
		return Attr{}, false, blockErr
	}
	if metaErr != nil {
		return Attr{}, false, metaErr
	}
	if !metaChanged && !blockChanged {
		return prev, false, nil
	}
	attr, err = combineDirAttr(key, next.meta, next.metaObj.LastModified, next.obj)
	if err != nil {
		return Attr{}, false, err
	}
	attr.held = &next
	return attr, true, nil
}

func (f *Filesystem) lookup(ctx context.Context, dirKey, name string, fold bool) (block.Entry, Attr, error) {
	entry, err := f.find(ctx, dirKey, name, fold)
	if err != nil {
		return block.Entry{}, Attr{}, err
	}
	attr, err := f.Stat(ctx, entry.UUID, entry.Type)
	if err != nil {
		return block.Entry{}, Attr{}, err
	}
	return entry, attr, nil
}

// LookupFold is Lookup, matching name case-insensitively (as NTFS does;
// see block.CompareFold): the entry named exactly name when there is
// one, otherwise one whose name differs only in case. Storage stays
// case-preserving either way; this is only how a case-insensitive mount
// finds things.
//
// On a primary-Windows filesystem directories are sorted
// case-insensitively, so this costs one descent, the same as Lookup. On
// a primary-POSIX filesystem a name with no exact match means reading
// the whole directory.
func (f *Filesystem) LookupFold(ctx context.Context, dirKey, name string) (block.Entry, Attr, error) {
	return f.lookup(ctx, dirKey, name, true)
}

// find is the entry named name in dirKey (with fold, as LookupFold finds
// it), or ErrNotFound.
func (f *Filesystem) find(ctx context.Context, dirKey, name string, fold bool) (block.Entry, error) {
	if err := f.checkNameLength(name); err != nil {
		return block.Entry{}, err
	}
	var entry block.Entry
	var ok bool
	var err error
	switch {
	case !fold:
		entry, ok, err = f.findInTree(ctx, dirKey, name)
	case f.collation() == block.Folded:
		entry, ok, err = f.findFoldInTree(ctx, dirKey, name)
	default:
		entry, ok, err = f.findInTree(ctx, dirKey, name)
		if err == nil && !ok {
			var entries []block.Entry
			entries, err = f.collectEntries(ctx, dirKey)
			for _, e := range entries {
				if block.EqualFold(e.Name, name) {
					entry, ok = e, true
					break
				}
			}
		}
	}
	if err != nil {
		return block.Entry{}, err
	}
	if !ok {
		return block.Entry{}, ErrNotFound
	}
	return entry, nil
}

// ReadDir lists the entries of the directory at dirKey, across however
// many shard-tree levels it currently has.
func (f *Filesystem) ReadDir(ctx context.Context, dirKey string) ([]block.Entry, error) {
	return f.collectEntries(ctx, dirKey)
}

// ReadDirKeys is ReadDir that also returns the keys of the blocks below
// the directory's root it read.
func (f *Filesystem) ReadDirKeys(ctx context.Context, dirKey string) ([]block.Entry, []string, error) {
	var entries []block.Entry
	var keys []string
	var walk func(key, upper string) error
	walk = func(key, upper string) error {
		for {
			blk, _, err := f.readBlock(ctx, key)
			if err != nil {
				return err
			}
			if key != dirKey {
				keys = append(keys, key)
			}
			if blk.Kind == block.Leaf {
				entries = append(entries, blk.Entries...)
			} else {
				for i, c := range blk.Children {
					if err := walk(c.UUID, childUpper(blk, i, upper)); err != nil {
						return err
					}
				}
			}
			if !followRight(blk, upper) {
				return nil
			}
			key = blk.Right
		}
	}
	return entries, keys, walk(dirKey, "")
}

// Mkdir creates a new, empty directory named name inside dirKey: its
// .metadata object, then its (empty) root block, then the entry in the
// parent — same order and cleanup as Create.
func (f *Filesystem) Mkdir(ctx context.Context, dirKey, name string, mode, uid, gid uint32) (string, Attr, error) {
	if err := f.checkWritable(); err != nil {
		return "", Attr{}, err
	}
	if err := f.checkName(name); err != nil {
		return "", Attr{}, err
	}
	newUUID, err := f.newKey(ctx)
	if err != nil {
		return "", Attr{}, err
	}
	empty, err := (&block.Block{Kind: block.Leaf}).Encode()
	if err != nil {
		return "", Attr{}, err
	}
	// ctime is now; mtime is a declared time (changeTime), else that same
	// instant: two clock reads would put ctime before mtime (generic/423).
	now := time.Now()
	mtime := now
	if t, ok := objstore.DeclaredTime(ctx); ok {
		mtime = t
	}
	attr := Attr{Mode: mode, Uid: uid, Gid: gid, Nlink: 1, Mtime: mtime, Ctime: now}
	if err := f.inheritACLs(ctx, dirKey, &attr, true); err != nil {
		return "", Attr{}, err
	}
	metaData, err := f.encodeMetadata(ctx, attr)
	if err != nil {
		return "", Attr{}, err
	}
	metaObj, err := f.store.Put(ctx, metadataObjectKey(newUUID), bytes.NewReader(metaData), nil, "")
	if err != nil {
		return "", Attr{}, err
	}
	blockObj, err := f.store.Put(objstore.AsBlock(ctx, newUUID), newUUID, bytes.NewReader(empty), nil, "")
	if err != nil {
		_ = f.store.Delete(ctx, metadataObjectKey(newUUID))
		return "", Attr{}, err
	}

	if err := f.insertEntry(ctx, dirKey, name, newUUID, TypeDir); err != nil {
		_ = f.store.Delete(ctx, newUUID) // best-effort cleanup of the orphaned objects
		_ = f.store.Delete(ctx, metadataObjectKey(newUUID))
		return "", Attr{}, err
	}
	if err := f.touchDir(ctx, dirKey); err != nil {
		return "", Attr{}, err
	}
	// Exactly what a Stat of the new directory will say (see Create).
	created, err := combineDirAttr(newUUID, metaData, metaObj.LastModified, blockObj)
	if err != nil {
		return "", Attr{}, err
	}
	return newUUID, created, nil
}

// Create makes a new, empty regular file named name in dirKey. Its
// attributes go in its .metadata object; the content object carries none.
// The third result is the empty content's ETag, so a caller can open the
// file for writing without reading it back.
func (f *Filesystem) Create(ctx context.Context, dirKey, name string, mode, uid, gid uint32) (string, Attr, string, error) {
	if err := f.checkWritable(); err != nil {
		return "", Attr{}, "", err
	}
	if err := f.checkName(name); err != nil {
		return "", Attr{}, "", err
	}
	newUUID, err := f.newKey(ctx)
	if err != nil {
		return "", Attr{}, "", err
	}
	contentObj, err := f.store.Put(ctx, newUUID, bytes.NewReader(nil), nil, "")
	if err != nil {
		return "", Attr{}, "", err
	}

	attr := Attr{Mode: mode, Uid: uid, Gid: gid, Nlink: 1, Ctime: time.Now()}
	if err := f.inheritACLs(ctx, dirKey, &attr, false); err != nil {
		_ = f.store.Delete(ctx, newUUID)
		return "", Attr{}, "", err
	}
	metaData, err := f.encodeMetadata(ctx, attr)
	if err != nil {
		_ = f.store.Delete(ctx, newUUID)
		return "", Attr{}, "", err
	}
	metaObj, err := f.store.Put(ctx, metadataObjectKey(newUUID), bytes.NewReader(metaData), nil, "")
	if err != nil {
		_ = f.store.Delete(ctx, newUUID)
		return "", Attr{}, "", err
	}

	if err := f.insertEntry(ctx, dirKey, name, newUUID, TypeFile); err != nil {
		_ = f.store.Delete(ctx, newUUID)
		_ = f.store.Delete(ctx, metadataObjectKey(newUUID))
		return "", Attr{}, "", err
	}
	if err := f.touchDir(ctx, dirKey); err != nil {
		return "", Attr{}, "", err
	}
	// Exactly what a Stat of the new item will say: the kernel may cache
	// this reply, then ask again, and the two must agree.
	created, err := combineFileAttr(newUUID, metaData, metaObj.LastModified, contentObj)
	if err != nil {
		return "", Attr{}, "", err
	}
	return newUUID, created, contentObj.ETag, nil
}

// CreateWith is Create with the new file's content and what's recorded
// about it in the same writes: the content object written once, with
// data, and .metadata once, with the Windows security descriptor sddl
// (nil to inherit, as Create does) and info (its ContentETag taken to be
// the content's). Create and then a write cost four object writes and an
// empty version left behind; this costs two. The attributes returned are
// what a Stat would say.
func (f *Filesystem) CreateWith(ctx context.Context, dirKey, name string, mode, uid, gid uint32, data []byte, sddl []byte, info ItemInfo) (string, Attr, error) {
	return f.createWith(ctx, dirKey, name, mode, uid, gid, sddl, info, func(ctx context.Context, key string) (*objstore.Object, error) {
		return f.store.Put(ctx, key, bytes.NewReader(data), nil, "")
	}, nil)
}

// CreateWithStream is CreateWith with the content sent from body as it
// arrives (WriteStream, with size as there, UnknownSize included): the
// content object is written first, so a body that falls short or fails
// writes nothing, not even the name. info's Checksums, if they're the
// caller's own, are read once the body has gone by, which is when the
// caller who sums it as it goes knows them.
func (f *Filesystem) CreateWithStream(ctx context.Context, dirKey, name string, mode, uid, gid uint32, body io.Reader, size int64, sddl []byte, info ItemInfo) (string, Attr, error) {
	return f.createWith(ctx, dirKey, name, mode, uid, gid, sddl, info, func(ctx context.Context, key string) (*objstore.Object, error) {
		return f.WriteStream(ctx, key, body, size, "")
	}, nil)
}

// CreateWithContent is CreateWith with the content written by put, given
// the new file's key, before anything else (T82-10 round 4): a put that
// fails or is cut writes nothing a reader can reach, not even the name.
// The name is linked only after the content and .metadata are written, so
// a reader of the folder sees no file, then the whole file. info is read
// after put returns (its Checksums, if a pointer the caller fills as put
// goes, are recorded then). On any failure before the link, put's own
// included, every version of what the create wrote is erased
// (eraseUnnamed), as for CreateWithStream: nothing is left unnamed.
func (f *Filesystem) CreateWithContent(ctx context.Context, dirKey, name string, mode, uid, gid uint32, sddl []byte, info ItemInfo,
	put func(ctx context.Context, key string) (*objstore.Object, error)) (string, Attr, error) {
	return f.createWith(ctx, dirKey, name, mode, uid, gid, sddl, info, put, nil)
}

// createWith is CreateWith with the content's write, put, given the new
// key (CreateWithRef's writes a stub), and edit, if not nil, recording
// more in .metadata about the content version put wrote.
func (f *Filesystem) createWith(ctx context.Context, dirKey, name string, mode, uid, gid uint32, sddl []byte, info ItemInfo,
	put func(ctx context.Context, key string) (*objstore.Object, error), edit func(a *Attr, content *objstore.Object)) (string, Attr, error) {
	if err := f.checkWritable(); err != nil {
		return "", Attr{}, err
	}
	if err := f.checkName(name); err != nil {
		return "", Attr{}, err
	}
	newUUID, err := f.newKey(ctx)
	if err != nil {
		return "", Attr{}, err
	}
	attr := Attr{Mode: mode, Uid: uid, Gid: gid, Nlink: 1, Ctime: time.Now()}
	if err := f.inheritACLs(ctx, dirKey, &attr, false); err != nil {
		return "", Attr{}, err
	}
	if sddl != nil {
		attr.WindowsSDDL = sddl
	}
	// From here until the link, a failure erases what this create wrote
	// (T82-10 round 5): put's own error included (a commit the store
	// finished after the client gave up).
	contentObj, err := put(ctx, newUUID)
	if err != nil {
		f.eraseUnnamed(ctx, newUUID)
		return "", Attr{}, err
	}
	info.ContentETag = contentObj.ETag
	info.apply(&attr, TypeFile)
	if edit != nil {
		edit(&attr, contentObj)
	}
	metaData, err := f.encodeMetadata(ctx, attr)
	if err != nil {
		f.eraseUnnamed(ctx, newUUID)
		return "", Attr{}, err
	}
	metaObj, err := f.store.Put(ctx, metadataObjectKey(newUUID), bytes.NewReader(metaData), nil, "")
	if err != nil {
		f.eraseUnnamed(ctx, newUUID)
		return "", Attr{}, err
	}
	if err := f.insertEntry(ctx, dirKey, name, newUUID, TypeFile); err != nil {
		f.eraseUnnamed(ctx, newUUID)
		return "", Attr{}, err
	}
	if err := f.touchDir(ctx, dirKey); err != nil {
		return "", Attr{}, err
	}
	created, err := combineFileAttr(newUUID, metaData, metaObj.LastModified, contentObj)
	if err != nil {
		return "", Attr{}, err
	}
	return newUUID, created, nil
}

// unnamedEraseTimeout bounds the erase of a create that failed before its
// name was linked.
const unnamedEraseTimeout = time.Minute

// eraseUnnamed erases every version of every object a create that failed
// before its link wrote under key (its content, .metadata, its .version
// date table): key is a UUIDv7 minted for that create, so its prefix holds
// nothing else. A delete would only hide them behind markers on a
// versioned store, where nothing reaches or reclaims them (review 4's P1).
// It runs under a context of its own, which the caller's cut (a stop, the
// usual reason it runs) does not cancel, bounded by unnamedEraseTimeout.
// An erase that fails is logged with the key and counted
// (UnnamedLeft); nothing else finds what it left (see UnnamedLeft).
func (f *Filesystem) eraseUnnamed(ctx context.Context, key string) {
	ectx, cancel := context.WithTimeout(context.WithoutCancel(ctx), unnamedEraseTimeout)
	defer cancel()
	// Not dated afterwards (in source time): there is nothing left to date.
	objstore.ForgetNew(ctx, key)
	if err := f.store.EraseAll(ectx, key); err != nil {
		f.unnamedLeft.Add(1)
		log.Printf("icbfs: filesystem %s: a failed create's objects under %s were not erased (left, unnamed, until erased by hand): %v", f.id, key, err)
	}
}

// UnnamedLeft is how many failed creates' objects this process could not
// erase (eraseUnnamed), each logged with its key. Nothing in icbfs finds
// them afterwards: fs check lists a current one as unreachable (not one
// behind a delete marker), DiskUsage counts only a current one, and no
// sweep looks for them. An operator erases one by its logged key: every
// version under that key prefix (the store's own console, or EraseAll).
func (f *Filesystem) UnnamedLeft() int64 { return f.unnamedLeft.Load() }

// Mknod creates a FIFO, a Unix socket, or a character or block device (typ
// TypeFifo, TypeSocket, TypeCharDevice or TypeBlockDevice); rdev is stored
// only for devices.
//
// It has the same two objects as a file (an empty content object that is
// never written again, and .metadata), so Stat, SetAttr and TouchAtime work
// unchanged. The kernel serves these types' I/O itself, so there is no
// OpenFile and no ETag.
func (f *Filesystem) Mknod(ctx context.Context, dirKey, name string, mode uint32, typ EntryType, rdev, uid, gid uint32) (string, Attr, error) {
	if err := f.checkWritable(); err != nil {
		return "", Attr{}, err
	}
	if err := f.checkName(name); err != nil {
		return "", Attr{}, err
	}
	newUUID, err := f.newKey(ctx)
	if err != nil {
		return "", Attr{}, err
	}
	contentObj, err := f.store.Put(ctx, newUUID, bytes.NewReader(nil), nil, "")
	if err != nil {
		return "", Attr{}, err
	}

	attr := Attr{Mode: mode, Uid: uid, Gid: gid, Nlink: 1, Ctime: time.Now()}
	if typ == TypeCharDevice || typ == TypeBlockDevice {
		attr.Rdev = rdev
	}
	if err := f.inheritACLs(ctx, dirKey, &attr, false); err != nil {
		_ = f.store.Delete(ctx, newUUID)
		return "", Attr{}, err
	}
	metaData, err := f.encodeMetadata(ctx, attr)
	if err != nil {
		_ = f.store.Delete(ctx, newUUID)
		return "", Attr{}, err
	}
	metaObj, err := f.store.Put(ctx, metadataObjectKey(newUUID), bytes.NewReader(metaData), nil, "")
	if err != nil {
		_ = f.store.Delete(ctx, newUUID)
		return "", Attr{}, err
	}

	if err := f.insertEntry(ctx, dirKey, name, newUUID, typ); err != nil {
		_ = f.store.Delete(ctx, newUUID)
		_ = f.store.Delete(ctx, metadataObjectKey(newUUID))
		return "", Attr{}, err
	}
	if err := f.touchDir(ctx, dirKey); err != nil {
		return "", Attr{}, err
	}
	// Exactly what a Stat of the new item will say (see Create).
	created, err := combineFileAttr(newUUID, metaData, metaObj.LastModified, contentObj)
	if err != nil {
		return "", Attr{}, err
	}
	return newUUID, created, nil
}

// Symlink creates a new symlink named name inside dirKey, pointing at
// target. The target string is stored as the object's content; mode/
// uid/gid/nlink live in metadataObjectKey, same as for a regular file.
func (f *Filesystem) Symlink(ctx context.Context, dirKey, name, target string, uid, gid uint32) (string, Attr, error) {
	if err := f.checkWritable(); err != nil {
		return "", Attr{}, err
	}
	if err := f.checkName(name); err != nil {
		return "", Attr{}, err
	}
	newUUID, err := f.newKey(ctx)
	if err != nil {
		return "", Attr{}, err
	}
	contentObj, err := f.store.Put(ctx, newUUID, bytes.NewReader([]byte(target)), nil, "")
	if err != nil {
		return "", Attr{}, err
	}

	attr := Attr{Mode: 0777, Uid: uid, Gid: gid, Nlink: 1, Ctime: time.Now()}
	metaData, err := f.encodeMetadata(ctx, attr)
	if err != nil {
		_ = f.store.Delete(ctx, newUUID)
		return "", Attr{}, err
	}
	metaObj, err := f.store.Put(ctx, metadataObjectKey(newUUID), bytes.NewReader(metaData), nil, "")
	if err != nil {
		_ = f.store.Delete(ctx, newUUID)
		return "", Attr{}, err
	}

	if err := f.insertEntry(ctx, dirKey, name, newUUID, TypeSymlink); err != nil {
		_ = f.store.Delete(ctx, newUUID)
		_ = f.store.Delete(ctx, metadataObjectKey(newUUID))
		return "", Attr{}, err
	}
	if err := f.touchDir(ctx, dirKey); err != nil {
		return "", Attr{}, err
	}
	// Exactly what a Stat of the new item will say (see Create).
	created, err := combineFileAttr(newUUID, metaData, metaObj.LastModified, contentObj)
	if err != nil {
		return "", Attr{}, err
	}
	return newUUID, created, nil
}

// Readlink returns a symlink's target.
func (f *Filesystem) Readlink(ctx context.Context, key string) (string, error) {
	body, _, err := f.store.Get(objstore.CacheContent(ctx), key)
	if err != nil {
		return "", mapNotFound(err)
	}
	defer body.Close()
	data, err := io.ReadAll(body)
	if err != nil {
		return "", err
	}
	return string(data), nil
}

const nlinkZero = 0

// adjustNlink changes uuid's link count by delta, a conditional
// read-modify-write of its .metadata. At zero it first writes nlink=0 under
// the same condition, so a concurrent Link either sees the tombstone or
// loses the race and retries; it never revives an item this call is
// deleting. Then it deletes the item's objects.
func (f *Filesystem) adjustNlink(ctx context.Context, uuid string, delta int) (deleted bool, err error) {
	deleted, _, err = f.adjustNlinkAttr(ctx, uuid, delta)
	return deleted, err
}

// adjustNlinkAttr is adjustNlink that also returns, when it deleted the
// item, the attributes the item had: what its trash entry records.
func (f *Filesystem) adjustNlinkAttr(ctx context.Context, uuid string, delta int) (deleted bool, last Attr, err error) {
	mk := metadataObjectKey(uuid)
	for attempt := 0; attempt < maxTreeRetries; attempt++ {
		retryPause(ctx, attempt)
		body, obj, err := f.store.Get(ctx, mk)
		if err != nil {
			return false, Attr{}, mapNotFound(err)
		}
		data, readErr := io.ReadAll(body)
		body.Close()
		if readErr != nil {
			return false, Attr{}, readErr
		}
		attr, err := decodeFileMetadata(data)
		if err != nil {
			return false, Attr{}, err
		}
		if attr.Nlink == nlinkZero {
			// Already tombstoned by a prior/concurrent Unlink; nothing to
			// resurrect, and nothing further for a decrement to do either.
			return false, Attr{}, ErrNotFound
		}
		newNlink := int(attr.Nlink) + delta
		attr.Ctime = time.Now() // a link count change is a status change

		if newNlink <= 0 {
			attr.Nlink = nlinkZero
			tomb, err := f.encodeMetadata(ctx, attr)
			if err != nil {
				return false, Attr{}, err
			}
			_, err = f.store.Put(ctx, mk, bytes.NewReader(tomb), nil, obj.ETag)
			if objstore.IsPreconditionFailed(err) {
				continue
			}
			if err != nil {
				return false, Attr{}, err
			}
			// This call wrote the zero, so no Link can get past it:
			// deleting is safe now.
			f.deleteUnlessOpen(ctx, uuid, attr.Streams)
			return true, attr, nil
		}

		attr.Nlink = uint32(newNlink)
		updated, err := f.encodeMetadata(ctx, attr)
		if err != nil {
			return false, Attr{}, err
		}
		_, err = f.store.Put(ctx, mk, bytes.NewReader(updated), nil, obj.ETag)
		if objstore.IsPreconditionFailed(err) {
			continue
		}
		return false, Attr{}, err
	}
	return false, Attr{}, fmt.Errorf("adjust nlink %s: exceeded %d retries", uuid, maxTreeRetries)
}

// updateFileMetadata applies mutate to a file's or symlink's .metadata
// under compare-and-swap, retrying on a lost race, so concurrent chmod,
// chown and link serialize instead of losing each other. Any change through
// it is a status change (see writeMetadata).
func (f *Filesystem) updateFileMetadata(ctx context.Context, uuid string, mutate func(*Attr)) (Attr, error) {
	if err := f.writeMetadata(ctx, uuid, true, mutate); err != nil {
		return Attr{}, err
	}
	return f.statFile(ctx, uuid)
}

// updateDirMetadata is updateFileMetadata for a directory.
func (f *Filesystem) updateDirMetadata(ctx context.Context, key string, mutate func(*Attr)) (Attr, error) {
	if err := f.writeMetadata(ctx, key, true, mutate); err != nil {
		return Attr{}, err
	}
	return f.statDir(ctx, key)
}

// updateMetadata is updateDirMetadata or updateFileMetadata, by type.
func (f *Filesystem) updateMetadata(ctx context.Context, key string, typ EntryType, mutate func(*Attr)) (Attr, error) {
	if typ == TypeDir {
		return f.updateDirMetadata(ctx, key, mutate)
	}
	return f.updateFileMetadata(ctx, key, mutate)
}

// writeMetadata applies mutate to key's .metadata under CAS, retrying on
// a lost race. statusChange stamps ctime with the time of the write;
// every change is one except a read's atime update (TouchAtime).
func (f *Filesystem) writeMetadata(ctx context.Context, key string, statusChange bool, mutate func(*Attr)) error {
	return f.writeMetadataIf(ctx, key, statusChange, func(a *Attr) bool { mutate(a); return true })
}

// writeMetadataIf is writeMetadata whose mutate can decline (false), and
// then nothing is written. A write that isn't a status change keeps the
// record's ctime: one with none stored gets its current one, the
// record's own LastModified, so the write can't move it.
func (f *Filesystem) writeMetadataIf(ctx context.Context, key string, statusChange bool, mutate func(*Attr) bool) error {
	_, _, err := f.writeMetadataRead(ctx, key, statusChange, mutate)
	return err
}

// writeMetadataRead is writeMetadataIf returning what it wrote and the
// store's description of it (nil, nil if mutate declined).
func (f *Filesystem) writeMetadataRead(ctx context.Context, key string, statusChange bool, mutate func(*Attr) bool) ([]byte, *objstore.Object, error) {
	mk := metadataObjectKey(key)
	for attempt := 0; attempt < maxTreeRetries; attempt++ {
		retryPause(ctx, attempt)
		body, obj, err := f.store.Get(ctx, mk)
		if err != nil {
			return nil, nil, mapNotFound(err)
		}
		data, readErr := io.ReadAll(body)
		body.Close()
		if readErr != nil {
			return nil, nil, readErr
		}
		attr, err := decodeFileMetadata(data)
		if err != nil {
			return nil, nil, err
		}
		if !mutate(&attr) {
			return nil, nil, nil
		}
		if statusChange {
			attr.Ctime = time.Now()
		} else if attr.Ctime.IsZero() {
			attr.Ctime = obj.LastModified
		}
		newData, err := f.encodeMetadata(ctx, attr)
		if err != nil {
			return nil, nil, err
		}
		written, err := f.store.Put(objstore.Over(objstore.Replacing(ctx, obj.VersionID), obj), mk, bytes.NewReader(newData), nil, obj.ETag)
		if objstore.IsPreconditionFailed(err) {
			continue
		}
		if err != nil {
			return nil, nil, err
		}
		return newData, written, nil
	}
	return nil, nil, fmt.Errorf("update metadata %s: exceeded %d retries", key, maxTreeRetries)
}

// touchDir records that an entry was added to or removed from the
// directory at key: its mtime and ctime become now. For an ordinary
// change it's best effort, like TouchAtime: the entry change itself has
// happened, and failing it over a timestamp would misreport it. A change
// under a declared time (a mirror's) is the folder's history, and fails
// without it.
func (f *Filesystem) touchDir(ctx context.Context, key string) error {
	// A directory an entry change wrote dated at its newest state
	// (lateDating) has its .metadata dated there too.
	if t, ok := presentDate(ctx, key); ok {
		ctx = objstore.WithDeclaredTime(ctx, t)
	}
	// One instant for both: a status-change write stamps ctime when it
	// writes, after reading the .metadata, a round trip later than this,
	// so the two fell in different seconds whenever one ticked over in
	// between (pjdfstest link/00.t on S3, where the round trip is long).
	now := time.Now()
	mtime := now
	if t, ok := objstore.DeclaredTime(ctx); ok {
		mtime = t
	}
	err := f.writeMetadata(ctx, key, false, func(a *Attr) {
		a.Mtime = mtime
		a.Ctime = now
	})
	if _, dated := objstore.DeclaredTime(ctx); !dated {
		return nil
	}
	return err
}

// touchCtime records a status change to the file or directory at key
// that changed nothing else in its .metadata (a rename). Best effort,
// like touchDir.
func (f *Filesystem) touchCtime(ctx context.Context, key string) {
	_ = f.writeMetadata(ctx, key, true, func(*Attr) {})
}

// SetWindowsAttributes stores a file's or symlink's ReadOnly, Hidden,
// System and Archive bits, whatever the primary mode. Whether they or the
// POSIX mode is authoritative when read is the caller's decision, by
// primary mode.
func (f *Filesystem) SetWindowsAttributes(ctx context.Context, uuid string, typ EntryType, bits uint32) (Attr, error) {
	if err := f.checkWritable(); err != nil {
		return Attr{}, err
	}
	return f.updateMetadata(ctx, uuid, typ, func(a *Attr) {
		a.WindowsAttrs, a.HasWindowsAttrs = bits&windowsAttrMask, true
	})
}

// MarkWindowsDirSymlink records that symlink uuid is a Windows directory
// symlink (see Attr.WindowsDirSymlink).
func (f *Filesystem) MarkWindowsDirSymlink(ctx context.Context, uuid string) (Attr, error) {
	if err := f.checkWritable(); err != nil {
		return Attr{}, err
	}
	return f.updateFileMetadata(ctx, uuid, func(a *Attr) {
		a.WindowsDirSymlink = true
	})
}

// SetWindowsCreateMetadata stores a new file's or directory's Windows
// attribute bits and, when sddl is non-nil, its security descriptor, in
// one metadata write — what a Windows create needs, without a separate
// round trip for each.
func (f *Filesystem) SetWindowsCreateMetadata(ctx context.Context, uuid string, typ EntryType, bits uint32, sddl []byte) (Attr, error) {
	if err := f.checkWritable(); err != nil {
		return Attr{}, err
	}
	return f.updateMetadata(ctx, uuid, typ, func(a *Attr) {
		a.WindowsAttrs, a.HasWindowsAttrs = bits&windowsAttrMask, true
		if sddl != nil {
			a.WindowsSDDL = sddl
		}
	})
}

// SetWindowsACL stores a file's, symlink's or directory's Windows
// security descriptor, as SDDL (see Attr.WindowsACL).
func (f *Filesystem) SetWindowsACL(ctx context.Context, uuid string, typ EntryType, sddl []byte) (Attr, error) {
	if err := f.checkWritable(); err != nil {
		return Attr{}, err
	}
	return f.updateMetadata(ctx, uuid, typ, func(a *Attr) {
		a.WindowsSDDL = sddl
	})
}

// SetAppData sets (or, with a nil value, removes) one entry of the data
// icbfs's own tools keep about an item (Attr.App), never visible through
// a mount. App data is icbfs's bookkeeping, not a change to the item:
// like an access time or checksums, writing it doesn't move ctime.
func (f *Filesystem) SetAppData(ctx context.Context, uuid string, typ EntryType, key string, value []byte) error {
	return f.SetItemInfo(ctx, uuid, typ, ItemInfo{App: map[string][]byte{key: value}})
}

// ItemInfo is what SetItemInfo records about an item in one metadata
// write. Every field is optional: nil, or an empty map, leaves that part
// as it is.
type ItemInfo struct {
	// Mtime is the item's time at the source it was copied from: for a
	// file an override tied to the content version ContentETag, so a later
	// real write puts mtime back to the content's (as SetAttr's does); for
	// a directory its mtime.
	Mtime *time.Time
	// Btime is the item's creation time, which stays through later writes.
	Btime *time.Time
	// ContentETag names the content version Mtime and Checksums are for.
	ContentETag string
	// Mode is the item's permission bits (its access ACL follows, as with
	// chmod); WindowsAttrs its ReadOnly, Hidden, System and Archive bits.
	Mode         *uint32
	WindowsAttrs *uint32
	// App is app data to set; a nil value removes the key.
	App map[string][]byte
	// Checksums are content version ContentETag's.
	Checksums *Checksums
}

// SetItemInfo records info about an item in one metadata write, so a sync
// daemon's write costs one metadata write, not one per field. A time or
// a mode is a change to the item and moves ctime; app data and checksums
// are icbfs's bookkeeping and don't. It returns no attributes, so it
// costs no stat: a caller that wants them asks. A directory's record
// changed under a declared time behind its newest state is written into
// its present, dated at that state, where ctx asks for it
// (recordDating).
func (f *Filesystem) SetItemInfo(ctx context.Context, uuid string, typ EntryType, info ItemInfo) error {
	if err := f.checkWritable(); err != nil {
		return err
	}
	if info.Empty() {
		return nil
	}
	statusChange := info.Mtime != nil || info.Btime != nil || info.Mode != nil || info.WindowsAttrs != nil
	if typ == TypeDir {
		var err error
		if ctx, err = f.recordDating(ctx, uuid); err != nil {
			return err
		}
	}
	return f.writeMetadata(ctx, uuid, statusChange, func(a *Attr) { info.apply(a, typ) })
}

// SetInfoWith is SetItemInfo for an item whose object the caller holds
// as current: a file's content version (as a write just returned it, or
// Attr.ContentVersion; info.ContentETag is taken to be its), a
// directory's root block (Attr.ContentVersion). The attributes it
// returns are built from what it wrote and that, with no stat.
func (f *Filesystem) SetInfoWith(ctx context.Context, key string, typ EntryType, current *objstore.Object, info ItemInfo) (Attr, error) {
	if err := f.checkWritable(); err != nil {
		return Attr{}, err
	}
	if typ != TypeDir {
		info.ContentETag = current.ETag
	}
	statusChange := info.Mtime != nil || info.Btime != nil || info.Mode != nil || info.WindowsAttrs != nil
	if typ == TypeDir {
		var err error
		if ctx, err = f.recordDating(ctx, key); err != nil {
			return Attr{}, err
		}
	}
	data, obj, err := f.writeMetadataRead(ctx, key, statusChange, func(a *Attr) bool { info.apply(a, typ); return true })
	if err != nil {
		return Attr{}, err
	}
	if typ == TypeDir {
		return combineDirAttr(key, data, obj.LastModified, current)
	}
	return combineFileAttr(key, data, obj.LastModified, current)
}

// Empty reports whether info records nothing.
func (info ItemInfo) Empty() bool {
	return info.Mtime == nil && info.Btime == nil && info.Mode == nil && info.WindowsAttrs == nil && len(info.App) == 0 && info.Checksums == nil
}

// apply records info in a.
func (info ItemInfo) apply(a *Attr, typ EntryType) {
	if info.Btime != nil {
		a.Btime = *info.Btime
	}
	if info.Mtime != nil {
		a.Mtime = *info.Mtime
		if typ != TypeDir {
			a.mtimeOverrideETag = info.ContentETag
		}
	}
	if info.Mode != nil {
		a.Mode = *info.Mode
		chmodACL(a, *info.Mode)
	}
	if info.WindowsAttrs != nil {
		a.WindowsAttrs, a.HasWindowsAttrs = *info.WindowsAttrs&windowsAttrMask, true
	}
	for k, v := range info.App {
		if v == nil {
			delete(a.App, k)
			continue
		}
		if a.App == nil {
			a.App = make(map[string][]byte)
		}
		a.App[k] = v
	}
	if info.Checksums != nil {
		if a.Checksums == nil {
			a.Checksums = map[string]Checksums{}
		}
		a.Checksums[info.ContentETag] = *info.Checksums
	}
}

// SetGenericReparseData stores a file's raw, non-symlink reparse point
// buffer as is (see Attr.GenericReparse).
func (f *Filesystem) SetGenericReparseData(ctx context.Context, uuid string, buf []byte) (Attr, error) {
	if err := f.checkWritable(); err != nil {
		return Attr{}, err
	}
	return f.updateFileMetadata(ctx, uuid, func(a *Attr) {
		a.Reparse = buf
	})
}

// DeleteGenericReparseData removes a file's non-symlink reparse point
// buffer, if any (FSCTL_DELETE_REPARSE_POINT), making it an ordinary file
// again.
func (f *Filesystem) DeleteGenericReparseData(ctx context.Context, uuid string) (Attr, error) {
	if err := f.checkWritable(); err != nil {
		return Attr{}, err
	}
	return f.updateFileMetadata(ctx, uuid, func(a *Attr) {
		a.Reparse = nil
	})
}

// Link creates a hard link named name inside dirKey, pointing at the
// existing node targetUUID/targetType, incrementing its nlink via the
// CAS-protected metadataObjectKey object. The name goes in first: a link
// that stops before the count leaves it one short, so deleting the last
// name it counts sends the item to the trash (restorable); the other way,
// one over, the item would outlive its names, untrashed and unreachable.
func (f *Filesystem) Link(ctx context.Context, dirKey, name, targetUUID string, targetType EntryType) (Attr, error) {
	if err := f.checkWritable(); err != nil {
		return Attr{}, err
	}
	if err := f.checkName(name); err != nil {
		return Attr{}, err
	}
	if err := f.insertEntry(ctx, dirKey, name, targetUUID, targetType); err != nil {
		return Attr{}, err
	}
	if _, err := f.adjustNlink(ctx, targetUUID, +1); err != nil {
		if _, uerr := f.removeEntryIf(ctx, dirKey, name, func(e block.Entry) error {
			if e.UUID != targetUUID {
				return ErrExists
			}
			return nil
		}); uerr != nil {
			return Attr{}, fmt.Errorf("link %s: %w; and taking the name back: %v (it isn't counted)", name, err, uerr)
		}
		return Attr{}, err
	}
	if err := f.touchDir(ctx, dirKey); err != nil {
		return Attr{}, err
	}
	return f.Stat(ctx, targetUUID, targetType)
}

// Unlink removes a non-directory entry named name from dirKey,
// decrementing the target's nlink via the CAS-protected metadataObjectKey
// object and deleting its blob once the count reaches zero.
func (f *Filesystem) Unlink(ctx context.Context, dirKey, name string) error {
	if err := f.checkWritable(); err != nil {
		return err
	}
	if err := f.checkNameLength(name); err != nil {
		return err
	}
	// The trash entry first, if this is the last name (trashFirst): in
	// the walk that removes the name, once it has found the item and
	// before the block that drops it is written.
	var pending *pendingTrash
	entry, err := f.removeEntryIf(ctx, dirKey, name, func(e block.Entry) error {
		if e.Type == TypeDir {
			return ErrIsDir
		}
		if pending != nil && pending.e.ItemID == e.UUID {
			return nil // a retry of the block's write, for the same item
		}
		pending.cancel(ctx, f) // the name names another item now
		var err error
		pending, err = f.trashFirst(ctx, e, dirKey, name, nil)
		return err
	})
	if err != nil {
		pending.cancel(ctx, f)
		return err
	}
	var before *objstore.Object
	if pending == nil {
		before, _ = f.store.Head(ctx, entry.UUID) // for an entry after all, should this be the last name
	}
	touched := f.touchDir(ctx, dirKey) // reported once the item's own steps are done

	deleted, last, err := f.adjustNlinkAttr(ctx, entry.UUID, -1)
	if err != nil && !errors.Is(err, ErrNotFound) {
		return err
	}
	switch {
	case deleted && pending == nil:
		// Its other name went at the same time.
		var size int64
		var version string
		if before != nil {
			size, version = before.Size, before.VersionID
		}
		if err := f.recordTrash(ctx, entry.UUID, entry.Type, dirKey, name, size, version, last.App[AppDriveOrigin]); err != nil {
			return err
		}
	case !deleted:
		pending.cancel(ctx, f) // a name was added meanwhile: the item stays
	}
	return touched
}

// Rmdir removes an empty directory named name from dirKey.
func (f *Filesystem) Rmdir(ctx context.Context, dirKey, name string) error {
	if err := f.checkWritable(); err != nil {
		return err
	}
	if err := f.checkNameLength(name); err != nil {
		return err
	}
	entry, ok, err := f.findInTree(ctx, dirKey, name)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}
	if entry.Type != TypeDir {
		return ErrNotDir
	}

	children, err := f.collectEntries(ctx, entry.UUID)
	if err != nil {
		return err
	}
	if len(children) > 0 {
		return ErrNotEmpty
	}

	dirAttr, err := f.statDir(ctx, entry.UUID)
	if err != nil {
		return err
	}
	pending, err := f.trashFirst(ctx, entry, dirKey, name, &dirAttr)
	if err != nil {
		return err
	}
	if _, err := f.removeEntry(ctx, dirKey, name); err != nil {
		pending.cancel(ctx, f)
		return err
	}
	touched := f.touchDir(ctx, dirKey) // reported once the directory is deleted
	if err := f.store.Delete(ctx, entry.UUID); err != nil {
		return err
	}
	f.deleteStreamObjects(ctx, entry.UUID, dirAttr.Streams)
	if err := f.store.Delete(ctx, metadataObjectKey(entry.UUID)); err != nil && !objstore.IsNotFound(err) {
		return err
	}
	return touched
}

// dirContains reports whether targetUUID is ancestorUUID or anywhere under
// it, so Rename can refuse to move a directory into itself (EINVAL). There
// are no parent pointers, so it walks down from ancestorUUID.
func (f *Filesystem) dirContains(ctx context.Context, ancestorUUID, targetUUID string) (bool, error) {
	if ancestorUUID == targetUUID {
		return true, nil
	}
	entries, err := f.collectEntries(ctx, ancestorUUID)
	if err != nil {
		return false, err
	}
	for _, e := range entries {
		if e.Type != TypeDir {
			continue
		}
		found, err := f.dirContains(ctx, e.UUID, targetUUID)
		if err != nil {
			return false, err
		}
		if found {
			return true, nil
		}
	}
	return false, nil
}

// Rename moves the entry oldName in oldDirKey to newName in newDirKey (the
// same directory if the keys are equal), with rename(2)'s semantics.
//
// replace false is RENAME_NOREPLACE (FUSE's flag; WinFsp's replaceIfExist).
// Otherwise an existing target is replaced as rename(2) says: a file can't
// replace a non-empty directory or the other way round, and two names for
// the same object are a no-op either way.
//
// Remove and insert are separate conditional writes, not one transaction,
// so a concurrent reader can briefly see the entry in neither place.
func (f *Filesystem) Rename(ctx context.Context, oldDirKey, oldName, newDirKey, newName string, replace bool) error {
	if err := f.checkWritable(); err != nil {
		return err
	}
	if err := f.checkNameLength(oldName); err != nil {
		return err
	}
	if err := f.checkName(newName); err != nil {
		return err
	}
	if oldDirKey == newDirKey && oldName == newName {
		return nil
	}

	entry, ok, err := f.findInTree(ctx, oldDirKey, oldName)
	if err != nil {
		return err
	}
	if !ok {
		return ErrNotFound
	}

	if entry.Type == TypeDir {
		contains, err := f.dirContains(ctx, entry.UUID, newDirKey)
		if err != nil {
			return err
		}
		if contains {
			return ErrInvalidRename
		}
	}

	existing, existingOK, err := f.findInTree(ctx, newDirKey, newName)
	if err != nil {
		return err
	}
	if existingOK {
		if existing.UUID == entry.UUID {
			// Two names for the same object (or, in one directory, the same
			// entry): rename(2) does nothing and succeeds, whatever replace
			// says. Unless the two names are a rename stopped between them
			// (moveEntry adds the new name first): then the rename is
			// finished, and the old name goes (finishRename).
			return f.finishRename(ctx, entry, oldDirKey, oldName, newDirKey, newName)
		}
		if !replace {
			return ErrExists
		}
		if existing.Type == TypeDir {
			if entry.Type != TypeDir {
				return ErrIsDir
			}
			children, err := f.collectEntries(ctx, existing.UUID)
			if err != nil {
				return err
			}
			if len(children) > 0 {
				return ErrNotEmpty
			}
			replaced, err := f.statDir(ctx, existing.UUID)
			if err != nil {
				return err
			}
			pending, err := f.trashFirst(ctx, existing, newDirKey, newName, &replaced)
			if err != nil {
				return err
			}
			if _, err := f.removeEntry(ctx, newDirKey, newName); err != nil {
				pending.cancel(ctx, f)
				return err
			}
			if err := f.store.Delete(ctx, existing.UUID); err != nil {
				return err
			}
			if err := f.store.Delete(ctx, metadataObjectKey(existing.UUID)); err != nil && !objstore.IsNotFound(err) {
				return err
			}
		} else {
			if entry.Type == TypeDir {
				return ErrNotDir
			}
			pending, err := f.trashFirst(ctx, existing, newDirKey, newName, nil)
			if err != nil {
				return err
			}
			var before *objstore.Object
			if pending == nil {
				before, _ = f.store.Head(ctx, existing.UUID)
			}
			if _, err := f.removeEntry(ctx, newDirKey, newName); err != nil {
				pending.cancel(ctx, f)
				return err
			}
			deleted, last, err := f.adjustNlinkAttr(ctx, existing.UUID, -1)
			if err != nil && !errors.Is(err, ErrNotFound) {
				return err
			}
			switch {
			case deleted && pending == nil:
				var size int64
				var version string
				if before != nil {
					size, version = before.Size, before.VersionID
				}
				if err := f.recordTrash(ctx, existing.UUID, existing.Type, newDirKey, newName, size, version, last.App[AppDriveOrigin]); err != nil {
					return err
				}
			case !deleted:
				pending.cancel(ctx, f)
			}
		}
	}

	if err := f.moveEntry(ctx, entry, oldDirKey, oldName, newDirKey, newName); err != nil {
		return err
	}
	if err := f.touchDir(ctx, oldDirKey); err != nil {
		return err
	}
	if newDirKey != oldDirKey {
		if err := f.touchDir(ctx, newDirKey); err != nil {
			return err
		}
	}
	f.touchCtime(ctx, entry.UUID) // as Linux filesystems do
	return nil
}

// finishRename is Rename onto a name that already names entry's object.
// Two entries for one object that counts fewer links than that are a
// rename (or a move) stopped after its new name was written and before
// its old one went (moveEntry: the process killed between the two
// writes; docs/STATES.md IT-29 in interloc): asked again, the rename is
// finished, and the old name goes, written as the rename would have
// written it (dated, under a declared time, as any change). A directory
// has one name, always; a file with two links of its own (Link) keeps
// rename(2)'s answer: nothing is done. Two names for one entry in one
// directory (a name and its case) are the same entry: nothing is done.
func (f *Filesystem) finishRename(ctx context.Context, entry block.Entry, oldDirKey, oldName, newDirKey, newName string) error {
	if oldDirKey == newDirKey && block.EqualFold(oldName, newName) {
		return nil
	}
	if entry.Type != TypeDir {
		a, err := f.Stat(ctx, entry.UUID, entry.Type)
		if err != nil {
			return err
		}
		if a.Nlink > 1 {
			return nil // two links of its own: rename(2)'s no-op
		}
	}
	if _, err := f.removeEntryIf(ctx, oldDirKey, oldName, func(e block.Entry) error {
		if e.UUID != entry.UUID {
			return ErrExists // the old name names another object now: not ours to remove
		}
		return nil
	}); err != nil {
		if errors.Is(err, ErrNotFound) {
			return nil // gone meanwhile: the rename is whole
		}
		return err
	}
	if err := f.touchDir(ctx, oldDirKey); err != nil {
		return err
	}
	f.touchCtime(ctx, entry.UUID)
	return nil
}

// moveEntry gives entry, named oldName in oldDirKey, its new name: the new
// name first, then the old one goes, so a rename that stops in between
// leaves the item with both (and a delete of either sends it to the
// trash), never with neither. A name that differs only in case, in the
// same directory, would clash with the old one, so it goes the other way.
// An undo that fails is reported with the error that called for it.
func (f *Filesystem) moveEntry(ctx context.Context, entry block.Entry, oldDirKey, oldName, newDirKey, newName string) error {
	if oldDirKey == newDirKey && block.EqualFold(oldName, newName) {
		if _, err := f.removeEntry(ctx, oldDirKey, oldName); err != nil {
			return err
		}
		if err := f.insertEntry(ctx, newDirKey, newName, entry.UUID, entry.Type); err != nil {
			if uerr := f.insertEntry(ctx, oldDirKey, oldName, entry.UUID, entry.Type); uerr != nil {
				return fmt.Errorf("rename %s: %w; and putting its name back: %v (it has none)", oldName, err, uerr)
			}
			return err
		}
		return nil
	}
	if err := f.insertEntry(ctx, newDirKey, newName, entry.UUID, entry.Type); err != nil {
		return err
	}
	if _, err := f.removeEntry(ctx, oldDirKey, oldName); err != nil {
		if _, uerr := f.removeEntryIf(ctx, newDirKey, newName, func(e block.Entry) error {
			if e.UUID != entry.UUID {
				return ErrExists
			}
			return nil
		}); uerr != nil {
			return fmt.Errorf("rename %s: %w; and taking back its new name %s: %v (it has both)", oldName, err, newName, uerr)
		}
		return err
	}
	return nil
}

// ReadFile returns a regular file's whole content and attributes, fetching
// content and .metadata concurrently, and the content's ETag, so a caller
// that edits and writes back can make that write conditional on it.
func (f *Filesystem) ReadFile(ctx context.Context, key string) ([]byte, Attr, string, error) {
	if isStreamKey(key) {
		body, obj, err := f.store.Get(ctx, key)
		if err != nil {
			return nil, Attr{}, "", mapNotFound(err)
		}
		defer body.Close()
		data, err := io.ReadAll(body)
		if err != nil {
			return nil, Attr{}, "", err
		}
		return data, Attr{Nlink: 1, Size: obj.Size, Mtime: obj.LastModified, Ctime: obj.LastModified}, obj.ETag, nil
	}
	var data []byte
	var metaData []byte
	var metaLastModified time.Time
	var contentObj *objstore.Object
	var contentErr, metaErr error

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		body, obj, err := GetContent(ctx, f.store, key)
		if err != nil {
			contentErr = mapNotFound(err)
			return
		}
		defer body.Close()
		data, contentErr = io.ReadAll(body)
		contentObj = obj
	}()
	go func() {
		defer wg.Done()
		body, obj, err := f.store.Get(objstore.CacheContent(ctx), metadataObjectKey(key))
		if err != nil {
			metaErr = mapNotFound(err)
			return
		}
		defer body.Close()
		metaData, metaErr = io.ReadAll(body)
		metaLastModified = obj.LastModified
	}()
	wg.Wait()

	if contentErr != nil {
		return nil, Attr{}, "", contentErr
	}
	if metaErr != nil {
		return nil, Attr{}, "", metaErr
	}
	attr, err := combineFileAttr(key, metaData, metaLastModified, contentObj)
	if err != nil {
		return nil, Attr{}, "", err
	}
	return data, attr, contentObj.ETag, nil
}

// WriteFile replaces a regular file's whole content. Attributes are in
// .metadata and untouched, so the content object's LastModified is the
// file's mtime.
//
// ifMatch makes the write conditional on the content's current ETag, as
// objstore.Store.Put's does; empty means unconditional. It returns the
// version written (its ETag, so the next write can be conditional on this
// one without a read), and no attributes, so it costs no stat.
func (f *Filesystem) WriteFile(ctx context.Context, key string, data []byte, ifMatch string) (*objstore.Object, error) {
	if err := f.checkWritable(); err != nil {
		return nil, err
	}
	return f.store.Put(ctx, key, bytes.NewReader(data), nil, ifMatch)
}

// UnknownSize is WriteStream's size for a body whose length isn't known.
const UnknownSize int64 = -1

// WriteStream is WriteFile from a body of a known length, as it arrives:
// nothing spooled. A body that fits one part is read into memory and put;
// a larger one goes up in parts straight from the body, one part in memory
// at a time (objstore.StreamParts). A body shorter or longer than size
// fails the write, which then writes nothing. size past the max file size
// is ErrFileTooLarge before a byte is read.
//
// With size UnknownSize, the body goes up in parts as it arrives until it
// ends, whatever its length (objstore.StreamPartsUpTo), one part in
// memory at a time; one longer than the max file size fails the write.
// So does a body whose Read fails, even at what would have been its end:
// the upload is aborted and nothing is written, which is how a caller
// that learns only at the end that the write shouldn't be (a hash it
// sees go by) stops it.
func (f *Filesystem) WriteStream(ctx context.Context, key string, body io.Reader, size int64, ifMatch string) (*objstore.Object, error) {
	if err := f.checkWritable(); err != nil {
		return nil, err
	}
	if size == UnknownSize {
		return f.store.PutParts(ctx, key, objstore.StreamPartsUpTo(body, f.maxFileSize, f.partSize()), nil, ifMatch)
	}
	if size < 0 {
		return nil, ErrInvalidArgument
	}
	if size > f.maxFileSize {
		return nil, ErrFileTooLarge
	}
	partSize := f.partSize()
	if size <= partSize {
		data := make([]byte, size)
		if _, err := io.ReadFull(body, data); err != nil {
			return nil, fmt.Errorf("the body ended before its %d bytes: %w", size, io.ErrUnexpectedEOF)
		}
		var one [1]byte
		if n, _ := body.Read(one[:]); n > 0 {
			return nil, fmt.Errorf("the body is longer than its %d bytes", size)
		}
		return f.store.Put(ctx, key, bytes.NewReader(data), nil, ifMatch)
	}
	return f.store.PutParts(ctx, key, objstore.StreamParts(body, size, partSize), nil, ifMatch)
}

// WriteFrom is WriteFile from content the caller holds, read at offsets:
// a file of theirs is the scratch file, parts are read from it as they
// go up and read again if one is retried, and nothing is copied.
func (f *Filesystem) WriteFrom(ctx context.Context, key string, content io.ReaderAt, size int64, ifMatch string) (*objstore.Object, error) {
	if err := f.checkWritable(); err != nil {
		return nil, err
	}
	if size < 0 {
		return nil, ErrInvalidArgument
	}
	if size > f.maxFileSize {
		return nil, ErrFileTooLarge
	}
	partSize := f.partSize()
	if size <= partSize {
		return f.store.Put(ctx, key, io.NewSectionReader(content, 0, size), nil, ifMatch)
	}
	var parts []objstore.Part
	for off := int64(0); off < size; off += partSize {
		n := min(partSize, size-off)
		parts = append(parts, objstore.Part{Size: n, Body: io.NewSectionReader(content, off, n)})
	}
	return f.store.PutParts(ctx, key, parts, nil, ifMatch)
}

// SetAttr applies the given changes (each may be nil) to the node at key.
// typ must be the node's type (see Stat).
//
// For a directory, every change goes to its .metadata under
// compare-and-swap; size is ignored.
//
// For a file or symlink, a size change rewrites content through an OpenFile
// session (a real content change, so mtime moves); mode, uid and gid go
// through updateFileMetadata.
//
// mtime is an explicit override (SetFileTime, utimensat), with no content
// write. For a file it's tied to the content version it was set on and
// lapses at the next write, so mtime follows content again; that costs one
// Head per explicit set, nothing on the write path.
//
// btime is an explicit creation-time override (SetFileTime's CreationTime);
// unset, creation time is the one in the UUIDv7 key.
func (f *Filesystem) SetAttr(ctx context.Context, key string, typ EntryType, mode, uid, gid *uint32, size *int64, atime, mtime, btime *time.Time) (Attr, error) {
	if err := f.checkWritable(); err != nil {
		return Attr{}, err
	}
	// A negative size is invalid (truncate(2) says EINVAL); one past this
	// filesystem's limit is "file too large" (EFBIG) — pjdfstest probes
	// truncate(path, 999999999999999) and accepts either.
	if size != nil && *size < 0 {
		return Attr{}, ErrInvalidArgument
	}
	if size != nil && *size > f.maxFileSize {
		return Attr{}, ErrFileTooLarge
	}
	if typ == TypeDir {
		if mode == nil && uid == nil && gid == nil && atime == nil && mtime == nil && btime == nil {
			return f.statDir(ctx, key)
		}
		return f.updateDirMetadata(ctx, key, func(a *Attr) {
			if mode != nil {
				a.Mode = *mode
				chmodACL(a, *mode)
			}
			if uid != nil {
				a.Uid = *uid
			}
			if gid != nil {
				a.Gid = *gid
			}
			if atime != nil {
				a.Atime = *atime
			}
			if mtime != nil {
				a.Mtime = *mtime
			}
			if btime != nil {
				a.Btime = *btime
			}
		})
	}

	if size != nil {
		if err := f.truncate(ctx, key, *size); err != nil {
			return Attr{}, err
		}
	}

	var contentETag string
	if mtime != nil {
		// Tie the override to the current content version — see
		// combineFileAttr — and, if it has writes still to flush, to the
		// version they'll make.
		head, err := f.store.Head(ctx, key)
		if err != nil {
			return Attr{}, mapNotFound(err)
		}
		contentETag = head.ETag
		if c := f.openContent(key); c != nil {
			c.keepMtime(*mtime)
		}
	}
	if mode != nil || uid != nil || gid != nil || atime != nil || mtime != nil || btime != nil {
		return f.updateFileMetadata(ctx, key, func(a *Attr) {
			if mode != nil {
				a.Mode = *mode
				chmodACL(a, *mode)
			}
			if uid != nil {
				a.Uid = *uid
			}
			if gid != nil {
				a.Gid = *gid
			}
			if atime != nil {
				a.Atime = *atime
			}
			if mtime != nil {
				// a.Mtime here is only ever the override (see
				// combineFileAttr), so setting it is setting the override.
				a.Mtime = *mtime
				a.mtimeOverrideETag = contentETag
			}
			if btime != nil {
				a.Btime = *btime // likewise only ever the override here
			}
		})
	}

	return f.Stat(ctx, key, typ)
}

// TouchAtime records an access to key now, as the mount's AtimeMode says
// (SetAtime). Access layers call it after a real read or directory
// listing, never from stat, which must not change atime. Strict, a file's
// first read in each open session and every listing cost a metadata
// write; the other modes write far less often.
//
// A lost race against a concurrent chmod, chown or write just means this
// access time is superseded by that writer's version, which is fine for a
// best-effort field.
func (f *Filesystem) TouchAtime(ctx context.Context, key string, typ EntryType) error {
	if isStreamKey(key) || f.readOnly {
		return nil // a stream has no .metadata of its own; a read-only view records nothing
	}
	if f.atime == AtimeNever || (typ == TypeDir && f.noDirAtime) {
		return nil
	}
	now := time.Now()
	switch f.atime {
	case AtimeRelative:
		a, err := f.Stat(ctx, key, typ)
		if err != nil {
			return err
		}
		if !relatimeDue(a, now) {
			return nil
		}
	case AtimeHourly:
		// What this mount recorded within the hour needs no look at the
		// store: a folder listed or a file read again and again costs
		// nothing more.
		if f.atimeSeen(key, now) {
			return nil
		}
		a, err := f.Stat(ctx, key, typ)
		if err != nil {
			return err
		}
		if now.Sub(a.Atime) < atimeHour {
			f.atimeRecorded(key, a.Atime)
			return nil
		}
	}
	err := f.writeMetadataIf(objstore.KeepDate(ctx), key, false, func(a *Attr) bool {
		a.Atime = now
		return true
	})
	if err == nil && f.atime == AtimeHourly {
		f.atimeRecorded(key, now)
	}
	return err
}

// atimeSeen reports whether key's access time is known, from this mount,
// to be less than an hour old.
func (f *Filesystem) atimeSeen(key string, now time.Time) bool {
	f.atimeMu.Lock()
	defer f.atimeMu.Unlock()
	t, ok := f.atimeKnown[key]
	return ok && now.Sub(t) < atimeHour
}

// atimeRecorded remembers key's access time is t, dropping what's over an
// hour old once the memory grows, so it holds about an hour's worth.
func (f *Filesystem) atimeRecorded(key string, t time.Time) {
	f.atimeMu.Lock()
	defer f.atimeMu.Unlock()
	if f.atimeKnown == nil {
		f.atimeKnown = map[string]time.Time{}
	}
	if len(f.atimeKnown) >= 1<<16 {
		now := time.Now()
		for k, v := range f.atimeKnown {
			if now.Sub(v) >= atimeHour {
				delete(f.atimeKnown, k)
			}
		}
	}
	f.atimeKnown[key] = t
}

// truncate sets a file's size through an OpenFile, so the content is
// staged on local disk (a grow is a sparse extend there) and stored by the
// same CAS-retried flush as any other edit. If the file is open here, that
// is the content every open of it shares, so they all see the new size and
// none of them puts the old bytes back.
func (f *Filesystem) truncate(ctx context.Context, key string, size int64) error {
	o, err := f.Open(ctx, key)
	if err != nil {
		return err
	}
	defer o.Close()
	if err := o.Truncate(size); err != nil {
		return err
	}
	_, err = o.Flush(ctx)
	return err
}

// AtimeMode is when reads record an access time, as Linux's mount
// options: AtimeStrict on every read (strictatime), AtimeRelative only
// when the recorded one is no newer than the last change or a day old
// (relatime, Linux's default), AtimeNever not at all (noatime); and
// AtimeHourly, NTFS's rule when it keeps access times at all, only when
// the recorded one is more than an hour old (Windows mounts' default).
type AtimeMode int

const (
	AtimeStrict AtimeMode = iota
	AtimeRelative
	AtimeNever
	AtimeHourly
)

// atimeHour is AtimeHourly's granularity, NTFS's.
const atimeHour = time.Hour

// SetAtime sets when reads record access times; dirs false records none
// for directories (nodiratime). The default is AtimeStrict, with dirs.
func (f *Filesystem) SetAtime(mode AtimeMode, dirs bool) {
	f.atime, f.noDirAtime = mode, !dirs
}

// relatimeDue is relatime's rule: record an access if the item was never
// read, or its access time is no newer than its last modification or
// status change, or a day old.
func relatimeDue(a Attr, now time.Time) bool {
	return a.Atime.IsZero() || !a.Atime.After(a.Mtime) || !a.Atime.After(a.Ctime) || now.Sub(a.Atime) >= 24*time.Hour
}

func mapNotFound(err error) error {
	if err == nil {
		return nil
	}
	if objstore.IsNotFound(err) {
		return fmt.Errorf("%w: %v", ErrNotFound, err)
	}
	return err
}

// Close lets go of what the Filesystem holds on this machine: its own
// cache directory (made by its first open file in the temp directory) is
// removed (T82-16). A directory given with SetCacheOptions keeps its
// entries (only this process's working part of it goes), and one given
// with SetReadCache is the caller's to close, as is a cache shared from
// the live Filesystem a view of the past was made from (BootstrapViewOf). The caller closes the open files
// first: nothing may be in flight on a Filesystem when it is closed.
// After Close an open needing the disk cache fails; Close again does
// nothing.
func (f *Filesystem) Close() error {
	if !f.ownCache {
		return nil
	}
	return f.cache.close()
}
