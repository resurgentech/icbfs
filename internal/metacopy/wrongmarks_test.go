package metacopy

import (
	"bytes"
	"io"
	"strings"
	"sync"
	"testing"

	"github.com/resurgentech/icbfs/internal/objstore"
)

// hooked opens a copy whose wrong marks are collected.
func hooked(t *testing.T) (*Store, *testStore, func() []string) {
	t.Helper()
	c, s, m := openCopy(t, t.TempDir())
	var mu sync.Mutex
	var keys []string
	c.SetWrongMarkHook(func(k string) {
		mu.Lock()
		keys = append(keys, k)
		mu.Unlock()
	})
	return s, m, func() []string {
		mu.Lock()
		defer mu.Unlock()
		out := keys
		keys = nil
		return out
	}
}

func wantMarks(t *testing.T, got []string, want ...string) {
	t.Helper()
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("wrong marks told %v, want %v", got, want)
	}
}

// TestMC38_EachAlwaysCheckReadTellsAChangedConfirmedRow: Get, Head and
// GetIfChanged, an object changed or gone behind a Confirmed row: the
// caller gets the store's answer and the hook is told the key, once.
// An unchanged check tells nothing.
func TestMC38_EachAlwaysCheckReadTellsAChangedConfirmedRow(t *testing.T) {
	s, m, marks := hooked(t)
	const k = "fs1-a.metadata"
	m.set(k, []byte("one"))
	read(t, s, check, k) // Confirmed
	read(t, s, check, k) // unchanged: no mark
	o0, _ := s.Head(check, k)
	s.GetIfChanged(block(check), k, o0.ETag)
	wantMarks(t, marks())

	m.set(k, []byte("two"))
	if got, _ := read(t, s, check, k); got != "two" {
		t.Fatalf("Get after a change: %q", got)
	}
	wantMarks(t, marks(), k)

	m.set(k, []byte("three"))
	o, err := s.Head(check, k)
	if err != nil || o.Size != 5 {
		t.Fatalf("Head after a change: %v %v", o, err)
	}
	wantMarks(t, marks(), k)

	o, _ = s.Head(check, k) // Confirmed at three
	m.set(k, []byte("four"))
	body, _, changed, err := s.GetIfChanged(block(check), k, o.ETag)
	if err != nil || !changed {
		t.Fatalf("GetIfChanged after a change: %v %v", changed, err)
	}
	b, _ := io.ReadAll(body)
	body.Close()
	if string(b) != "four" {
		t.Fatalf("GetIfChanged body %q", b)
	}
	wantMarks(t, marks(), k)

	// Gone behind the copy: a change too.
	read(t, s, check, k)
	m.Store.Delete(bg, k)
	if _, err := read(t, s, check, k); !objstore.IsNotFound(err) {
		t.Fatalf("Get of a deleted object: %v", err)
	}
	wantMarks(t, marks(), k)
	read(t, s, check, k) // held Gone, still gone: no mark
	wantMarks(t, marks())
}

// TestMC38_RefusedWriteOfConfirmedRowTells: a write based on the version
// the copy held Confirmed, refused because another writer moved it.
func TestMC38_RefusedWriteOfConfirmedRowTells(t *testing.T) {
	s, m, marks := hooked(t)
	const k = "fs1-b.metadata"
	o := m.set(k, []byte("one"))
	read(t, s, check, k)
	m.set(k, []byte("two"))
	_, err := s.Put(bg, k, bytes.NewReader([]byte("mine")), nil, o.ETag)
	if !objstore.IsPreconditionFailed(err) {
		t.Fatalf("a write on a moved base: %v", err)
	}
	wantMarks(t, marks(), k)
}
