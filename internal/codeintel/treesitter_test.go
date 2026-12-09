package codeintel

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	tsruntime "github.com/odvcencio/gotreesitter/grammars/runtime"
)

// renderOutline prints symbols one per line: indentation, kind, name,
// 1-based start line and (when set) the detail.
func renderOutline(syms []Symbol, depth int, b *strings.Builder) {
	for _, s := range syms {
		fmt.Fprintf(b, "%s%s %s @%d", strings.Repeat("  ", depth), s.Kind, s.Name, s.Range.Line)
		if s.Detail != "" {
			fmt.Fprintf(b, " | %s", s.Detail)
		}
		b.WriteByte('\n')
		renderOutline(s.Children, depth+1, b)
	}
}

var tsSamples = map[string]struct {
	file, src, want string
}{
	"go": {"sample.go", `package sample

import "fmt"

// Answer is the answer.
const Answer = 42

const (
	A, B = 1, 2
	c    = "x"
)

var (
	verbose bool
	x, y    = 1, 2
)

type Point struct {
	X, Y int
	Name string ` + "`json:\"name\"`" + `
	fmt.Stringer
}

type Shape interface {
	Area() float64
	fmt.Stringer
}

type ID = string

type (
	Celsius float64
	Pair[K comparable, V any] struct{ Key K; Val V }
)

func New(x, y int) *Point { return &Point{X: x, Y: y} }

func (p *Point) Dist(q Point) float64 {
	return 0
}

func (Pair[K, V]) String() string { return "" }

func Map[T, U any](xs []T, f func(T) U) []U { return nil }
`, `constant Answer @6
constant A @9
constant B @9
constant c @10
variable verbose @14 | bool
variable x @15
variable y @15
struct Point @18
  field X @19 | int
  field Y @19 | int
  field Name @20 | string
  field Stringer @21 | fmt.Stringer
interface Shape @24
  method Area @25 | Area() float64
  interface Stringer @26 | fmt.Stringer
type ID @29 | = string
type Celsius @32 | float64
struct Pair @33
  field Key @33 | K
  field Val @33 | V
function New @36 | func New(x, y int) *Point
method Dist @38 | func (p *Point) Dist(q Point) float64
method String @42 | func (Pair[K, V]) String() string
function Map @44 | func Map[T, U any](xs []T, f func(T) U) []U
`},
	"typescript": {"sample.ts", `import { x } from "y";
export const API = "v1";
let counter = 0;
export function add(a: number, b: number): number { return a + b; }
export default class Widget<T> extends Base implements I {
  private name: string = "";
  static count = 0;
  constructor(public id: number) { super(); }
  get label(): string { return this.name; }
  render(): void { const inner = () => 1; }
}
interface Shape { area(): number; readonly sides: number; }
type Point = { x: number; y: number };
enum Color { Red, Green = 2 }
export const handler = async (req: Request) => { return 1; };
namespace NS { export function inner() {} }
declare module "foo" { export function bar(): void; }
function* gen() {}
abstract class Abs { abstract m(): void; }
`, `constant API @2
variable counter @3
function add @4 | function add(a: number, b: number): number
class Widget @5 | extends Base implements I
  property name @6 | string
  property count @7
  constructor constructor @8 | constructor(public id: number)
  property label @9 | get label(): string
  method render @10 | render(): void
interface Shape @12
  method area @12 | area(): number
  property sides @12 | number
type Point @13 | { x: number; y: number }
enum Color @14
  enumMember Red @14
  enumMember Green @14 | 2
function handler @15 | async (req: Request) =>
namespace NS @16
  function inner @16 | function inner()
module foo @17
  function bar @17 | function bar(): void
function gen @18 | function* gen()
class Abs @19
  method m @19 | abstract m(): void
`},
	"tsx": {"view.tsx", `import React from "react";
type Props = { title: string };
export function Header({ title }: Props) { return <h1 className="t">{title}</h1>; }
export const Footer = () => <footer>bye</footer>;
export default class App extends React.Component<Props> {
  render() { return <div><Header title="x" /><Footer /></div>; }
}
`, `type Props @2 | { title: string }
function Header @3 | function Header({ title }: Props)
function Footer @4 | () =>
class App @5 | extends React.Component<Props>
  method render @6 | render()
`},
	"javascript": {"lib.mjs", `const fs = require("fs");
export const VERSION = "1.0";
var legacy = 1;
export function load(path) { return fs.readFileSync(path); }
export class Cache extends Map {
  #secret = 1;
  static create() { return new Cache(); }
  get size2() { return this.size; }
  async fetch(key) {}
}
module.exports.helper = function helper() {};
const arrow = async (a, b) => a + b;
function* items() {}
`, `constant fs @1
constant VERSION @2
variable legacy @3
function load @4 | function load(path)
class Cache @5 | extends Map
  property #secret @6
  method create @7 | static create()
  property size2 @8 | get size2()
  method fetch @9 | async fetch(key)
function helper @11 | module.exports.helper = function helper()
function arrow @12 | async (a, b) =>
function items @13 | function* items()
`},
	"python": {"mod.py", `"""Docstring."""
import os

MAX_SIZE = 10
counter = 0

def helper(a, b=2, *args, **kw) -> int:
    def inner():
        pass
    return a

@decorator
def decorated():
    pass

class Base:
    pass

class Widget(Base, metaclass=Meta):
    """A widget."""
    kind = "w"
    LIMIT: int = 3

    def __init__(self, name):
        self.name = name

    @property
    def label(self) -> str:
        return self.name

    async def run(self):
        pass

    class Inner:
        def deep(self): ...

async def main():
    pass
`, `constant MAX_SIZE @4
variable counter @5
function helper @7 | def helper(a, b=2, *args, **kw) -> int
function decorated @12 | def decorated()
class Base @16
class Widget @19 | (Base, metaclass=Meta)
  field kind @21
  field LIMIT @22 | int
  constructor __init__ @24 | def __init__(self, name)
  method label @27 | def label(self) -> str
  method run @31 | async def run(self)
  class Inner @34
    method deep @35 | def deep(self)
function main @37 | async def main()
`},
	"rust": {"lib.rs", `use std::fmt;

pub const MAX: usize = 10;
static mut COUNTER: u32 = 0;

/// A point.
#[derive(Debug)]
pub struct Point { pub x: i32, y: i32 }

pub struct Unit;

pub enum Shape { Circle(f64), Square { side: f64 }, Empty }

pub trait Area {
    type Output;
    const SIDES: u32;
    fn area(&self) -> f64;
}

impl Area for Point {
    type Output = f64;
    const SIDES: u32 = 0;
    fn area(&self) -> f64 { 0.0 }
}

impl<T: fmt::Debug> Wrapper<T> {
    pub fn new(v: T) -> Self { Wrapper(v) }
}

pub mod nested {
    pub fn inner() {}
}

macro_rules! square { ($x:expr) => { $x * $x }; }

type Result<T> = std::result::Result<T, String>;

pub async fn fetch<'a>(url: &'a str) -> Result<String> { todo!() }

union Bits { i: u32, f: f32 }

extern "C" { fn abs(x: i32) -> i32; }
`, `constant MAX @3 | usize
variable COUNTER @4 | u32
struct Point @8
  field x @8 | i32
  field y @8 | i32
struct Unit @10
enum Shape @12
  enumMember Circle @12
  enumMember Square @12
  enumMember Empty @12
interface Area @14
  type Output @15
  constant SIDES @16 | u32
  method area @17 | fn area(&self) -> f64
impl impl Area for Point @20
  type Output @21 | f64
  constant SIDES @22 | u32
  method area @23 | fn area(&self) -> f64
impl impl Wrapper<T> @26
  method new @27 | pub fn new(v: T) -> Self
module nested @30
  function inner @31 | pub fn inner()
macro square @34
type Result @36 | std::result::Result<T, String>
function fetch @38 | pub async fn fetch<'a>(url: &'a str) -> Result<String>
struct Bits @40
  field i @40 | u32
  field f @40 | f32
function abs @42 | fn abs(x: i32) -> i32
`},
}

func TestTreeSitterOutlines(t *testing.T) {
	if grammarsLoadedAtStart != 0 {
		t.Fatalf("%d grammars were loaded before any test ran: loading must be lazy", grammarsLoadedAtStart)
	}
	ws := canonTempDir(t)
	p := NewPool(testConfig(nil), nil)
	defer p.Close()
	for lang, sample := range tsSamples {
		t.Run(lang, func(t *testing.T) {
			path := filepath.Join(ws, sample.file)
			if err := os.WriteFile(path, []byte(sample.src), 0o644); err != nil {
				t.Fatal(err)
			}
			syms, engine, err := p.Outline(context.Background(), ws, sample.file)
			if err != nil {
				t.Fatal(err)
			}
			if engine != "treesitter" {
				t.Fatalf("engine = %q", engine)
			}
			var b strings.Builder
			renderOutline(syms, 0, &b)
			if got := b.String(); got != sample.want {
				t.Errorf("outline mismatch\n--- got\n%s--- want\n%s", got, sample.want)
			}
			checkRanges(t, syms, sample.src, path)
		})
	}
}

// checkRanges verifies every symbol range lies inside the file, starts
// before it ends, and contains the symbol's name (except synthetic names).
func checkRanges(t *testing.T, syms []Symbol, src, path string) {
	t.Helper()
	idx := newTextIndex([]byte(src))
	for _, s := range syms {
		r := s.Range
		if r.Path != path {
			t.Errorf("%s: path %q, want %q", s.Name, r.Path, path)
		}
		start, ok1 := idx.userOffset(r.Line, r.Column)
		end, ok2 := idx.userOffset(r.EndLine, r.EndColumn)
		if !ok1 || !ok2 || end < start {
			t.Errorf("%s: bad range %+v", s.Name, r)
			continue
		}
		text := src[start:end]
		if s.Kind != "impl" && !strings.Contains(text, strings.Trim(s.Name, `"`)) {
			t.Errorf("%s: range text %q does not contain the name", s.Name, text)
		}
		checkRanges(t, s.Children, src, path)
	}
}

func TestTreeSitterRobustness(t *testing.T) {
	var ts treeSitter
	ctx := context.Background()
	// Syntax errors still produce the recognisable declarations.
	syms, err := ts.outline(ctx, tsGo, []byte("package x\n\nfunc Good() {}\n\nfunc Broken( {\n\nfunc After() {}\n"))
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, s := range syms {
		names = append(names, s.name)
	}
	if !strings.Contains(strings.Join(names, ","), "Good") {
		t.Errorf("broken file outline = %q", names)
	}
	// Empty input.
	if syms, err := ts.outline(ctx, tsPython, nil); err != nil || len(syms) != 0 {
		t.Errorf("empty outline = %v, %v", syms, err)
	}
	// Oversized input is refused.
	if _, err := ts.outline(ctx, tsGo, make([]byte, maxOutlineBytes+1)); err == nil {
		t.Error("oversized input accepted")
	}
	// A cancelled context stops the parse.
	cctx, cancel := context.WithCancel(ctx)
	cancel()
	big := []byte("package x\n" + strings.Repeat("func F() { if true { for { x := []int{1,2,3}; _ = x } } }\n", 20000))
	if _, err := ts.outline(cctx, tsGo, big); err == nil {
		t.Error("cancelled parse succeeded")
	}
}

func TestGrammarFor(t *testing.T) {
	cases := map[string]tsGrammar{
		"a.go": tsGo, "a.ts": tsTypeScript, "a.mts": tsTypeScript, "a.cts": tsTypeScript, "a.d.ts": tsTypeScript,
		"a.tsx": tsTSX, "a.js": tsJavaScript, "a.jsx": tsJavaScript, "a.mjs": tsJavaScript, "a.cjs": tsJavaScript,
		"a.py": tsPython, "a.pyi": tsPython, "a.rs": tsRust, "A.GO": tsGo, "a.c": tsNone, "Makefile": tsNone,
	}
	for name, want := range cases {
		if got := grammarFor(name); got != want {
			t.Errorf("grammarFor(%q) = %v, want %v", name, got, want)
		}
	}
}

// TestTreeSitterUnload checks that Sweep unloads grammars idle for longer
// than the TTL, and that a later outline reloads them.
func TestTreeSitterUnload(t *testing.T) {
	var ts treeSitter
	if _, err := ts.outline(context.Background(), tsPython, []byte("def f(): pass\n")); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(strings.Join(ts.loaded(), ","), "python") {
		t.Fatalf("loaded = %q", ts.loaded())
	}
	if n := ts.sweep(time.Now(), time.Hour); n != 0 {
		t.Fatalf("sweep of fresh grammar unloaded %d", n)
	}
	if n := ts.sweep(time.Now().Add(2*time.Hour), time.Hour); n < 1 {
		t.Fatalf("sweep unloaded %d grammars", n)
	}
	if strings.Contains(strings.Join(ts.loaded(), ","), "python") {
		t.Fatalf("python still loaded: %q", ts.loaded())
	}
	loadedBefore, _ := tsruntime.EmbeddedLanguageCacheStats()
	syms, err := ts.outline(context.Background(), tsPython, []byte("def g(): pass\n"))
	if err != nil || len(syms) != 1 || syms[0].name != "g" {
		t.Fatalf("outline after unload = %v, %v", syms, err)
	}
	if loadedAfter, _ := tsruntime.EmbeddedLanguageCacheStats(); loadedAfter != loadedBefore+1 {
		t.Errorf("grammar cache %d → %d after reload", loadedBefore, loadedAfter)
	}
}

func TestFindSymbol(t *testing.T) {
	var ts treeSitter
	src := []byte(`package x

type T struct{ F int }

func (t *T) Method() {}

func (T) Other() {}

func Method() {}
`)
	syms, err := ts.outline(context.Background(), tsGo, src)
	if err != nil {
		t.Fatal(err)
	}
	idx := newTextIndex(src)
	check := func(name string, wantLine int, wantOK bool) {
		t.Helper()
		s, ok := findSymbol(syms, name)
		if ok != wantOK {
			t.Fatalf("findSymbol(%q) ok = %v", name, ok)
		}
		if !ok {
			return
		}
		if l, _ := idx.userPos(s.nameStart); l != wantLine {
			t.Errorf("findSymbol(%q) at line %d, want %d", name, l, wantLine)
		}
		if got := string(src[s.nameStart:s.nameEnd]); !strings.HasSuffix(name, got) {
			t.Errorf("findSymbol(%q) name span %q", name, got)
		}
	}
	check("Method", 5, true)   // first declaration
	check("T.Method", 5, true) // receiver match
	check("T.Other", 7, true)
	check("T.F", 3, true) // nested child
	check("F", 3, true)
	check("T", 3, true)
	check("Nope", 0, false)
	check("U.Method", 0, false)
}
