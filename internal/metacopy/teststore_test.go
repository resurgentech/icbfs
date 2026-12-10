package metacopy

import (
	"bytes"
	"context"
	"errors"
	"io"
	"sync"
	"testing"

	"github.com/resurgentech/icbfs/internal/objstore"
	"github.com/resurgentech/icbfs/internal/testutil/miniotest"
)

// testStore is the package's MinIO (miniotest), wrapped as the drive's
// tests wrap it (requests_test.go): it counts the requests the copy
// sends, and can fail or interleave with the next one.
type testStore struct {
	objstore.Store
	mu sync.Mutex
	n  int
	// fail, if set, is the error of the next request (then cleared).
	fail error
	// during, if set, runs inside the next request, before it is sent.
	during func()
	// afterGet, if set, runs once the next Get has its answer, before the
	// answer reaches the copy.
	afterGet func()
	// sizeZero makes Get answer Size 0, as a response with no length.
	sizeZero bool
}

// newStore is a throwaway MinIO of the test's own.
func newStore(t *testing.T) *testStore {
	t.Helper()
	return &testStore{Store: miniotest.Store(t)}
}

func (m *testStore) take() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	n := m.n
	m.n = 0
	return n
}

func (m *testStore) req() error {
	m.mu.Lock()
	m.n++
	err, during := m.fail, m.during
	m.fail, m.during = nil, nil
	m.mu.Unlock()
	if during != nil {
		during()
	}
	return err
}

// set writes key behind the copy's back (another writer), uncounted.
func (m *testStore) set(key string, body []byte) *objstore.Object {
	o, err := m.Store.Put(context.Background(), key, bytes.NewReader(body), nil, "")
	if err != nil {
		panic(err)
	}
	return o
}

func (m *testStore) Get(ctx context.Context, key string) (io.ReadCloser, *objstore.Object, error) {
	if err := m.req(); err != nil {
		return nil, nil, err
	}
	body, o, err := m.Store.Get(ctx, key)
	m.mu.Lock()
	after, zero := m.afterGet, m.sizeZero
	m.afterGet = nil
	m.mu.Unlock()
	if after != nil {
		after()
	}
	if o != nil && zero {
		o.Size = 0
	}
	return body, o, err
}

func (m *testStore) Head(ctx context.Context, key string) (*objstore.Object, error) {
	if err := m.req(); err != nil {
		return nil, err
	}
	return m.Store.Head(ctx, key)
}

func (m *testStore) GetIfChanged(ctx context.Context, key, etag string) (io.ReadCloser, *objstore.Object, bool, error) {
	if err := m.req(); err != nil {
		return nil, nil, false, err
	}
	return m.Store.GetIfChanged(ctx, key, etag)
}

func (m *testStore) Put(ctx context.Context, key string, body io.Reader, md map[string]string, ifMatch string) (*objstore.Object, error) {
	b, _ := io.ReadAll(body)
	if err := m.req(); err != nil {
		return nil, err
	}
	return m.Store.Put(ctx, key, bytes.NewReader(b), md, ifMatch)
}

func (m *testStore) PutIfAbsent(ctx context.Context, key string, body io.Reader, md map[string]string) (*objstore.Object, error) {
	b, _ := io.ReadAll(body)
	if err := m.req(); err != nil {
		return nil, err
	}
	return m.Store.PutIfAbsent(ctx, key, bytes.NewReader(b), md)
}

func (m *testStore) Delete(ctx context.Context, key string) error {
	if err := m.req(); err != nil {
		return err
	}
	return m.Store.Delete(ctx, key)
}

func (m *testStore) Undelete(ctx context.Context, key string) error {
	if err := m.req(); err != nil {
		return err
	}
	return m.Store.Undelete(ctx, key)
}

func (m *testStore) EraseAll(ctx context.Context, prefix string) error {
	if err := m.req(); err != nil {
		return err
	}
	return m.Store.EraseAll(ctx, prefix)
}

var errCut = errors.New("connection reset")
