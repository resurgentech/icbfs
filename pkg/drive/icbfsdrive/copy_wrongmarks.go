package icbfsdrive

// The count of wrong marks and the program's hook (T106-1d, rows MC-38
// and MC-39, interloc's docs/STATES.md section 16). The copy finds a
// wrong mark where an "always check" read of a Confirmed row gets a
// changed version (metacopy.Store.Get's changed branch, and Head's and
// GetIfChanged's) or a write of a Confirmed row is refused
// (metacopy.Store.endWrite with ErrPreconditionFailed): 1d counts it
// there and tells the hook. Until built, nothing is counted.

// WrongMark is one object the copy held as Confirmed that had changed:
// its key, and the path of the call when the drive knows it (MC-38).
type WrongMark struct {
	Key  string
	Path string
}

// WrongMarks is how many wrong marks this drive's filesystem has found
// since its copy opened (MC-38). Until built, 0.
func (d *Drive) WrongMarks() int64 { return 0 }

// OnWrongMark sets the program's hook, told of each wrong mark (MC-38).
// It may be nil. Until built, it is never called.
func (d *Drive) OnWrongMark(fn func(WrongMark)) {}
