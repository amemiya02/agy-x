package cli

import (
	"testing"

	"github.com/amemiya02/agy-x/internal/lazyre"
)

// Every package-level pattern in the binary compiles: lazyre defers
// compilation to first use, so this is where a bad pattern must fail.
func TestAllLazyRegexpsCompile(t *testing.T) {
	if n := lazyre.Count(); n < 90 {
		t.Fatalf("only %d lazy patterns registered: the binary's packages are not all linked", n)
	}
	if err := lazyre.CompileAll(); err != nil {
		t.Fatal(err)
	}
}
