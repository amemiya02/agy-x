//go:build race

package bridge

// raceEnabled reports a race-instrumented test build: timings are logged,
// not asserted (budgets are checked on the uninstrumented build).
const raceEnabled = true
