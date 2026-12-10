package icbfsdrive

import (
	"sync"

	"github.com/resurgentech/icbfs/internal/metacopy"
)

// The count of wrong marks and the program's hook (T106-1d, rows MC-38
// and MC-39, interloc's docs/STATES.md section 16). The copy finds a
// wrong mark where an "always check" read of a Confirmed row gets a
// changed version (metacopy.Store.Get's changed branch) or a write of a
// Confirmed row is refused (metacopy.Store.endWrite with
// ErrPreconditionFailed), and tells the hook metacopy.Copy holds. The
// copy is one a filesystem in a process (MC-5), shared by every drive of
// it, so the count is the copy's and each drive's hook is told.
//
// MC-39: nothing here starts work. A check runs inside the call it
// belongs to, with that call's context, and a stop cuts it with the call.

// WrongMark is one object the copy held as Confirmed that had changed:
// its key, and the path of the call when the drive knows it (MC-38).
type WrongMark struct {
	Key  string
	Path string
}

// wrongMarks is a copy's count and the hooks of the drives that use it.
type wrongMarks struct {
	mu     sync.Mutex
	drives int // drives open on the copy
	count  int64
	hooks  map[*Drive]func(WrongMark)
}

var (
	wrongMarksMu sync.Mutex
	wrongMarksOf = map[*metacopy.Copy]*wrongMarks{}
)

// watchWrongMarks notes one more drive on c, setting c's hook the first
// time. Called where the drive opens its copy.
func watchWrongMarks(c *metacopy.Copy) {
	if c == nil {
		return
	}
	wrongMarksMu.Lock()
	defer wrongMarksMu.Unlock()
	w := wrongMarksOf[c]
	if w == nil {
		w = &wrongMarks{hooks: map[*Drive]func(WrongMark){}}
		wrongMarksOf[c] = w
		c.SetWrongMarkHook(w.found)
	}
	w.drives++
}

// unwatchWrongMarks notes d gone from c; the last drive drops c's count.
func unwatchWrongMarks(c *metacopy.Copy, d *Drive) {
	if c == nil {
		return
	}
	wrongMarksMu.Lock()
	defer wrongMarksMu.Unlock()
	w := wrongMarksOf[c]
	if w == nil {
		return
	}
	w.mu.Lock()
	delete(w.hooks, d)
	w.drives--
	last := w.drives <= 0
	w.mu.Unlock()
	if last {
		c.SetWrongMarkHook(nil)
		delete(wrongMarksOf, c)
	}
}

// found counts one wrong mark and tells each drive's hook, outside the
// lock. The path is the call's when known; the copy's hook gives only
// the key today, so it is "".
func (w *wrongMarks) found(key string) {
	w.mu.Lock()
	w.count++
	fns := make([]func(WrongMark), 0, len(w.hooks))
	for _, fn := range w.hooks {
		fns = append(fns, fn)
	}
	w.mu.Unlock()
	m := WrongMark{Key: key}
	for _, fn := range fns {
		fn(m)
	}
}

func (d *Drive) wrongMarkState() *wrongMarks {
	if d.copy == nil {
		return nil
	}
	wrongMarksMu.Lock()
	defer wrongMarksMu.Unlock()
	return wrongMarksOf[d.copy]
}

// WrongMarks is how many wrong marks this drive's filesystem has found
// since its copy opened (MC-38). Off is 0.
func (d *Drive) WrongMarks() int64 {
	w := d.wrongMarkState()
	if w == nil {
		return 0
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.count
}

// OnWrongMark sets the program's hook, told of each wrong mark (MC-38).
// It may be nil. With the copy Off it is never called.
func (d *Drive) OnWrongMark(fn func(WrongMark)) {
	w := d.wrongMarkState()
	if w == nil {
		return
	}
	w.mu.Lock()
	defer w.mu.Unlock()
	if fn == nil {
		delete(w.hooks, d)
		return
	}
	w.hooks[d] = fn
}
