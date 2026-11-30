package linecov

import (
	"bytes"
	"context"
	"fmt"
	"go/ast"
	"go/importer"
	"go/parser"
	"go/token"
	"go/types"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
)

// strippedTestFiles are copies of the test files of a compilation in which the
// function bodies that cannot change the line table of the other files are
// replaced with a call to panic.
//
// The line table only counts lines of files that are not test files. The code
// of a test function is at lines of its test file, as inlining is off, except
// for the generic functions and methods it instantiates: the compilation
// generates their code, at the lines of the files that declare them. The
// compiler also generates the methods of every instance of a generic type that
// it reads, and it reads a type with its underlying type and the signatures of
// its methods, so a body instantiates the methods of every instance that the
// types it refers to reach that way, in any package. A body that reaches no
// instance compiles to code at lines of its own file only.
type strippedTestFiles struct {
	// Copies maps the test files that have a copy to their copy.
	Copies map[string]string
	// Bodies is the number of function bodies in the test files.
	Bodies int
	// Kept are the functions whose bodies stay, as "<file>:<line> <name>".
	Kept []string
}

// stripTestBodies writes to dir copies of the test files of a compile command
// line, without the tool and with its flags as lineTableArgs writes them. A
// function body stays when it refers to a generic function or type, a method
// of an instance of a generic type, or to anything whose type reaches an
// instance of a generic type, of the package being compiled or of any package
// outside the standard library. Imports that only removed bodies refer to
// become blank imports. Line numbers do not change. It returns no copies when
// the compilation has no test file or no body to remove.
func stripTestBodies(ctx context.Context, args []string, pkgPath string, modulePath string, dir string) (strippedTestFiles, error) {
	c, err := checkCompile(ctx, args, pkgPath)
	if err != nil || c == nil {
		return strippedTestFiles{}, err
	}
	fset, files, astFiles, sources, info, pkg, cfg := c.fset, c.files, c.astFiles, c.sources, c.info, c.pkg, c.cfg

	finder := &genericFinder{
		pkg:      pkg,
		relevant: relevantPackage(pkg, modulePath),
		info:     info,
		done:     map[types.Type]bool{},
		walking:  map[types.Type]*walkState{},
	}
	result := strippedTestFiles{Copies: map[string]string{}}
	for i, f := range astFiles {
		if !isTestFile(files[i]) {
			continue
		}
		stripped := map[*ast.FuncDecl]bool{}
		for _, decl := range f.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil {
				continue
			}
			result.Bodies++
			if fn.Type.TypeParams != nil || hasTypeParams(fn.Recv) || finder.nodeMentions(fn.Body) {
				result.Kept = append(result.Kept, fmt.Sprintf("%s:%d %s", filepath.Base(files[i]), fset.Position(fn.Pos()).Line, fn.Name.Name))
				continue
			}
			stripped[fn] = true
		}
		if len(stripped) == 0 {
			continue
		}
		src := stripFile(fset.File(f.Pos()), sources[i], f, stripped, info, pkg, cfg.ImportMap)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return strippedTestFiles{}, err
		}
		copyPath := filepath.Join(dir, fmt.Sprintf("%d_%s", i, filepath.Base(files[i])))
		if err := os.WriteFile(copyPath, src, 0o644); err != nil {
			return strippedTestFiles{}, err
		}
		result.Copies[files[i]] = copyPath
	}
	return result, nil
}

// checkedCompile is the type-checked source of a compilation.
type checkedCompile struct {
	fset     *token.FileSet
	files    []string
	astFiles []*ast.File
	sources  [][]byte
	info     *types.Info
	pkg      *types.Package
	cfg      importConfig
}

// checkCompile parses and type-checks the files of a compile command line,
// without the tool. It returns nil for a compilation of the standard library
// or one without test files.
func checkCompile(ctx context.Context, args []string, pkgPath string) (*checkedCompile, error) {
	var (
		importCfgPath string
		lang          string
	)
	files := commandFiles(args)
	for _, arg := range args {
		if arg == "--" {
			break
		}
		name, value, _ := strings.Cut(arg, "=")
		switch name {
		case "-importcfg":
			importCfgPath = value
		case "-lang":
			lang = value
		case "-std":
			return nil, nil
		}
	}
	if !slices.ContainsFunc(files, isTestFile) {
		return nil, nil
	}

	fset := token.NewFileSet()
	astFiles := make([]*ast.File, len(files))
	sources := make([][]byte, len(files))
	for i, file := range files {
		src, err := os.ReadFile(file)
		if err != nil {
			return nil, err
		}
		f, err := parser.ParseFile(fset, file, src, parser.SkipObjectResolution)
		if err != nil {
			return nil, err
		}
		astFiles[i], sources[i] = f, src
	}

	var cfg importConfig
	if importCfgPath != "" {
		var err error
		if cfg, err = parseImportConfig(importCfgPath); err != nil {
			return nil, err
		}
	}
	info := &types.Info{
		Uses:      map[*ast.Ident]types.Object{},
		Instances: map[*ast.Ident]types.Instance{},
		Implicits: map[ast.Node]types.Object{},
	}
	var typeErr error
	conf := types.Config{
		GoVersion: lang,
		Importer:  importer.ForCompiler(fset, "gc", cfg.Lookup),
		Sizes:     types.SizesFor("gc", goarch()),
		Error: func(err error) {
			if typeErr == nil {
				typeErr = err
			}
		},
	}
	pkg, _ := conf.Check(pkgPath, fset, astFiles, info)
	if typeErr != nil {
		return nil, fmt.Errorf("type-checking: %w", typeErr)
	}
	return &checkedCompile{fset: fset, files: files, astFiles: astFiles, sources: sources, info: info, pkg: pkg, cfg: cfg}, nil
}

func isTestFile(name string) bool {
	return strings.HasSuffix(name, "_test.go")
}

func goarch() string {
	if arch := os.Getenv("GOARCH"); arch != "" {
		return arch
	}
	return runtime.GOARCH
}

// relevantPackage returns whether code of a package can be at lines that the
// line table counts: pkg itself, and packages outside the standard library,
// whose first path element has a dot, or of the main module.
func relevantPackage(pkg *types.Package, modulePath string) func(*types.Package) bool {
	return func(p *types.Package) bool {
		if p == nil {
			return false
		}
		if p == pkg {
			return true
		}
		path := p.Path()
		if modulePath != "" && (path == modulePath || strings.HasPrefix(path, modulePath+"/")) {
			return true
		}
		first, _, _ := strings.Cut(path, "/")
		return strings.Contains(first, ".")
	}
}

// hasTypeParams returns whether a method receiver is a generic type.
func hasTypeParams(recv *ast.FieldList) bool {
	if recv == nil {
		return false
	}
	for _, field := range recv.List {
		t := field.Type
		for {
			switch e := t.(type) {
			case *ast.StarExpr:
				t = e.X
				continue
			case *ast.ParenExpr:
				t = e.X
				continue
			case *ast.IndexExpr, *ast.IndexListExpr:
				return true
			}
			break
		}
	}
	return false
}

// genericFinder finds references to generic code: generic functions and types
// of relevant packages, their instances and methods, and the types that reach
// them.
//
// Types refer to each other in cycles, so mentions walks them with Tarjan's
// algorithm for strongly connected components: a type's answer is known once
// its whole component is walked, and every type of a component has the same
// answer.
type genericFinder struct {
	pkg      *types.Package
	relevant func(*types.Package) bool
	info     *types.Info

	// done holds the types whose answer is known.
	done map[types.Type]bool
	// walking holds the types of components still being walked, in the order
	// stack has them.
	walking map[types.Type]*walkState
	stack   []types.Type
	// path holds the types whose walk is in progress, outermost first.
	path []*walkState
	next int
}

type walkState struct {
	// index orders the types by the start of their walk; lowest is the lowest
	// index of a type still being walked that the type reaches.
	index, lowest int
}

// nodeMentions returns whether a syntax tree refers to generic code.
func (g *genericFinder) nodeMentions(node ast.Node) bool {
	found := false
	ast.Inspect(node, func(n ast.Node) bool {
		if found {
			return false
		}
		id, ok := n.(*ast.Ident)
		if !ok {
			return true
		}
		if inst, ok := g.info.Instances[id]; ok {
			if obj := g.info.Uses[id]; obj != nil && g.relevant(obj.Pkg()) {
				found = true
				return false
			}
			for i := range inst.TypeArgs.Len() {
				if g.mentions(inst.TypeArgs.At(i)) {
					found = true
					return false
				}
			}
		}
		if obj := g.info.Uses[id]; obj != nil && g.objectMentions(obj) {
			found = true
		}
		return false
	})
	return found
}

func (g *genericFinder) objectMentions(obj types.Object) bool {
	switch obj := obj.(type) {
	case *types.Func:
		if origin := obj.Origin(); origin != obj && g.relevant(origin.Pkg()) {
			// A method of an instance of a generic type.
			return true
		}
		sig := obj.Signature()
		if sig.TypeParams().Len() > 0 && g.relevant(obj.Pkg()) {
			return true
		}
		if recv := sig.Recv(); recv != nil && g.mentions(recv.Type()) {
			return true
		}
		return g.mentions(sig)
	case *types.Var, *types.Const, *types.TypeName:
		return g.mentions(obj.Type())
	}
	return false
}

// mentions returns whether a type reaches an instance of a generic type of a
// relevant package, or one of its generic types, through the types it is made
// of, and for named types, through their underlying types and the signatures of
// their methods.
func (g *genericFinder) mentions(t types.Type) bool {
	if t == nil {
		return false
	}
	if result, ok := g.done[t]; ok {
		return result
	}
	var parent *walkState
	if len(g.path) > 0 {
		parent = g.path[len(g.path)-1]
	}
	if s, ok := g.walking[t]; ok {
		// t is in the component being walked; its answer comes with the
		// component's. Between walks, nothing is being walked, so t has a
		// parent.
		parent.lowest = min(parent.lowest, s.index)
		return false
	}
	s := &walkState{index: g.next, lowest: g.next}
	g.next++
	g.walking[t] = s
	g.stack = append(g.stack, t)
	g.path = append(g.path, s)
	result := g.walk(t)
	g.path = g.path[:len(g.path)-1]
	switch {
	case result:
		// Every type on the stack reaches t: each reaches a type of the path or
		// t itself, and the types of the path are the ones whose walk led to t.
		for _, u := range g.stack {
			g.done[u] = true
			delete(g.walking, u)
		}
		g.stack = g.stack[:0]
	case s.lowest == s.index:
		// t's component is complete, and none of its types reaches generic code.
		for {
			u := g.stack[len(g.stack)-1]
			g.stack = g.stack[:len(g.stack)-1]
			g.done[u] = false
			delete(g.walking, u)
			if u == t {
				break
			}
		}
	default:
		// t reaches a type whose walk is in progress, so t is not the first
		// walked type of its component, and has a parent.
		parent.lowest = min(parent.lowest, s.lowest)
	}
	return result
}

func (g *genericFinder) walk(t types.Type) bool {
	switch t := t.(type) {
	case *types.Named:
		if args := t.TypeArgs(); args.Len() > 0 {
			if g.relevant(t.Origin().Obj().Pkg()) {
				return true
			}
			for i := range args.Len() {
				if g.mentions(args.At(i)) {
					return true
				}
			}
			return false
		}
		if t.TypeParams().Len() > 0 {
			return g.relevant(t.Obj().Pkg())
		}
		if !g.relevant(t.Obj().Pkg()) {
			// A type of the standard library, or a predeclared type: they reach
			// only generic code of the standard library.
			return false
		}
		// The compiler reads a named type with its underlying type and its
		// methods, wherever it is declared.
		if g.mentions(t.Underlying()) {
			return true
		}
		for i := range t.NumMethods() {
			if g.mentions(t.Method(i).Type()) {
				return true
			}
		}
		return false
	case *types.Alias:
		return g.mentions(types.Unalias(t))
	case *types.Pointer:
		return g.mentions(t.Elem())
	case *types.Slice:
		return g.mentions(t.Elem())
	case *types.Array:
		return g.mentions(t.Elem())
	case *types.Chan:
		return g.mentions(t.Elem())
	case *types.Map:
		return g.mentions(t.Key()) || g.mentions(t.Elem())
	case *types.Signature:
		return g.mentions(t.Params()) || g.mentions(t.Results())
	case *types.Tuple:
		for i := range t.Len() {
			if g.mentions(t.At(i).Type()) {
				return true
			}
		}
		return false
	case *types.Struct:
		for i := range t.NumFields() {
			if g.mentions(t.Field(i).Type()) {
				return true
			}
		}
		return false
	case *types.Interface:
		for i := range t.NumEmbeddeds() {
			if g.mentions(t.EmbeddedType(i)) {
				return true
			}
		}
		for i := range t.NumExplicitMethods() {
			if g.mentions(t.ExplicitMethod(i).Type()) {
				return true
			}
		}
		return false
	case *types.Union:
		for i := range t.Len() {
			if g.mentions(t.Term(i).Type()) {
				return true
			}
		}
		return false
	}
	return false
}

// stripFile returns the source of a test file with the bodies of the stripped
// functions replaced, and the imports that only they use made blank.
func stripFile(tf *token.File, src []byte, f *ast.File, stripped map[*ast.FuncDecl]bool, info *types.Info, pkg *types.Package, importMap map[string]string) []byte {
	type edit struct {
		start, end int
		text       string
	}
	var edits []edit
	for fn := range stripped {
		start, end := tf.Offset(fn.Body.Lbrace), tf.Offset(fn.Body.Rbrace)+1
		newlines := bytes.Count(src[start:end], []byte{'\n'})
		edits = append(edits, edit{start, end, "{ panic(0)" + strings.Repeat("\n", newlines) + "}"})
	}

	// The imports the rest of the file refers to: by name, and for dot imports,
	// by the packages of the package-level objects of other packages it refers
	// to without a qualifier.
	usedNames := map[string]bool{}
	usedPackages := map[string]bool{}
	var visit func(n ast.Node) bool
	visit = func(n ast.Node) bool {
		switch n := n.(type) {
		case *ast.FuncDecl:
			if stripped[n] {
				// The signature stays.
				if n.Recv != nil {
					ast.Inspect(n.Recv, visit)
				}
				ast.Inspect(n.Type, visit)
				return false
			}
		case *ast.SelectorExpr:
			if x, ok := n.X.(*ast.Ident); ok {
				if name, ok := info.Uses[x].(*types.PkgName); ok {
					usedNames[name.Name()] = true
					return false
				}
			}
		case *ast.Ident:
			if obj := info.Uses[n]; obj != nil && obj.Pkg() != nil && obj.Pkg() != pkg && obj.Parent() == obj.Pkg().Scope() {
				usedPackages[obj.Pkg().Path()] = true
			}
		}
		return true
	}
	for _, decl := range f.Decls {
		if gen, ok := decl.(*ast.GenDecl); ok && gen.Tok == token.IMPORT {
			continue
		}
		ast.Inspect(decl, visit)
	}
	for _, spec := range f.Imports {
		path, err := strconv.Unquote(spec.Path.Value)
		if err != nil {
			continue
		}
		switch {
		case spec.Name == nil:
			name, ok := info.Implicits[spec].(*types.PkgName)
			if !ok || usedNames[name.Name()] {
				continue
			}
			at := tf.Offset(spec.Path.Pos())
			edits = append(edits, edit{at, at, "_ "})
		case spec.Name.Name == "_":
			continue
		case spec.Name.Name == ".":
			if mapped, ok := importMap[path]; ok {
				path = mapped
			}
			if usedPackages[path] {
				continue
			}
			edits = append(edits, edit{tf.Offset(spec.Name.Pos()), tf.Offset(spec.Name.End()), "_"})
		default:
			if usedNames[spec.Name.Name] {
				continue
			}
			edits = append(edits, edit{tf.Offset(spec.Name.Pos()), tf.Offset(spec.Name.End()), "_"})
		}
	}

	slices.SortFunc(edits, func(a, b edit) int { return a.start - b.start })
	var out bytes.Buffer
	out.Grow(len(src))
	last := 0
	for _, e := range edits {
		out.Write(src[last:e.start])
		out.WriteString(e.text)
		last = e.end
	}
	out.Write(src[last:])
	return out.Bytes()
}
