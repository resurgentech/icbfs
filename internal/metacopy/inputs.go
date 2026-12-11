package metacopy

import "errors"

// ErrTrustAfterForget is "trust what you hold" after "forget everything"
// in this open (MC-30, MC-31): the rows the last run left would come back
// Confirmed over the program's own forget. Refused, never done.
var ErrTrustAfterForget = errors.New("metacopy: trust what you hold refused: everything was forgotten since the open")

// TrustHeld counts as Confirmed again the rows the last run left
// Confirmed (MC-31): those still at the previous term, which no read,
// write or forget of this open has touched. Only the program can know the
// last run ended clean and nothing else has written since; an open alone
// never does this (MC-4). After a MoveTerm in this open it is refused.
func (c *Copy) TrustHeld() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.full {
		return ErrDiskFull
	}
	if c.off || c.db == nil {
		return nil
	}
	if c.term != c.prevTerm+1 {
		return ErrTrustAfterForget
	}
	if c.prevTerm == 0 {
		return nil // a new file: no last run
	}
	if _, err := c.db.Exec(`UPDATE rows SET term=? WHERE term=?`, c.term, c.prevTerm); err != nil {
		c.fail(err)
		return c.errOr(err)
	}
	return nil
}
