package linecov

import (
	"encoding/json"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
)

const linesSource = `package p

func header(x int) int { // header
	return x + 1
}

func void(x int) { // void
	if x > 0 {
		println(x)
	}
} // void end

func cases(x int) int {
	switch x {
	case 1: // case 1
		return 10
	case 2, // case 2
		3: // case 2 more
		return 20
	default:
		return 0
	}
}

func noDefault(x int) {
	switch x {
	case 1: // nd 1
		println(1)
	case 2: // nd 2
		println(2)
	}
} // noDefault end

func sel(a, b chan int) {
	select {
	case v := <-a: // sel a
		println(v)
	case b <- 1: // sel b
	default:
	}
} // sel end

func loop() {
	for {
	}
}

func breakLoop(x int) {
	for {
		if x > 0 {
			break
		}
	}
} // breakLoop end

func empty() { // empty
} // empty end

func elseIf(x int) {
	if x > 0 {
		println(1)
	} else if x < 0 {
		println(2)
	}
} // elseIf end

var lit = func() { // lit
	println()
} // lit end

func calls(f func() int) int {
	x := f()
	x += f()
	return x
}

func falls(x int) int {
	n := 0
	switch {
	case x == 1:
		n++
		fallthrough
	case x == 2:
		n++
	case x == 3:
		fallthrough
	case x == 4:
	}
	switch y := x * 2; y {
	case 2:
		fallthrough
	default:
		n += y
	}
	return n
}
`

// lineOf returns the line of linesSource that ends with the comment marker.
func lineOf(t *testing.T, marker string) int {
	t.Helper()
	return markedLine(t, linesSource, marker)
}

// markedLine returns the line of source that ends with the comment marker.
func markedLine(t *testing.T, source string, marker string) int {
	t.Helper()
	for i, line := range strings.Split(source, "\n") {
		if strings.HasSuffix(line, "// "+marker) {
			return i + 1
		}
	}
	t.Fatalf("no line marked %q", marker)
	return 0
}

func instrumentLinesSource(t *testing.T) (*PackageInstrumenter, string, []byte) {
	t.Helper()
	return instrumentLinesSourceWith(t, false)
}

func instrumentLinesSourceWith(t *testing.T, atomicCounters bool) (*PackageInstrumenter, string, []byte) {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "p.go")
	require.NoError(t, os.WriteFile(path, []byte(linesSource), 0o644))
	p := NewPackageInstrumenter("example.com/p")
	p.AtomicCounters = atomicCounters
	out := filepath.Join(dir, "out", "p.go")
	changed, err := p.InstrumentFile(path, out)
	require.NoError(t, err)
	require.True(t, changed)
	content, err := os.ReadFile(out)
	require.NoError(t, err)
	return p, path, content
}

// creditedLines returns the lines blocks credit besides their ranges, and the
// lines of blocks without a range.
func creditedLines(p *PackageInstrumenter) []int {
	var lines []int
	for _, b := range p.blocks {
		lines = append(lines, b.lines...)
	}
	slices.Sort(lines)
	return slices.Compact(lines)
}

func TestInstrumentFileCreditsLines(t *testing.T) {
	p, _, _ := instrumentLinesSource(t)

	credited := creditedLines(p)
	for _, marker := range []string{
		"header", "void", "void end", "case 1", "case 2", "case 2 more", "nd 1", "nd 2",
		"noDefault end", "sel a", "sel b", "sel end", "breakLoop end", "empty", "empty end",
		"elseIf end", "lit end",
	} {
		assert.Contains(t, credited, lineOf(t, marker), marker)
	}
	// The header line of a function literal in a package-level initialiser is
	// an init line: running the body does not credit it.
	assert.NotContains(t, credited, lineOf(t, "lit"), "lit")

	// The second case clause credits its own case lines and the first one's;
	// the default credits all of them.
	var clause2, clauseDefault []int
	for _, b := range p.blocks {
		if slices.Contains(b.lines, lineOf(t, "case 2")) {
			if slices.Contains(b.lines, lineOf(t, "case 1")) && len(b.lines) == 3 && clause2 == nil {
				clause2 = b.lines
			} else {
				clauseDefault = b.lines
			}
		}
	}
	assert.Equal(t, []int{lineOf(t, "case 1"), lineOf(t, "case 2"), lineOf(t, "case 2 more")}, clause2)
	assert.Equal(t, clause2, clauseDefault)

	// A function whose end cannot be reached gets no probe at its closing brace.
	for _, b := range p.blocks {
		if b.noRange {
			assert.NotContains(t, b.lines, lineOf(t, "header")+2, "function with results")
		}
	}
}

// TestInstrumentFileCreditsStatementTails checks that the block a statement
// with a function literal starts in credits the lines of the statement past
// the literal's body, including the closing brace line of a literal the
// statement calls, which holds the call.
func TestInstrumentFileCreditsStatementTails(t *testing.T) {
	const source = `package p

func direct(b bool) bool {
	stopped := func() bool { // direct
		if b {
			return false
		}
		return true
	}() // direct call
	return stopped
}

func deferred(b bool) (err error) {
	defer func() { // deferred
		if b {
			return
		}
		err = nil
	}() // deferred call
	return nil
}

func spawned(ch chan int) {
	go func() { // go
		ch <- 1
	}() // go call
}

func args(x int) int {
	return call(func() int { // args
		return x
	}, // args body end
		x+1, // args after
	)
}

func notCalled(x int) func() int {
	return func() int { // not called
		return x
	} // not called end
}

func header(x int) {
	if err := func() error { // if init
		return nil
	}(); err != nil { // if init call
		println(x) // if body
	}
}

func call(f func() int, x int) int { return f() + x }
`
	dir := t.TempDir()
	path := filepath.Join(dir, "p.go")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
	p := NewPackageInstrumenter("example.com/p")
	changed, err := p.InstrumentFile(path, filepath.Join(dir, "out", "p.go"))
	require.NoError(t, err)
	require.True(t, changed)

	// creditedFrom returns the lines credited by the block whose range holds the
	// line marked start.
	creditedFrom := func(start string) []int {
		line := markedLine(t, source, start)
		for _, b := range p.blocks {
			if !b.noRange && b.startLine <= line && line <= b.endLine {
				return b.lines
			}
		}
		t.Fatalf("no block holds the line marked %q", start)
		return nil
	}
	for _, c := range []struct {
		start    string
		credits  []string
		excludes []string
	}{
		{start: "direct", credits: []string{"direct call"}},
		{start: "deferred", credits: []string{"deferred call"}},
		{start: "go", credits: []string{"go call"}},
		{start: "args", credits: []string{"args after"}, excludes: []string{"args body end"}},
		{start: "not called", excludes: []string{"not called end"}},
		{start: "if init", credits: []string{"if init call"}, excludes: []string{"if body"}},
	} {
		lines := creditedFrom(c.start)
		for _, marker := range c.credits {
			assert.Contains(t, lines, markedLine(t, source, marker), c.start)
		}
		for _, marker := range c.excludes {
			assert.NotContains(t, lines, markedLine(t, source, marker), c.start)
		}
	}
}

// TestInstrumentFileSplitsBlocksAfterCalls checks that a block ends after a
// statement that calls a function, which can panic or end the goroutine, so
// that the lines past the call are credited only when control gets past it.
// Calls of builtins that cannot panic, conversions to predeclared types and
// the call a defer statement schedules do not end a block.
func TestInstrumentFileSplitsBlocksAfterCalls(t *testing.T) {
	const source = `package p

import "sync"

func cut(f func() int, mu *sync.Mutex, b []byte) int {
	x := f() // call
	x++ // after call
	n := len(b) // builtin
	s := string(b) // conversion
	defer mu.Unlock() // deferred
	x += n + len(s) // after deferred
	defer println(f()) // deferred args
	x++ // after deferred args
	f(); x++ // same line
	x = add(x, // multi start
		f()) // multi end
	if x > 0 { // after multi
		x--
	}
	return x
}

func add(a, b int) int { return a + b }
`
	dir := t.TempDir()
	path := filepath.Join(dir, "p.go")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
	p := NewPackageInstrumenter("example.com/p")
	changed, err := p.InstrumentFile(path, filepath.Join(dir, "out", "p.go"))
	require.NoError(t, err)
	require.True(t, changed)

	blockOf := func(marker string) block {
		line := markedLine(t, source, marker)
		for _, b := range p.blocks {
			if !b.noRange && b.startLine <= line && line <= b.endLine {
				return b
			}
		}
		t.Fatalf("no block holds the line marked %q", marker)
		return block{}
	}
	holds := func(b block, marker string) bool {
		line := markedLine(t, source, marker)
		return b.startLine <= line && line <= b.endLine
	}
	for _, c := range []struct {
		start    string
		holds    []string
		excludes string
	}{
		{start: "call", excludes: "after call"},
		{start: "after call", holds: []string{"builtin", "conversion", "deferred", "after deferred", "deferred args"}, excludes: "after deferred args"},
		{start: "after deferred args", holds: []string{"same line"}, excludes: "multi start"},
		{start: "multi start", holds: []string{"multi end"}, excludes: "after multi"},
	} {
		b := blockOf(c.start)
		for _, marker := range c.holds {
			assert.True(t, holds(b, marker), "the block of %q should hold %q", c.start, marker)
		}
		assert.False(t, holds(b, c.excludes), "the block of %q should end before %q", c.start, c.excludes)
	}
}

// TestInstrumentFileFallthroughCreditsCaseLinesOnDispatch checks that a clause
// the previous one falls into credits its case lines only with a probe of its
// own, which the fallthrough skips by setting a flag the switch declares.
func TestInstrumentFileFallthroughCreditsCaseLinesOnDispatch(t *testing.T) {
	const source = `package p

func tagless(x int) int {
	n := 0
	switch {
	case x == 1: // tagless 1
		n++
		fallthrough
	case x == 2: // tagless 2
		n++ // tagless 2 body
	case x == 3: // tagless 3
		n-- // tagless 3 body
	}
	return n
}

func withInit(x int) int {
	switch y := x * 2; y {
	case 2: // init 1
		fallthrough
	case 4: // init 2
		return y // init 2 body
	}
	return 0
}
`
	dir := t.TempDir()
	path := filepath.Join(dir, "p.go")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
	p := NewPackageInstrumenter("example.com/p")
	out := filepath.Join(dir, "out", "p.go")
	changed, err := p.InstrumentFile(path, out)
	require.NoError(t, err)
	require.True(t, changed)
	content, err := os.ReadFile(out)
	require.NoError(t, err)

	line := func(marker string) int { return markedLine(t, source, marker) }
	bodyOf := func(marker string) block {
		for _, b := range p.blocks {
			if !b.noRange && b.startLine <= line(marker) && line(marker) <= b.endLine {
				return b
			}
		}
		t.Fatalf("no block holds the line marked %q", marker)
		return block{}
	}
	hasCaseProbe := func(lines ...int) bool {
		return slices.ContainsFunc(p.blocks, func(b block) bool { return b.noRange && slices.Equal(b.lines, lines) })
	}

	assert.Empty(t, bodyOf("tagless 2 body").lines, "a clause fallen into credits no case line")
	assert.True(t, hasCaseProbe(line("tagless 1"), line("tagless 2")), "the case probe of the clause fallen into")
	assert.Equal(t, []int{line("tagless 1"), line("tagless 2"), line("tagless 3")}, bodyOf("tagless 3 body").lines,
		"a clause nothing falls into credits its case lines on entry")
	assert.Empty(t, bodyOf("init 2 body").lines, "a clause fallen into credits no case line")
	assert.True(t, hasCaseProbe(line("init 1"), line("init 2")), "the case probe of the clause fallen into")

	text := string(content)
	assert.Contains(t, text, fallthroughFlag+" := 0;", text)
	assert.Contains(t, text, ", "+fallthroughFlag, text)
	assert.Equal(t, 2, strings.Count(text, fallthroughFlag+" = 1;"), text)
	assert.Equal(t, 2, strings.Count(text, "if "+fallthroughFlag+" == 0 { "), text)
}

// TestInstrumentFileKeepsPositions checks that every identifier of the source
// keeps its line and column, and that the probes map to the generated file.
func TestInstrumentFileKeepsPositions(t *testing.T) {
	for _, atomicCounters := range []bool{false, true} {
		t.Run(fmt.Sprintf("atomic=%v", atomicCounters), func(t *testing.T) {
			testInstrumentFileKeepsPositions(t, atomicCounters)
		})
	}
}

func testInstrumentFileKeepsPositions(t *testing.T, atomicCounters bool) {
	_, path, content := instrumentLinesSourceWith(t, atomicCounters)
	if testing.Verbose() {
		t.Log(string(content))
	}

	idents := func(fset *token.FileSet, file *ast.File) []string {
		var result []string
		ast.Inspect(file, func(n ast.Node) bool {
			switch n := n.(type) {
			case *ast.ImportSpec:
				// The import of the probes goes on the line of the package clause.
				return n.Name == nil || !strings.HasPrefix(n.Name.Name, "__ddcov_")
			case *ast.SelectorExpr:
				// A function of a package that only probes import.
				if x, ok := n.X.(*ast.Ident); ok && strings.HasPrefix(x.Name, "__ddcov_") {
					assert.NotEqual(t, path, fset.Position(x.Pos()).Filename, "%s.%s", x.Name, n.Sel.Name)
					return false
				}
			case *ast.Ident:
				pos := fset.Position(n.Pos())
				if pos.Filename == path {
					result = append(result, fmt.Sprintf("%s@%d:%d", n.Name, pos.Line, pos.Column))
				} else {
					assert.True(t, strings.HasPrefix(n.Name, "__ddcov_"), "%s at %s", n.Name, pos)
				}
			}
			return true
		})
		return result
	}

	fset := token.NewFileSet()
	original, err := parser.ParseFile(fset, path, linesSource, 0)
	require.NoError(t, err)
	instrumented, err := parser.ParseFile(fset, path+".out", content, 0)
	require.NoError(t, err, string(content))
	assert.Equal(t, idents(fset, original), idents(fset, instrumented))
}

// TestInstrumentFileCompiles type-checks the instrumented file with the
// declarations probes use.
func TestInstrumentFileCompiles(t *testing.T) {
	for counterType, atomicCounters := range map[string]bool{"byte": false, "uint32": true} {
		t.Run(counterType, func(t *testing.T) {
			_, _, content := instrumentLinesSourceWith(t, atomicCounters)
			dir := t.TempDir()
			instrumented := filepath.Join(dir, "p.go")
			require.NoError(t, os.WriteFile(instrumented, content, 0o644))
			declarations := filepath.Join(dir, "decls.go")
			require.NoError(t, os.WriteFile(declarations, []byte(`package p

const __ddcov_N = 64

const __ddcov_M = 1024*__ddcov_N - 1

var __ddcov_X [__ddcov_M + 1]`+counterType+"\n"), 0o644))
			assert.NoError(t, checkWithRuntimeStub(t, instrumented, declarations), string(content))
			assert.Contains(t, string(content), "; import "+runtimeImport+` "runtime"`, string(content))
			assert.Equal(t, atomicCounters, strings.Contains(string(content), atomicImport+".StoreUint32(&"), string(content))
		})
	}
}

// TestCounterArrayLen checks that the counter array holds every row, and that
// its length is a power of two, so that the mask of probes bounds their index.
func TestCounterArrayLen(t *testing.T) {
	for rowSize, want := range map[int]int{64: 1 << 16, 128: 1 << 17, 192: 1 << 18, 4096: 1 << 22} {
		assert.Equal(t, want, counterArrayLen(rowSize), "row size %d", rowSize)
	}
}

// TestWriteDeclarationsKeepsFunctions checks that the declarations reference
// the functions and methods that have a value, and type-check.
func TestWriteDeclarationsKeepsFunctions(t *testing.T) {
	for _, atomicCounters := range []bool{false, true} {
		t.Run(fmt.Sprintf("atomic=%v", atomicCounters), func(t *testing.T) {
			testWriteDeclarationsKeepsFunctions(t, atomicCounters)
		})
	}
}

func testWriteDeclarationsKeepsFunctions(t *testing.T, atomicCounters bool) {
	const source = `package p

type T struct{}

type G[K any] struct{}

func Plain() {}

func (T) Value() {}

func (*T) Pointer() {}

func (t *(T)) Paren() {}

func Generic[K any]() {}

func (G[K]) OfGeneric() {}

func init() {}

func (T) init() {}

func _() {}
`
	dir := t.TempDir()
	path := filepath.Join(dir, "p.go")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
	p := NewPackageInstrumenter("example.com/p")
	p.AtomicCounters = atomicCounters
	out := filepath.Join(dir, "out", "p.go")
	changed, err := p.InstrumentFile(path, out)
	require.NoError(t, err)
	require.True(t, changed)
	assert.Equal(t, []string{"Plain", "T.Value", "(*T).Pointer", "(*T).Paren"}, p.funcRefs)

	declarations := filepath.Join(dir, "out", "declarations.go")
	require.NoError(t, p.WriteDeclarations(declarations))
	content, _ := os.ReadFile(declarations)
	assert.NoError(t, checkWithRuntimeStub(t, declarations, out), string(content))
}

// TestInstrumentFileInitLines checks that the header lines of the function
// literals of package-level variable initialisers are init lines, and that the
// block table ends with them.
func TestInstrumentFileInitLines(t *testing.T) {
	const source = `package p

var handlers = map[string]func() int{
	"a": func() int { // a
		nested := func() int { return 1 } // nested
		return nested()
	},
}

var x, y = 1, func() {} // y

func F() {
	local := func() {} // local
	local()
}
`
	dir := t.TempDir()
	path := filepath.Join(dir, "p.go")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
	p := NewPackageInstrumenter("example.com/p")
	changed, err := p.InstrumentFile(path, filepath.Join(dir, "out", "p.go"))
	require.NoError(t, err)
	require.True(t, changed)
	lineA, lineY := markedLine(t, source, "a"), markedLine(t, source, "y")
	assert.Equal(t, map[int][]int{0: {lineA, lineY}}, p.initLines)
	// One file, of index 0, with two lines; each value fits in one byte. No line
	// table follows.
	assert.True(t, strings.HasSuffix(p.encodeMeta(), string([]byte{1, 0, 2, byte(lineA), byte(lineY), 0})))
}

// TestInstrumentFileInitLiteralHeaders checks that running the body of a
// function literal in a package-level initialiser does not credit the literal's
// header line, which is initialiser code, unless the body has code on that
// line, and that the bodies of other function literals still credit theirs.
func TestInstrumentFileInitLiteralHeaders(t *testing.T) {
	const source = `package p

var _ = pool(func() *int { // multi-line
	n := 4 // multi-line body
	return &n
})

var one = func() int { return 1 } // one-line

var none = func() {} // empty

var table = map[string]func() int{
	"k": func() int { // in table
		nested := func() int { // nested
			return 2 // nested body
		}
		return nested()
	},
}

func pool(f func() *int) *int { return f() }

func G() {
	local := func() int { // local
		return 3 // local body
	}
	local()
}
`
	dir := t.TempDir()
	path := filepath.Join(dir, "p.go")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
	p := NewPackageInstrumenter("example.com/p")
	changed, err := p.InstrumentFile(path, filepath.Join(dir, "out", "p.go"))
	require.NoError(t, err)
	require.True(t, changed)

	// credited reports whether a block credits line, by its range or besides it.
	credited := func(line int) bool {
		for _, b := range p.blocks {
			if (!b.noRange && b.startLine <= line && line <= b.endLine) || slices.Contains(b.lines, line) {
				return true
			}
		}
		return false
	}
	// entryLines returns the lines besides its range that the block whose range
	// starts at line credits.
	entryLines := func(line int) []int {
		for _, b := range p.blocks {
			if !b.noRange && b.startLine == line {
				return b.lines
			}
		}
		t.Fatalf("no block starts at line %d", line)
		return nil
	}
	assert.False(t, credited(markedLine(t, source, "multi-line")), "multi-line")
	assert.False(t, credited(markedLine(t, source, "in table")), "in table")
	assert.Empty(t, entryLines(markedLine(t, source, "multi-line body")), "multi-line body")
	assert.Empty(t, entryLines(markedLine(t, source, "nested")), "body of the literal in table")
	// The body of a one-line literal has code on the header line, and so has the
	// closing brace of an empty body, which holds the epilogue.
	assert.True(t, credited(markedLine(t, source, "one-line")), "one-line")
	assert.True(t, credited(markedLine(t, source, "empty")), "empty")
	// A literal in the body of another function is built when that function
	// runs: its header line holds its prologue as for any function.
	assert.Equal(t, []int{markedLine(t, source, "nested")}, entryLines(markedLine(t, source, "nested body")))
	assert.Equal(t, []int{markedLine(t, source, "local")}, entryLines(markedLine(t, source, "local body")))
}

// TestInstrumentFileInitFunctionLiteralHeaders checks that running the body of
// a function literal built by an init function does not credit the literal's
// header line, which a block of the init function credits, and that a literal
// built by another literal still credits its own.
func TestInstrumentFileInitFunctionLiteralHeaders(t *testing.T) {
	const source = `package p

var registry = map[string]func() int{}

func register(name string, f func() int) { registry[name] = f }

func init() {
	register("a", func() int { // a
		return 1 // a body
	})
	if len(registry) > 0 {
		register("b", func() int { // b
			nested := func() int { // nested
				return 2 // nested body
			}
			return nested()
		})
	}
}

func G() {
	local := func() int { // local
		return 3 // local body
	}
	local()
}
`
	dir := t.TempDir()
	path := filepath.Join(dir, "p.go")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
	p := NewPackageInstrumenter("example.com/p")
	changed, err := p.InstrumentFile(path, filepath.Join(dir, "out", "p.go"))
	require.NoError(t, err)
	require.True(t, changed)

	// creditedByInit reports whether an init block credits line by its range.
	creditedByInit := func(line int) bool {
		for _, b := range p.blocks {
			if b.isInit && !b.noRange && b.startLine <= line && line <= b.endLine {
				return true
			}
		}
		return false
	}
	// entryLines returns the lines besides its range that the block whose range
	// starts at line credits.
	entryLines := func(line int) []int {
		for _, b := range p.blocks {
			if !b.noRange && b.startLine == line {
				return b.lines
			}
		}
		t.Fatalf("no block starts at line %d", line)
		return nil
	}
	for _, mark := range []string{"a", "b"} {
		assert.True(t, creditedByInit(markedLine(t, source, mark)), mark)
	}
	assert.Empty(t, entryLines(markedLine(t, source, "a body")), "a body")
	assert.Empty(t, entryLines(markedLine(t, source, "nested")), "body of b")
	assert.Equal(t, []int{markedLine(t, source, "nested")}, entryLines(markedLine(t, source, "nested body")))
	assert.Equal(t, []int{markedLine(t, source, "local")}, entryLines(markedLine(t, source, "local body")))
}

// TestWriteDeclarationsWithoutBlocks checks the declarations of a package
// whose files initialise variables but have no blocks: they register the files.
func TestWriteDeclarationsWithoutBlocks(t *testing.T) {
	const source = `package p

import "strings"

var Replacer = strings.NewReplacer("a", "b")

const C = 1
`
	for _, atomicCounters := range []bool{false, true} {
		t.Run(fmt.Sprintf("atomic=%v", atomicCounters), func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "p.go")
			require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
			p := NewPackageInstrumenter("example.com/p")
			p.AtomicCounters = atomicCounters
			changed, err := p.InstrumentFile(path, filepath.Join(dir, "out", "p.go"))
			require.NoError(t, err)
			assert.False(t, changed)
			assert.Zero(t, p.BlockCount())
			assert.True(t, p.HasVarInitializers())
			assert.Equal(t, []string{"runtime"}, p.Imports())
			assert.Contains(t, p.encodeMeta(), path)

			declarations := filepath.Join(dir, "out", "declarations.go")
			require.NoError(t, p.WriteDeclarations(declarations))
			content, _ := os.ReadFile(declarations)
			assert.Contains(t, string(content), "DDCoverageRegister(nil, 0, 0, ")
			assert.NoError(t, checkWithRuntimeStub(t, declarations, path), string(content))
		})
	}

	t.Run("lines of other files only", func(t *testing.T) {
		// An external test package: no files of its own are instrumented, and its
		// line table holds the lines of a generic function it instantiates.
		dir := t.TempDir()
		testPath := filepath.Join(dir, "p_test.go")
		require.NoError(t, os.WriteFile(testPath, []byte("package p_test\n"), 0o644))
		name, err := PackageName(testPath)
		require.NoError(t, err)
		assert.Equal(t, "p_test", name)

		p := NewPackageInstrumenter("example.com/p_test")
		assert.False(t, p.HasLinesOfOtherFiles())
		generic := filepath.Join(dir, "p.go")
		p.SetLineTable(LineTable{Code: map[string][]int{generic: {4, 5}}})
		p.SetPackageName(name)
		assert.True(t, p.HasLinesOfOtherFiles())
		assert.Contains(t, p.encodeMeta(), generic)

		declarations := filepath.Join(dir, "out", "declarations.go")
		require.NoError(t, p.WriteDeclarations(declarations))
		content, _ := os.ReadFile(declarations)
		assert.Contains(t, string(content), "package p_test\n")
		assert.Contains(t, string(content), "DDCoverageRegister(nil, 0, 0, ")
		assert.NoError(t, checkWithRuntimeStub(t, declarations), string(content))
	})

	t.Run("no initialisers", func(t *testing.T) {
		dir := t.TempDir()
		path := filepath.Join(dir, "p.go")
		require.NoError(t, os.WriteFile(path, []byte("package p\n\nconst C = 1\n\nvar V int\n"), 0o644))
		p := NewPackageInstrumenter("example.com/p")
		_, err := p.InstrumentFile(path, filepath.Join(dir, "out", "p.go"))
		require.NoError(t, err)
		assert.False(t, p.HasVarInitializers())
		declarations := filepath.Join(dir, "out", "declarations.go")
		require.NoError(t, p.WriteDeclarations(declarations))
		content, _ := os.ReadFile(declarations)
		assert.NotContains(t, string(content), "DDCoverageRegister")
		assert.NoError(t, checkWithRuntimeStub(t, declarations, path), string(content))
	})
}

// checkWithRuntimeStub type-checks the files of a package, with a runtime
// package that declares the functions the line coverage runtime patch adds.
func checkWithRuntimeStub(t *testing.T, files ...string) error {
	t.Helper()
	return checkWithRuntimeStubAt(t, "", files...)
}

// checkWithRuntimeStubAt is checkWithRuntimeStub at language version
// goVersion, or the toolchain's when it is "".
func checkWithRuntimeStubAt(t *testing.T, goVersion string, files ...string) error {
	t.Helper()
	const runtimeStub = `package runtime

import "unsafe"

func DDCoverageRow() uint

func DDCoverageRegister(counters *byte, numBlocks int, rowSize int, pkgPath string, meta string, funcs []any) bool

func DDCoverageAddMeta(p unsafe.Pointer, dlen uint32, hash [16]byte, pkgpath string, pkgid int, cmode uint8, cgran uint8) uint32
`
	fset := token.NewFileSet()
	stubFile, err := parser.ParseFile(fset, "runtime.go", runtimeStub, 0)
	require.NoError(t, err)
	stub, err := (&types.Config{Importer: importer.Default()}).Check("runtime", fset, []*ast.File{stubFile}, nil)
	require.NoError(t, err)
	var parsed []*ast.File
	for _, name := range files {
		file, err := parser.ParseFile(fset, name, nil, 0)
		require.NoError(t, err)
		parsed = append(parsed, file)
	}
	conf := types.Config{GoVersion: goVersion, Importer: importerFunc(func(path string) (*types.Package, error) {
		if path == "runtime" {
			return stub, nil
		}
		return importer.Default().Import(path)
	})}
	_, err = conf.Check("example.com/p", fset, parsed, nil)
	return err
}

// TestMergeCompilerConfig checks the configuration and the declarations of a
// package that `go test -cover` instruments too.
func TestMergeCompilerConfig(t *testing.T) {
	dir := t.TempDir()
	native := coverFixupConfig{
		MetaVar:            "goCover_0123456789ab_M",
		MetaLen:            3,
		MetaHash:           "89ee74fe0d37b023233cc61693f96334",
		Strategy:           "normal",
		CounterPrefix:      "goCover_0123456789ab_",
		PkgIdVar:           "goCover_0123456789ab_P",
		CounterMode:        "atomic",
		CounterGranularity: "perblock",
	}
	nativePath := filepath.Join(dir, "coveragecfg")
	data, err := json.Marshal(native)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(nativePath, data, 0o644))
	// The variables file of `go test -cover`, which comes first.
	covervars := filepath.Join(dir, "covervars.go")
	require.NoError(t, os.WriteFile(covervars, []byte(`package p

var goCover_0123456789ab_P uint32
var goCover_0123456789ab__0 [6]uint32
var goCover_0123456789ab_M = [...]byte{
 0x1, 0x2, 0x3,
}
`), 0o644))

	instrument := func(t *testing.T) (*PackageInstrumenter, string) {
		path := filepath.Join(dir, "p.go")
		require.NoError(t, os.WriteFile(path, []byte(linesSource), 0o644))
		p := NewPackageInstrumenter("example.com/p")
		out := filepath.Join(t.TempDir(), "p.go")
		changed, err := p.InstrumentFile(path, out)
		require.NoError(t, err)
		require.True(t, changed)
		return p, out
	}

	t.Run("merged", func(t *testing.T) {
		p, out := instrument(t)
		merged := filepath.Join(t.TempDir(), "linecov.cfg")
		ok, err := p.MergeCompilerConfig(nativePath, merged, "example.com/p", covervars)
		require.NoError(t, err)
		require.True(t, ok)

		data, err := os.ReadFile(merged)
		require.NoError(t, err)
		var cfg coverFixupConfig
		require.NoError(t, json.Unmarshal(data, &cfg))
		want := native
		want.PkgIdVar = counterVar
		want.CounterMode = "testmain"
		// Names the counters, but no longer the package ID variable.
		want.CounterPrefix = "goCover_0123456789ab__"
		assert.Equal(t, want, cfg)

		declarations := filepath.Join(filepath.Dir(out), "declarations.go")
		require.NoError(t, p.WriteDeclarations(declarations))
		content, err := os.ReadFile(declarations)
		require.NoError(t, err)
		assert.Contains(t, string(content), "goCover_0123456789ab_P = __ddcov_rt.DDCoverageAddMeta("+
			"__ddcov_unsafe.Pointer(&goCover_0123456789ab_M), 3, [16]uint8{0x89, 0xee, 0x74, 0xfe, 0xd, 0x37, 0xb0, 0x23, "+
			`0x23, 0x3c, 0xc6, 0x16, 0x93, 0xf9, 0x63, 0x34}, "example.com/p", -1, 3, 1)`)
		// The registration is the first declaration.
		assert.Less(t, strings.Index(string(content), "DDCoverageAddMeta"), strings.Index(string(content), "var "+counterVar))
		assert.NoError(t, checkWithRuntimeStub(t, declarations, covervars, out), string(content))
	})

	t.Run("meta-data not in the first file", func(t *testing.T) {
		p, out := instrument(t)
		merged := filepath.Join(t.TempDir(), "linecov.cfg")
		ok, err := p.MergeCompilerConfig(nativePath, merged, "example.com/p", out)
		require.NoError(t, err)
		assert.False(t, ok)
		assert.NoFileExists(t, merged)
		assert.Nil(t, p.native)
	})

	for name, variables := range map[string]string{
		"package ID variable not in the first file": "var goCover_0123456789ab__0 [6]uint32\nvar goCover_0123456789ab_M = [...]byte{0x1, 0x2, 0x3}\n",
		"counter not named <prefix>_<n>":            "var goCover_0123456789ab_P uint32\nvar goCover_0123456789ab_0 [6]uint32\nvar goCover_0123456789ab_M = [...]byte{0x1, 0x2, 0x3}\n",
	} {
		t.Run(name, func(t *testing.T) {
			first := filepath.Join(t.TempDir(), "covervars.go")
			require.NoError(t, os.WriteFile(first, []byte("package p\n\n"+variables), 0o644))
			p, _ := instrument(t)
			merged := filepath.Join(t.TempDir(), "linecov.cfg")
			ok, err := p.MergeCompilerConfig(nativePath, merged, "example.com/p", first)
			require.NoError(t, err)
			assert.False(t, ok)
			assert.NoFileExists(t, merged)
			assert.Nil(t, p.native)
		})
	}

	t.Run("testmain", func(t *testing.T) {
		testMain := native
		testMain.MetaVar, testMain.CounterMode = "", "testmain"
		data, err := json.Marshal(testMain)
		require.NoError(t, err)
		testMainPath := filepath.Join(t.TempDir(), "coveragecfg")
		require.NoError(t, os.WriteFile(testMainPath, data, 0o644))

		p, _ := instrument(t)
		ok, err := p.MergeCompilerConfig(testMainPath, filepath.Join(t.TempDir(), "linecov.cfg"), "example.com/p", covervars)
		require.NoError(t, err)
		assert.True(t, ok)
		assert.Nil(t, p.native)
	})
}

type importerFunc func(path string) (*types.Package, error)

func (f importerFunc) Import(path string) (*types.Package, error) { return f(path) }

func TestIsTerminating(t *testing.T) {
	for src, want := range map[string]bool{
		"return":                                   true,
		"panic(1)":                                 true,
		"for {}":                                   true,
		"for { break }":                            false,
		"L: for { for { break L } }":               false,
		"for { for { break } }":                    true,
		"for { switch { default: break } }":        true,
		"if true { return } else { return }":       true,
		"if true { return }":                       false,
		"switch { default: return }":               true,
		"switch { case true: return }":             false,
		"switch { default: break }":                false,
		"select {}":                                true,
		"select { case <-make(chan int): return }": true,
		"{ return }":                               true,
		"println()":                                false,
		"goto L; L: println()":                     false,
	} {
		file, err := parser.ParseFile(token.NewFileSet(), "", "package p\nfunc f() {\n"+src+"\n}", 0)
		require.NoError(t, err, src)
		body := file.Decls[0].(*ast.FuncDecl).Body.List
		assert.Equal(t, want, isTerminating(body[len(body)-1]), src)
	}
}
