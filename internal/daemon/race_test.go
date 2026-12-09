//go:build race

package daemon

import "time"

// Race-instrumented builds run several times slower, and the full suite runs
// packages in parallel: scale the hook-path budgets so tests check what is
// injected, not how a loaded race build compares with production budgets
// (those are measured on the uninstrumented build).
func init() {
	for _, d := range []*time.Duration{&sessionIngestWait, &turnIngestWait, &invokeIngestWait, &bridgeBudget, &memoryBudget} {
		*d *= 5
	}
}
