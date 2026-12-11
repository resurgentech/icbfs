package metacopy

import (
	"context"
	"io"

	"github.com/resurgentech/icbfs/internal/objstore"
)

// A full disk refuses (MC-9, as the owner changed it on 2026-12-11). Each
// of the store's calls the copy wraps asks here before it starts and again
// when it is done: once a write to the copy's database has failed because
// the disk is full, the call that needed the write and every call after it
// answer ErrDiskFull, and the store is not asked. The calls of the store
// that the copy does not wrap (a version by its id, a listing in one piece,
// the part limits) pass through as before.

// diskFull is ErrDiskFull once the copy refuses.
func (s *Store) diskFull() error {
	if s.Copy != nil && s.Copy.DiskFull() {
		return ErrDiskFull
	}
	return nil
}

func (s *Store) Get(ctx context.Context, key string) (io.ReadCloser, *objstore.Object, error) {
	if err := s.diskFull(); err != nil {
		return nil, nil, err
	}
	body, o, err := s.doGet(ctx, key)
	if full := s.diskFull(); full != nil {
		if body != nil {
			body.Close()
		}
		return nil, nil, full
	}
	return body, o, err
}

func (s *Store) Head(ctx context.Context, key string) (*objstore.Object, error) {
	if err := s.diskFull(); err != nil {
		return nil, err
	}
	o, err := s.doHead(ctx, key)
	if full := s.diskFull(); full != nil {
		return nil, full
	}
	return o, err
}

func (s *Store) GetIfChanged(ctx context.Context, key, etag string) (io.ReadCloser, *objstore.Object, bool, error) {
	if err := s.diskFull(); err != nil {
		return nil, nil, false, err
	}
	body, o, changed, err := s.doGetIfChanged(ctx, key, etag)
	if full := s.diskFull(); full != nil {
		if body != nil {
			body.Close()
		}
		return nil, nil, false, full
	}
	return body, o, changed, err
}

func (s *Store) Put(ctx context.Context, key string, body io.Reader, md map[string]string, ifMatch string) (*objstore.Object, error) {
	if err := s.diskFull(); err != nil {
		return nil, err
	}
	o, err := s.doPut(ctx, key, body, md, ifMatch)
	if full := s.diskFull(); full != nil {
		return nil, full
	}
	return o, err
}

func (s *Store) PutIfAbsent(ctx context.Context, key string, body io.Reader, md map[string]string) (*objstore.Object, error) {
	if err := s.diskFull(); err != nil {
		return nil, err
	}
	o, err := s.doPutIfAbsent(ctx, key, body, md)
	if full := s.diskFull(); full != nil {
		return nil, full
	}
	return o, err
}

func (s *Store) PutParts(ctx context.Context, key string, parts []objstore.Part, md map[string]string, ifMatch string) (*objstore.Object, error) {
	if err := s.diskFull(); err != nil {
		return nil, err
	}
	o, err := s.doPutParts(ctx, key, parts, md, ifMatch)
	if full := s.diskFull(); full != nil {
		return nil, full
	}
	return o, err
}

// refusing runs one of the calls that answer an error alone.
func (s *Store) refusing(do func() error) error {
	if err := s.diskFull(); err != nil {
		return err
	}
	err := do()
	if full := s.diskFull(); full != nil {
		return full
	}
	return err
}

func (s *Store) Delete(ctx context.Context, key string) error {
	return s.refusing(func() error { return s.doDelete(ctx, key) })
}

func (s *Store) Undelete(ctx context.Context, key string) error {
	return s.refusing(func() error { return s.doUndelete(ctx, key) })
}

func (s *Store) Erase(ctx context.Context, key, versionID string) error {
	return s.refusing(func() error { return s.doErase(ctx, key, versionID) })
}

func (s *Store) EraseAll(ctx context.Context, prefix string) error {
	return s.refusing(func() error { return s.doEraseAll(ctx, prefix) })
}

func (s *Store) ListPages(ctx context.Context, prefix string, fn func([]objstore.Object) error) error {
	return s.refusing(func() error { return s.doListPages(ctx, prefix, fn) })
}

func (s *Store) ListPagesAfter(ctx context.Context, prefix, after string, fn func([]objstore.Object) error) error {
	return s.refusing(func() error { return s.doListPagesAfter(ctx, prefix, after, fn) })
}

func (s *Store) AbortCopy(ctx context.Context, key, id string) error {
	return s.refusing(func() error { return s.doAbortCopy(ctx, key, id) })
}
