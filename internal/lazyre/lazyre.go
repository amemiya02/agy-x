// Package lazyre provides package-level regular expressions that compile on
// first use. agy-x is one binary: every short-lived `agy-x hook` process runs
// every linked package's initialisers, and the daemon-side packages hold
// about a hundred patterns the hook client never uses. Deferring compilation
// keeps them off the hook latency path. CompileAll (run by a test over the
// whole binary) reports a bad pattern before it can reach production.
package lazyre

import (
	"fmt"
	"regexp"
	"sync"
)

// Regexp is a *regexp.Regexp compiled on first use. It is safe for
// concurrent use.
type Regexp struct {
	pattern string
	once    sync.Once
	re      *regexp.Regexp
}

var (
	mu  sync.Mutex
	all []*Regexp
)

// New returns a Regexp for pattern; it panics on first use if pattern is
// invalid, as regexp.MustCompile does at init.
func New(pattern string) *Regexp {
	r := &Regexp{pattern: pattern}
	mu.Lock()
	all = append(all, r)
	mu.Unlock()
	return r
}

// CompileAll compiles every Regexp created so far and reports the first
// invalid pattern.
func CompileAll() error {
	mu.Lock()
	rs := append([]*Regexp(nil), all...)
	mu.Unlock()
	for _, r := range rs {
		if _, err := regexp.Compile(r.pattern); err != nil {
			return fmt.Errorf("lazyre: %q: %w", r.pattern, err)
		}
	}
	return nil
}

// Count reports how many Regexps exist (tests).
func Count() int {
	mu.Lock()
	defer mu.Unlock()
	return len(all)
}

// Regexp returns the compiled expression.
func (r *Regexp) Regexp() *regexp.Regexp {
	r.once.Do(func() { r.re = regexp.MustCompile(r.pattern) })
	return r.re
}

func (r *Regexp) String() string                       { return r.pattern }
func (r *Regexp) MatchString(s string) bool            { return r.Regexp().MatchString(s) }
func (r *Regexp) Match(b []byte) bool                  { return r.Regexp().Match(b) }
func (r *Regexp) FindString(s string) string           { return r.Regexp().FindString(s) }
func (r *Regexp) FindStringIndex(s string) []int       { return r.Regexp().FindStringIndex(s) }
func (r *Regexp) FindStringSubmatch(s string) []string { return r.Regexp().FindStringSubmatch(s) }
func (r *Regexp) FindStringSubmatchIndex(s string) []int {
	return r.Regexp().FindStringSubmatchIndex(s)
}
func (r *Regexp) FindAllString(s string, n int) []string { return r.Regexp().FindAllString(s, n) }
func (r *Regexp) FindAllStringIndex(s string, n int) [][]int {
	return r.Regexp().FindAllStringIndex(s, n)
}
func (r *Regexp) FindAllStringSubmatch(s string, n int) [][]string {
	return r.Regexp().FindAllStringSubmatch(s, n)
}
func (r *Regexp) FindAllStringSubmatchIndex(s string, n int) [][]int {
	return r.Regexp().FindAllStringSubmatchIndex(s, n)
}
func (r *Regexp) FindIndex(b []byte) []int               { return r.Regexp().FindIndex(b) }
func (r *Regexp) FindAllIndex(b []byte, n int) [][]int   { return r.Regexp().FindAllIndex(b, n) }
func (r *Regexp) ReplaceAllString(s, repl string) string { return r.Regexp().ReplaceAllString(s, repl) }
func (r *Regexp) ReplaceAllLiteralString(s, repl string) string {
	return r.Regexp().ReplaceAllLiteralString(s, repl)
}
func (r *Regexp) ReplaceAllStringFunc(s string, f func(string) string) string {
	return r.Regexp().ReplaceAllStringFunc(s, f)
}
func (r *Regexp) ReplaceAll(b, repl []byte) []byte { return r.Regexp().ReplaceAll(b, repl) }
func (r *Regexp) Split(s string, n int) []string   { return r.Regexp().Split(s, n) }
func (r *Regexp) SubexpNames() []string            { return r.Regexp().SubexpNames() }
func (r *Regexp) SubexpIndex(name string) int      { return r.Regexp().SubexpIndex(name) }
func (r *Regexp) NumSubexp() int                   { return r.Regexp().NumSubexp() }
