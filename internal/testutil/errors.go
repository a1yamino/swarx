// Package testutil provides fixtures and assertions shared by Swarx tests.
package testutil

import "testing"

// NoError fails at the call site if err is non-nil, optionally naming the operation.
func NoError(t testing.TB, err error, operation ...string) {
	if err == nil {
		return
	}
	t.Helper()
	if len(operation) > 0 {
		t.Fatalf("%s: %v", operation[0], err)
	}
	t.Fatal(err)
}
