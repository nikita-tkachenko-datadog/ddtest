package linecov

import (
	"context"
	"fmt"
	"go/ast"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"strings"
)

// strippedVariants are copies of the files of a compilation for two cheaper
// ways of compiling its line table, which the "verify2" mode of
// EnvStripTestBodies measures against the compilation of the files as they
// are.
type strippedVariants struct {
	// Refined holds copies of the test files without the function bodies that
	// reach only instances of generic code that the rest of the compilation
	// generates too. The compiler generates all the methods of every instance
	// that it reads, and the code of every instance of a generic function that
	// is called, once per compilation, so such a body adds no line.
	Refined strippedTestFiles
	// GenericOnly maps the files that have a copy in a compilation of the
	// generic code only: the test files of Refined, and the files that are not
	// test files without the bodies of their functions that are not generic.
	// Its line table, restricted to generic code, completes the table of the
	// files that are not test files compiled alone.
	GenericOnly map[string]string
	// NonTestBodies is the number of bodies that GenericOnly removes from files
	// that are not test files.
	NonTestBodies int
	// GenericLines holds, by absolute file name, the line ranges of the generic
	// functions and methods of the files that are not test files.
	GenericLines map[string][][2]int
	// OwnFiles are the absolute names of the files that are not test files.
	OwnFiles map[string]bool
	// TestFilesAddNothing is set when Refined keeps no body and the
	// declarations and signatures of the test files can reach no instance that
	// the code compiled for the other files does not reach: the line table is
	// then that of the other files compiled alone, and empty when all the files
	// are test files.
	TestFilesAddNothing bool
	// GenericTestMethods is set when the test files declare methods of generic
	// types: the packages that import the package compile them for every
	// instance of those types that they read.
	GenericTestMethods bool
}

// variantsAnalysis is the strippedVariants of a compilation before the copies
// of the files that are not test files for GenericOnly are written, with what
// writing them needs.
type variantsAnalysis struct {
	strippedVariants
	c   *checkedCompile
	dir string
}

// stripRefinedTestBodies writes to dir copies of the test files of a compile
// command line, without the tool and with its flags as lineTableArgs writes
// them, without the function bodies that reach only instances of generic code
// that the rest of the compilation generates too: the code compiled for the
// files that are not test files, for the declarations and signatures of the
// test files, and for the bodies kept before, in the order of the files.
// Imports that only removed bodies refer to become blank imports. Line
// numbers do not change. It returns no copies when the compilation has no test
// file or no body to remove.
func stripRefinedTestBodies(ctx context.Context, args []string, pkgPath string, modulePath string, dir string) (strippedTestFiles, error) {
	v, err := stripVariants(ctx, args, pkgPath, modulePath, dir, false)
	return v.Refined, err
}

// stripVariants writes to dir the copies of strippedVariants for a compile
// command line, without the tool and with its flags as lineTableArgs writes
// them, or with genericOnly false, the copies of Refined only. It returns no
// copies when the compilation has no test file.
func stripVariants(ctx context.Context, args []string, pkgPath string, modulePath string, dir string, genericOnly bool) (strippedVariants, error) {
	a, err := analyzeVariants(ctx, args, pkgPath, modulePath, dir)
	if err != nil || a == nil {
		return strippedVariants{}, err
	}
	if genericOnly {
		if err := a.writeGenericOnly(); err != nil {
			return strippedVariants{}, err
		}
	}
	return a.strippedVariants, nil
}

// analyzeVariants writes to dir the copies of the test files of Refined for a
// compile command line, without the tool and with its flags as lineTableArgs
// writes them, and returns the analysis that writeGenericOnly completes. It
// returns nil when the compilation has no test file.
func analyzeVariants(ctx context.Context, args []string, pkgPath string, modulePath string, dir string) (*variantsAnalysis, error) {
	c, err := checkCompile(ctx, args, pkgPath)
	if err != nil || c == nil {
		return nil, err
	}
	finder := &instanceFinder{
		relevant: relevantPackage(c.pkg, modulePath),
		info:     c.info,
		done:     map[types.Type]map[string]bool{},
		walking:  map[types.Type]*reachState{},
	}
	v := strippedVariants{
		Refined:      strippedTestFiles{Copies: map[string]string{}},
		GenericOnly:  map[string]string{},
		GenericLines: map[string][][2]int{},
		OwnFiles:     map[string]bool{},
	}

	// What the compilation generates whatever the test bodies are: the
	// instances that the code it compiles for the files that are not test
	// files (own), and for the declarations (testLive) and signatures
	// (testSignatures) of the test files, reaches. testDecls has all the
	// instances that the declarations of the test files name, a superset of
	// what the compiler generates for them.
	own := map[string]bool{}
	testLive := map[string]bool{}
	testDecls := map[string]bool{}
	testSignatures := map[string]bool{}
	for i, f := range c.astFiles {
		test := isTestFile(c.files[i])
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok {
				if test {
					finder.liveDecl(decl, c.pkg, testLive)
					finder.nodeReach(decl, testDecls)
				} else {
					finder.liveDecl(decl, c.pkg, own)
				}
				continue
			}
			if test && fn.Recv != nil && fn.Name.Name != "_" && hasTypeParams(fn.Recv) {
				v.GenericTestMethods = true
			}
			if fn.Name.Name == "_" || isGenericFunc(fn) {
				continue
			}
			signatures := own
			if test {
				signatures = testSignatures
			}
			if fn.Recv != nil {
				finder.nodeReach(fn.Recv, signatures)
			}
			finder.nodeReach(fn.Type, signatures)
			if !test && fn.Body != nil {
				finder.liveStmts(fn.Body.List, own)
			}
		}
	}
	addsNothing := true
	for _, keys := range []map[string]bool{testDecls, testSignatures} {
		for key := range keys {
			if !own[key] {
				addsNothing = false
			}
		}
	}
	reached := make(map[string]bool, len(own)+len(testLive)+len(testSignatures))
	for _, keys := range []map[string]bool{own, testLive, testSignatures} {
		for key := range keys {
			reached[key] = true
		}
	}
	for i, f := range c.astFiles {
		if !isTestFile(c.files[i]) {
			continue
		}
		stripped := map[*ast.FuncDecl]bool{}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			v.Refined.Bodies++
			if fn.Name.Name == "_" {
				// The compiler compiles nothing for a blank function.
				stripped[fn] = true
				continue
			}
			keep := isGenericFunc(fn)
			if !keep {
				keys := map[string]bool{}
				finder.nodeReach(fn.Body, keys)
				for key := range keys {
					if !reached[key] {
						keep = true
						break
					}
				}
				if keep {
					// The body stays, so the instances that the code compiled for it
					// reaches are generated: later bodies that reach only those can
					// go.
					finder.liveStmts(fn.Body.List, reached)
				}
			}
			if keep {
				v.Refined.Kept = append(v.Refined.Kept, fmt.Sprintf("%s:%d %s", filepath.Base(c.files[i]), c.fset.Position(fn.Pos()).Line, fn.Name.Name))
				continue
			}
			stripped[fn] = true
		}
		if len(stripped) == 0 {
			continue
		}
		src := stripFile(c.fset.File(f.Pos()), c.sources[i], f, stripped, c.info, c.pkg, c.cfg.ImportMap)
		copyPath, err := writeStrippedCopy(filepath.Join(dir, "refined"), i, c.files[i], src)
		if err != nil {
			return nil, err
		}
		v.Refined.Copies[c.files[i]] = copyPath
		v.GenericOnly[c.files[i]] = copyPath
	}
	v.TestFilesAddNothing = addsNothing && len(v.Refined.Kept) == 0
	return &variantsAnalysis{strippedVariants: v, c: c, dir: dir}, nil
}

// writeGenericOnly writes the copies of the files that are not test files for
// GenericOnly, and sets NonTestBodies, GenericLines and OwnFiles.
func (a *variantsAnalysis) writeGenericOnly() error {
	c, v := a.c, &a.strippedVariants
	for i, f := range c.astFiles {
		if isTestFile(c.files[i]) {
			continue
		}
		abs, err := filepath.Abs(c.files[i])
		if err != nil {
			return err
		}
		v.OwnFiles[abs] = true
		stripped := map[*ast.FuncDecl]bool{}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			if isGenericFunc(fn) {
				v.GenericLines[abs] = append(v.GenericLines[abs], [2]int{c.fset.Position(fn.Pos()).Line, c.fset.Position(fn.End()).Line})
				continue
			}
			stripped[fn] = true
		}
		if len(stripped) == 0 {
			continue
		}
		v.NonTestBodies += len(stripped)
		src := stripFile(c.fset.File(f.Pos()), c.sources[i], f, stripped, c.info, c.pkg, c.cfg.ImportMap)
		// The copy keeps the positions of the file it copies, so that its
		// generic code is at the lines of the original. The directive takes a
		// line of its own: a //go:build line after it on the same line is
		// misplaced.
		src = append([]byte(fmt.Sprintf("//line %s:1:1\n", abs)), src...)
		copyPath, err := writeStrippedCopy(filepath.Join(a.dir, "generic"), i, c.files[i], src)
		if err != nil {
			return err
		}
		v.GenericOnly[c.files[i]] = copyPath
	}
	return nil
}

func writeStrippedCopy(dir string, index int, file string, src []byte) (string, error) {
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	copyPath := filepath.Join(dir, fmt.Sprintf("%d_%s", index, filepath.Base(file)))
	return copyPath, os.WriteFile(copyPath, src, 0o644)
}

// isGenericFunc returns whether a function declaration is a generic function
// or a method of a generic type.
func isGenericFunc(fn *ast.FuncDecl) bool {
	return fn.Type.TypeParams != nil || hasTypeParams(fn.Recv)
}

// genericCode returns the lines of a table that are generic code: the lines
// of files other than ownFiles, whose code a compilation only generates for
// instances of their generic functions and types, and the lines of ownFiles in
// the ranges of genericLines.
func genericCode(lines map[string][]int, ownFiles map[string]bool, genericLines map[string][][2]int) map[string][]int {
	out := map[string][]int{}
	for file, list := range lines {
		if !ownFiles[file] {
			out[file] = list
			continue
		}
		var kept []int
		for _, line := range list {
			for _, r := range genericLines[file] {
				if line >= r[0] && line <= r[1] {
					kept = append(kept, line)
					break
				}
			}
		}
		if len(kept) > 0 {
			out[file] = kept
		}
	}
	return out
}

// unionLines returns the lines of a and b, by file, sorted.
func unionLines(a, b map[string][]int) map[string][]int {
	sets := map[string]map[int]bool{}
	for _, m := range []map[string][]int{a, b} {
		for file, list := range m {
			for _, line := range list {
				addLine(sets, file, line)
			}
		}
	}
	return sortedLines(sets)
}

// withoutTestFiles returns a copy of a compile command line, without the
// tool, without its test files.
func withoutTestFiles(args []string) []string {
	drop := map[int]bool{}
	for _, i := range fileIndexes(args) {
		if isTestFile(args[i]) {
			drop[i] = true
		}
	}
	out := make([]string, 0, len(args))
	for i, arg := range args {
		if !drop[i] {
			out = append(out, arg)
		}
	}
	return out
}

// instanceFinder collects the instances of generic code of relevant packages
// that syntax reaches, the way genericFinder decides whether it reaches any:
// the instances of generic functions and types it names, and the instances
// that the types of what it refers to reach through the types they are made
// of, and for named types, through their underlying types and the signatures
// of their methods. An instance is identified by its type, or for a function,
// by its name and type arguments.
//
// Types refer to each other in cycles, so the walk finds their strongly
// connected components with Tarjan's algorithm: every type of a component
// reaches the same instances.
type instanceFinder struct {
	relevant func(*types.Package) bool
	info     *types.Info

	// done holds the instances that each type whose walk is complete reaches.
	done map[types.Type]map[string]bool
	// walking holds the types of components still being walked, in the order
	// stack has them.
	walking map[types.Type]*reachState
	stack   []types.Type
	// path holds the types whose walk is in progress, outermost first.
	path []*reachState
	next int
}

type reachState struct {
	// index orders the types by the start of their walk; lowest is the lowest
	// index of a type still being walked that the type reaches.
	index, lowest int
	// keys are the instances the type reaches outside its component, and its
	// own.
	keys map[string]bool
}

// nodeReach adds to keys the instances that a syntax tree reaches.
func (f *instanceFinder) nodeReach(node ast.Node, keys map[string]bool) {
	ast.Inspect(node, func(n ast.Node) bool {
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		f.identReach(id, keys)
		return false
	})
}

func (f *instanceFinder) identReach(id *ast.Ident, keys map[string]bool) {
	obj := f.info.Uses[id]
	if inst, ok := f.info.Instances[id]; ok {
		if obj != nil && f.relevant(obj.Pkg()) {
			keys[instanceKey(obj, inst)] = true
		}
		for i := range inst.TypeArgs.Len() {
			f.visit(inst.TypeArgs.At(i), keys)
		}
	}
	if obj != nil {
		f.objectReach(obj, keys)
	}
}

// The live functions below add to keys the instances that the code the
// compiler compiles reaches. Before it generates any code, the compiler leaves
// out (see the writer of cmd/compile/internal/noder): generic functions and
// types, which it compiles only for the instances that the compilation reaches;
// blank functions and types; interfaces that only constrain type parameters;
// constants and constant expressions, which it compiles as their values; local
// types, which it compiles where they are used; statements after one that ends
// the flow; and the branches of if statements, the bodies of for statements and
// the clauses of switch statements that a constant condition or tag rules out.
// Where it cannot tell whether an expression is constant, a live function
// leaves out all that the compiler may leave out for it: it may leave out more
// than the compiler, never less.

// liveDecl adds to keys the instances that the code compiled for a
// declaration of a file reaches, except for functions.
func (f *instanceFinder) liveDecl(decl ast.Decl, pkg *types.Package, keys map[string]bool) {
	gen, ok := decl.(*ast.GenDecl)
	if !ok || gen.Tok == token.CONST || gen.Tok == token.IMPORT {
		return
	}
	for _, spec := range gen.Specs {
		switch spec := spec.(type) {
		case *ast.TypeSpec:
			if spec.TypeParams != nil || spec.Name.Name == "_" {
				continue
			}
			if name, ok := pkg.Scope().Lookup(spec.Name.Name).(*types.TypeName); ok {
				if iface, ok := name.Type().Underlying().(*types.Interface); ok && !iface.IsMethodSet() {
					continue
				}
			}
			f.nodeReach(spec.Type, keys)
		case *ast.ValueSpec:
			f.liveValues(spec, keys)
		}
	}
}

func (f *instanceFinder) liveValues(spec *ast.ValueSpec, keys map[string]bool) {
	if spec.Type != nil {
		f.nodeReach(spec.Type, keys)
	}
	for _, value := range spec.Values {
		f.liveNode(value, keys)
	}
}

func (f *instanceFinder) liveStmts(list []ast.Stmt, keys map[string]bool) {
	for _, stmt := range list {
		f.liveStmt(stmt, keys)
		if f.mayTerminate(stmt) {
			return
		}
	}
}

func (f *instanceFinder) liveStmt(stmt ast.Stmt, keys map[string]bool) {
	switch s := stmt.(type) {
	case nil:
	case *ast.BlockStmt:
		f.liveStmts(s.List, keys)
	case *ast.LabeledStmt:
		f.liveStmt(s.Stmt, keys)
	case *ast.DeclStmt:
		gen, ok := s.Decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			return
		}
		for _, spec := range gen.Specs {
			if spec, ok := spec.(*ast.ValueSpec); ok {
				f.liveValues(spec, keys)
			}
		}
	case *ast.IfStmt:
		f.liveStmt(s.Init, keys)
		if f.mayBeStatic(s.Cond) {
			return
		}
		f.liveNode(s.Cond, keys)
		f.liveStmts(s.Body.List, keys)
		f.liveStmt(s.Else, keys)
	case *ast.ForStmt:
		f.liveStmt(s.Init, keys)
		if s.Cond != nil {
			if f.mayBeStatic(s.Cond) {
				return
			}
			f.liveNode(s.Cond, keys)
		}
		f.liveStmt(s.Post, keys)
		f.liveStmts(s.Body.List, keys)
	case *ast.RangeStmt:
		if s.Key != nil {
			f.liveNode(s.Key, keys)
		}
		if s.Value != nil {
			f.liveNode(s.Value, keys)
		}
		f.liveNode(s.X, keys)
		f.liveStmts(s.Body.List, keys)
	case *ast.SwitchStmt:
		f.liveStmt(s.Init, keys)
		if s.Tag == nil || f.mayBeConstant(s.Tag) {
			for _, clause := range s.Body.List {
				for _, expr := range clause.(*ast.CaseClause).List {
					if f.mayBeConstant(expr) {
						return
					}
				}
			}
		}
		if s.Tag != nil {
			f.liveNode(s.Tag, keys)
		}
		for _, clause := range s.Body.List {
			clause := clause.(*ast.CaseClause)
			for _, expr := range clause.List {
				f.liveNode(expr, keys)
			}
			f.liveStmts(clause.Body, keys)
		}
	case *ast.TypeSwitchStmt:
		f.liveStmt(s.Init, keys)
		f.liveStmt(s.Assign, keys)
		for _, clause := range s.Body.List {
			clause := clause.(*ast.CaseClause)
			for _, expr := range clause.List {
				f.nodeReach(expr, keys)
			}
			f.liveStmts(clause.Body, keys)
		}
	case *ast.SelectStmt:
		for _, clause := range s.Body.List {
			clause := clause.(*ast.CommClause)
			f.liveStmt(clause.Comm, keys)
			f.liveStmts(clause.Body, keys)
		}
	default:
		f.liveNode(s, keys)
	}
}

// liveNode adds to keys the instances that a simple statement or an
// expression reaches in the code compiled for it.
func (f *instanceFinder) liveNode(node ast.Node, keys map[string]bool) {
	ast.Inspect(node, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncLit:
			f.nodeReach(n.Type, keys)
			f.liveStmts(n.Body.List, keys)
			return false
		case *ast.Ident:
			f.identReach(n, keys)
			return false
		case ast.Expr:
			return !f.mayBeConstant(n)
		}
		return true
	})
}

// mayTerminate reports whether the compiler may take a statement to end the
// flow: a return, a goto, a call of panic, a block that ends with one, or an
// if statement whose branches, those of them that a constant condition may
// leave, do.
func (f *instanceFinder) mayTerminate(stmt ast.Stmt) bool {
	switch s := stmt.(type) {
	case *ast.ReturnStmt:
		return true
	case *ast.BranchStmt:
		return s.Tok == token.GOTO
	case *ast.ExprStmt:
		call, ok := ast.Unparen(s.X).(*ast.CallExpr)
		if !ok {
			return false
		}
		builtin, ok := f.info.Uses[calleeName(call)].(*types.Builtin)
		return ok && builtin.Name() == "panic"
	case *ast.BlockStmt:
		for i := len(s.List) - 1; i >= 0; i-- {
			if _, empty := s.List[i].(*ast.EmptyStmt); !empty {
				return f.mayTerminate(s.List[i])
			}
		}
	case *ast.LabeledStmt:
		return f.mayTerminate(s.Stmt)
	case *ast.IfStmt:
		then := f.mayTerminate(s.Body)
		other := s.Else != nil && f.mayTerminate(s.Else)
		if f.mayBeStatic(s.Cond) {
			return then || other
		}
		return then && other
	}
	return false
}

// mayBeStatic reports whether the compiler may find a condition always true or
// always false: when it may be constant, or is a negation, a conjunction or a
// disjunction of conditions that may be.
func (f *instanceFinder) mayBeStatic(cond ast.Expr) bool {
	if f.mayBeConstant(cond) {
		return true
	}
	switch e := cond.(type) {
	case *ast.ParenExpr:
		return f.mayBeStatic(e.X)
	case *ast.UnaryExpr:
		return e.Op == token.NOT && f.mayBeStatic(e.X)
	case *ast.BinaryExpr:
		return (e.Op == token.LAND || e.Op == token.LOR) && (f.mayBeStatic(e.X) || f.mayBeStatic(e.Y))
	}
	return false
}

// mayBeConstant reports whether an expression may be constant: whether the
// rules of constant expressions allow it, given the objects its names denote.
func (f *instanceFinder) mayBeConstant(expr ast.Expr) bool {
	switch e := expr.(type) {
	case *ast.BasicLit:
		return true
	case *ast.Ident:
		_, ok := f.info.Uses[e].(*types.Const)
		return ok
	case *ast.SelectorExpr:
		_, ok := f.info.Uses[e.Sel].(*types.Const)
		return ok
	case *ast.ParenExpr:
		return f.mayBeConstant(e.X)
	case *ast.UnaryExpr:
		return e.Op != token.ARROW && f.mayBeConstant(e.X)
	case *ast.BinaryExpr:
		return f.mayBeConstant(e.X) && f.mayBeConstant(e.Y)
	case *ast.CallExpr:
		switch callee := f.info.Uses[calleeName(e)].(type) {
		case *types.TypeName:
			// A conversion.
			return len(e.Args) == 1 && f.mayBeConstant(e.Args[0])
		case *types.Builtin:
			switch callee.Name() {
			case "Sizeof", "Alignof", "Offsetof":
				return true
			case "len", "cap":
				// Constant for an array, or a pointer to one, without receives or
				// calls that are not constant.
				return len(e.Args) == 1 && !f.hasCallOrReceive(e.Args[0])
			case "min", "max", "real", "imag", "complex":
				for _, arg := range e.Args {
					if !f.mayBeConstant(arg) {
						return false
					}
				}
				return true
			}
		}
	}
	return false
}

func (f *instanceFinder) hasCallOrReceive(expr ast.Expr) bool {
	found := false
	ast.Inspect(expr, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.CallExpr:
			if !f.mayBeConstant(n) {
				found = true
			}
		case *ast.UnaryExpr:
			if n.Op == token.ARROW {
				found = true
			}
		case *ast.FuncLit:
			return false
		}
		return !found
	})
	return found
}

// calleeName returns the name that a call calls, if the callee is a name or a
// qualified name.
func calleeName(call *ast.CallExpr) *ast.Ident {
	switch fun := ast.Unparen(call.Fun).(type) {
	case *ast.Ident:
		return fun
	case *ast.SelectorExpr:
		return fun.Sel
	}
	return nil
}

func (f *instanceFinder) objectReach(obj types.Object, keys map[string]bool) {
	switch obj := obj.(type) {
	case *types.Func:
		sig := obj.Signature()
		if recv := sig.Recv(); recv != nil {
			// For a method of an instance, the receiver is the instance.
			f.visit(recv.Type(), keys)
		}
		if sig.TypeParams().Len() == 0 {
			f.visit(sig, keys)
		}
	case *types.Var, *types.Const:
		f.visit(obj.Type(), keys)
	case *types.TypeName:
		if named, ok := obj.Type().(*types.Named); ok && named.TypeParams().Len() > 0 && named.TypeArgs().Len() == 0 {
			// A generic type: its instances are in Instances.
			return
		}
		f.visit(obj.Type(), keys)
	}
}

// instanceKey identifies an instance of a generic function or type.
func instanceKey(obj types.Object, inst types.Instance) string {
	if _, ok := obj.(*types.TypeName); ok {
		return types.TypeString(inst.Type, nil)
	}
	var b strings.Builder
	b.WriteString("func ")
	if obj.Pkg() != nil {
		b.WriteString(obj.Pkg().Path())
		b.WriteByte('.')
	}
	b.WriteString(obj.Name())
	b.WriteByte('[')
	for i := range inst.TypeArgs.Len() {
		if i > 0 {
			b.WriteString(", ")
		}
		b.WriteString(types.TypeString(inst.TypeArgs.At(i), nil))
	}
	b.WriteByte(']')
	return b.String()
}

// visit adds to into the instances that t reaches, or for a type of the
// component being walked, leaves them to the component's first type.
func (f *instanceFinder) visit(t types.Type, into map[string]bool) {
	if t == nil {
		return
	}
	if keys, ok := f.done[t]; ok {
		for key := range keys {
			into[key] = true
		}
		return
	}
	var parent *reachState
	if len(f.path) > 0 {
		parent = f.path[len(f.path)-1]
	}
	if s, ok := f.walking[t]; ok {
		// Between walks, nothing is being walked, so t has a parent.
		parent.lowest = min(parent.lowest, s.index)
		return
	}
	s := &reachState{index: f.next, lowest: f.next, keys: map[string]bool{}}
	f.next++
	f.walking[t] = s
	f.stack = append(f.stack, t)
	f.path = append(f.path, s)
	f.walk(t, s.keys)
	f.path = f.path[:len(f.path)-1]
	if s.lowest < s.index {
		// t's component is still being walked: its first type collects t's keys.
		parent.lowest = min(parent.lowest, s.lowest)
		return
	}
	first := len(f.stack) - 1
	for f.stack[first] != t {
		first--
	}
	union := s.keys
	for _, u := range f.stack[first:] {
		for key := range f.walking[u].keys {
			union[key] = true
		}
	}
	for _, u := range f.stack[first:] {
		f.done[u] = union
		delete(f.walking, u)
	}
	f.stack = f.stack[:first]
	for key := range union {
		into[key] = true
	}
}

func (f *instanceFinder) walk(t types.Type, keys map[string]bool) {
	switch t := t.(type) {
	case *types.Named:
		if args := t.TypeArgs(); args.Len() > 0 {
			if f.relevant(t.Origin().Obj().Pkg()) {
				keys[types.TypeString(t, nil)] = true
			}
			for i := range args.Len() {
				f.visit(args.At(i), keys)
			}
			return
		}
		if t.TypeParams().Len() > 0 || !f.relevant(t.Obj().Pkg()) {
			return
		}
		f.visit(t.Underlying(), keys)
		for i := range t.NumMethods() {
			f.visit(t.Method(i).Type(), keys)
		}
	case *types.Alias:
		f.visit(types.Unalias(t), keys)
	case *types.Pointer:
		f.visit(t.Elem(), keys)
	case *types.Slice:
		f.visit(t.Elem(), keys)
	case *types.Array:
		f.visit(t.Elem(), keys)
	case *types.Chan:
		f.visit(t.Elem(), keys)
	case *types.Map:
		f.visit(t.Key(), keys)
		f.visit(t.Elem(), keys)
	case *types.Signature:
		f.visit(t.Params(), keys)
		f.visit(t.Results(), keys)
	case *types.Tuple:
		for i := range t.Len() {
			f.visit(t.At(i).Type(), keys)
		}
	case *types.Struct:
		for i := range t.NumFields() {
			f.visit(t.Field(i).Type(), keys)
		}
	case *types.Interface:
		for i := range t.NumEmbeddeds() {
			f.visit(t.EmbeddedType(i), keys)
		}
		for i := range t.NumExplicitMethods() {
			f.visit(t.ExplicitMethod(i).Type(), keys)
		}
	case *types.Union:
		for i := range t.Len() {
			f.visit(t.Term(i).Type(), keys)
		}
	}
}
