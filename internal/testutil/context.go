// SPDX-License-Identifier: MIT

package testutil

import (
	"cmp"
	"context"
	"time"
)

// CancelAfter is a context that is canceled after a number of checks instead of at a
// point in time, so a test can stop code that polls a context at an exact check. Each
// call of Err or Done is a check. A Done channel obtained earlier does not see a later
// cancel. Do not derive a context from it: the context package then calls Done too,
// partly from a goroutine of its own. The zero value is already canceled.
type CancelAfter struct {
	Checks int   // checks left that find the context live; each later one subtracts 1 more
	Reason error // what Err returns once canceled; nil means context.Canceled
}

// Err implements context.Context. It returns nil while checks are left and the reason
// from then on.
func (c *CancelAfter) Err() error {
	c.Checks--
	if c.Checks >= 0 {
		return nil
	}
	return cmp.Or(c.Reason, context.Canceled)
}

// Done implements context.Context. The channel it returns is closed when no checks
// are left, and otherwise never closes.
func (c *CancelAfter) Done() <-chan struct{} {
	done := make(chan struct{})
	if c.Err() != nil {
		close(done)
	}
	return done
}

// Deadline implements context.Context.
func (*CancelAfter) Deadline() (deadline time.Time, ok bool) { return time.Time{}, false }

// Value implements context.Context.
func (*CancelAfter) Value(any) any { return nil }
