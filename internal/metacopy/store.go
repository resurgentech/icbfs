package metacopy

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"strings"

	"github.com/resurgentech/icbfs/internal/objstore"
)

// Mode is what a read wants of the copy (section 16, "The three modes").
type Mode int

const (
	// AlwaysCheck checks with the store whatever the mark: the mode of a
	// call that names none.
	AlwaysCheck Mode = iota
	// IfConfirmed answers from the copy when the row is Confirmed, and
	// checks it first otherwise.
	IfConfirmed
	// WhatYouHold answers from the copy whatever the mark, and never asks
	// the store; not held is ErrNotHeld ("could not tell").
	WhatYouHold
)

type modeKey struct{}

// WithMode is ctx whose reads want m of the copy.
func WithMode(ctx context.Context, m Mode) context.Context {
	return context.WithValue(ctx, modeKey{}, m)
}

// ModeOf is ctx's mode: AlwaysCheck when it names none.
func ModeOf(ctx context.Context) Mode {
	m, _ := ctx.Value(modeKey{}).(Mode)
	return m
}

// ErrNotHeld is a "what you hold" read of an object the copy doesn't hold,
// or a copy that turned itself off: "could not tell", never "not there"
// (MC-14, MC-8).
var ErrNotHeld = errors.New("metacopy: not held in the local copy (could not tell)")

// Store is the store under a filesystem with its copy: every read of the
// present passes it. A nil Copy is Off (MC-1): every call goes to the
// store as it is.
type Store struct {
	objstore.Store
	Copy *Copy
}

// isMetadata says a read's body may be kept: a block (marked
// CacheContent), a .metadata, a dates record, an origin record, a record
// beside the tree. A file's content never. (A folder's check, GetIfChanged,
// is metadata whatever its key: see doGetIfChanged.)
func isMetadata(ctx context.Context, key string) bool {
	return objstore.CachingContent(ctx) ||
		strings.HasSuffix(key, ".metadata") ||
		strings.HasSuffix(key, objstore.VersionSuffix) ||
		strings.Contains(key, "-origin-") ||
		strings.Contains(key, "-app-")
}

func rowOf(o *objstore.Object) Row {
	return Row{Key: o.Key, VersionID: o.VersionID, ETag: o.ETag, Size: o.Size, LastModified: o.LastModified, Metadata: o.Metadata}
}

func (r Row) object() *objstore.Object {
	return &objstore.Object{Key: r.Key, VersionID: r.VersionID, ETag: r.ETag, Size: r.Size, LastModified: r.LastModified, Metadata: r.Metadata}
}

func (r Row) reader() io.ReadCloser { return io.NopCloser(bytes.NewReader(r.Body)) }

// begin takes key's row and sequence number for a read, which holds the
// number until the read's finish (MC-40).
func (s *Store) begin(key string) (Row, bool, uint64, bool) {
	c := s.Copy
	c.mu.Lock()
	defer c.mu.Unlock()
	c.reading[key]++
	if c.off {
		return Row{}, false, 0, false
	}
	r, ok := c.get(key)
	return r, ok, c.seqOf(key), true
}

// finish ends the read begin started.
func (s *Store) finish(key string) {
	c := s.Copy
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.reading[key]--; c.reading[key] <= 0 {
		delete(c.reading, key)
	}
	c.settle(key)
}

func (s *Store) keep(r Row, seq uint64) {
	c := s.Copy
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.seqOf(r.Key) != seq {
		return // overtaken by a forget or a write: the row is theirs (MC-21, MC-32)
	}
	c.put(r, true)
}

// notConfirmed leaves key's row Not confirmed without moving its
// sequence number (MC-15).
func (s *Store) notConfirmed(key string) {
	c := s.Copy
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.off || c.db == nil {
		return
	}
	if err := c.lowerRow(key); err != nil {
		c.failLowering(err)
	}
}

// readBody reads body whole when it is small enough to keep, and hands
// the caller what it read either way.
func (s *Store) readBody(body io.ReadCloser, o *objstore.Object) (io.ReadCloser, []byte, bool, error) {
	if o.Size > s.Copy.opts.BodyLimit {
		return body, nil, false, nil
	}
	b, err := io.ReadAll(io.LimitReader(body, s.Copy.opts.BodyLimit+1))
	if err != nil {
		body.Close()
		return nil, nil, false, err
	}
	if int64(len(b)) > s.Copy.opts.BodyLimit {
		// The store under-reported the size: the caller gets the whole
		// body, what was read and then the rest; nothing is kept.
		return struct {
			io.Reader
			io.Closer
		}{io.MultiReader(bytes.NewReader(b), body), body}, nil, false, nil
	}
	body.Close()
	return io.NopCloser(bytes.NewReader(b)), b, true, nil
}

func (s *Store) doGet(ctx context.Context, key string) (io.ReadCloser, *objstore.Object, error) {
	if s.Copy == nil {
		return s.Store.Get(ctx, key)
	}
	r, held, seq, on := s.begin(key)
	defer s.finish(key)
	if ModeOf(ctx) == WhatYouHold && (!on || !held || !r.Gone && !r.HasBody) {
		return nil, nil, ErrNotHeld // never a request (MC-14)
	}
	if !isMetadata(ctx, key) && !(held && r.HasBody) {
		return s.Store.Get(ctx, key) // a file's content: never kept
	}
	if !on {
		if ModeOf(ctx) == WhatYouHold {
			return nil, nil, ErrNotHeld
		}
		return s.Store.Get(ctx, key)
	}
	mode := ModeOf(ctx)
	switch {
	case mode == WhatYouHold:
		if !held || (!r.Gone && !r.HasBody) {
			return nil, nil, ErrNotHeld
		}
		if r.Gone {
			return nil, nil, objstore.ErrNotFound
		}
		return r.reader(), r.object(), nil
	case mode == IfConfirmed && held && r.Confirmed && r.Gone:
		return nil, nil, objstore.ErrNotFound
	case mode == IfConfirmed && held && r.Confirmed && r.HasBody:
		return r.reader(), r.object(), nil
	}
	if held && !r.Gone && r.HasBody && r.ETag != "" {
		// MC-11, MC-13: one request, "only if it is no longer this version".
		body, o, changed, err := s.Store.GetIfChanged(ctx, key, r.ETag)
		switch {
		case objstore.IsNotFound(err):
			s.markIfGone(key, r, held) // MC-38 (T106-1d)
			s.keep(Row{Key: key, Gone: true}, seq)
			return nil, nil, err
		case err != nil:
			s.notConfirmed(key) // MC-15
			return nil, nil, err
		case !changed:
			s.keep(r, seq)
			return r.reader(), r.object(), nil
		}
		if r.Confirmed {
			s.Copy.wrongMark(key) // MC-38
		}
		return s.keepBody(key, body, o, seq)
	}
	body, o, err := s.Store.Get(ctx, key)
	switch {
	case objstore.IsNotFound(err):
		s.markIfGone(key, r, held)             // MC-38 (T106-1d)
		s.keep(Row{Key: key, Gone: true}, seq) // MC-16
		return nil, nil, err
	case err != nil:
		if held {
			s.notConfirmed(key)
		}
		return nil, nil, err
	}
	return s.keepBody(key, body, o, seq)
}

func (s *Store) keepBody(key string, body io.ReadCloser, o *objstore.Object, seq uint64) (io.ReadCloser, *objstore.Object, error) {
	out, b, ok, err := s.readBody(body, o)
	if err != nil {
		s.notConfirmed(key)
		return nil, nil, err
	}
	row := rowOf(o)
	row.Key = key
	row.Body, row.HasBody = b, ok
	s.keep(row, seq)
	return out, o, nil
}

// Head is the object's facts (MC-17): from the copy when the mode allows,
// otherwise one request, kept. A file's content is never kept, only its
// facts.
func (s *Store) doHead(ctx context.Context, key string) (*objstore.Object, error) {
	if s.Copy == nil {
		return s.Store.Head(ctx, key)
	}
	r, held, seq, on := s.begin(key)
	defer s.finish(key)
	mode := ModeOf(ctx)
	if !on {
		if mode == WhatYouHold {
			return nil, ErrNotHeld
		}
		return s.Store.Head(ctx, key)
	}
	switch {
	case mode == WhatYouHold && !held:
		return nil, ErrNotHeld
	case mode == WhatYouHold, mode == IfConfirmed && held && r.Confirmed:
		if r.Gone {
			return nil, objstore.ErrNotFound
		}
		return r.object(), nil
	}
	o, err := s.Store.Head(ctx, key)
	switch {
	case objstore.IsNotFound(err):
		s.markIfGone(key, r, held) // MC-38 (T106-1d)
		s.keep(Row{Key: key, Gone: true}, seq)
		return nil, err
	case err != nil:
		if held {
			s.notConfirmed(key)
		}
		return nil, err
	}
	if held && r.Confirmed && (r.Gone || r.ETag != o.ETag || r.VersionID != o.VersionID) {
		s.Copy.wrongMark(key) // MC-38 (T106-1d)
	}
	row := rowOf(o)
	row.Key = key
	if held && r.HasBody && r.ETag == o.ETag && r.VersionID == o.VersionID {
		row.Body, row.HasBody = r.Body, true
	}
	s.keep(row, seq)
	return o, nil
}

// GetIfChanged is the filesystem's own check of a folder (Revalidate):
// answered from the copy when the row is Confirmed at etag and the mode
// allows; otherwise sent, and its answer kept (MC-41, MC-42).
//
// Every key it is asked of is metadata, marked or not: its one caller is
// the folder's check, of the folder's block and its .metadata, never of
// a file's content (TestGetIfChangedOnlyAFoldersCheck holds that). A new
// caller that reads anything else must not come through here.
func (s *Store) doGetIfChanged(ctx context.Context, key, etag string) (io.ReadCloser, *objstore.Object, bool, error) {
	if s.Copy == nil {
		return s.Store.GetIfChanged(ctx, key, etag)
	}
	r, held, seq, on := s.begin(key)
	defer s.finish(key)
	if ModeOf(ctx) == WhatYouHold { // never a request (MC-14)
		switch {
		case !on || !held || !r.Gone && !r.HasBody:
			return nil, nil, false, ErrNotHeld
		case r.Gone:
			return nil, nil, false, objstore.ErrNotFound
		case r.ETag == etag:
			return nil, nil, false, nil
		}
		return r.reader(), r.object(), true, nil
	}
	mode := ModeOf(ctx)
	if on && held && !r.Gone && r.ETag == etag && (mode == WhatYouHold || mode == IfConfirmed && r.Confirmed) {
		return nil, nil, false, nil
	}
	if !on {
		return s.Store.GetIfChanged(ctx, key, etag)
	}
	body, o, changed, err := s.Store.GetIfChanged(ctx, key, etag)
	switch {
	case objstore.IsNotFound(err):
		s.markIfGone(key, r, held) // MC-38 (T106-1d)
		s.keep(Row{Key: key, Gone: true}, seq)
		return nil, nil, false, err
	case err != nil:
		if held {
			s.notConfirmed(key)
		}
		return nil, nil, false, err
	case !changed && held && !r.Gone && r.ETag == etag:
		s.keep(r, seq)
		return nil, nil, false, nil
	case !changed:
		// The copy holds no row at the caller's tag: none (a read overtaken,
		// MC-32, MC-34), or one behind. A row held Confirmed was a wrong
		// mark (MC-38). One plain read follows, kept as any read (MC-41).
		if held && r.Confirmed {
			s.Copy.wrongMark(key)
		}
		return s.readAfterNotChanged(ctx, key, etag, held, seq)
	}
	if held && r.Confirmed {
		s.Copy.wrongMark(key) // MC-38 (T106-1d)
	}
	out, o, err := s.keepBody(key, body, o, seq)
	return out, o, true, err
}

// readAfterNotChanged is MC-41's plain read, after the store answered a
// folder's check "not changed" while the copy held no row at the caller's
// tag. Kept as any read (not when overtaken, MC-32). At the caller's tag:
// "not changed". At another (it changed between the two requests):
// "changed", with that body. Failed: "not changed", as the store said, and
// a row held is left as it was, Not confirmed.
func (s *Store) readAfterNotChanged(ctx context.Context, key, etag string, held bool, seq uint64) (io.ReadCloser, *objstore.Object, bool, error) {
	body, o, err := s.Store.Get(ctx, key)
	if err != nil {
		if held {
			s.notConfirmed(key)
		}
		return nil, nil, false, nil
	}
	out, o, err := s.keepBody(key, body, o, seq)
	if err != nil {
		return nil, nil, false, nil // the body's read failed: as a failed read
	}
	if o.ETag == etag {
		out.Close()
		return nil, nil, false, nil
	}
	return out, o, true, nil
}

// startWrite notes key In flight (MC-21): its row Not confirmed and its
// sequence number moved, before the request.
func (s *Store) startWrite(key string) uint64 {
	c := s.Copy
	c.mu.Lock()
	defer c.mu.Unlock()
	if r, ok := c.get(key); ok && r.Confirmed {
		c.wasConfirmed[key]++
	}
	c.inFlight[key]++
	c.markNotConfirmed(key)
	return c.seqOf(key)
}

// endWrite keeps the store's answer to a write (MC-21), or leaves the row
// Not confirmed (MC-22, MC-23). A panic of the store's call goes on.
func (s *Store) endWrite(key string, seq uint64, row *Row, err *error) {
	r := recover()
	c := s.Copy
	c.mu.Lock()
	c.inFlight[key]--
	if c.inFlight[key] <= 0 {
		delete(c.inFlight, key)
	}
	wasConfirmed := c.wasConfirmed[key] > 0
	if wasConfirmed {
		c.wasConfirmed[key]--
		if c.wasConfirmed[key] == 0 {
			delete(c.wasConfirmed, key)
		}
	}
	if r == nil && wasConfirmed && objstore.IsPreconditionFailed(*err) {
		defer c.wrongMark(key) // MC-22, MC-38: after mu is let go
	}
	if r == nil && *err == nil && row != nil && c.seqOf(key) == seq {
		c.put(*row, true) // a later write or a forget of the key wins (MC-32)
	}
	c.settle(key)
	c.mu.Unlock()
	if r != nil {
		panic(r)
	}
}

// sendable is the body to send for a write of key and, when it is small
// metadata, its bytes to keep (MC-21). A body that may be kept is read
// first, up to the limit, and sent from memory: the store gets a body it
// can seek (S3 computes the payload's hash and sends a retry from the
// start; a reader that copied as it was read would hide Seek and keep a
// retried body twice). A file's content passes as the caller gave it.
func (s *Store) sendable(ctx context.Context, key string, body io.Reader) (io.Reader, []byte, bool, error) {
	if body == nil || !isMetadata(ctx, key) {
		return body, nil, false, nil
	}
	limit := s.Copy.opts.BodyLimit
	buf, err := io.ReadAll(io.LimitReader(body, limit+1))
	if err != nil {
		return nil, nil, false, err
	}
	if int64(len(buf)) <= limit {
		return bytes.NewReader(buf), buf, true, nil
	}
	// Over the limit: not kept. Back to where the body stood when it can
	// seek; otherwise what was read, then the rest.
	if sk, ok := body.(io.Seeker); ok {
		if _, err := sk.Seek(-int64(len(buf)), io.SeekCurrent); err == nil {
			return body, nil, false, nil
		}
	}
	return io.MultiReader(bytes.NewReader(buf), body), nil, false, nil
}

func (s *Store) written(key string, o *objstore.Object, kept []byte, has bool) *Row {
	if o == nil {
		return nil
	}
	row := rowOf(o)
	row.Key = key
	if has {
		row.Body, row.HasBody = kept, true
	}
	return &row
}

func (s *Store) doPut(ctx context.Context, key string, body io.Reader, md map[string]string, ifMatch string) (o *objstore.Object, err error) {
	if s.Copy == nil {
		return s.Store.Put(ctx, key, body, md, ifMatch)
	}
	var row *Row
	seq := s.startWrite(key)
	defer func() { s.endWrite(key, seq, row, &err) }()
	if err = s.diskFull(); err != nil {
		return nil, err // refused before the request (MC-9)
	}
	send, kept, has, err := s.sendable(ctx, key, body)
	if err != nil {
		return nil, err
	}
	o, err = s.Store.Put(ctx, key, send, md, ifMatch)
	row = s.written(key, withMD(o, md), kept, has)
	return o, err
}

func (s *Store) doPutIfAbsent(ctx context.Context, key string, body io.Reader, md map[string]string) (o *objstore.Object, err error) {
	if s.Copy == nil {
		return s.Store.PutIfAbsent(ctx, key, body, md)
	}
	var row *Row
	seq := s.startWrite(key)
	defer func() { s.endWrite(key, seq, row, &err) }()
	if err = s.diskFull(); err != nil {
		return nil, err // refused before the request (MC-9)
	}
	send, kept, has, err := s.sendable(ctx, key, body)
	if err != nil {
		return nil, err
	}
	o, err = s.Store.PutIfAbsent(ctx, key, send, md)
	row = s.written(key, withMD(o, md), kept, has)
	return o, err
}

func (s *Store) doPutParts(ctx context.Context, key string, parts []objstore.Part, md map[string]string, ifMatch string) (o *objstore.Object, err error) {
	if s.Copy == nil {
		return s.Store.PutParts(ctx, key, parts, md, ifMatch)
	}
	var row *Row
	seq := s.startWrite(key)
	defer func() { s.endWrite(key, seq, row, &err) }()
	if err = s.diskFull(); err != nil {
		return nil, err // refused before the request (MC-9)
	}
	o, err = s.Store.PutParts(ctx, key, parts, md, ifMatch)
	row = s.written(key, withMD(o, md), nil, false) // facts only: parts are content
	return o, err
}

func (s *Store) doDelete(ctx context.Context, key string) (err error) {
	if s.Copy == nil {
		return s.Store.Delete(ctx, key)
	}
	row := &Row{Key: key, Gone: true}
	seq := s.startWrite(key)
	defer func() { s.endWrite(key, seq, row, &err) }()
	if err = s.diskFull(); err != nil {
		return err // refused before the request (MC-9)
	}
	return s.Store.Delete(ctx, key)
}

// Undelete leaves the row Not confirmed: the version made current again
// is not in the store's answer.
func (s *Store) doUndelete(ctx context.Context, key string) (err error) {
	if s.Copy == nil {
		return s.Store.Undelete(ctx, key)
	}
	seq := s.startWrite(key)
	defer func() { s.endWrite(key, seq, nil, &err) }()
	if err = s.diskFull(); err != nil {
		return err // refused before the request (MC-9)
	}
	return s.Store.Undelete(ctx, key)
}

func (s *Store) doErase(ctx context.Context, key, versionID string) error {
	if s.Copy != nil {
		s.Copy.erase(key, false) // not held while the erase is under way (MC-25)
	}
	if err := s.diskFull(); err != nil {
		return err // refused before the request (MC-9)
	}
	err := s.Store.Erase(ctx, key, versionID)
	if s.Copy != nil {
		s.Copy.erase(key, false) // MC-25: whatever the outcome, the row goes
	}
	return err
}

func (s *Store) doEraseAll(ctx context.Context, prefix string) error {
	if s.Copy != nil {
		s.Copy.erase(prefix, true) // not held while the erase is under way (MC-25)
	}
	if err := s.diskFull(); err != nil {
		return err // refused before the request (MC-9)
	}
	err := s.Store.EraseAll(ctx, prefix)
	if s.Copy != nil {
		s.Copy.erase(prefix, true)
	}
	return err
}

func withMD(o *objstore.Object, md map[string]string) *objstore.Object {
	if o == nil || o.Metadata != nil {
		return o
	}
	c := *o
	c.Metadata = md
	return &c
}

func encodeMD(md map[string]string) string {
	if len(md) == 0 {
		return ""
	}
	b, _ := json.Marshal(md)
	return string(b)
}

func decodeMD(s string) map[string]string {
	if s == "" {
		return nil
	}
	var md map[string]string
	json.Unmarshal([]byte(s), &md)
	return md
}
