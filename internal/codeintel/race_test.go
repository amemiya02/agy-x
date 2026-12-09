//go:build race

package codeintel

// The race detector slows the pure-Go parser several times over; under a
// loaded parallel test run a 3 s budget would stop small parses early.
func init() { tsParseTimeout *= 10 }
