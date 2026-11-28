package icbfsdrive

import (
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"time"

	"github.com/resurgentech/icbfs/internal/block"
	"github.com/resurgentech/icbfs/internal/icbfs"
	"github.com/resurgentech/icbfs/internal/objstore"
	"github.com/resurgentech/icbfs/pkg/drive"
)

// The tiers of a write of unknown length (drive.SpoolInMemory and
// drive.SpoolInFile are the mirror's): inMemoryWrite is the largest
// write sent from memory; a bigger body, up to inFileWrite, is spooled to
// a temporary file in the cache directory and written the way a mount
// writes a large file (in parts, through a scratch file); a bigger one
// still goes up in parts as it arrives (icbfs.UnknownSize), hashed on the
// way, after what was spooled. Variables, for the tests.
var (
	inMemoryWrite int64 = 2 << 20
	inFileWrite   int64 = 100 << 20
)

// writeTier, if set (a test hook), is told how each write's content
// goes: "memory", "file" or "stream" for a body of unknown length,
// "known" for one of known length, "from" for the caller's (WriteFrom).
var writeTier func(string)

func tier(name string) {
	if writeTier != nil {
		writeTier(name)
	}
}

// Write makes the body a file's content, creating the file if need be.
// With opts.Size the body goes to the store as it arrives (source);
// without, it is read first.
func (d *Drive) Write(ctx context.Context, p string, body io.Reader, cond drive.Condition, opts drive.WriteOptions) (drive.Item, error) {
	return d.write(ctx, p, writeSource{r: body, size: opts.Size}, cond, opts)
}

// WriteFrom is Write from content the caller holds (drive.FileWriter):
// parts are read from it at offsets as they go up, and nothing is copied.
func (d *Drive) WriteFrom(ctx context.Context, p string, content io.ReaderAt, size int64, cond drive.Condition, opts drive.WriteOptions) (drive.Item, error) {
	if opts.SameAs == nil && (content == nil || size < 0) {
		return drive.Item{}, fmt.Errorf("write from: no content: %w", drive.ErrInvalid)
	}
	return d.write(ctx, p, writeSource{at: content, size: size}, cond, opts)
}

var _ drive.FileWriter = (*Drive)(nil)

// writeSource is a write's content, one of three: a body of unknown length
// (r, size 0), read first, into memory or a temporary file, or, past
// inFileWrite, sent as it arrives after what was read; a body of
// known length (r, size), sent as it arrives, one part in memory at a
// time; or content the caller holds (at, size), read at offsets.
type writeSource struct {
	r    io.Reader
	at   io.ReaderAt
	size int64
	// upload, if set, is an upload's staged parts (parts.go), copied on
	// the store's side: no body.
	upload *icbfs.UploadSource
	// plan, with upload, is told the key before the first byte, and the
	// store's copy id before the first piece (drive.UploadWrite.Plan).
	plan func(ctx context.Context, p drive.UploadPlan) error
}

// streamed is whether the content goes to the store as it arrives, so
// that it can't be sent twice.
func (s writeSource) streamed() bool { return s.at == nil && s.size > 0 }

// putFunc writes content as key's new version if key is still at etag.
type putFunc func(ctx context.Context, key, etag string) (*objstore.Object, error)

func (d *Drive) write(ctx context.Context, p string, src writeSource, cond drive.Condition, opts drive.WriteOptions) (_ drive.Item, err error) {
	ctx, done, err := d.begin(ctx)
	if err != nil {
		return drive.Item{}, err
	}
	defer done(&err)
	if _, err := appData(opts.App, nil); err != nil { // refused before anything is written
		return drive.Item{}, err
	}
	var ref *refTarget
	if opts.SameAs != nil {
		src = writeSource{} // the body is ignored
		if ref, err = d.refTarget(ctx, *opts.SameAs, opts.Checksums); err != nil {
			return drive.Item{}, err
		}
	}
	parent, name, err := d.resolveParent(ctx, p, opts.Parents)
	if err != nil {
		return drive.Item{}, err
	}
	// The content is taken once the write is known to go ahead: a write
	// its condition refuses reads none of it (a mirror opens its source
	// only when it's read). A body of unknown length is read here; a
	// known one is sent by put as it arrives, and its checksums are known
	// only then (late); the caller's own content is summed here, a pass
	// over their file, and sent by put.
	var data []byte
	var spool *os.File
	var sp *drive.Spool
	var sums icbfs.Checksums
	var put putFunc
	var stream io.Reader // a body past inFileWrite, as it arrives
	var endErr error     // why stream stopped at its end
	late := false
	read := false
	readBody := func() error {
		if read {
			return nil
		}
		read = true
		switch {
		case ref != nil:
			// A stub, not bytes: its checksums are the target's, which
			// writing it records.
			put = func(ctx context.Context, key, etag string) (*objstore.Object, error) {
				obj, err := d.fs.PutRef(ctx, key, ref.key, ref.version, ref.sha256, etag)
				return obj, refErr(err)
			}
			return nil
		case src.upload != nil:
			// An upload's parts (T82-10): copied by the store, the
			// checksums made as they were staged.
			sums = src.upload.Sums
			put = func(ctx context.Context, key, etag string) (*objstore.Object, error) {
				if src.plan != nil {
					// T82-10 round 6 (AS-14, AS-15): the key before any
					// byte (a new file's when there is no etag: create's
					// put), and the store's copy id before its first piece.
					plan := drive.UploadPlan{Key: key, New: etag == ""}
					if err := src.plan(ctx, plan); err != nil {
						return nil, err
					}
					ctx = objstore.WithCopyStarted(ctx, func(id string) error {
						plan.Copy = id
						return src.plan(ctx, plan)
					})
				}
				return d.fs.WriteUpload(ctx, key, *src.upload, etag)
			}
		case src.at != nil:
			if src.size > d.fs.MaxFileSize() {
				return drive.ErrTooLarge
			}
			var err error
			if sums, err = icbfs.ChecksumsOf(io.NewSectionReader(src.at, 0, src.size)); err != nil {
				return err
			}
			tier("from")
			put = func(ctx context.Context, key, etag string) (*objstore.Object, error) {
				return d.fs.WriteFrom(ctx, key, src.at, src.size, etag)
			}
		case src.size > 0:
			if src.size > d.fs.MaxFileSize() {
				return drive.ErrTooLarge
			}
			tier("known")
			sum := icbfs.NewChecksummer()
			r := io.TeeReader(src.r, sum)
			late = true
			put = func(ctx context.Context, key, etag string) (*objstore.Object, error) {
				obj, err := d.fs.WriteStream(ctx, key, r, src.size, etag)
				if err == nil {
					sums = sum.Sum()
				}
				return obj, err
			}
			return nil
		default:
			var err error
			if sp, err = d.readBody(src.r); err != nil {
				return err
			}
			if sp.Streamed() {
				// Its checksums are known at its end, and checked then:
				// a mismatch fails the read, so the upload is aborted.
				stream = sp.Stream(func() error {
					sums = icbfs.Checksums{MD5: sp.MD5, SHA256: sp.SHA256}
					endErr = checkSums(opts.Checksums, sums)
					return endErr
				})
				put = func(ctx context.Context, key, etag string) (*objstore.Object, error) {
					return d.fs.WriteStream(ctx, key, stream, icbfs.UnknownSize, etag)
				}
				return nil
			}
			data, spool = sp.Bytes(), sp.File()
			sums = icbfs.Checksums{MD5: sp.MD5, SHA256: sp.SHA256}
		}
		return checkSums(opts.Checksums, sums)
	}
	defer func() { sp.Close() }()
	// streamErr is the error a write sent from stream failed with: the
	// end's own, if that's why.
	streamErr := func(err error) error {
		if stream != nil && endErr != nil {
			return endErr
		}
		return err
	}

	for attempt := 0; attempt < 3; attempt++ {
		// The first look starts from the block the parent's resolve
		// read; one after a race reads it again.
		lookup := d.step
		if attempt > 0 {
			lookup = d.lookupIn
		}
		e, a, lerr := lookup(ctx, parent, name)
		if lerr == nil {
			if e.Type != icbfs.TypeFile {
				return drive.Item{}, drive.ErrIsDir
			}
			n := parent.child(e, a)
			if err := d.check(ctx, n, needWrite); err != nil {
				return drive.Item{}, err
			}
			if err := d.lockCheck(ctx, n); err != nil {
				return drive.Item{}, err
			}
			cur, ok := a.ContentVersion()
			if !ok {
				head, err := d.fs.Store().Head(ctx, n.key)
				if err != nil {
					return drive.Item{}, mapErr(err)
				}
				cur = *head
			}
			if cond.IfNoneMatch || cond.IfMatch != "" && cond.IfMatch != cur.VersionID {
				return drive.Item{}, &drive.PreconditionError{Current: cur.VersionID}
			}
			if err := readBody(); err != nil {
				return drive.Item{}, err
			}
			written, err := d.writeContent(ctx, n.key, data, spool, put, cur.ETag)
			if err != nil {
				err = streamErr(err)
				if objstore.IsPreconditionFailed(err) {
					if cond.IfMatch != "" {
						now, _ := d.fs.Store().Head(ctx, n.key)
						current := ""
						if now != nil {
							current = now.VersionID
						}
						return drive.Item{}, &drive.PreconditionError{Current: current}
					}
					if src.streamed() || stream != nil {
						// The body went once and can't go again.
						return drive.Item{}, fmt.Errorf("another write landed first and a streamed body can't be sent again: %w", drive.ErrBusy)
					}
					continue // someone else wrote; an unconditional write just goes again
				}
				return drive.Item{}, mapErr(err)
			}
			if late {
				if err := checkSums(opts.Checksums, sums); err != nil {
					// Known only now, with the version written: it goes.
					_ = d.fs.Store().Erase(ctx, n.key, written.VersionID)
					return drive.Item{}, err
				}
			}
			if n.attr, err = d.afterWrite(ctx, n.key, n.path, written, opts, sums); err != nil {
				return drive.Item{}, err
			}
			d.changed(parent)
			return d.written(ctx, n), nil
		}
		if !errors.Is(mapErr(lerr), drive.ErrNotFound) {
			return drive.Item{}, mapErr(lerr)
		}
		if cond.IfMatch != "" {
			return drive.Item{}, &drive.PreconditionError{}
		}
		if err := d.check(ctx, parent, needAddFile); err != nil {
			return drive.Item{}, err
		}
		if err := readBody(); err != nil {
			return drive.Item{}, err
		}
		var n *node
		switch {
		case ref != nil:
			n, err = d.createRef(ctx, parent, name, ref, opts)
		case stream != nil:
			n, err = d.createStream(ctx, parent, name, stream, opts, &sums)
			err = streamErr(err)
		default:
			n, err = d.create(ctx, parent, name, data, spool, put, late, opts, &sums)
		}
		if errors.Is(err, icbfs.ErrExists) {
			if cond.IfNoneMatch {
				return drive.Item{}, &drive.PreconditionError{}
			}
			if stream != nil || src.streamed() {
				// The content went first, and the name was another
				// writer's by then: a body sent as it arrived can't go again.
				return drive.Item{}, fmt.Errorf("another write made the file first and a streamed body can't be sent again: %w", drive.ErrBusy)
			}
			continue // made meanwhile: write over it
		}
		if err != nil {
			return drive.Item{}, err
		}
		d.changed(parent)
		d.idPaths.put(n.key, n.path)
		return d.written(ctx, n), nil
	}
	return drive.Item{}, drive.ErrBusy
}

// written is file n's item as a write just left it: in source time its
// version is dated then, which its .version record will say once the
// operation is done.
func (d *Drive) written(ctx context.Context, n *node) drive.Item {
	t, ok := drive.SourceTime(ctx)
	if !ok {
		return d.item(ctx, n, true)
	}
	it := d.item(ctx, n, false)
	if obj, ok := n.attr.ContentVersion(); ok {
		it.Version = d.currentVersion(ctx, n, objstore.Dates{obj.VersionID: t})
	}
	return it
}

// refTarget is what a WriteOptions.SameAs names, checked: the version a
// stub of it names (the version itself, or, if that's a stub, its
// target: never a chain), and the SHA-256 the caller knows, if any.
type refTarget struct {
	key, version string
	sha256       []byte
}

// refTarget checks what r names before anything is written: the item is
// a file of this drive the profile may read (ErrForbidden), and its
// version exists and has, if recorded, the checksums the caller gives
// (in r, or the write's, want). A version it can't be is
// ErrRefUnavailable; the filesystem checks the rest as it writes the
// stub (PutRef, CreateWithRef: refErr).
func (d *Drive) refTarget(ctx context.Context, r drive.Ref, want *drive.Checksums) (*refTarget, error) {
	if r.ID == "" || r.Version == "" {
		return nil, fmt.Errorf("SameAs names no item or no version: %w", drive.ErrInvalid)
	}
	sha, err := hex.DecodeString(r.SHA256)
	if err != nil {
		return nil, fmt.Errorf("SameAs SHA-256 %q: %w", r.SHA256, drive.ErrInvalid)
	}
	unavailable := func(why string, args ...any) error {
		return fmt.Errorf("%s version %s: %s: %w", r.ID, r.Version, fmt.Sprintf(why, args...), drive.ErrRefUnavailable)
	}
	// r.Path is where the caller believes the item is (a mirror's
	// recorded place): tried first, and taken only for the item r.ID
	// names (resolve checks it); else the lookup by id, as without it.
	n, err := d.resolve(ctx, d.fs, drive.ItemRef{ID: r.ID, Path: r.Path})
	if errors.Is(err, drive.ErrNotFound) {
		return nil, unavailable("not an item of this drive") // another drive's or filesystem's, or gone
	}
	if errors.Is(err, drive.ErrNotSearched) && ctx.Err() == nil {
		// Not found within the search's budget, or the tree changed under
		// it: the caller writes the bytes in full (LC-3). A cut context is
		// a stop, which ends the write too.
		return nil, unavailable("could not be searched for: %v", err)
	}
	if err != nil {
		return nil, err
	}
	if n.typ != icbfs.TypeFile {
		return nil, unavailable("not a file")
	}
	if err := d.check(ctx, n, needRead); err != nil {
		return nil, err
	}
	obj, err := d.fs.Store().HeadVersion(ctx, n.key, r.Version)
	if objstore.IsNotFound(err) {
		return nil, unavailable("no such version")
	}
	if err != nil {
		return nil, mapErr(err)
	}
	if obj.Deleted {
		return nil, unavailable("a delete marker")
	}
	// A stub's .metadata records its target's checksums under its own
	// ETag, as any version's are.
	if sums, ok := n.attr.Checksums[obj.ETag]; ok {
		known := &drive.Checksums{SHA256: r.SHA256}
		for _, w := range []*drive.Checksums{known, want} {
			if err := checkSums(w, sums); err != nil {
				return nil, unavailable("%v", err)
			}
		}
	}
	if len(sha) == 0 && want != nil && want.SHA256 != "" {
		if sha, err = hex.DecodeString(want.SHA256); err != nil {
			return nil, fmt.Errorf("Checksums SHA-256 %q: %w", want.SHA256, drive.ErrInvalid)
		}
	}
	t := &refTarget{key: n.key, version: obj.VersionID, sha256: sha}
	if target, ok, err := icbfs.RefOf(obj); err != nil {
		return nil, unavailable("%v", err)
	} else if ok {
		t.key, t.version = target.Key, target.VersionID
	}
	return t, nil
}

// refErr is the filesystem's refusal of a stub's target as the drive's:
// ErrRefUnavailable, and nothing was written.
func refErr(err error) error {
	if errors.Is(err, icbfs.ErrRefTarget) || errors.Is(err, icbfs.ErrRefChecksum) || errors.Is(err, icbfs.ErrRefToRef) || errors.Is(err, icbfs.ErrBadRef) {
		return fmt.Errorf("%w (%v)", drive.ErrRefUnavailable, err)
	}
	return err
}

// createRef makes the file name in parent whose first version is a stub
// of ref's target (icbfs CreateWithRef), with what opts say recorded in
// the same write, as create does.
func (d *Drive) createRef(ctx context.Context, parent *node, name string, ref *refTarget, opts drive.WriteOptions) (*node, error) {
	sddl, mode, uid, gid := d.newOwnership(ctx, parent, false)
	info, err := d.writeInfo(ctx, opts, icbfs.Checksums{})
	if err != nil {
		return nil, err
	}
	key, attr, err := d.fs.CreateWithRef(ctx, parent.key, name, mode, uid, gid, sddl, info, ref.key, ref.version, ref.sha256)
	if err != nil {
		return nil, mapCreateErr(refErr(err))
	}
	if opts.Origin != nil {
		if err := d.recordOrigin(ctx, key, joinPath(parent.path, name), *opts.Origin, nil); err != nil {
			return nil, err
		}
	}
	return parent.child(block.Entry{Name: name, UUID: key, Type: icbfs.TypeFile}, attr), nil
}

// readBody reads up to the filesystem's max file size, through the
// drive library's spool (drive.NewSpool), by the write tiers: into
// memory when small, else into a temporary file, and past inFileWrite
// only so far, the rest to be streamed (Spool.Stream); and the content's
// checksums, as it goes by.
func (d *Drive) readBody(body io.Reader) (*drive.Spool, error) {
	sp, err := drive.NewSpool(body, drive.SpoolOptions{Dir: d.cfg.CacheDir, InMemory: inMemoryWrite, InFile: inFileWrite, Max: d.fs.MaxFileSize()})
	if err != nil {
		return nil, err
	}
	switch {
	case sp.Streamed():
		tier("stream")
	case sp.File() != nil:
		tier("file")
	default:
		tier("memory")
	}
	return sp, nil
}

// checkSums fails with ErrChecksum if a checksum the caller gave isn't
// the content's.
func checkSums(want *drive.Checksums, got icbfs.Checksums) error {
	if want == nil {
		return nil
	}
	if want.MD5 != "" && !strings.EqualFold(want.MD5, hex.EncodeToString(got.MD5)) {
		return fmt.Errorf("MD5 %s given, %x arrived: %w", want.MD5, got.MD5, drive.ErrChecksum)
	}
	if want.SHA256 != "" && !strings.EqualFold(want.SHA256, hex.EncodeToString(got.SHA256)) {
		return fmt.Errorf("SHA-256 %s given, %x arrived: %w", want.SHA256, got.SHA256, drive.ErrChecksum)
	}
	return nil
}

// toChecksums is c in the drive API's form; nil for none.
func toChecksums(c icbfs.Checksums) *drive.Checksums {
	if len(c.MD5) == 0 && len(c.SHA256) == 0 {
		return nil
	}
	return &drive.Checksums{MD5: hex.EncodeToString(c.MD5), SHA256: hex.EncodeToString(c.SHA256)}
}

// create makes the file name in parent with its content: in the same two
// writes when the content is in memory (icbfs CreateWith); a large one,
// spooled or sent as it arrives (put), written first, to the new file's
// key, and named only once it has landed (icbfs CreateWithContent, T82-10
// round 4). So a write that fails or is cut (a stop, mid-copy) leaves no
// name behind: a reader of the folder sees no file until the whole file;
// and nothing in the store either: every version under the new key is
// erased (round 5).
// sums are the content's, or, when late, become known as put sends it, and
// are checked before the name is made.
func (d *Drive) create(ctx context.Context, parent *node, name string, data []byte, spool *os.File, put putFunc, late bool, opts drive.WriteOptions, sums *icbfs.Checksums) (*node, error) {
	sddl, mode, uid, gid := d.newOwnership(ctx, parent, false)
	p := joinPath(parent.path, name)
	var key string
	var attr icbfs.Attr
	if spool == nil && put == nil {
		info, err := d.writeInfo(ctx, opts, *sums)
		if err != nil {
			return nil, err
		}
		if key, attr, err = d.fs.CreateWith(ctx, parent.key, name, mode, uid, gid, data, sddl, info); err != nil {
			return nil, mapCreateErr(err)
		}
	} else {
		if put == nil {
			st, err := spool.Stat()
			if err != nil {
				return nil, err
			}
			size := st.Size()
			put = func(ctx context.Context, key, etag string) (*objstore.Object, error) {
				return d.fs.WriteFrom(ctx, key, spool, size, etag)
			}
		}
		info, err := d.writeInfo(ctx, opts, icbfs.Checksums{})
		if err != nil {
			return nil, err
		}
		info.Checksums = sums // known by the time put returns, which is when they're recorded
		key, attr, err = d.fs.CreateWithContent(ctx, parent.key, name, mode, uid, gid, sddl, info, func(ctx context.Context, key string) (*objstore.Object, error) {
			written, err := put(ctx, key, "")
			if err != nil {
				return nil, mapErr(err)
			}
			if late {
				if err := checkSums(opts.Checksums, *sums); err != nil {
					// Known only now, with the content written to a key no
					// folder names: no name is made, and CreateWithContent
					// erases every version under the key (Azure refuses to
					// erase a current version one by one).
					return nil, err
				}
			}
			return written, nil
		})
		if err != nil {
			return nil, mapCreateErr(err)
		}
	}
	if opts.Origin != nil {
		if err := d.recordOrigin(ctx, key, p, *opts.Origin, nil); err != nil {
			return nil, err
		}
	}
	return parent.child(block.Entry{Name: name, UUID: key, Type: icbfs.TypeFile}, attr), nil
}

// createStream makes the file name in parent with its content sent from
// body as it arrives (icbfs CreateWithStream): nothing is written, the
// name included, unless the whole body is. sums are the content's once
// body has gone by, which is when they're recorded.
func (d *Drive) createStream(ctx context.Context, parent *node, name string, body io.Reader, opts drive.WriteOptions, sums *icbfs.Checksums) (*node, error) {
	sddl, mode, uid, gid := d.newOwnership(ctx, parent, false)
	info, err := d.writeInfo(ctx, opts, icbfs.Checksums{})
	if err != nil {
		return nil, err
	}
	info.Checksums = sums // filled in as the body ends, before they're recorded
	key, attr, err := d.fs.CreateWithStream(ctx, parent.key, name, mode, uid, gid, body, icbfs.UnknownSize, sddl, info)
	if err != nil {
		return nil, mapCreateErr(err)
	}
	p := joinPath(parent.path, name)
	if opts.Origin != nil {
		if err := d.recordOrigin(ctx, key, p, *opts.Origin, nil); err != nil {
			return nil, err
		}
	}
	return parent.child(block.Entry{Name: name, UUID: key, Type: icbfs.TypeFile}, attr), nil
}

// mapCreateErr is mapErr, leaving icbfs.ErrExists as it is for Write to
// retry on.
func mapCreateErr(err error) error {
	if errors.Is(err, icbfs.ErrExists) {
		return err
	}
	return mapErr(err)
}

// writeContent replaces key's content, if it's still at etag, and returns
// the version written: from memory, by put (a stream or the caller's
// file), or from the spool through the engine's scratch file, as a mount
// writes.
func (d *Drive) writeContent(ctx context.Context, key string, data []byte, spool *os.File, put putFunc, etag string) (*objstore.Object, error) {
	if put != nil {
		return put(ctx, key, etag)
	}
	if spool == nil {
		return d.fs.WriteFile(ctx, key, data, etag)
	}
	of, err := d.fs.Open(ctx, key)
	if err != nil {
		return nil, err
	}
	defer of.Close()
	if err := of.Truncate(0); err != nil {
		return nil, err
	}
	buf := make([]byte, 8<<20)
	var off int64
	if _, err := spool.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	for {
		n, rerr := spool.Read(buf)
		if n > 0 {
			if err := of.WriteAt(buf[:n], off); err != nil {
				return nil, err
			}
			off += int64(n)
		}
		if rerr == io.EOF {
			break
		}
		if rerr != nil {
			return nil, rerr
		}
	}
	if _, err := of.Flush(ctx); err != nil {
		return nil, err
	}
	return d.fs.Store().Head(ctx, key)
}

// writeInfo is what opts say to record about content just written, with
// sums: its content type, its times at the source, its origin, and its
// checksums.
func (d *Drive) writeInfo(ctx context.Context, opts drive.WriteOptions, sums icbfs.Checksums) (icbfs.ItemInfo, error) {
	app, err := appData(opts.App, opts.Origin)
	if err != nil {
		return icbfs.ItemInfo{}, err
	}
	if opts.ContentType != "" {
		app[icbfs.AppDriveContentType] = []byte(opts.ContentType)
	}
	mtime := timeOrNil(opts.ModTime)
	if t, ok := drive.SourceTime(ctx); ok && mtime == nil {
		mtime = &t // a version written in source time is modified then
	}
	info := icbfs.ItemInfo{
		Mtime: mtime, Btime: timeOrNil(opts.Created),
		Mode: opts.Mode, WindowsAttrs: opts.WindowsAttrs, App: app, Checksums: &sums,
	}
	if len(sums.MD5) == 0 && len(sums.SHA256) == 0 {
		info.Checksums = nil // a stub: writing it recorded its target's
	}
	return info, nil
}

// afterWrite records, in one metadata write, what opts say about content
// just written to the file key at drive path p (writeInfo), and indexes
// the origin. It returns the file's attributes, as a stat would.
func (d *Drive) afterWrite(ctx context.Context, key, p string, written *objstore.Object, opts drive.WriteOptions, sums icbfs.Checksums) (icbfs.Attr, error) {
	info, err := d.writeInfo(ctx, opts, sums)
	if err != nil {
		return icbfs.Attr{}, err
	}
	attr, err := d.fs.SetInfoWith(ctx, key, icbfs.TypeFile, written, info)
	if err != nil {
		return icbfs.Attr{}, mapErr(err)
	}
	if opts.Origin != nil {
		return attr, d.recordOrigin(ctx, key, p, *opts.Origin, nil)
	}
	return attr, nil
}

func (d *Drive) statItem(ctx context.Context, p string) (drive.Item, error) {
	n, err := d.resolvePath(ctx, d.fs, p)
	if err != nil {
		return drive.Item{}, err
	}
	return d.item(ctx, n, true), nil
}

// Mkdir makes a directory (and its parents, with parents; an existing
// directory is then fine).
func (d *Drive) Mkdir(ctx context.Context, p string, parents bool) (_ drive.Item, err error) {
	ctx, done, err := d.begin(ctx)
	if err != nil {
		return drive.Item{}, err
	}
	defer done(&err)
	if parents {
		n, err := d.mkdirAll(ctx, p)
		if err != nil {
			return drive.Item{}, err
		}
		return d.item(ctx, n, false), nil
	}
	parent, name, err := d.resolveParent(ctx, p, false)
	if err != nil {
		return drive.Item{}, err
	}
	n, err := d.mkdirIn(ctx, parent, name)
	if err != nil {
		return drive.Item{}, err
	}
	return d.item(ctx, n, false), nil
}

func (d *Drive) mkdirIn(ctx context.Context, parent *node, name string) (*node, error) {
	if err := d.check(ctx, parent, needAddDir); err != nil {
		return nil, err
	}
	sddl, mode, uid, gid := d.newOwnership(ctx, parent, true)
	key, attr, err := d.fs.Mkdir(ctx, parent.key, name, mode, uid, gid)
	if err != nil {
		return nil, mapErr(err)
	}
	if sddl != nil {
		if attr, err = d.fs.SetWindowsACL(ctx, key, icbfs.TypeDir, sddl); err != nil {
			return nil, mapErr(err)
		}
	}
	d.changed(parent)
	n := parent.child(block.Entry{Name: name, UUID: key, Type: icbfs.TypeDir}, attr)
	d.idPaths.put(n.key, n.path)
	return n, nil
}

// mkdirAll makes p and every missing directory above it.
func (d *Drive) mkdirAll(ctx context.Context, p string) (*node, error) {
	n, err := d.rootNode(ctx, d.fs)
	if err != nil {
		return nil, err
	}
	for _, part := range splitPath(cleanPath(p)) {
		if err := d.checkTraverse(ctx, n); err != nil {
			return nil, err
		}
		// A step down from n, which holds its block; made if it isn't
		// there, and looked up afresh if someone made it meanwhile.
		var next *node
		e, a, err := d.step(ctx, n, part)
		if err = mapErr(err); err == nil {
			next = n.child(e, a)
		} else if errors.Is(err, drive.ErrNotFound) {
			next, err = d.mkdirIn(ctx, n, part)
			if errors.Is(err, drive.ErrExists) {
				e, a, err = d.lookupIn(ctx, n, part)
				if err = mapErr(err); err == nil {
					next = n.child(e, a)
				}
			}
		}
		if err != nil {
			return nil, err
		}
		if next.typ != icbfs.TypeDir {
			return nil, fmt.Errorf("%s: %w", next.path, drive.ErrNotDir)
		}
		n = next
	}
	return n, nil
}

// Move renames or moves an item; its id doesn't change.
func (d *Drive) Move(ctx context.Context, from drive.ItemRef, to string, replace bool) (_ drive.Item, err error) {
	ctx, done, err := d.begin(ctx)
	if err != nil {
		return drive.Item{}, err
	}
	defer done(&err)
	src, err := d.resolve(ctx, d.fs, from)
	if err != nil {
		return drive.Item{}, err
	}
	if src.path == "/" {
		return drive.Item{}, fmt.Errorf("the drive's root: %w", drive.ErrInvalidName)
	}
	if err := d.canDelete(ctx, src); err != nil {
		return drive.Item{}, err
	}
	if err := d.lockCheckBelow(ctx, src); err != nil {
		return drive.Item{}, err
	}
	parent, name, err := d.resolveParent(ctx, to, false)
	if err != nil {
		return drive.Item{}, err
	}
	what := needAddFile
	if src.typ == icbfs.TypeDir {
		what = needAddDir
	}
	if err := d.check(ctx, parent, what); err != nil {
		return drive.Item{}, err
	}
	if replace {
		if existing, err := d.resolvePath(ctx, d.fs, joinPath(parent.path, name)); err == nil {
			if err := d.canDelete(ctx, existing); err != nil {
				return drive.Item{}, err
			}
			if err := d.lockCheckBelow(ctx, existing); err != nil {
				return drive.Item{}, err
			}
		}
	}
	dctx := icbfs.WithDeleteInfo(ctx, icbfs.DeleteInfo{By: drive.Actor(ctx), Path: d.fsPath(joinPath(parent.path, name))})
	if err := d.fs.Rename(dctx, src.parentKey(), src.name, parent.key, name, replace); err != nil {
		return drive.Item{}, mapErr(err)
	}
	d.changed(parentNode(src))
	d.changed(parent)
	// Origin records still name the old path; this keeps FindByOrigin
	// from searching the whole tree for the item after the move.
	d.idPaths.moved(src.key, src.path, joinPath(parent.path, name), src.typ == icbfs.TypeDir)
	return d.statItem(ctx, joinPath(parent.path, name))
}

// Delete moves an item to the trash; recursive for a non-empty
// directory, as one batch.
func (d *Drive) Delete(ctx context.Context, ref drive.ItemRef, recursive bool, cond drive.Condition) (err error) {
	ctx, done, err := d.begin(ctx)
	if err != nil {
		return err
	}
	defer done(&err)
	n, err := d.resolve(ctx, d.fs, ref)
	if err != nil {
		return err
	}
	if n.path == "/" {
		return fmt.Errorf("the drive's root: %w", drive.ErrInvalidName)
	}
	if err := d.canDelete(ctx, n); err != nil {
		return err
	}
	if err := d.lockCheck(ctx, n); err != nil {
		return err
	}
	if cond.IfMatch != "" {
		cur, err := d.fs.Store().Head(ctx, n.key)
		if err != nil {
			return mapErr(err)
		}
		if n.typ != icbfs.TypeFile || cur.VersionID != cond.IfMatch {
			return &drive.PreconditionError{Current: cur.VersionID}
		}
	}
	by, pass := drive.Actor(ctx), drive.Pass(ctx)
	if n.typ != icbfs.TypeDir {
		dctx := icbfs.WithDeleteInfo(ctx, icbfs.DeleteInfo{By: by, Path: d.fsPath(n.path), Pass: pass})
		if err := d.fs.Unlink(dctx, n.parentKey(), n.name); err != nil {
			return mapErr(err)
		}
		d.changed(parentNode(n))
		return nil
	}
	if !recursive {
		dctx := icbfs.WithDeleteInfo(ctx, icbfs.DeleteInfo{By: by, Path: d.fsPath(n.path), Pass: pass})
		if err := d.fs.Rmdir(dctx, n.parentKey(), n.name); err != nil {
			return mapErr(err)
		}
		d.changed(parentNode(n))
		return nil
	}
	// Everything under it must be deletable, and unlocked, before
	// anything is.
	var below []*node
	if err := d.walkBelow(ctx, n, func(c *node) error {
		below = append(below, c)
		if err := d.canDelete(ctx, c); err != nil {
			return err
		}
		return d.lockCheck(ctx, c)
	}); err != nil {
		return err
	}
	batch, err := icbfs.NewUUIDv7()
	if err != nil {
		return err
	}
	// Children before their directory (walkBelow's order is
	// directories first, so go backwards).
	for i := len(below) - 1; i >= 0; i-- {
		c := below[i]
		dctx := icbfs.WithDeleteInfo(ctx, icbfs.DeleteInfo{By: by, Path: d.fsPath(c.path), Batch: batch, Pass: pass})
		if c.typ == icbfs.TypeDir {
			err = d.fs.Rmdir(dctx, c.parentKey(), c.name)
		} else {
			err = d.fs.Unlink(dctx, c.parentKey(), c.name)
		}
		if err != nil && !errors.Is(err, icbfs.ErrNotFound) {
			return mapErr(err)
		}
	}
	dctx := icbfs.WithDeleteInfo(ctx, icbfs.DeleteInfo{By: by, Path: d.fsPath(n.path), Batch: batch, EntryID: batch, Pass: pass})
	if err := d.fs.Rmdir(dctx, n.parentKey(), n.name); err != nil {
		return mapErr(err)
	}
	d.changed(parentNode(n))
	return nil
}

// walkBelow calls fn for everything under directory n, each directory
// before what's in it.
func (d *Drive) walkBelow(ctx context.Context, n *node, fn func(*node) error) error {
	entries, err := n.fsys.ReadDir(ctx, n.key)
	if err != nil {
		return mapErr(err)
	}
	chain := append(append([]ancestor(nil), n.chain...), ancestor{key: n.key, path: n.path, attr: n.attr})
	for _, e := range entries {
		a, err := n.fsys.Stat(ctx, e.UUID, e.Type)
		if err != nil {
			continue
		}
		c := &node{fsys: n.fsys, key: e.UUID, typ: e.Type, name: e.Name, path: joinPath(n.path, e.Name), attr: a, chain: chain}
		if err := fn(c); err != nil {
			return err
		}
		if e.Type == icbfs.TypeDir {
			if err := d.walkBelow(ctx, c, fn); err != nil {
				return err
			}
		}
	}
	return nil
}

// errDriveReadOnly is what a change through a Config.ReadOnly drive gets.
var errDriveReadOnly = fmt.Errorf("the drive is read-only: %w", drive.ErrReadOnly)

// begin starts a change. It fails if the drive is read-only or the
// filesystem has been archived (since this drive attached, too: one read
// of the master block per change), and dates everything the change
// writes at ctx's source time, if it has one (drive.WithSourceTime).
// done, to be deferred with the change's error, then dates what it
// wrote and tells history caches that the past has changed; a change
// whose writes can't all be dated fails (finishDated).
func (d *Drive) begin(ctx context.Context) (context.Context, func(*error), error) {
	// A change checks every folder of its walk against the store, whatever
	// a unit of work holds (UW-18).
	ctx = drive.WithoutUnit(ctx)
	if d.cfg.ReadOnly {
		return ctx, nil, errDriveReadOnly
	}
	if err := d.fs.Refresh(ctx); err != nil {
		return ctx, nil, mapErr(err)
	}
	if d.fs.Archived() {
		return ctx, nil, fmt.Errorf("the filesystem is archived: %w", drive.ErrReadOnly)
	}
	t, ok := drive.SourceTime(ctx)
	if !ok {
		return ctx, func(*error) {}, nil
	}
	if t.After(time.Now().Add(maxSourceTimeAhead)) {
		return ctx, nil, fmt.Errorf("source time %s is in the future: %w", t.Format(time.RFC3339), drive.ErrInvalid)
	}
	// From the first change in a source's time on, every version of the
	// filesystem's items is dated, whatever writes it.
	if err := d.fs.MarkSourceTime(ctx); err != nil {
		return ctx, nil, mapErr(err)
	}
	rec := &objstore.Recorder{}
	changes := &icbfs.DirChanges{}
	written := &writtenKeys{}
	ctx = objstore.WithRecorder(objstore.WithDeclaredTime(ctx, t), rec)
	// The .version tables the change reads (its folder's, to tell late from
	// on time) are read once for it: its dating after reuses them.
	ctx = objstore.WithDatesRead(ctx, &objstore.DatesRead{})
	ctx = withWrittenKeys(icbfs.WithDirChanges(ctx, changes), written)
	// Only a caller that settles late changes (a deferring drive's, with
	// somewhere to report them) may make one; anyone else's is refused
	// before the folder is written, and what the change wrote before that
	// (a new file's content) is undone.
	// A deferring drive's caller's late change is written into its
	// folder's present, dated at the folder's newest state, and reported
	// (reportLateFolders): a folder is never written behind its newest
	// state.
	if !d.cfg.DeferLateFolders || drive.LateChangesFrom(ctx) == nil {
		ctx = icbfs.RefuseLateChanges(ctx)
	} else {
		ctx = icbfs.WithPresentDating(ctx)
	}
	return ctx, func(errp *error) {
		var refused *icbfs.LateChangeError
		if *errp != nil && (errors.As(*errp, &refused) || errors.Is(*errp, drive.ErrLateChange)) {
			d.undoRefused(ctx, rec)
			if refused != nil && !errors.Is(*errp, drive.ErrLateChange) {
				*errp = lateChangeErr(refused)
			}
		} else if err := d.finishDated(ctx, rec, changes); err != nil && *errp == nil {
			*errp = err
		}
		d.past.changed(ctx)
		// Views forget what this change wrote, not the whole past.
		keys, prefixes := written.forgettable()
		d.views.forgetKeys(context.WithoutCancel(ctx), keys, prefixes...)
	}, nil
}

// datingTries is how many times a change tries to date what it wrote.
const datingTries = 3

// finishDated dates what a change in a source's time wrote, and puts
// right anything written behind its item's current state: the item's
// current version back on top, and a directory changed behind its newest
// state reported for the caller to settle (reportLateFolders). Both are
// part of the change: one whose writes can't be dated is undone, each
// version it wrote that is still its key's newest erased, and fails.
// Undated, a version would be taken for a write that never finished. A
// directory written into its present (dated at its newest state) that the
// undo could not take back whole still holds the change: its late changes
// are reported all the same (LF-28), as for a write that failed part way.
func (d *Drive) finishDated(ctx context.Context, rec *objstore.Recorder, changes *icbfs.DirChanges) error {
	var restored map[string]bool
	var err error
	for try := 0; try < datingTries; try++ {
		if restored, err = d.fs.RecordDates(ctx, rec); err == nil {
			break
		}
	}
	if err != nil {
		left := d.undo(ctx, rec)
		d.reportPresentDated(ctx, changes, func(dir string) bool {
			for _, w := range left {
				if w.Dir == dir || objstore.BaseKey(w.Key) == dir {
					return true
				}
			}
			return false
		})
		return fmt.Errorf("the change is undone: dating what it wrote: %w", err)
	}
	return d.reportLateFolders(ctx, rec, restored, changes)
}

// undo erases what rec recorded written, newest first, where it's still
// its key's newest version: one something has written over since stays.
// It returns what it did not erase (written over, or the store failed).
func (d *Drive) undo(ctx context.Context, rec *objstore.Recorder) (left []objstore.Written) {
	ctx = context.WithoutCancel(objstore.WithoutDeclaredTime(ctx))
	written := rec.Written()
	for i := len(written) - 1; i >= 0; i-- {
		w := written[i]
		head, err := d.fs.Store().Head(ctx, w.Key)
		switch {
		case objstore.IsNotFound(err):
			continue // gone: nothing of it stays
		case err == nil && head.VersionID == w.VersionID:
			if err := d.fs.Store().Erase(ctx, w.Key, w.VersionID); err == nil || objstore.IsNotFound(err) {
				continue
			}
		}
		left = append(left, w)
	}
	return left
}

// undoRefused undoes a change refused as late (icbfs.LateChangeError)
// after it wrote something: an item the change made (a new file's
// content and .metadata, and whatever its own failure left of it, a
// deletion on top or a .version record) goes whole; any other version it
// wrote goes as undo has it.
func (d *Drive) undoRefused(ctx context.Context, rec *objstore.Recorder) {
	ctx = context.WithoutCancel(objstore.WithoutDeclaredTime(ctx))
	made := map[string]bool{}
	for _, w := range rec.Written() {
		if base := objstore.BaseKey(w.Key); rec.IsNew(base) && !made[base] {
			made[base] = true
			_ = d.fs.Store().EraseAll(ctx, base) // its companions share its key as prefix
		}
	}
	d.undo(ctx, rec)
}

// maxSourceTimeAhead is how far past this machine's clock a source time
// may be: a source's clock and ours differ a little.
const maxSourceTimeAhead = time.Second

// SetOrigin records where an item was copied from.
func (d *Drive) SetOrigin(ctx context.Context, ref drive.ItemRef, o drive.Origin) (err error) {
	ctx, done, err := d.begin(ctx)
	if err != nil {
		return err
	}
	defer done(&err)
	n, err := d.resolve(ctx, d.fs, ref)
	if err != nil {
		return err
	}
	data, err := json.Marshal(o)
	if err != nil {
		return err
	}
	prev := priorOrigin(n)
	if err := d.fs.SetAppData(ctx, n.key, n.typ, icbfs.AppDriveOrigin, data); err != nil {
		return mapErr(err)
	}
	return d.recordOrigin(ctx, n.key, n.path, o, prev)
}

// SetTimes sets an item's times at its source (drive.TimeSetter), in one
// metadata write: no new version of its content.
func (d *Drive) SetTimes(ctx context.Context, ref drive.ItemRef, modified, created time.Time) (drive.Item, error) {
	return d.SetInfo(ctx, ref, drive.ItemInfo{Modified: modified, Created: created})
}

// SetInfo records info about an item (drive.InfoSetter) in one metadata
// write: no new version of its content.
func (d *Drive) SetInfo(ctx context.Context, ref drive.ItemRef, info drive.ItemInfo) (_ drive.Item, err error) {
	ctx, done, err := d.begin(ctx)
	if err != nil {
		return drive.Item{}, err
	}
	defer done(&err)
	n, err := d.resolve(ctx, d.fs, ref)
	if err != nil {
		return drive.Item{}, err
	}
	if err := d.check(ctx, n, needWrite); err != nil {
		return drive.Item{}, err
	}
	app, err := appData(info.App, info.Origin)
	if err != nil {
		return drive.Item{}, err
	}
	// A file's mtime is tied to the content version it's set on, as
	// SetAttr's is: the one the resolve read.
	fi := icbfs.ItemInfo{Btime: timeOrNil(info.Created), Mtime: timeOrNil(info.Modified), Mode: info.Mode, WindowsAttrs: info.WindowsAttrs, App: app}
	prev := priorOrigin(n)
	cur, ok := n.attr.ContentVersion()
	if !ok {
		head, err := d.fs.Store().Head(ctx, n.key)
		if err != nil {
			return drive.Item{}, mapErr(err)
		}
		cur = *head
	}
	if !fi.Empty() {
		if n.attr, err = d.fs.SetInfoWith(ctx, n.key, n.typ, &cur, fi); err != nil {
			return drive.Item{}, mapErr(err)
		}
	}
	if info.Origin != nil {
		if err := d.recordOrigin(ctx, n.key, n.path, *info.Origin, prev); err != nil {
			return drive.Item{}, err
		}
	}
	return d.item(ctx, n, true), nil
}

// appData is the app map a caller's app keys and origin make: each key
// checked (drive.CheckAppKey), the origin as the drive's own key.
func appData(app map[string][]byte, origin *drive.Origin) (map[string][]byte, error) {
	out := make(map[string][]byte, len(app)+2)
	for k, v := range app {
		if err := drive.CheckAppKey(k); err != nil {
			return nil, err
		}
		out[k] = v
	}
	if origin != nil {
		data, err := json.Marshal(origin)
		if err != nil {
			return nil, err
		}
		out[icbfs.AppDriveOrigin] = data
	}
	return out, nil
}

// timeOrNil is t, or nil for the zero time: an icbfs time left as it is.
func timeOrNil(t time.Time) *time.Time {
	if t.IsZero() {
		return nil
	}
	return &t
}

// priorOrigin is n's origin as its attributes were read, if it has one:
// what an origin set over it may no longer claim (recordOrigin).
func priorOrigin(n *node) *drive.Origin {
	if o, ok := n.attr.App[icbfs.AppDriveOrigin]; ok {
		return decodeOrigin(o)
	}
	return nil
}

func decodeOrigin(data []byte) *drive.Origin {
	var o drive.Origin
	if json.Unmarshal(data, &o) != nil {
		return nil
	}
	return &o
}

// ID is the drive's registry id.
func (d *Drive) ID() string { return d.cfg.ID }
