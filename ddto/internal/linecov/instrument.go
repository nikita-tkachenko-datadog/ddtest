package linecov

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
)

const (
	// RowCount is the number of rows of counters of a package. The runtime
	// groups them into coverage slots of 8 rows, one per lane: slot 0 collects
	// work that belongs to no test, and the others are leased to test windows.
	// Each goroutine stores into the row of its slot and lane.
	RowCount = 1024

	// rowAlign is the row size granularity, in bytes, so that different rows
	// do not share cache lines.
	rowAlign = 64

	counterVar    = "__ddcov_X"
	rowSizeConst  = "__ddcov_N"
	indexMaskVar  = "__ddcov_M"
	funcsVar      = "__ddcov_F"
	tableVar      = "__ddcov_T"
	unhexFunc     = "__ddcov_unhex"
	nibbleFunc    = "__ddcov_nibble"
	runtimeImport = "__ddcov_rt"
	atomicImport  = "__ddcov_atomic"
	unsafeImport  = "__ddcov_unsafe"
	// fallthroughFlag is the variable a switch with fallthrough statements
	// declares in its init statement, which each fallthrough sets.
	fallthroughFlag = "__ddcov_ft"

	// metaVersion is the version of the block metadata encoding.
	metaVersion = 5
	// blockFlagInit marks blocks of the own body of a `func init()`.
	blockFlagInit = 1
	// blockFlagLines marks blocks that credit lines outside their range.
	blockFlagLines = 2
	// blockFlagNoRange marks blocks without lines of their own: the probe at
	// the closing brace of a function, and the probe of an implicit default.
	blockFlagNoRange = 4

	// generatedFile is the file name probes are mapped to, so that their code
	// adds no line to the line table of the instrumented file.
	generatedFile = "<generated>"
)

// block is one coverable block of code.
type block struct {
	file      int
	startLine int
	endLine   int
	isInit    bool
	noRange   bool
	// lines are lines of the same file the block credits when it runs,
	// besides its range: the header of the function it starts, the case lines
	// a switch evaluated before the clause it starts, the case lines of the
	// select it is a clause of, or the closing brace a function returns at.
	// Like the lines of the range, they count only where the line table maps
	// code to them.
	lines []int
}

// pos2 is a pair of positions, used to make block positions unique the same
// way cmd/cover does.
type pos2 struct {
	p1, p2 token.Position
}

// PackageInstrumenter adds coverage probes to the files of one package.
type PackageInstrumenter struct {
	importPath string
	files      []string
	fileIdx    map[string]int
	blocks     []block
	seenPos    map[pos2]bool
	pkgName    string
	// funcRefs are expressions for the functions and methods of the package
	// that are not generic. Without a line table of its own, the declarations
	// pass them to the runtime, so that the linker keeps the out-of-line copy
	// of each function, and the line table of the binary maps code to every
	// line the function has code on, even where all its calls were inlined.
	funcRefs []string
	// lineTable is the line table of the package compiled without probes and
	// without inlining, or nil when there is none.
	lineTable *LineTable
	// lineTableFromLinker makes the declarations read the line table from a
	// string variable that the linker sets; see DeferLineTable.
	lineTableFromLinker bool
	// varInit is true when a file of the package declares a package-level
	// variable with a value: its initialiser runs at package initialization.
	varInit bool
	// initLines are, by file index, the header lines of the function literals
	// in package-level variable initialisers. The func value of such a literal
	// is built at package initialization, so its header line runs then.
	initLines map[int][]int

	// AtomicCounters makes the counters uint32 and the probes atomic stores,
	// for builds with the race detector: plain stores into the same counter by
	// goroutines of one test would be reported as data races. The compiler
	// treats both kinds of stores as free when it decides what to inline.
	AtomicCounters bool

	// HoistRowPointer makes each function body with probes read the row of the
	// calling goroutine once, at its top, and its probes store through that
	// row at constant indexes. A function literal reads its own row. A body
	// keeps storing into the row it read if its goroutine changes row while it
	// runs. Unlike stores into the counter array, the row read and the stores
	// through it count in inlining decisions.
	HoistRowPointer bool

	// native is the registration of the package's `go test -cover` data that
	// the declarations make in place of the compiler; see MergeCompilerConfig.
	native *nativeRegistration
	// coverStatements recognizes the statements cmd/cover adds, which stay out
	// of the blocks; see IgnoreCoverStatements.
	coverStatements *coverStatements
}

// nativeRegistration holds the arguments the compiler passes to
// runtime.addCovMeta to register the `go test -cover` data of a package, and
// the variable that gets the package ID it returns.
type nativeRegistration struct {
	metaVar     string
	metaLen     int
	metaHash    [16]byte
	pkgPath     string
	pkgIDVar    string
	mode        uint8
	granularity uint8
}

// NewPackageInstrumenter returns an instrumenter for the package with the
// provided import path.
func NewPackageInstrumenter(importPath string) *PackageInstrumenter {
	return &PackageInstrumenter{
		importPath: importPath,
		fileIdx:    make(map[string]int),
		seenPos:    make(map[pos2]bool),
	}
}

// packageInstrumenter is the type the block visitor works with.
type packageInstrumenter = PackageInstrumenter

func (p *PackageInstrumenter) addBlock(b block) int {
	p.blocks = append(p.blocks, b)
	return len(p.blocks) - 1
}

func (p *PackageInstrumenter) fileIndex(name string) int {
	if idx, found := p.fileIdx[name]; found {
		return idx
	}
	idx := len(p.files)
	p.files = append(p.files, name)
	p.fileIdx[name] = idx
	return idx
}

// dedup returns a pair of positions that does not repeat an earlier pair, as
// cmd/cover does when //line directives without columns make positions repeat.
func (p *PackageInstrumenter) dedup(p1, p2 token.Position) (token.Position, token.Position) {
	key := pos2{p1: p1, p2: p2}
	key.p1.Offset = 0
	key.p2.Offset = 0
	for p.seenPos[key] {
		key.p2.Column++
	}
	p.seenPos[key] = true
	return key.p1, key.p2
}

// BlockCount returns the number of blocks found so far.
func (p *PackageInstrumenter) BlockCount() int {
	return len(p.blocks)
}

// SetLineTable gives the package the line table the collector filters lines
// with, in place of the line table of the binary.
func (p *PackageInstrumenter) SetLineTable(table LineTable) {
	p.lineTable = &table
}

// DeferLineTable makes the declarations read the line table from a string
// variable that the linker sets, so that the package compiles while its line
// table is still being made. The linker gets the value from LinkerFlag, with
// the data of LineTableData. The variable holds no line table otherwise.
// With deferred false, the declarations hold the line table again, as set by
// SetLineTable.
func (p *PackageInstrumenter) DeferLineTable(deferred bool) {
	p.lineTableFromLinker = deferred
}

// LineTableData returns the value for the line table variable of declarations
// written after DeferLineTable: the line table part of the metadata, as set by
// SetLineTable, in hexadecimal.
func (p *PackageInstrumenter) LineTableData() string {
	return hex.EncodeToString(p.appendLineTable(nil))
}

// LinkerFlag returns the linker flag that sets the line table variable of the
// package compiled with -p pkgPath to data, from LineTableData.
func LinkerFlag(pkgPath string, data string) string {
	return "-X=" + pkgPath + "." + tableVar + "=" + data
}

// HasVarInitializers reports whether a file seen so far declares a
// package-level variable with a value. A package without blocks still needs
// declarations then, so that the collector knows its files and reads the lines
// of their initialisers from the line table.
func (p *PackageInstrumenter) HasVarInitializers() bool {
	return p.varInit
}

// HasLinesOfOtherFiles reports whether the line table holds lines of files the
// package does not have: those of the generic functions of other packages that
// it instantiates. A package without blocks still needs declarations then, so
// that the collector counts those lines.
func (p *PackageInstrumenter) HasLinesOfOtherFiles() bool {
	if p.lineTable == nil {
		return false
	}
	for name, lines := range p.lineTable.Code {
		if _, own := p.fileIdx[name]; !own && len(lines) > 0 {
			return true
		}
	}
	return false
}

// SetPackageName sets the name of the package the declarations are written
// for, when none of its files is instrumented.
func (p *PackageInstrumenter) SetPackageName(name string) {
	if p.pkgName == "" {
		p.pkgName = name
	}
}

// PackageName returns the name of the package that the Go file at path
// declares.
func PackageName(path string) (string, error) {
	file, err := parser.ParseFile(token.NewFileSet(), path, nil, parser.PackageClauseOnly)
	if err != nil {
		return "", err
	}
	return file.Name.Name, nil
}

// scanVarInitializers records whether file declares package-level variables
// with values, and the function literals in those values, with their header
// lines. A literal in the body of another one is built when that one runs, not
// at package initialization.
func (f *fileVisitor) scanVarInitializers(file *ast.File) {
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			values := spec.(*ast.ValueSpec).Values
			if len(values) > 0 {
				f.pkg.varInit = true
			}
			for _, value := range values {
				ast.Inspect(value, func(n ast.Node) bool {
					lit, ok := n.(*ast.FuncLit)
					if !ok {
						return true
					}
					if f.initLiterals == nil {
						f.initLiterals = map[*ast.FuncLit]bool{}
					}
					f.initLiterals[lit] = true
					if name, line := f.sourceLine(lit.Type.Func); !strings.HasPrefix(filepath.Base(name), "<") {
						f.pkg.addInitLine(f.pkg.fileIndex(name), line)
					}
					return false
				})
			}
		}
	}
}

func (p *PackageInstrumenter) addInitLine(file int, line int) {
	if p.initLines == nil {
		p.initLines = map[int][]int{}
	}
	p.initLines[file] = append(p.initLines[file], line)
}

// probeStatement returns the statement that marks block idx as executed in the
// row of the calling goroutine. It stays an assignment to an element of the
// counter array, which costs nothing in inlining decisions, whatever its index
// expression; an array of rows would not. The mask bounds the index, so the
// compiler emits no bounds check, which it would otherwise build and remove
// later at a cost to the compile time. Rows are below RowCount, so the mask
// never changes the index. The index calls the runtime directly rather than
// through helper functions, which would each be inlined at every probe.
func (p *PackageInstrumenter) probeStatement(idx int) string {
	counter := counterVar + "[(" + runtimeImport + ".DDCoverageRow()*" + rowSizeConst + "+" +
		strconv.Itoa(idx) + ")&" + indexMaskVar + "]"
	if p.AtomicCounters {
		return atomicImport + ".StoreUint32(&" + counter + ", 1)"
	}
	return counter + " = 1"
}

// counterSize returns the size of a counter, in bytes.
func (p *PackageInstrumenter) counterSize() int {
	if p.AtomicCounters {
		return 4
	}
	return 1
}

// counterType returns the Go type of a counter.
func (p *PackageInstrumenter) counterType() string {
	if p.AtomicCounters {
		return "uint32"
	}
	return "byte"
}

// Imports returns the packages the instrumented files import.
func (p *PackageInstrumenter) Imports() []string {
	if p.AtomicCounters && len(p.blocks) > 0 {
		return []string{"runtime", "sync/atomic"}
	}
	return []string{"runtime"}
}

// InstrumentFile adds probes to the Go source file at path, and writes the
// result to outPath. The source may start with a `//line <name>:1:1` directive,
// as `go tool cover` outputs do; name is then the file the lines belong to.
// It returns false when the file has nothing to instrument; outPath is not
// written then.
func (p *PackageInstrumenter) InstrumentFile(path string, outPath string) (bool, error) {
	content, err := os.ReadFile(path)
	if err != nil {
		return false, err
	}

	name, body := splitLineDirective(content)
	if name == "" {
		name = path
	}
	if !filepath.IsAbs(name) {
		if abs, err := filepath.Abs(name); err == nil {
			name = abs
		}
	}

	fset := token.NewFileSet()
	file, err := parser.ParseFile(fset, name, body, parser.ParseComments|parser.SkipObjectResolution)
	if err != nil {
		return false, fmt.Errorf("parsing %q: %w", path, err)
	}
	if p.pkgName == "" {
		p.pkgName = file.Name.Name
	}

	// The blocks are those of the file without the statements of cmd/cover,
	// which the output keeps.
	scanned := body
	if p.coverStatements != nil {
		if removed := p.coverStatements.remove(fset, file, body); len(removed) > 0 {
			scanned = blank(body, removed)
		}
	}
	visitor := &fileVisitor{
		fset:     fset,
		content:  scanned,
		edit:     newEditBuffer(body),
		pkg:      p,
		fileIdx:  p.fileIndex(name),
		name:     name,
		adjusted: hasLineDirectives(body),
	}
	if visitor.adjusted {
		visitor.directiveNames = lineDirectiveNames(fset, file, name)
	}
	visitor.scanVarInitializers(file)
	before := len(p.blocks)
	ast.Walk(visitor, file)
	if len(p.blocks) == before {
		return false, nil
	}
	// On the line of the package clause, so that no line moves.
	imports := "; import " + runtimeImport + ` "runtime"`
	if p.AtomicCounters {
		imports += "; import " + atomicImport + ` "sync/atomic"`
	}
	visitor.edit.Insert(visitor.offset(file.Name.End()), imports)

	var out bytes.Buffer
	out.Grow(len(body) + 64*(len(p.blocks)-before) + len(name) + 16)
	fmt.Fprintf(&out, "//line %s:1:1\n", name)
	out.Write(visitor.edit.Bytes())
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return false, err
	}
	return true, os.WriteFile(outPath, out.Bytes(), 0o644)
}

// splitLineDirective returns the file name of a leading `//line <name>:1:1`
// directive, and the content that follows it. It returns an empty name and the
// whole content when there is no such directive.
func splitLineDirective(content []byte) (string, []byte) {
	const prefix = "//line "
	if !bytes.HasPrefix(content, []byte(prefix)) {
		return "", content
	}
	eol := bytes.IndexByte(content, '\n')
	if eol < 0 {
		return "", content
	}
	line := strings.TrimRight(string(content[len(prefix):eol]), "\r")
	name, ok := strings.CutSuffix(line, ":1:1")
	if !ok || name == "" {
		return "", content
	}
	return name, content[eol+1:]
}

// hasLineDirectives reports whether content has a //line directive.
func hasLineDirectives(content []byte) bool {
	return bytes.Contains(content, []byte("\n//line ")) || bytes.Contains(content, []byte("/*line "))
}

// resolveLineDirectiveName resolves a file name found in a //line directive of
// the file at path, the way the compiler does.
func resolveLineDirectiveName(path string, name string) string {
	if filepath.IsAbs(name) {
		return name
	}
	return filepath.Join(filepath.Dir(path), name)
}

// lineDirectiveNames maps the file names that go/token reports for the //line
// directives of file to the names as the directives write them, which is what
// the compiler records. The file's own name maps to itself.
func lineDirectiveNames(fset *token.FileSet, file *ast.File, name string) map[string]string {
	names := map[string]string{name: name}
	for _, group := range file.Comments {
		for _, c := range group.List {
			text, ok := strings.CutPrefix(c.Text, "//line ")
			if ok && fset.PositionFor(c.Slash, false).Column != 1 {
				continue // A //line directive must start a line.
			}
			if !ok {
				if text, ok = strings.CutPrefix(c.Text, "/*line "); !ok {
					continue
				}
				text = strings.TrimSuffix(text, "*/")
			}
			raw, ok := lineDirectiveFile(text)
			if !ok || raw == "" {
				continue
			}
			// go/scanner reports relative names joined to the file's directory.
			resolved := filepath.Clean(raw)
			if !filepath.IsAbs(resolved) {
				resolved = filepath.Join(filepath.Dir(name), resolved)
			}
			names[resolved] = raw
		}
	}
	return names
}

// lineDirectiveFile returns the file name of a line directive, given its text
// after "line ": the text without its trailing ":line" or ":line:col".
func lineDirectiveFile(text string) (string, bool) {
	cut := func(s string) (string, bool) {
		i := strings.LastIndexByte(s, ':')
		if i < 0 {
			return s, false
		}
		if _, err := strconv.ParseUint(s[i+1:], 10, 32); err != nil {
			return s, false
		}
		return s[:i], true
	}
	rest, ok := cut(text)
	if !ok {
		return "", false
	}
	if withoutLine, ok := cut(rest); ok {
		rest = withoutLine
	}
	return rest, true
}

// rowSize returns the number of counters in a row: one per block, rounded up so
// that rows do not share cache lines.
func (p *PackageInstrumenter) rowSize() int {
	perLine := rowAlign / p.counterSize()
	return (len(p.blocks) + perLine - 1) / perLine * perLine
}

// counterArrayLen returns the length of the counter array of a package whose
// rows have rowSize counters: the power of two at or above RowCount*rowSize.
func counterArrayLen(rowSize int) int {
	n := 1
	for n < RowCount*rowSize {
		n <<= 1
	}
	return n
}

// WriteDeclarations writes the Go file that declares the counters of the
// package and registers them with the runtime. A package without blocks
// registers its files only. A package with nothing to register, as it has no
// blocks, variable initialisers or lines of other files, gets its package
// clause only.
func (p *PackageInstrumenter) WriteDeclarations(outPath string) error {
	var out bytes.Buffer
	fmt.Fprintf(&out, "// Code generated by orchestrion. DO NOT EDIT.\n\n")
	fmt.Fprintf(&out, "package %s\n\n", p.pkgName)
	if len(p.blocks) == 0 && !p.varInit && !p.HasLinesOfOtherFiles() && !p.lineTableFromLinker {
		return writeFile(outPath, out.Bytes())
	}
	fmt.Fprintf(&out, "import %s %q\n\n", runtimeImport, "runtime")
	if len(p.blocks) == 0 {
		p.writeLineTableDecoder(&out)
		fmt.Fprintf(&out, "var _ = %s.DDCoverageRegister(nil, 0, 0, %q, %s, nil)\n", runtimeImport, p.importPath, p.metaExpr())
		return writeFile(outPath, out.Bytes())
	}
	if p.AtomicCounters || p.native != nil {
		fmt.Fprintf(&out, "import %s %q\n\n", unsafeImport, "unsafe")
	}
	if n := p.native; n != nil {
		// The first variable of the package, so that the registration runs before
		// any code of the package, as it does when the compiler makes it. The
		// variables file of `go test -cover`, which declares the meta-data, comes
		// right after this file. Only standard library packages have hard-coded
		// package IDs, and they are never instrumented: the ID is -1.
		fmt.Fprintf(&out, "var _ = func() bool {\n\t%s = %s.DDCoverageAddMeta(%s.Pointer(&%s), %d, %#v, %q, -1, %d, %d)\n\treturn true\n}()\n\n",
			n.pkgIDVar, runtimeImport, unsafeImport, n.metaVar, n.metaLen, n.metaHash, n.pkgPath, n.mode, n.granularity)
	}
	counterType, counters := p.counterType(), "&"+counterVar+"[0]"
	if p.AtomicCounters {
		counters = "(*byte)(" + unsafeImport + ".Pointer(" + counters + "))"
	}
	fmt.Fprintf(&out, "const %s = %d\n\n", rowSizeConst, p.rowSize())
	// The array is padded to a power of two, so that a mask bounds the index of
	// each probe; the padding is never written.
	fmt.Fprintf(&out, "const %s = %d\n\n", indexMaskVar, counterArrayLen(p.rowSize())-1)
	fmt.Fprintf(&out, "var %s [%s+1]%s\n\n", counterVar, indexMaskVar, counterType)
	funcs := "nil"
	if p.lineTable == nil && !p.lineTableFromLinker {
		funcs = funcsVar
		// interface{} rather than any, which needs go1.18.
		fmt.Fprintf(&out, "var %s = []interface{}{", funcsVar)
		for i, ref := range p.funcRefs {
			if i%8 == 0 {
				out.WriteString("\n\t")
			} else {
				out.WriteByte(' ')
			}
			out.WriteString(ref)
			out.WriteByte(',')
		}
		out.WriteString("\n}\n\n")
	}
	p.writeLineTableDecoder(&out)
	// The runtime gets the row size in bytes.
	fmt.Fprintf(&out, "var _ = %s.DDCoverageRegister(%s, %d, %s*%d, %q, %s, %s)\n",
		runtimeImport, counters, len(p.blocks), rowSizeConst, p.counterSize(), p.importPath, p.metaExpr(), funcs)
	return writeFile(outPath, out.Bytes())
}

// writeLineTableDecoder writes, after DeferLineTable, the line table variable
// that the linker sets and the function that decodes it. Its default value is
// the line table part of metadata without a line table.
func (p *PackageInstrumenter) writeLineTableDecoder(out *bytes.Buffer) {
	if !p.lineTableFromLinker {
		return
	}
	fmt.Fprintf(out, "var %s = %q\n\n", tableVar, hex.EncodeToString(binary.AppendUvarint(nil, 0)))
	fmt.Fprintf(out, "func %s(s string) string {\n\tb := make([]byte, len(s)/2)\n\tfor i := range b {\n\t\tb[i] = %s(s[2*i])<<4 | %s(s[2*i+1])\n\t}\n\treturn string(b)\n}\n\n",
		unhexFunc, nibbleFunc, nibbleFunc)
	fmt.Fprintf(out, "func %s(c byte) byte {\n\tif c >= 'a' {\n\t\treturn c - 'a' + 10\n\t}\n\treturn c - '0'\n}\n\n", nibbleFunc)
}

func writeFile(path string, content []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	return os.WriteFile(path, content, 0o644)
}

// encodeMeta encodes the file names, the line ranges of the blocks and the
// init lines:
//
//	uvarint version
//	uvarint counter size in bytes
//	uvarint file count, then for each file: uvarint length, bytes
//	uvarint block count, then for each block:
//	  uvarint file index, uvarint start line, uvarint end line - start line, byte flags
//	  with blockFlagLines: uvarint line count, then each line as a uvarint
//	uvarint count of files with init lines, then for each:
//	  uvarint file index, uvarint line count, then each line as a uvarint
//	uvarint 1 when a line table follows, 0 otherwise; the line table is:
//	  uvarint count of files of the package with lines, then for each:
//	    uvarint file index, the file's lines
//	  uvarint count of files of other packages, then for each:
//	    uvarint length, bytes of the file name, the file's lines
//	  where the lines of a file are:
//	    uvarint count of code lines, then each line minus the one before it, the first minus 0
//	    uvarint count of variable initialiser lines, then each the same way
//
// The files of other packages hold generic functions that the package
// instantiates: their code is compiled with the package.
func (p *PackageInstrumenter) encodeMeta() string {
	return string(p.appendLineTable(p.appendMetaHead(nil)))
}

// metaExpr returns the Go expression for the metadata that the declarations
// register: with DeferLineTable, the part before the line table is a literal,
// and the line table comes from the variable that the linker sets.
func (p *PackageInstrumenter) metaExpr() string {
	if !p.lineTableFromLinker {
		return strconv.Quote(p.encodeMeta())
	}
	return fmt.Sprintf("%q + %s(%s)", string(p.appendMetaHead(nil)), unhexFunc, tableVar)
}

// appendMetaHead appends the part of the metadata before the line table.
func (p *PackageInstrumenter) appendMetaHead(buf []byte) []byte {
	buf = slices.Grow(buf, 16+len(p.blocks)*5)
	buf = binary.AppendUvarint(buf, metaVersion)
	buf = binary.AppendUvarint(buf, uint64(p.counterSize()))
	buf = binary.AppendUvarint(buf, uint64(len(p.files)))
	for _, f := range p.files {
		buf = binary.AppendUvarint(buf, uint64(len(f)))
		buf = append(buf, f...)
	}
	buf = binary.AppendUvarint(buf, uint64(len(p.blocks)))
	for _, b := range p.blocks {
		var flags byte
		if b.isInit {
			flags |= blockFlagInit
		}
		if len(b.lines) > 0 {
			flags |= blockFlagLines
		}
		if b.noRange {
			flags |= blockFlagNoRange
		}
		buf = binary.AppendUvarint(buf, uint64(b.file))
		buf = binary.AppendUvarint(buf, uint64(b.startLine))
		buf = binary.AppendUvarint(buf, uint64(b.endLine-b.startLine))
		buf = append(buf, flags)
		if len(b.lines) > 0 {
			buf = binary.AppendUvarint(buf, uint64(len(b.lines)))
			for _, l := range b.lines {
				buf = binary.AppendUvarint(buf, uint64(l))
			}
		}
	}
	buf = binary.AppendUvarint(buf, uint64(len(p.initLines)))
	for _, file := range slices.Sorted(maps.Keys(p.initLines)) {
		lines := slices.Compact(slices.Sorted(slices.Values(p.initLines[file])))
		buf = binary.AppendUvarint(buf, uint64(file))
		buf = binary.AppendUvarint(buf, uint64(len(lines)))
		for _, l := range lines {
			buf = binary.AppendUvarint(buf, uint64(l))
		}
	}
	return buf
}

func (p *PackageInstrumenter) appendLineTable(buf []byte) []byte {
	t := p.lineTable
	if t == nil {
		return binary.AppendUvarint(buf, 0)
	}
	buf = binary.AppendUvarint(buf, 1)
	var own []int
	for i, name := range p.files {
		if len(t.Code[name]) > 0 || len(t.VarInit[name]) > 0 {
			own = append(own, i)
		}
	}
	buf = binary.AppendUvarint(buf, uint64(len(own)))
	for _, i := range own {
		buf = binary.AppendUvarint(buf, uint64(i))
		buf = appendFileLines(buf, t, p.files[i])
	}
	var others []string
	for name := range t.Code {
		if _, found := p.fileIdx[name]; !found {
			others = append(others, name)
		}
	}
	slices.Sort(others)
	buf = binary.AppendUvarint(buf, uint64(len(others)))
	for _, name := range others {
		buf = binary.AppendUvarint(buf, uint64(len(name)))
		buf = append(buf, name...)
		buf = appendFileLines(buf, t, name)
	}
	return buf
}

func appendFileLines(buf []byte, t *LineTable, name string) []byte {
	for _, lines := range [][]int{t.Code[name], t.VarInit[name]} {
		buf = binary.AppendUvarint(buf, uint64(len(lines)))
		prev := 0
		for _, l := range lines {
			buf = binary.AppendUvarint(buf, uint64(l-prev))
			prev = l
		}
	}
	return buf
}

// coverFixupConfig is the compiler's -coveragecfg input; see
// cmd/internal/cov/covcmd.CoverFixupConfig.
type coverFixupConfig struct {
	MetaVar            string
	MetaLen            int
	MetaHash           string
	Strategy           string
	CounterPrefix      string
	PkgIdVar           string
	CounterMode        string
	CounterGranularity string
}

// counterModes and counterGranularities map the counter modes and
// granularities of -coveragecfg files to their values in internal/coverage.
var (
	counterModes         = map[string]uint8{"set": 1, "count": 2, "atomic": 3, "regonly": 4, "testmain": 5}
	counterGranularities = map[string]uint8{"perblock": 1, "perfunc": 2}
)

// WriteCompilerConfig writes the -coveragecfg file that makes the compiler
// treat the counter array as a coverage variable: stores into it then cost
// nothing in inlining decisions. The package ID variable is one of the two
// kinds of coverage variables; in the testmain counter mode, the compiler
// does not assign it.
func (p *PackageInstrumenter) WriteCompilerConfig(outPath string) error {
	sum := sha256.Sum256([]byte(p.importPath))
	return writeCompilerConfig(outPath, coverFixupConfig{
		MetaHash:           hex.EncodeToString(sum[:16]),
		Strategy:           "normal",
		CounterPrefix:      "__ddcov_none_",
		PkgIdVar:           counterVar,
		CounterMode:        "testmain",
		CounterGranularity: "perblock",
	})
}

// MergeCompilerConfig writes the -coveragecfg file of a compilation that has
// one from `go test -cover` already, at nativePath. The compiler reads one
// configuration. The merged one keeps the `go test -cover` counters, and names
// the counter array as the package ID variable, in the testmain counter mode,
// as WriteCompilerConfig does. As the compiler then does not register the
// `go test -cover` data of the package with the runtime, WriteDeclarations
// emits the registration instead. pkgPath is the package path the compiler
// gets with -p.
//
// The registration needs the meta-data and package ID variables, which the go
// command declares in the first Go file of the compilation, firstFile. When
// that file does not declare them, the registration might run after other code
// of the package, so MergeCompilerConfig writes nothing and returns false. It
// does the same when it cannot tell the counters from the package ID variable:
// see coverCounterPrefix.
func (p *PackageInstrumenter) MergeCompilerConfig(nativePath string, outPath string, pkgPath string, firstFile string) (bool, error) {
	data, err := os.ReadFile(nativePath)
	if err != nil {
		return false, err
	}
	var cfg coverFixupConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return false, fmt.Errorf("parsing %s: %w", nativePath, err)
	}
	mode, ok := counterModes[cfg.CounterMode]
	if !ok {
		return false, fmt.Errorf("unknown counter mode %q in %s", cfg.CounterMode, nativePath)
	}
	if cfg.CounterMode != "testmain" {
		granularity, ok := counterGranularities[cfg.CounterGranularity]
		if !ok {
			return false, fmt.Errorf("unknown counter granularity %q in %s", cfg.CounterGranularity, nativePath)
		}
		hash, err := hex.DecodeString(cfg.MetaHash)
		if err != nil || len(hash) != 16 {
			return false, fmt.Errorf("invalid meta-data hash %q in %s", cfg.MetaHash, nativePath)
		}
		first, err := os.ReadFile(firstFile)
		if err != nil {
			return false, err
		}
		counterPrefix, ok := coverCounterPrefix(cfg, first)
		if !ok {
			return false, nil
		}
		cfg.CounterPrefix = counterPrefix
		p.native = &nativeRegistration{
			metaVar:     cfg.MetaVar,
			metaLen:     cfg.MetaLen,
			metaHash:    [16]byte(hash),
			pkgPath:     pkgPath,
			pkgIDVar:    cfg.PkgIdVar,
			mode:        mode,
			granularity: granularity,
		}
	}
	cfg.PkgIdVar = counterVar
	cfg.CounterMode = "testmain"
	return true, writeCompilerConfig(outPath, cfg)
}

// coverCounterPrefix returns a prefix that names the `go test -cover` counter
// variables of a compilation, but not its package ID variable. The merged
// configuration no longer names that variable as the package ID one, so with
// the original prefix the compiler would lay it out among the counters, where
// the runtime reads it as one. cmd/cover declares the variables in the first
// file, variables: the counters as <prefix>_<n>, the meta-data and package ID
// variables as <prefix>M and <prefix>P. It returns false when the file does not
// declare the meta-data and package ID variables, or declares other variables
// that the original prefix names and the returned one does not.
func coverCounterPrefix(cfg coverFixupConfig, variables []byte) (string, bool) {
	if cfg.MetaVar == "" || cfg.PkgIdVar == "" {
		return "", false
	}
	file, err := parser.ParseFile(token.NewFileSet(), "", variables, parser.SkipObjectResolution)
	if err != nil {
		return "", false
	}
	prefix := cfg.CounterPrefix
	if strings.HasPrefix(cfg.PkgIdVar, prefix) {
		prefix += "_"
	}
	if strings.HasPrefix(cfg.PkgIdVar, prefix) {
		return "", false
	}
	declared := make(map[string]bool)
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			continue
		}
		for _, spec := range gen.Specs {
			for _, name := range spec.(*ast.ValueSpec).Names {
				declared[name.Name] = true
				if name.Name != cfg.MetaVar && name.Name != cfg.PkgIdVar &&
					strings.HasPrefix(name.Name, cfg.CounterPrefix) && !strings.HasPrefix(name.Name, prefix) {
					return "", false
				}
			}
		}
	}
	return prefix, declared[cfg.MetaVar] && declared[cfg.PkgIdVar]
}

func writeCompilerConfig(outPath string, cfg coverFixupConfig) error {
	data, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(outPath), 0o755); err != nil {
		return err
	}
	return os.WriteFile(outPath, data, 0o644)
}
