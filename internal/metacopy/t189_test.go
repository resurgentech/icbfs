package metacopy

import (
	"context"
	"io"
	"testing"

	"github.com/resurgentech/icbfs/internal/objstore"
)

// T189: the filesystem's folder check (Revalidate) of a folder's block
// and its .metadata, each "only if changed" with the tag it holds in
// memory, unmarked as Revalidate calls it today.

// folderKeys are what a folder's check reads: its block (no suffix) and
// its .metadata.
var folderKeys = []string{"fs1-dir", "fs1-dir.metadata"}

// checkModes are the modes of a folder's check that may ask the store.
var checkModes = []struct {
	name string
	ctx  context.Context
}{{"if confirmed", confirmed}, {"always check", check}}

func ifChanged(t *testing.T, s *Store, ctx context.Context, key, etag string) (string, bool) {
	t.Helper()
	body, _, changed, err := s.GetIfChanged(ctx, key, etag)
	if err != nil {
		t.Fatalf("GetIfChanged %s: %v", key, err)
	}
	if !changed {
		if body != nil {
			t.Fatalf("GetIfChanged %s: a body with \"not changed\"", key)
		}
		return "", false
	}
	b, _ := io.ReadAll(body)
	body.Close()
	return string(b), true
}

func wantRow(t *testing.T, c *Copy, key, etag, body string) {
	t.Helper()
	r, ok := c.Get(key)
	if !ok || !r.Confirmed || r.ETag != etag || !r.HasBody || string(r.Body) != body {
		t.Fatalf("%s: row held %v %+v, want Confirmed at %s with %q", key, ok, r, etag, body)
	}
}

// TestMC41_NotChangedIsFollowedByOnePlainRead: no row (a read overtaken
// by a forget, or never read), or a row at another tag; the store
// answers "not changed": one plain read follows and is kept, and the
// caller is answered "not changed".
func TestMC41_NotChangedIsFollowedByOnePlainRead(t *testing.T) {
	for _, mode := range checkModes {
		for _, k := range folderKeys {
			t.Run(mode.name+"/"+k, func(t *testing.T) {
				states := []struct {
					name string
					make func(c *Copy, s *Store, m *testStore) *objstore.Object
				}{
					{"read overtaken by a forget", func(c *Copy, s *Store, m *testStore) *objstore.Object {
						o := m.set(k, []byte("v1"))
						m.during = func() { c.MarkNotConfirmed(k) }
						if got, err := read(t, s, block(check), k); err != nil || got != "v1" {
							t.Fatalf("the overtaken read: %q %v", got, err)
						}
						if _, ok := c.Get(k); ok {
							t.Fatal("a read overtaken by a forget kept a row")
						}
						return o
					}},
					{"no row at all", func(c *Copy, s *Store, m *testStore) *objstore.Object {
						return m.set(k, []byte("v1"))
					}},
					{"row at another tag", func(c *Copy, s *Store, m *testStore) *objstore.Object {
						m.set(k, []byte("v0"))
						read(t, s, block(check), k) // Confirmed at v0
						return m.set(k, []byte("v1"))
					}},
				}
				for _, st := range states {
					t.Run(st.name, func(t *testing.T) {
						c, s, m := openCopy(t, t.TempDir())
						var wrong []string
						c.SetWrongMarkHook(func(key string) { wrong = append(wrong, key) })
						o := st.make(c, s, m)
						m.take()
						if got, changed := ifChanged(t, s, mode.ctx, k, o.ETag); changed {
							t.Fatalf("answered changed with %q, want not changed", got)
						}
						wantReqs(t, m, 2, "a check answered not changed, then its plain read")
						wantRow(t, c, k, o.ETag, "v1")
						if st.name == "row at another tag" && len(wrong) != 1 {
							t.Fatalf("wrong marks %v, want the Confirmed row behind told once (MC-38)", wrong)
						}
					})
				}
			})
		}
	}
}

// TestMC41_ChangedBetweenTheTwoRequests: the object changes between the
// store's "not changed" and the plain read: the caller is answered
// "changed", with that body, and the row is at its tag.
func TestMC41_ChangedBetweenTheTwoRequests(t *testing.T) {
	for _, mode := range checkModes {
		for _, k := range folderKeys {
			t.Run(mode.name+"/"+k, func(t *testing.T) {
				c, s, m := openCopy(t, t.TempDir())
				o1 := m.set(k, []byte("v1"))
				var o2 *objstore.Object
				m.during = func() { // inside the conditional request
					m.mu.Lock()
					m.during = func() { o2 = m.set(k, []byte("v2")) } // before the plain read
					m.mu.Unlock()
				}
				got, changed := ifChanged(t, s, mode.ctx, k, o1.ETag)
				if !changed || got != "v2" {
					t.Fatalf("answered changed %v %q, want changed with v2", changed, got)
				}
				wantReqs(t, m, 2, "a check and its plain read")
				wantRow(t, c, k, o2.ETag, "v2")
			})
		}
	}
}

// TestMC41_PlainReadFailsLeavesTheRow: the plain read fails: the caller
// is answered "not changed", as the store said, and the row is left as
// it was, Not confirmed.
func TestMC41_PlainReadFailsLeavesTheRow(t *testing.T) {
	for _, mode := range checkModes {
		for _, k := range folderKeys {
			t.Run(mode.name+"/"+k, func(t *testing.T) {
				c, s, m := openCopy(t, t.TempDir())
				o0 := m.set(k, []byte("v0"))
				read(t, s, block(check), k) // Confirmed at v0
				o1 := m.set(k, []byte("v1"))
				m.during = func() { // inside the conditional request: fail the next
					m.mu.Lock()
					m.fail = errCut
					m.mu.Unlock()
				}
				m.take()
				if got, changed := ifChanged(t, s, mode.ctx, k, o1.ETag); changed {
					t.Fatalf("answered changed with %q, want not changed", got)
				}
				wantReqs(t, m, 2, "a check and its failed plain read")
				r, ok := c.Get(k)
				if !ok || r.Confirmed || r.ETag != o0.ETag || string(r.Body) != "v0" {
					t.Fatalf("row held %v %+v, want as it was (v0), Not confirmed", ok, r)
				}

				// No row: none is made.
				k2 := k + "-none"
				if k == "fs1-dir.metadata" {
					k2 = "fs1-none.metadata"
				}
				o := m.set(k2, []byte("x"))
				m.during = func() {
					m.mu.Lock()
					m.fail = errCut
					m.mu.Unlock()
				}
				if _, changed := ifChanged(t, s, mode.ctx, k2, o.ETag); changed {
					t.Fatal("answered changed, want not changed")
				}
				if _, ok := c.Get(k2); ok {
					t.Fatal("a failed plain read made a row")
				}
			})
		}
	}
}

// TestMC41_PlainReadOvertakenIsNotKept: a forget arrives during the
// plain read: the caller has its answer, and no row is Confirmed (MC-32).
func TestMC41_PlainReadOvertakenIsNotKept(t *testing.T) {
	for _, k := range folderKeys {
		t.Run(k, func(t *testing.T) {
			c, s, m := openCopy(t, t.TempDir())
			o := m.set(k, []byte("v1"))
			m.during = func() {
				m.mu.Lock()
				m.during = func() { c.MarkNotConfirmed(k) }
				m.mu.Unlock()
			}
			if got, changed := ifChanged(t, s, confirmed, k, o.ETag); changed {
				t.Fatalf("answered changed with %q", got)
			}
			if r, ok := c.Get(k); ok && r.Confirmed {
				t.Fatal("a plain read overtaken by a forget left its row Confirmed")
			}
		})
	}
}

// TestMC42_ChangedIsKeptForTheBlockAsForTheMetadata: no row, or a row at
// another tag; the store answers "changed": the body is kept, whether or
// not the call's context is marked.
func TestMC42_ChangedIsKeptForTheBlockAsForTheMetadata(t *testing.T) {
	marks := []struct {
		name string
		ctx  func(context.Context) context.Context
	}{{"unmarked", func(c context.Context) context.Context { return c }}, {"marked", block}}
	for _, mode := range checkModes {
		for _, mark := range marks {
			for _, k := range folderKeys {
				t.Run(mode.name+"/"+mark.name+"/"+k, func(t *testing.T) {
					for _, rowFirst := range []bool{false, true} {
						c, s, m := openCopy(t, t.TempDir())
						o0 := m.set(k, []byte("v0"))
						if rowFirst {
							m.set(k, []byte("v1"))
							read(t, s, block(check), k) // a row at v1, not the caller's v0
						}
						o2 := m.set(k, []byte("v2"))
						m.take()
						got, changed := ifChanged(t, s, mark.ctx(mode.ctx), k, o0.ETag)
						if !changed || got != "v2" {
							t.Fatalf("row first %v: changed %v %q, want v2", rowFirst, changed, got)
						}
						wantReqs(t, m, 1, "a check answered changed")
						wantRow(t, c, k, o2.ETag, "v2")
					}
				})
			}
		}
	}
}

// TestMC43_ConfirmedCheckMakesNoRequest: after MC-41 or MC-42, the
// folder's check again, "if confirmed": no store request.
func TestMC43_ConfirmedCheckMakesNoRequest(t *testing.T) {
	for _, k := range folderKeys {
		t.Run(k, func(t *testing.T) {
			c, s, m := openCopy(t, t.TempDir())
			// After MC-41: a read overtaken, then a check answered "not changed".
			o := m.set(k, []byte("v1"))
			m.during = func() { c.MarkNotConfirmed(k) }
			read(t, s, block(check), k)
			ifChanged(t, s, confirmed, k, o.ETag)
			m.take()
			for range 2 {
				if _, changed := ifChanged(t, s, confirmed, k, o.ETag); changed {
					t.Fatal("answered changed")
				}
			}
			wantReqs(t, m, 0, "a Confirmed folder's check after MC-41")

			// After MC-42: a check of a key with no row answered "changed".
			// (Not k: its row is Confirmed at v1, so "if confirmed" at v1 is
			// answered from the copy, which is MC-43 itself.)
			k2 := "fs1-other"
			if k == "fs1-dir.metadata" {
				k2 = "fs1-other.metadata"
			}
			o1 := m.set(k2, []byte("v1"))
			o2 := m.set(k2, []byte("v2"))
			if _, changed := ifChanged(t, s, confirmed, k2, o1.ETag); !changed {
				t.Fatal("answered not changed, want changed")
			}
			m.take()
			if _, changed := ifChanged(t, s, confirmed, k2, o2.ETag); changed {
				t.Fatal("answered changed")
			}
			wantReqs(t, m, 0, "a Confirmed folder's check after MC-42")
		})
	}
}
