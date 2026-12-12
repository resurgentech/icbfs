package metacopy

import "testing"

// N2 (T185): an "always check" folder check that finds the store unchanged
// at the caller's tag while the row is Confirmed at another tag counts a
// wrong mark (MC-38), and the row no longer stands at its old tag. Since
// T189 (MC-41) the plain read that follows keeps the row at the store's
// tag, Confirmed, so the read after it is answered from the copy.
func TestN2_UnchangedAtAnotherTagLowersTheMark(t *testing.T) {
	const k = "fs1-a.metadata"
	c, s, m := openCopy(t, t.TempDir())
	var wrong []string
	c.SetWrongMarkHook(func(key string) { wrong = append(wrong, key) })
	m.set(k, []byte("v1"))
	read(t, s, check, k)
	o2 := m.set(k, []byte("v2")) // another writer
	if _, _, changed, err := s.GetIfChanged(bg, k, o2.ETag); err != nil || changed {
		t.Fatalf("changed %v, %v; want the store unchanged at v2's tag", changed, err)
	}
	if r, _ := c.Get(k); r.ETag != o2.ETag || string(r.Body) != "v2" {
		t.Fatalf("row %q at %s still at a tag the store no longer holds", r.Body, r.ETag)
	}
	if len(wrong) != 1 {
		t.Fatalf("wrong marks %v, want one", wrong)
	}
	m.take()
	if got, _ := read(t, s, confirmed, k); got != "v2" {
		t.Fatalf("a confirmed read got %q", got)
	}
	wantReqs(t, m, 0, "the read that follows, from the row the check kept")
}
