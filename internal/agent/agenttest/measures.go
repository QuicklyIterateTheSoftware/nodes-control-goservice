package agenttest

import "testing"

// Measures skips a test of speed or memory where its numbers say nothing: with -short, and under the race detector, which multiplies both.
func Measures(t testing.TB) {
	t.Helper()
	if testing.Short() || raced {
		t.Skip("a measurement")
	}
}
