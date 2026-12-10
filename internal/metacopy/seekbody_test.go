package metacopy

import (
	"bytes"
	"context"
	"io"
	"strings"
	"testing"

	"github.com/resurgentech/icbfs/internal/objstore"
)

// seekSpy notes, for each write the copy sends on, whether the store got a
// body it can seek.
type seekSpy struct {
	objstore.Store
	seekable []bool
	sent     []string
}

func (s *seekSpy) note(body io.Reader) io.Reader {
	_, ok := body.(io.Seeker)
	s.seekable = append(s.seekable, ok)
	b, _ := io.ReadAll(body)
	s.sent = append(s.sent, string(b))
	return bytes.NewReader(b)
}

func (s *seekSpy) Put(ctx context.Context, key string, body io.Reader, md map[string]string, ifMatch string) (*objstore.Object, error) {
	return s.Store.Put(ctx, key, s.note(body), md, ifMatch)
}

func (s *seekSpy) PutIfAbsent(ctx context.Context, key string, body io.Reader, md map[string]string) (*objstore.Object, error) {
	return s.Store.PutIfAbsent(ctx, key, s.note(body), md)
}

// MC-21: a write through the copy reaches the store with a body it can
// seek (S3 computes the payload's hash and sends a retry from the start),
// whole, and the row is the version written. Found by Drives' first write
// of a record beside the tree with a copy on: "failed to seek body to
// start, request stream is not seekable".
func TestMC21_WriteBodyStaysSeekable(t *testing.T) {
	c, s, m := openCopy(t, t.TempDir())
	// On the real store: a record beside the tree, written if absent.
	o, err := s.PutIfAbsent(bg, "fs1-app-clone.commits", bytes.NewReader([]byte("v1")), nil)
	if err != nil {
		t.Fatalf("PutIfAbsent with a copy on: %v", err)
	}
	r, ok := c.Get("fs1-app-clone.commits")
	if !ok || !r.Confirmed || r.ETag != o.ETag || string(r.Body) != "v1" {
		t.Fatalf("row after PutIfAbsent %+v", r)
	}
	if got, err := read(t, &Store{Store: m, Copy: nil}, bg, "fs1-app-clone.commits"); err != nil || got != "v1" {
		t.Fatalf("the store holds %q, %v", got, err)
	}

	// What the store is handed, for each kind of body.
	spy := &seekSpy{Store: m}
	sp := &Store{Store: spy, Copy: c}
	big := strings.Repeat("x", int(c.opts.BodyLimit)+10)
	writes := []struct {
		what, key, body string
		seekable        bool // the caller's body can seek
		wantSeek, kept  bool
	}{
		{"small metadata, a seekable body", "fs1-b.metadata", "small", true, true, true},
		{"small metadata, a body that cannot seek", "fs1-c.metadata", "small", false, true, true},
		{"metadata over the limit, a seekable body", "fs1-d.metadata", big, true, true, false},
		{"a file's content, a seekable body", "fs1-e", "content", true, true, false},
	}
	for i, w := range writes {
		var body io.Reader = strings.NewReader(w.body)
		if !w.seekable {
			body = io.MultiReader(body) // hides Seek
		}
		if _, err := sp.Put(bg, w.key, body, nil, ""); err != nil {
			t.Fatalf("%s: %v", w.what, err)
		}
		if spy.seekable[i] != w.wantSeek {
			t.Errorf("%s: the store got a seekable body: %v, want %v", w.what, spy.seekable[i], w.wantSeek)
		}
		if spy.sent[i] != w.body {
			t.Errorf("%s: the store got %d bytes, want the %d written", w.what, len(spy.sent[i]), len(w.body))
		}
		r, _ := c.Get(w.key)
		if r.HasBody != w.kept || (w.kept && string(r.Body) != w.body) {
			t.Errorf("%s: row keeps a body: %v (%d bytes), want kept %v", w.what, r.HasBody, len(r.Body), w.kept)
		}
	}
}
