// Copyright 2009 The Go Authors. All rights reserved.
// Use of this source code is governed by a BSD-style
// license that can be found in the LICENSE file.

// The block splitting below is copied from cmd/cover in Go 1.27
// (https://github.com/golang/go/blob/go1.27.2/src/cmd/cover/cover.go), so that
// the blocks match the ones `go test -cover` produces. Only the counter text,
// the recorded block data, and the visits of function bodies and of switch and
// select clauses (lines.go) differ.

package linecov

import (
	"cmp"
	"go/ast"
	"go/scanner"
	"go/token"
	"path/filepath"
	"slices"
	"strings"
)

// codeRange is a contiguous range of executable code within a basic block.
type codeRange struct {
	pos token.Pos
	end token.Pos
}

// rangeWithStatements is a code range and the number of statements in it.
type rangeWithStatements struct {
	codeRange
	numStmt int
}

// fileVisitor walks one file and inserts a probe at the start of each block.
type fileVisitor struct {
	fset    *token.FileSet
	content []byte
	edit    *editBuffer
	pkg     *packageInstrumenter
	fileIdx int
	// name is the name of the file, as compiled.
	name string
	// adjusted is true when the file has //line directives past its first line.
	adjusted bool
	// directiveNames maps the file names of the //line directives of an
	// adjusted file, as go/token reports them, to the names as written.
	directiveNames map[string]string
	// inInit is true while visiting the own body of a `func init()`, excluding
	// function literals declared in it.
	inInit bool
	// entryLines holds a position on each line the entry block of the function
	// body visited next credits: the function's header.
	entryLines []token.Pos
	// fallthroughBodies are the bodies of the switch statements that declare
	// the flag their fallthrough statements set.
	fallthroughBodies map[*ast.BlockStmt]bool
	// initLiterals are the function literals of package-level variable
	// initialisers. Their header lines are initialiser code, so running their
	// bodies does not credit them.
	initLiterals map[*ast.FuncLit]bool
	// rowPointers are the row pointers of the function bodies being visited,
	// innermost last, when the package hoists row reads.
	rowPointers []*rowPointer
}

// codeRanges analyzes a block range and returns the sub-ranges that contain
// executable code, excluding comment-only and blank lines. If no executable
// code is found, it returns a single zero-width range at start.
func (f *fileVisitor) codeRanges(start, end token.Pos) []codeRange {
	var (
		startOffset = f.offset(start)
		endOffset   = f.offset(end)
		src         = f.content[startOffset:endOffset]
		origFile    = f.fset.File(start)
	)

	scanFile := token.NewFileSet().AddFile("", -1, len(src))

	var s scanner.Scanner
	s.Init(scanFile, src, nil, 0)

	var ranges []codeRange
	var codeStart token.Pos
	prevEndLine := 0

	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.LBRACE || tok == token.RBRACE {
			continue
		}
		if tok == token.SEMICOLON && lit == "\n" {
			continue
		}

		startLine := scanFile.PositionFor(pos, false).Line
		endLine := startLine
		if tok == token.STRING {
			endLine = scanFile.PositionFor(pos+token.Pos(len(lit)), false).Line
		}

		if prevEndLine == 0 {
			codeStart = origFile.Pos(startOffset + scanFile.Offset(pos))
		} else if startLine > prevEndLine+1 {
			codeEnd := origFile.Pos(startOffset + scanFile.Offset(scanFile.LineStart(prevEndLine+1)))
			ranges = append(ranges, codeRange{pos: codeStart, end: codeEnd})
			codeStart = origFile.Pos(startOffset + scanFile.Offset(pos))
		}

		if endLine > prevEndLine {
			prevEndLine = endLine
		}
	}

	if prevEndLine > 0 {
		if prevEndLine < scanFile.LineCount() {
			codeEnd := origFile.Pos(startOffset + scanFile.Offset(scanFile.LineStart(prevEndLine+1)))
			ranges = append(ranges, codeRange{pos: codeStart, end: codeEnd})
		} else {
			ranges = append(ranges, codeRange{pos: codeStart, end: end})
		}
	}

	if len(ranges) == 0 {
		return []codeRange{{pos: start, end: start}}
	}
	return ranges
}

// insideStatement reports whether pos falls strictly inside (not at the start
// of) any statement in stmts.
func insideStatement(pos token.Pos, stmts []ast.Stmt) bool {
	i, _ := slices.BinarySearchFunc(stmts, pos, func(s ast.Stmt, p token.Pos) int {
		return cmp.Compare(s.Pos(), p)
	})
	return i > 0 && pos < stmts[i-1].End()
}

// mergeRangesWithinStatements merges consecutive ranges when a later range's
// start position falls strictly inside a statement.
func mergeRangesWithinStatements(ranges []codeRange, stmts []ast.Stmt) []rangeWithStatements {
	merged := make([]rangeWithStatements, 0, len(ranges))
	for _, r := range ranges {
		first, _ := slices.BinarySearchFunc(stmts, r.pos, func(s ast.Stmt, p token.Pos) int {
			return cmp.Compare(s.Pos(), p)
		})
		last, _ := slices.BinarySearchFunc(stmts, r.end, func(s ast.Stmt, p token.Pos) int {
			return cmp.Compare(s.Pos(), p)
		})
		numStmt := last - first

		if len(merged) > 0 && insideStatement(r.pos, stmts) {
			last := &merged[len(merged)-1]
			last.end = r.end
			last.numStmt += numStmt
		} else {
			merged = append(merged, rangeWithStatements{codeRange: r, numStmt: numStmt})
		}
	}
	return merged
}

// splitAfterCalls splits each range before the first statement that starts on
// a line past a statement that calls a function. The call can panic or end the
// goroutine, and the lines past it do not run then: the probe of the next
// range credits them only when control gets past the call. This departs from
// cmd/cover, whose blocks run to the next statement that changes the flow.
func (f *fileVisitor) splitAfterCalls(ranges []rangeWithStatements, stmts []ast.Stmt) []rangeWithStatements {
	split := make([]rangeWithStatements, 0, len(ranges))
	for _, r := range ranges {
		start := r.pos
		// callEnd is the last line of the statements since start that call a
		// function, or 0 when none does.
		callEnd := 0
		for _, s := range stmts {
			if s.Pos() < r.pos || s.Pos() >= r.end {
				continue
			}
			line := f.position(s.Pos()).Line
			if callEnd > 0 && line > callEnd {
				end := f.fset.File(s.Pos()).LineStart(line)
				split = append(split, rangeWithStatements{codeRange: codeRange{pos: start, end: end}})
				start, callEnd = s.Pos(), 0
			}
			if callsFunction(s) {
				callEnd = max(callEnd, f.position(s.End()).Line)
			}
		}
		split = append(split, rangeWithStatements{codeRange: codeRange{pos: start, end: r.end}})
	}
	return split
}

// noPanicBuiltins are the builtin functions whose calls cannot panic, or only
// on arguments a program does not use in practice.
var noPanicBuiltins = map[string]bool{
	"append": true, "cap": true, "clear": true, "complex": true, "copy": true, "delete": true,
	"imag": true, "len": true, "make": true, "max": true, "min": true, "new": true,
	"print": true, "println": true, "real": true, "recover": true,
}

// predeclaredTypes are the predeclared type names, whose conversions cannot
// panic.
var predeclaredTypes = map[string]bool{
	"any": true, "bool": true, "byte": true, "complex64": true, "complex128": true, "error": true,
	"float32": true, "float64": true, "int": true, "int8": true, "int16": true, "int32": true,
	"int64": true, "rune": true, "string": true, "uint": true, "uint8": true, "uint16": true,
	"uint32": true, "uint64": true, "uintptr": true,
}

// callsFunction reports whether running s calls a function. Calls in the bodies
// of function literals do not count, nor does the call a defer or go statement
// schedules: only the calls in its operands run with the statement. Without
// type information, a builtin or predeclared type is recognized by name, and a
// conversion to a type literal by its form.
func callsFunction(s ast.Stmt) bool {
	var roots []ast.Node
	switch s := s.(type) {
	case *ast.DeferStmt:
		roots = append(roots, s.Call.Fun)
		for _, arg := range s.Call.Args {
			roots = append(roots, arg)
		}
	case *ast.GoStmt:
		roots = append(roots, s.Call.Fun)
		for _, arg := range s.Call.Args {
			roots = append(roots, arg)
		}
	default:
		roots = append(roots, s)
	}
	found := false
	for _, root := range roots {
		ast.Inspect(root, func(n ast.Node) bool {
			if found {
				return false
			}
			switch n := n.(type) {
			case *ast.FuncLit:
				return false
			case *ast.CallExpr:
				found = !cannotPanic(n)
			}
			return !found
		})
	}
	return found
}

// cannotPanic reports whether the call is one of a builtin that cannot panic,
// or a conversion that cannot panic.
func cannotPanic(call *ast.CallExpr) bool {
	switch fun := unparen(call.Fun).(type) {
	case *ast.Ident:
		return noPanicBuiltins[fun.Name] || predeclaredTypes[fun.Name]
	case *ast.ArrayType:
		// A conversion to an array type panics when the slice is too short.
		return fun.Len == nil
	case *ast.StarExpr, *ast.FuncType, *ast.MapType, *ast.ChanType, *ast.InterfaceType:
		return true
	}
	return false
}

// findText finds text in the original source, starting at pos. It skips over
// comments and assumes it need not handle quoted strings. It returns a byte
// offset within f.content, or -1.
func (f *fileVisitor) findText(pos token.Pos, text string) int {
	b := []byte(text)
	start := f.offset(pos)
	i := start
	s := f.content
	for i < len(s) {
		if hasPrefix(s[i:], b) {
			return i
		}
		if i+2 <= len(s) && s[i] == '/' && s[i+1] == '/' {
			for i < len(s) && s[i] != '\n' {
				i++
			}
			continue
		}
		if i+2 <= len(s) && s[i] == '/' && s[i+1] == '*' {
			for i += 2; ; i++ {
				if i+2 > len(s) {
					return 0
				}
				if s[i] == '*' && s[i+1] == '/' {
					i += 2
					break
				}
			}
			continue
		}
		i++
	}
	return -1
}

func hasPrefix(s, prefix []byte) bool {
	return len(s) >= len(prefix) && string(s[:len(prefix)]) == string(prefix)
}

// Visit implements the ast.Visitor interface.
func (f *fileVisitor) Visit(node ast.Node) ast.Visitor {
	switch n := node.(type) {
	case *ast.BlockStmt:
		// If it's a switch or select, the body is a list of case clauses; don't tag the block itself.
		if len(n.List) > 0 {
			switch n.List[0].(type) {
			case *ast.CaseClause: // switch
				f.addSwitchCounters(n)
				return f
			case *ast.CommClause: // select
				f.addSelectCounters(n)
				return f
			}
		}
		entry := f.entryLines
		f.entryLines = nil
		f.addCounters(n.Lbrace, n.Lbrace+1, n.Rbrace+1, n.List, true, entry) // +1 to step past closing brace.
	case *ast.IfStmt:
		if n.Init != nil {
			ast.Walk(f, n.Init)
		}
		ast.Walk(f, n.Cond)
		ast.Walk(f, n.Body)
		if n.Else == nil {
			return nil
		}
		// An "else if" gets a hidden block so that it has a place for its probe:
		//	if x {
		//	} else {
		//		if y {
		//		}
		//	}
		elseOffset := f.findText(n.Body.End(), "else")
		if elseOffset < 0 {
			panic("lost else")
		}
		f.edit.Insert(elseOffset+4, "{")
		f.edit.Insert(f.offset(n.Else.End()), "}")

		pos := f.fset.File(n.Body.End()).Pos(elseOffset + 4)
		switch stmt := n.Else.(type) {
		case *ast.IfStmt:
			block := &ast.BlockStmt{
				Lbrace: pos,
				List:   []ast.Stmt{stmt},
				Rbrace: stmt.End(),
			}
			n.Else = block
		case *ast.BlockStmt:
			stmt.Lbrace = pos
		default:
			panic("unexpected node type in if")
		}
		ast.Walk(f, n.Else)
		return nil
	case *ast.SelectStmt:
		// Don't annotate an empty select - creates a syntax error.
		if n.Body == nil || len(n.Body.List) == 0 {
			return nil
		}
	case *ast.SwitchStmt:
		// Don't annotate an empty switch - creates a syntax error.
		if n.Body == nil || len(n.Body.List) == 0 {
			if n.Init != nil {
				ast.Walk(f, n.Init)
			}
			if n.Tag != nil {
				ast.Walk(f, n.Tag)
			}
			return nil
		}
		if hasFallthrough(n.Body) && f.declareFallthroughFlag(n) {
			if f.fallthroughBodies == nil {
				f.fallthroughBodies = map[*ast.BlockStmt]bool{}
			}
			f.fallthroughBodies[n.Body] = true
		}
	case *ast.TypeSwitchStmt:
		// Don't annotate an empty type switch - creates a syntax error.
		if n.Body == nil || len(n.Body.List) == 0 {
			if n.Init != nil {
				ast.Walk(f, n.Init)
			}
			ast.Walk(f, n.Assign)
			return nil
		}
	case *ast.FuncDecl:
		// Don't annotate functions with blank names - they cannot be executed.
		// Similarly for bodyless funcs.
		if n.Name.Name == "_" || n.Body == nil {
			return nil
		}
		f.inInit = n.Name.Name == "init" && n.Recv == nil
		f.visitFuncBody(n.Type, n.Body, true)
		if ref, ok := funcReference(n); ok {
			f.pkg.funcRefs = append(f.pkg.funcRefs, ref)
		}
		f.inInit = false
		return nil
	case *ast.FuncLit:
		// A function literal is a function of its own: its blocks are never
		// initializer code, even when it is declared in an init function. Its
		// header line is initialiser code when package initialization builds it,
		// in a package-level variable initialiser or in the own body of an init
		// function, so running its body does not credit that line.
		inInit := f.inInit
		f.inInit = false
		f.visitFuncBody(n.Type, n.Body, !f.initLiterals[n] && !inInit)
		f.inInit = inInit
		return nil
	}
	return f
}

// addCounters takes a list of statements and adds probes to the beginning of
// each basic block at the top level of that list. For instance, given
//
//	S1
//	if cond {
//		S2
//	}
//	S3
//
// probes will be added before S1 and before S3. The block containing S2 will be
// visited in a separate call. The first block, which runs when the list is
// entered, also credits the lines of the entry positions.
func (f *fileVisitor) addCounters(pos, insertPos, blockEnd token.Pos, list []ast.Stmt, extendToClosingBrace bool, entry []token.Pos) {
	// Special case: make sure we add a probe to an empty block. Can't do this
	// below or we will add a probe to an empty statement list after, say, a
	// return statement.
	if len(list) == 0 {
		r := f.codeRanges(insertPos, blockEnd)[0]
		if stmt, ok := f.newCounter(r.pos, r.end, entry, false); ok {
			f.edit.Insert(f.offset(r.pos), f.probeText(r.pos, stmt))
		}
		return
	}
	// Make a copy of the list, as we may mutate it and should leave the
	// existing list intact.
	list = append([]ast.Stmt(nil), list...)
	// We have a block (statement list), but it may have several basic blocks due
	// to the appearance of statements that affect the flow of control.
	for {
		// Find first statement that affects flow of control (break, continue, if,
		// etc.). It will be the last statement of this basic block.
		var last int
		end := blockEnd
		for last = 0; last < len(list); last++ {
			stmt := list[last]
			end = f.statementBoundary(stmt)
			if f.endsBasicSourceBlock(stmt) {
				// A labeled statement may be the target of a goto, so a probe goes
				// between the label and its statement, unless the statement is a
				// control statement such as a labeled for.
				if label, isLabel := stmt.(*ast.LabeledStmt); isLabel && !f.isControl(label.Stmt) {
					newLabel := *label
					newLabel.Stmt = &ast.EmptyStmt{
						Semicolon: label.Stmt.Pos(),
						Implicit:  true,
					}
					end = label.Pos() // Previous block ends before the label.
					list[last] = &newLabel
					// Open a gap and drop in the old statement, now without a label.
					list = append(list, nil)
					copy(list[last+1:], list[last:])
					list[last+1] = label.Stmt
				}
				last++
				extendToClosingBrace = false // Block is broken up now.
				break
			}
		}
		if extendToClosingBrace {
			end = blockEnd
		}
		if pos != end { // Can have no source to cover if e.g. blocks abut.
			ranges := mergeRangesWithinStatements(f.codeRanges(pos, end), list[:last])
			ranges = f.splitAfterCalls(ranges, list[:last])
			// The block ends inside its last statement when that statement holds a
			// function literal: the range the statement starts in also credits the
			// lines of the statement past the literal.
			var tail []token.Pos
			if last > 0 {
				tail = f.statementTailLines(list[last-1])
			}
			for i, r := range ranges {
				at := r.pos
				if i == 0 {
					at = insertPos
				}
				credit := entry
				if i == len(ranges)-1 && len(tail) > 0 {
					credit = append(slices.Clone(entry), tail...)
				}
				if stmt, ok := f.newCounter(r.pos, r.end, credit, false); ok {
					f.edit.Insert(f.offset(at), f.probeText(at, stmt))
				}
				entry = nil
			}
		}
		list = list[last:]
		if len(list) == 0 {
			break
		}
		pos = list[0].Pos()
		insertPos = pos
	}
}

// hasFuncLiteral reports the existence and position of the first func literal
// in the node, if any.
func hasFuncLiteral(n ast.Node) (bool, token.Pos) {
	if n == nil {
		return false, 0
	}
	var literal funcLitFinder
	ast.Walk(&literal, n)
	return literal.found(), token.Pos(literal)
}

// statementBoundary finds the location in s that terminates the current basic
// block in the source.
func (f *fileVisitor) statementBoundary(s ast.Stmt) token.Pos {
	switch s := s.(type) {
	case *ast.BlockStmt:
		return s.Lbrace
	case *ast.IfStmt:
		found, pos := hasFuncLiteral(s.Init)
		if found {
			return pos
		}
		found, pos = hasFuncLiteral(s.Cond)
		if found {
			return pos
		}
		return s.Body.Lbrace
	case *ast.ForStmt:
		found, pos := hasFuncLiteral(s.Init)
		if found {
			return pos
		}
		found, pos = hasFuncLiteral(s.Cond)
		if found {
			return pos
		}
		found, pos = hasFuncLiteral(s.Post)
		if found {
			return pos
		}
		return s.Body.Lbrace
	case *ast.LabeledStmt:
		return f.statementBoundary(s.Stmt)
	case *ast.RangeStmt:
		found, pos := hasFuncLiteral(s.X)
		if found {
			return pos
		}
		return s.Body.Lbrace
	case *ast.SwitchStmt:
		found, pos := hasFuncLiteral(s.Init)
		if found {
			return pos
		}
		found, pos = hasFuncLiteral(s.Tag)
		if found {
			return pos
		}
		return s.Body.Lbrace
	case *ast.SelectStmt:
		return s.Body.Lbrace
	case *ast.TypeSwitchStmt:
		found, pos := hasFuncLiteral(s.Init)
		if found {
			return pos
		}
		return s.Body.Lbrace
	}
	found, pos := hasFuncLiteral(s)
	if found {
		return pos
	}
	return s.End()
}

// endsBasicSourceBlock reports whether s changes the flow of control, or
// contains a function literal.
func (f *fileVisitor) endsBasicSourceBlock(s ast.Stmt) bool {
	switch s := s.(type) {
	case *ast.BlockStmt:
		return true
	case *ast.BranchStmt:
		return true
	case *ast.ForStmt:
		return true
	case *ast.IfStmt:
		return true
	case *ast.LabeledStmt:
		return true // A goto may branch here, starting a new basic block.
	case *ast.RangeStmt:
		return true
	case *ast.SwitchStmt:
		return true
	case *ast.SelectStmt:
		return true
	case *ast.TypeSwitchStmt:
		return true
	case *ast.ExprStmt:
		// Calls to panic change the flow.
		if call, ok := s.X.(*ast.CallExpr); ok {
			if ident, ok := call.Fun.(*ast.Ident); ok && ident.Name == "panic" && len(call.Args) == 1 {
				return true
			}
		}
	}
	found, _ := hasFuncLiteral(s)
	return found
}

// isControl reports whether s is a control statement that, if labeled, cannot
// be separated from its label.
func (f *fileVisitor) isControl(s ast.Stmt) bool {
	switch s.(type) {
	case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.SelectStmt, *ast.TypeSwitchStmt:
		return true
	}
	return false
}

// funcLitFinder implements the ast.Visitor pattern to find the location of any
// function literal in a subtree.
type funcLitFinder token.Pos

func (f *funcLitFinder) Visit(node ast.Node) (w ast.Visitor) {
	if f.found() {
		return nil // Prune search.
	}
	if n, ok := node.(*ast.FuncLit); ok {
		*f = funcLitFinder(n.Body.Lbrace)
		return nil // Prune search.
	}
	return f
}

func (f *funcLitFinder) found() bool {
	return token.Pos(*f) != token.NoPos
}

// position returns the Position for pos, ignoring //line directives.
func (f *fileVisitor) position(pos token.Pos) token.Position {
	return f.fset.PositionFor(pos, false)
}

// offset translates a token position into a 0-indexed byte offset.
func (f *fileVisitor) offset(pos token.Pos) int {
	return f.position(pos).Offset
}

// newCounter records a block and returns the probe statement for it. The
// block also credits the lines of the credit positions that are in its file.
// A block without range credits only those. It returns false for code that
// //line directives map to no source file, such as code orchestrion
// generated: such code has no probe.
func (f *fileVisitor) newCounter(start, end token.Pos, credit []token.Pos, noRange bool) (string, bool) {
	b := block{
		file:    f.fileIdx,
		isInit:  f.inInit,
		noRange: noRange,
	}
	name := f.name
	endCol := 0
	if noRange {
		b.startLine = f.position(start).Line
		b.endLine = b.startLine
	} else {
		stpos, enpos := f.pkg.dedup(f.position(start), f.position(end))
		b.startLine, b.endLine = lineRange(stpos.Line, enpos.Line, enpos.Column)
		endCol = enpos.Column
	}
	if f.adjusted {
		// The file has //line directives past its first line (cgo output, for
		// example): report the lines they map to.
		adjStart, adjEnd := f.fset.PositionFor(start, true), f.fset.PositionFor(end, true)
		if adjStart.Filename != "" {
			name = resolveLineDirectiveName(f.name, adjStart.Filename)
			if strings.HasPrefix(filepath.Base(name), "<") {
				return "", false
			}
			b.file = f.pkg.fileIndex(name)
			if noRange {
				b.startLine, b.endLine = adjStart.Line, adjStart.Line
			} else {
				b.startLine, b.endLine = lineRange(adjStart.Line, adjEnd.Line, endCol)
			}
		}
	}
	for _, pos := range credit {
		if lineName, line := f.sourceLine(pos); lineName == name {
			b.lines = append(b.lines, line)
		}
	}
	slices.Sort(b.lines)
	b.lines = slices.Compact(b.lines)
	return f.probeStatement(f.pkg.addBlock(b)), true
}

// lineRange returns the lines a block covers: from its start line to its end
// line, without the end line when the block ends at the start of that line.
// cmd/cover closes a range at the start of the line after its last line of
// code, so that line holds no code of the block.
func lineRange(startLine, endLine, endCol int) (int, int) {
	if endCol == 1 && endLine > startLine {
		endLine--
	}
	return startLine, endLine
}
