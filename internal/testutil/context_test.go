// SPDX-License-Identifier: MIT

package testutil

import (
	"context"
	"errors"
	"testing"
)

// TestCancelAfter checks that Err and Done draw on the same number of checks and
// agree on whether the context is canceled, so a test does not depend on which of the
// two the code polls.
func TestCancelAfter(t *testing.T) {
	ctx := &CancelAfter{Checks: 2}
	if err := ctx.Err(); err != nil {
		t.Fatalf("check 1: Err = %v, want nil", err)
	}
	if isDone(ctx) {
		t.Fatal("check 2: Done is closed, want it open")
	}
	if !isDone(ctx) {
		t.Error("check 3: Done is open, want it closed")
	}
	if err := ctx.Err(); !errors.Is(err, context.Canceled) {
		t.Errorf("check 4: Err = %v, want context.Canceled", err)
	}
	if ctx.Checks != -2 {
		t.Errorf("Checks = %d after 2 checks too many, want -2", ctx.Checks)
	}
}

func isDone(ctx context.Context) bool {
	select {
	case <-ctx.Done():
		return true
	default:
		return false
	}
}
