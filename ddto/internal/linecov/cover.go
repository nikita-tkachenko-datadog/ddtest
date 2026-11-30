package linecov

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// The files a compilation with -coveragecfg compiles are the output of
// cmd/cover, which `go test -cover` runs on the files of the package: copies
// of the files with statements added on their lines, and a file that declares
// the variables of the statements. The statements are a registration hook
// after the opening brace of each function body, made of stores into the
// function's counter array, and a counter update at the start of each block,
// after the colon of each case clause for instance:
//
//	func f(x int) int {goCover_0123456789ab__0[0] = 2 ; goCover_0123456789ab__0[1] = goCover_0123456789ab_P ; goCover_0123456789ab__0[2] = 0 ; goCover_0123456789ab__0[3] = 1;
//		switch x {
//		case 1:goCover_0123456789ab__0[4] = 1;
//
// The line table and the blocks are those of the files as cmd/cover reads
// them. The statements give code to lines that have none, such as the header
// of a function without a frame or a case line, and change the code the
// compiler generates around them; they would also start the blocks of case
// clauses on their case lines.

// coverAtomicPackage is the name under which cmd/cover imports sync/atomic in
// the atomic counter mode.
const coverAtomicPackage = "_cover_atomic_"

// readCoverConfig reads the -coveragecfg file that the go command passes to
// the compiler for the output of cmd/cover.
func readCoverConfig(path string) (coverFixupConfig, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return coverFixupConfig{}, err
	}
	var cfg coverFixupConfig
	if err := json.Unmarshal(data, &cfg); err != nil {
		return coverFixupConfig{}, fmt.Errorf("parsing %s: %w", path, err)
	}
	if cfg.CounterPrefix == "" {
		return coverFixupConfig{}, fmt.Errorf("no counter prefix in %s", path)
	}
	return cfg, nil
}

// IgnoreCoverStatements makes InstrumentFile leave the statements cmd/cover
// adds out of the blocks, for a compilation of its output. cfgPath is the
// -coveragecfg file of the compilation.
func (p *PackageInstrumenter) IgnoreCoverStatements(cfgPath string) error {
	cfg, err := readCoverConfig(cfgPath)
	if err != nil {
		return err
	}
	p.coverStatements = &coverStatements{prefix: cfg.CounterPrefix}
	return nil
}

// coverStatements recognizes the statements cmd/cover adds to a file, given
// the counter prefix of its -coveragecfg file. Its counter arrays are named
// <prefix>_<n>.
type coverStatements struct {
	prefix string
}

// isCounterArray reports whether name is the name of a counter array.
func (c *coverStatements) isCounterArray(name string) bool {
	n, ok := strings.CutPrefix(name, c.prefix+"_")
	if !ok || n == "" {
		return false
	}
	for _, r := range n {
		if r < '0' || r > '9' {
			return false
		}
	}
	return true
}

// isCounterElement reports whether x is an element of a counter array.
func (c *coverStatements) isCounterElement(x ast.Expr) bool {
	index, ok := x.(*ast.IndexExpr)
	if !ok {
		return false
	}
	array, ok := index.X.(*ast.Ident)
	return ok && c.isCounterArray(array.Name)
}

// is reports whether s is a statement that cmd/cover adds: a store into an
// element of a counter array, an increment of one, or, in the atomic mode, a
// call of AddUint32 or StoreUint32 on one.
func (c *coverStatements) is(s ast.Stmt) bool {
	switch s := s.(type) {
	case *ast.AssignStmt:
		return s.Tok == token.ASSIGN && len(s.Lhs) == 1 && len(s.Rhs) == 1 && c.isCounterElement(s.Lhs[0])
	case *ast.IncDecStmt:
		return s.Tok == token.INC && c.isCounterElement(s.X)
	case *ast.ExprStmt:
		call, ok := s.X.(*ast.CallExpr)
		if !ok || len(call.Args) != 2 {
			return false
		}
		fun, ok := call.Fun.(*ast.SelectorExpr)
		if !ok || (fun.Sel.Name != "AddUint32" && fun.Sel.Name != "StoreUint32") {
			return false
		}
		if pkg, ok := fun.X.(*ast.Ident); !ok || pkg.Name != coverAtomicPackage {
			return false
		}
		addr, ok := call.Args[0].(*ast.UnaryExpr)
		return ok && addr.Op == token.AND && c.isCounterElement(addr.X)
	}
	return false
}

// textRange is a range of byte offsets in the content of a file.
type textRange struct {
	start, end int
}

// remove removes the statements cmd/cover added from file, parsed from
// content, and returns the ranges of their text in content, each with the
// semicolon that ends it. A label that a counter update separates from its
// statement gets the statement back, and an else branch leaves the block
// cmd/cover puts it in, `else{ <counter>;{ ... }}`, whose braces stay in the
// text. In the atomic mode, remove also removes the declaration cmd/cover adds
// so that its import of sync/atomic is used, which has no code, without
// returning its text.
func (c *coverStatements) remove(fset *token.FileSet, file *ast.File, content []byte) []textRange {
	tokenFile := fset.File(file.Package)
	var removed []textRange
	add := func(s ast.Stmt) int {
		start, end := tokenFile.Offset(s.Pos()), tokenFile.Offset(s.End())
		next := end
		for next < len(content) && (content[next] == ' ' || content[next] == '\t') {
			next++
		}
		if next < len(content) && content[next] == ';' {
			end = next + 1
		}
		removed = append(removed, textRange{start: start, end: end})
		return end
	}
	list := func(stmts []ast.Stmt) []ast.Stmt {
		kept := make([]ast.Stmt, 0, len(stmts))
		for i := 0; i < len(stmts); i++ {
			s := stmts[i]
			if c.is(s) {
				add(s)
				continue
			}
			for label, ok := s.(*ast.LabeledStmt); ok && c.is(label.Stmt); label, ok = label.Stmt.(*ast.LabeledStmt) {
				end := add(label.Stmt)
				if i+1 < len(stmts) {
					i++
					label.Stmt = stmts[i]
				} else {
					label.Stmt = &ast.EmptyStmt{Semicolon: tokenFile.Pos(end), Implicit: true}
				}
			}
			kept = append(kept, s)
		}
		return kept
	}
	ast.Inspect(file, func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.IfStmt:
			if block, ok := n.Else.(*ast.BlockStmt); ok && len(block.List) > 0 && c.is(block.List[0]) {
				block.List = list(block.List)
				if len(block.List) == 1 {
					switch branch := block.List[0].(type) {
					case *ast.BlockStmt, *ast.IfStmt:
						n.Else = branch
					}
				}
			}
		case *ast.BlockStmt:
			n.List = list(n.List)
		case *ast.CaseClause:
			n.Body = list(n.Body)
		case *ast.CommClause:
			n.Body = list(n.Body)
		}
		return true
	})
	file.Decls = slices.DeleteFunc(file.Decls, isCoverAtomicReference)
	return removed
}

// isCoverAtomicReference reports whether decl is `var _ =
// _cover_atomic_.LoadUint32`, which cmd/cover adds at the end of a file in the
// atomic mode.
func isCoverAtomicReference(decl ast.Decl) bool {
	gen, ok := decl.(*ast.GenDecl)
	if !ok || gen.Tok != token.VAR || len(gen.Specs) != 1 {
		return false
	}
	spec := gen.Specs[0].(*ast.ValueSpec)
	if len(spec.Names) != 1 || spec.Names[0].Name != "_" || len(spec.Values) != 1 {
		return false
	}
	sel, ok := spec.Values[0].(*ast.SelectorExpr)
	if !ok || sel.Sel.Name != "LoadUint32" {
		return false
	}
	pkg, ok := sel.X.(*ast.Ident)
	return ok && pkg.Name == coverAtomicPackage
}

// blank returns a copy of content with the text of ranges replaced by
// spaces, so that the rest keeps its offsets and lines.
func blank(content []byte, ranges []textRange) []byte {
	out := bytes.Clone(content)
	for _, r := range ranges {
		for i := r.start; i < r.end; i++ {
			if out[i] != '\n' {
				out[i] = ' '
			}
		}
	}
	return out
}

// isCoverVariables reports whether content, a file that the go command
// compiles with -coveragecfg, is the file of the variables of cmd/cover: one
// that declares nothing but variables whose names start with the counter
// prefix, the meta-data variable among them.
func isCoverVariables(content []byte, cfg coverFixupConfig) bool {
	file, err := parser.ParseFile(token.NewFileSet(), "", content, parser.SkipObjectResolution)
	if err != nil {
		return false
	}
	declaresMeta := false
	for _, decl := range file.Decls {
		gen, ok := decl.(*ast.GenDecl)
		if !ok || gen.Tok != token.VAR {
			return false
		}
		for _, spec := range gen.Specs {
			for _, name := range spec.(*ast.ValueSpec).Names {
				if !strings.HasPrefix(name.Name, cfg.CounterPrefix) {
					return false
				}
				declaresMeta = declaresMeta || name.Name == cfg.MetaVar
			}
		}
	}
	return declaresMeta
}

// withoutCoverStatements returns the arguments of a line table compilation,
// compileArgs as lineTableArgs returns them, for the files as cmd/cover read
// them when the files are its output: without -coveragecfg, for which the
// compiler adds the registration of the coverage data to the package
// initialization; with copies of the files, written to dir, where the
// statements cmd/cover added are blank; and without the file of its variables
// once no file refers to them. It returns compileArgs as they are when they
// have no -coveragecfg, or when that fails.
func withoutCoverStatements(ctx context.Context, compileArgs []string, dir string) []string {
	flagStart, flagEnd, cfgPath := -1, -1, ""
	for i := 0; i < len(compileArgs); i++ {
		arg := compileArgs[i]
		if arg == "--" || !strings.HasPrefix(arg, "-") || arg == "-" {
			break
		}
		start := i
		name, value, hasValue := strings.Cut(arg, "=")
		name = "-" + strings.TrimLeft(name, "-")
		if !hasValue && compileValueFlags[name] && i+1 < len(compileArgs) {
			i++
			value = compileArgs[i]
		}
		if name == "-coveragecfg" {
			flagStart, flagEnd, cfgPath = start, i+1, value
		}
	}
	if flagStart < 0 {
		return compileArgs
	}
	args, err := removeCoverStatements(compileArgs, flagStart, flagEnd, cfgPath, dir)
	if err != nil {
		debugf("compiling the line table with the statements of cmd/cover: %v", err)
		return compileArgs
	}
	return args
}

// removeCoverStatements does the work of withoutCoverStatements; the
// -coveragecfg flag, which names cfgPath, spans compileArgs[flagStart:flagEnd].
func removeCoverStatements(compileArgs []string, flagStart int, flagEnd int, cfgPath string, dir string) ([]string, error) {
	cfg, err := readCoverConfig(cfgPath)
	if err != nil {
		return nil, err
	}
	statements := &coverStatements{prefix: cfg.CounterPrefix}
	prefix := []byte(cfg.CounterPrefix)
	replacements := map[int]string{}
	variables := -1
	referenced := false
	for n, i := range fileIndexes(compileArgs) {
		path := compileArgs[i]
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, err
		}
		if !bytes.Contains(content, prefix) {
			continue
		}
		if variables < 0 && isCoverVariables(content, cfg) {
			variables = i
			continue
		}
		fset := token.NewFileSet()
		file, err := parser.ParseFile(fset, path, content, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		ranges := statements.remove(fset, file, content)
		blanked := blank(content, ranges)
		// A statement of cmd/cover that remove does not know keeps its
		// variables needed.
		referenced = referenced || bytes.Contains(blanked, prefix)
		if len(ranges) == 0 {
			continue
		}
		copyPath := filepath.Join(dir, fmt.Sprintf("%d_%s", n, filepath.Base(path)))
		if err := writeFile(copyPath, blanked); err != nil {
			return nil, err
		}
		replacements[i] = copyPath
	}
	out := make([]string, 0, len(compileArgs))
	for i, arg := range compileArgs {
		switch {
		case i >= flagStart && i < flagEnd:
			continue
		case i == variables && !referenced:
			continue
		}
		if replacement, ok := replacements[i]; ok {
			arg = replacement
		}
		out = append(out, arg)
	}
	return out, nil
}
