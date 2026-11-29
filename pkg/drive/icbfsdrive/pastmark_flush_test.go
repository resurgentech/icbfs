package icbfsdrive

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"

	"github.com/resurgentech/icbfs/internal/icbfs"
	"github.com/resurgentech/icbfs/internal/testutil/miniotest"
)

// TestUC17_FlushPastMarkSendsTheMarkPutOffAndWaitsForOneBeingSent: a
// mark put off is sent by FlushPastMark at once, not at the second's end
// nor at Close; with none put off it sends nothing; one the timer is
// sending is waited for; the mark's error is returned (interloc
// docs/STATES.md UC-17: a Mirror daemon flushes before its clean release).
func TestUC17_FlushPastMarkSendsTheMarkPutOffAndWaitsForOneBeingSent(t *testing.T) {
	store := &requestCounter{Store: miniotest.Store(t), n: map[string]int{}}
	d := newDrive(t, store, icbfs.Settings{Name: "flushmark", Size: 1 << 30, RootMode: 0o777, Created: year(2015)}, "")
	ctx := system()
	marks := func() int {
		store.mu.Lock()
		defer store.mu.Unlock()
		n := store.n["PUT past"]
		delete(store.n, "PUT past")
		return n
	}
	// The last mark "an hour from now": the one put off waits past the
	// test's end unless flushed, so no timer sends it meanwhile.
	d.past.mu.Lock()
	d.past.last = time.Now().Add(time.Hour)
	d.past.mu.Unlock()
	d.past.changed(ctx)
	if n := marks(); n != 0 {
		t.Fatalf("set up: a change within a second of the last mark sent %d at once, want none", n)
	}
	if err := d.FlushPastMark(ctx); err != nil {
		t.Fatal(err)
	}
	if n := marks(); n != 1 {
		t.Fatalf("UC-17: FlushPastMark sent %d marks put off, want 1 at once", n)
	}
	if err := d.FlushPastMark(ctx); err != nil {
		t.Fatal(err)
	}
	d.Close()
	if n := marks(); n != 0 {
		t.Fatalf("UC-17: FlushPastMark again and Close sent %d marks with none put off, want none", n)
	}

	// One the timer is sending: the flush returns only once it is sent.
	p := &pastMarker{}
	sending, release := make(chan struct{}), make(chan struct{})
	var sent atomic.Bool
	p.mark = func(context.Context) error {
		close(sending)
		<-release
		sent.Store(true)
		return nil
	}
	p.last = time.Now()
	p.changed(ctx) // put off: the timer sends it within the second
	<-sending
	done := make(chan error, 1)
	go func() { done <- p.flushNow(ctx) }()
	// Not a bound on anything: a flush that does not wait for the timer's
	// mark returns at once, and this only gives it the time to.
	time.Sleep(100 * time.Millisecond)
	select {
	case <-done:
		t.Fatal("UC-17: the flush returned while the timer's mark was still being sent")
	default:
	}
	close(release)
	if err := <-done; err != nil || !sent.Load() {
		t.Fatalf("UC-17: the flush after the timer's mark: %v, sent %v; want nil after it was sent", err, sent.Load())
	}

	// A mark that fails: its error.
	q := &pastMarker{mark: func(context.Context) error { return errors.New("the store is down") }}
	q.last = time.Now().Add(time.Hour)
	q.changed(ctx)
	if err := q.flushNow(ctx); err == nil {
		t.Fatal("UC-17: a put-off mark that failed to send flushed with no error")
	}
}
