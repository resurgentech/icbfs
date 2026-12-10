package metacopy

// markIfGone tells the wrong-mark hook (MC-38) when the store answers
// "not there" for a row held Confirmed as there: the object had changed
// (it was deleted) behind the copy. T106-1d.
func (s *Store) markIfGone(key string, r Row, held bool) {
	if held && r.Confirmed && !r.Gone {
		s.Copy.wrongMark(key)
	}
}
