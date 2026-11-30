package linecov

import (
	"go/ast"
	"go/scanner"
	"go/token"
	"slices"
	"strconv"
)

// visitFuncBody adds the probes of a function body. With creditHeader, the
// block that runs on entry also credits the header line, which holds the
// prologue. A function without results whose end can be reached gets a probe at
// its closing brace, which holds the epilogue that runs when the function
// returns by reaching it.
func (f *fileVisitor) visitFuncBody(typ *ast.FuncType, body *ast.BlockStmt, creditHeader bool) {
	var entry []token.Pos
	if creditHeader && typ.Func.IsValid() {
		entry = append(entry, typ.Func)
	}
	void := typ.Results == nil || len(typ.Results.List) == 0
	if void && len(body.List) == 0 {
		entry = append(entry, body.Rbrace)
	}
	f.beginRowPointer(body)
	f.entryLines = entry
	ast.Walk(f, body)
	f.entryLines = nil
	// The probe goes in after the body's own edits, so that it lands after a
	// closing brace the body's last statement may have inserted at the same
	// offset.
	if void && len(body.List) > 0 && !isTerminating(body.List[len(body.List)-1]) {
		if stmt, ok := f.newCounter(body.Rbrace, body.Rbrace, []token.Pos{body.Rbrace}, true); ok {
			f.edit.Insert(f.offset(body.Rbrace), ";"+f.probeText(body.Rbrace, stmt))
		}
	}
	f.endRowPointer(body)
}

// funcReference returns an expression for the function or method fn declares,
// in the scope of its package: its name, or a method expression. It returns
// false for generic functions and methods of generic types, which have no
// value without type arguments, and for functions named init or _, which
// cannot be referred to.
func funcReference(fn *ast.FuncDecl) (string, bool) {
	if fn.Name.Name == "_" || fn.Name.Name == "init" || fn.Type.TypeParams != nil {
		return "", false
	}
	if fn.Recv == nil || len(fn.Recv.List) == 0 {
		return fn.Name.Name, true
	}
	typ := unparen(fn.Recv.List[0].Type)
	pointer := false
	if star, ok := typ.(*ast.StarExpr); ok {
		typ, pointer = unparen(star.X), true
	}
	name, ok := typ.(*ast.Ident)
	if !ok || name.Name == "_" {
		return "", false
	}
	if pointer {
		return "(*" + name.Name + ")." + fn.Name.Name, true
	}
	return name.Name + "." + fn.Name.Name, true
}

func unparen(e ast.Expr) ast.Expr {
	for {
		p, ok := e.(*ast.ParenExpr)
		if !ok {
			return e
		}
		e = p.X
	}
}

// addSwitchCounters adds the probes of the clauses of a switch statement. The
// entry block of a clause credits the case lines the switch evaluated to reach
// it: its own and those of the cases before it, or all of them for the
// default. A switch without a default gets one, whose probe credits all case
// lines: a switch that matched nothing evaluated all of them.
//
// Falling into a clause evaluates none of its case lines. In a switch that
// declares the fallthrough flag, a clause the previous one falls into credits
// them with a probe of its own, which runs only when the flag is not set.
func (f *fileVisitor) addSwitchCounters(body *ast.BlockStmt) {
	var all []token.Pos
	hasDefault := false
	for _, s := range body.List {
		clause := s.(*ast.CaseClause)
		if clause.List == nil {
			hasDefault = true
			continue
		}
		all = append(all, f.tokenLinePositions(clause.Case, clause.Colon)...)
	}
	flagged := f.fallthroughBodies[body]
	var evaluated []token.Pos
	for i, s := range body.List {
		clause := s.(*ast.CaseClause)
		credit := all
		if clause.List != nil {
			evaluated = append(evaluated, f.tokenLinePositions(clause.Case, clause.Colon)...)
			credit = slices.Clone(evaluated)
		}
		if flagged && i > 0 && endsInFallthrough(body.List[i-1].(*ast.CaseClause)) {
			at := clause.Colon + 1
			probe := "_ = " + fallthroughFlag
			if stmt, ok := f.newCounter(clause.Colon, clause.Colon, credit, true); ok {
				probe = "if " + fallthroughFlag + " == 0 { " + stmt + " }"
			}
			f.edit.Insert(f.offset(at), f.probeText(at, probe))
			credit = nil
			if len(clause.Body) == 0 {
				// The block of an empty clause would credit the case line.
				continue
			}
		}
		f.addCounters(clause.Colon+1, clause.Colon+1, clause.End(), clause.Body, false, credit)
		if flagged && endsInFallthrough(clause) {
			pos := clause.Body[len(clause.Body)-1].Pos()
			f.edit.Insert(f.offset(pos), f.probeText(pos, fallthroughFlag+" = 1"))
		}
	}
	if !hasDefault && len(all) > 0 {
		if stmt, ok := f.newCounter(body.Rbrace, body.Rbrace, all, true); ok {
			f.edit.Insert(f.offset(body.Rbrace), ";"+f.probeTextWithPrefix(body.Rbrace, "default:", stmt))
		}
	}
}

// hasFallthrough reports whether a clause of the switch body ends in a
// fallthrough statement.
func hasFallthrough(body *ast.BlockStmt) bool {
	for _, s := range body.List {
		if clause, ok := s.(*ast.CaseClause); ok && endsInFallthrough(clause) {
			return true
		}
	}
	return false
}

// endsInFallthrough reports whether the clause ends in a fallthrough statement.
func endsInFallthrough(clause *ast.CaseClause) bool {
	if len(clause.Body) == 0 {
		return false
	}
	branch, ok := clause.Body[len(clause.Body)-1].(*ast.BranchStmt)
	return ok && branch.Tok == token.FALLTHROUGH
}

// declareFallthroughFlag declares the fallthrough flag, 0, in the init
// statement of the switch, and reports whether it could. It cannot when the
// init statement is anything but a short variable declaration with as many
// values as names.
func (f *fileVisitor) declareFallthroughFlag(n *ast.SwitchStmt) bool {
	switch init := n.Init.(type) {
	case nil:
		at := n.Switch + token.Pos(len("switch"))
		f.edit.Insert(f.offset(at), f.probeText(at, fallthroughFlag+" := 0"))
		return true
	case *ast.AssignStmt:
		if init.Tok != token.DEFINE || len(init.Lhs) != len(init.Rhs) {
			return false
		}
		lhsEnd, rhsEnd := init.Lhs[len(init.Lhs)-1].End(), init.Rhs[len(init.Rhs)-1].End()
		f.edit.Insert(f.offset(lhsEnd), f.generatedText(lhsEnd, ", "+fallthroughFlag))
		f.edit.Insert(f.offset(rhsEnd), f.generatedText(rhsEnd, ", 0"))
		return true
	}
	return false
}

// addSelectCounters adds the probes of the clauses of a select statement.
// Entering a select evaluates the operands of all its cases, so the entry
// block of every clause credits all case lines.
func (f *fileVisitor) addSelectCounters(body *ast.BlockStmt) {
	var all []token.Pos
	for _, s := range body.List {
		clause := s.(*ast.CommClause)
		if clause.Comm != nil {
			all = append(all, f.tokenLinePositions(clause.Case, clause.Colon)...)
		}
	}
	for _, s := range body.List {
		clause := s.(*ast.CommClause)
		f.addCounters(clause.Colon+1, clause.Colon+1, clause.End(), clause.Body, false, all)
	}
}

// tokenLinePositions returns the position of the first token of each line of
// [start, end) that holds one.
func (f *fileVisitor) tokenLinePositions(start, end token.Pos) []token.Pos {
	startOffset := f.offset(start)
	src := f.content[startOffset:f.offset(end)]
	origFile := f.fset.File(start)
	scanFile := token.NewFileSet().AddFile("", -1, len(src))

	var s scanner.Scanner
	s.Init(scanFile, src, nil, 0)
	var positions []token.Pos
	lastLine := 0
	for {
		pos, tok, lit := s.Scan()
		if tok == token.EOF {
			break
		}
		if tok == token.SEMICOLON && lit == "\n" {
			continue
		}
		if line := scanFile.PositionFor(pos, false).Line; line != lastLine {
			positions = append(positions, origFile.Pos(startOffset+scanFile.Offset(pos)))
			lastLine = line
		}
	}
	return positions
}

// statementTailLines returns a position on each line of s past the opening
// brace line of the function literal its basic block ends at, which s runs
// itself: lines outside the bodies of its function literals, and the closing
// brace line of a literal it calls, which holds the call. Of a compound
// statement, only the header counts: its body is a block of its own.
func (f *fileVisitor) statementTailLines(s ast.Stmt) []token.Pos {
	end := s.End()
	switch s := s.(type) {
	case *ast.LabeledStmt:
		return f.statementTailLines(s.Stmt)
	case *ast.BlockStmt:
		return nil
	case *ast.IfStmt:
		end = s.Body.Lbrace
	case *ast.ForStmt:
		end = s.Body.Lbrace
	case *ast.RangeStmt:
		end = s.Body.Lbrace
	case *ast.SwitchStmt:
		end = s.Body.Lbrace
	case *ast.TypeSwitchStmt:
		end = s.Body.Lbrace
	case *ast.SelectStmt:
		end = s.Body.Lbrace
	}
	boundary := f.statementBoundary(s)
	if boundary >= end {
		return nil
	}
	// Each body leaves out the lines after its opening brace line through its
	// closing brace line, or through the line before it for a called literal.
	type lineSpan struct{ after, through int }
	var bodies []lineSpan
	called := map[*ast.FuncLit]bool{}
	ast.Inspect(s, func(n ast.Node) bool {
		if n == nil || n.Pos() >= end {
			return false
		}
		switch n := n.(type) {
		case *ast.CallExpr:
			if lit, ok := n.Fun.(*ast.FuncLit); ok {
				called[lit] = true
			}
		case *ast.FuncLit:
			through := f.position(n.Body.Rbrace).Line
			if called[n] {
				through--
			}
			bodies = append(bodies, lineSpan{f.position(n.Body.Lbrace).Line, through})
			return false
		}
		return true
	})
	file := f.fset.File(s.Pos())
	var positions []token.Pos
	for line := f.position(boundary).Line + 1; line <= f.position(end).Line; line++ {
		if !slices.ContainsFunc(bodies, func(b lineSpan) bool { return line > b.after && line <= b.through }) {
			positions = append(positions, file.LineStart(line))
		}
	}
	return positions
}

// isTerminating reports whether s is a terminating statement, as the Go
// specification defines it: control never flows past it. A call to panic is
// recognized by name.
func isTerminating(s ast.Stmt) bool {
	switch s := s.(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BranchStmt:
		return s.Tok == token.GOTO || s.Tok == token.FALLTHROUGH
	case *ast.ExprStmt:
		call, ok := s.X.(*ast.CallExpr)
		if !ok {
			return false
		}
		ident, ok := call.Fun.(*ast.Ident)
		return ok && ident.Name == "panic"
	case *ast.BlockStmt:
		return len(s.List) > 0 && isTerminating(s.List[len(s.List)-1])
	case *ast.IfStmt:
		return s.Else != nil && isTerminating(s.Body) && isTerminating(s.Else)
	case *ast.LabeledStmt:
		return isTerminatingLabeled(s.Stmt, s.Label.Name)
	}
	return isTerminatingLabeled(s, "")
}

// isTerminatingLabeled reports whether the for, switch or select statement s,
// with the provided label (empty when it has none), is terminating.
func isTerminatingLabeled(s ast.Stmt, label string) bool {
	switch s := s.(type) {
	case *ast.ForStmt:
		return s.Cond == nil && !hasBreak(s.Body, label, true)
	case *ast.SwitchStmt:
		return clausesTerminate(s.Body, label, true)
	case *ast.TypeSwitchStmt:
		return clausesTerminate(s.Body, label, true)
	case *ast.SelectStmt:
		return clausesTerminate(s.Body, label, false)
	case *ast.LabeledStmt, *ast.ReturnStmt, *ast.BranchStmt, *ast.ExprStmt, *ast.BlockStmt, *ast.IfStmt:
		return isTerminating(s)
	}
	return false
}

// clausesTerminate reports whether a switch or select body with the provided
// label is terminating: no break refers to it, every clause ends in a
// terminating statement (or a fallthrough), and a switch has a default.
func clausesTerminate(body *ast.BlockStmt, label string, needDefault bool) bool {
	hasDefault := false
	for _, s := range body.List {
		var list []ast.Stmt
		switch clause := s.(type) {
		case *ast.CaseClause:
			hasDefault = hasDefault || clause.List == nil
			list = clause.Body
		case *ast.CommClause:
			list = clause.Body
		}
		if len(list) == 0 || !isTerminating(list[len(list)-1]) {
			return false
		}
		if hasBreak(&ast.BlockStmt{List: list}, label, true) {
			return false
		}
	}
	return hasDefault || !needDefault
}

// hasBreak reports whether the statements under root hold a break that refers
// to the statement with the provided label (empty when it has none): a break
// with that label, or, when unlabeled is true, a break without a label outside
// of nested for, switch and select statements.
func hasBreak(root ast.Node, label string, unlabeled bool) bool {
	found := false
	ast.Inspect(root, func(n ast.Node) bool {
		if found || n == nil {
			return false
		}
		if n == root {
			return true
		}
		switch n := n.(type) {
		case *ast.BranchStmt:
			if n.Tok == token.BREAK && ((n.Label == nil && unlabeled) || (n.Label != nil && label != "" && n.Label.Name == label)) {
				found = true
			}
			return false
		case *ast.ForStmt, *ast.RangeStmt, *ast.SwitchStmt, *ast.TypeSwitchStmt, *ast.SelectStmt:
			// Inside, a break without a label refers to the nested statement.
			found = label != "" && hasBreak(n, label, false)
			return false
		case *ast.FuncLit:
			return false
		}
		return true
	})
	return found
}

// sourceLine returns the file and line that pos maps to.
func (f *fileVisitor) sourceLine(pos token.Pos) (string, int) {
	if f.adjusted {
		if adj := f.fset.PositionFor(pos, true); adj.Filename != "" {
			return resolveLineDirectiveName(f.name, adj.Filename), adj.Line
		}
	}
	return f.name, f.position(pos).Line
}

// probeText returns the text to insert at pos for a probe statement. A line
// directive maps the probe to a generated file, so that its code adds nothing
// to the line table of the source file, and a second one gives the text after
// the probe its own position back. Where that position cannot be written as a
// directive, the probe stays on the line it is inserted in.
func (f *fileVisitor) probeText(pos token.Pos, stmt string) string {
	return f.probeTextWithPrefix(pos, "", stmt)
}

// probeTextWithPrefix is probeText for a probe that follows prefix, such as
// the "default:" of an implicit default clause.
func (f *fileVisitor) probeTextWithPrefix(pos token.Pos, prefix string, stmt string) string {
	return f.generatedText(pos, prefix+stmt+";")
}

// generatedText returns text to insert at pos: the text, mapped to the
// generated file, followed by a line directive that gives the text after it
// the position pos has. Where that position cannot be written as a directive,
// it returns the text alone.
func (f *fileVisitor) generatedText(pos token.Pos, text string) string {
	restore, ok := f.positionDirective(pos)
	if !ok {
		return text
	}
	return "/*line " + generatedFile + ":1:1*/" + text + restore
}

// positionDirective returns a line directive that gives the text that follows
// it the position pos has in the file.
func (f *fileVisitor) positionDirective(pos token.Pos) (string, bool) {
	if !f.adjusted {
		p := f.position(pos)
		return "/*line " + f.name + ":" + strconv.Itoa(p.Line) + ":" + strconv.Itoa(p.Column) + "*/", true
	}
	adj := f.fset.PositionFor(pos, true)
	name, found := f.directiveNames[adj.Filename]
	if !found || adj.Line <= 0 {
		return "", false
	}
	if adj.Column <= 0 {
		// The directive in effect has no column, so columns are unknown.
		return "/*line " + name + ":" + strconv.Itoa(adj.Line) + "*/", true
	}
	return "/*line " + name + ":" + strconv.Itoa(adj.Line) + ":" + strconv.Itoa(adj.Column) + "*/", true
}
