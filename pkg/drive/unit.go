package drive

import "context"

// Unit is a unit of work's word on what a drive may take as checked
// against the store (icbfs-git's pkg/unit, T101-3): a folder a drive
// checked for a read while the unit's mark stood is used again without
// asking, until the mark moves. FolderMark is the unit's id and its mark
// now; ok is false when the unit may not be trusted for anything (ended,
// or not yet able to hear of its own writes). The mark moves at least at
// every write the unit sends to the store, every store request of it that
// failed, and its end.
//
// A drive with no Unit in the context (every program that carries none)
// behaves as before: it checks each folder at every use. A change through
// the drive checks every folder of its own walk whatever the Unit holds.
type Unit interface {
	FolderMark() (id, mark uint64, ok bool)
}

type unitKey struct{}

// WithUnit is ctx carrying u (nil: none).
func WithUnit(ctx context.Context, u Unit) context.Context {
	return context.WithValue(ctx, unitKey{}, u)
}

// UnitOf is the Unit ctx carries, or nil.
func UnitOf(ctx context.Context) Unit {
	u, _ := ctx.Value(unitKey{}).(Unit)
	return u
}

// WithoutUnit is ctx with no Unit: for a change, whose walk checks every
// folder as a drive with no unit does.
func WithoutUnit(ctx context.Context) context.Context {
	if UnitOf(ctx) == nil {
		return ctx
	}
	return context.WithValue(ctx, unitKey{}, nil)
}
