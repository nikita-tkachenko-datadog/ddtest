package linecov

import (
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const hoistSource = `package p

var handler = func(x int) int {
	if x > 0 {
		return x
	}
	return -x
}

func outer(ch chan int, xs []int) (n int) {
	defer func() {
		n++
	}()
	go func() {
		for _, x := range xs {
			ch <- x
		}
	}()
	f := func() func() int {
		return func() int { return len(xs) }
	}
	n = f()()
	switch {
	case n > 3:
		n--
		fallthrough
	case n > 1:
		n--
	}
	select {
	case v := <-ch:
		n += v
	default:
	}
loop:
	if n < 0 {
		n++
		goto loop
	}
	return n
}

func empty() {}

func noProbesOfItsOwn() func() {
	return func() {
		_ = 1
	}
}
`

// instrumentHoisted writes source to dir/p.go, instruments it with or without
// hoisted row reads, and returns the instrumenter, the source path and the
// output.
func instrumentHoisted(t *testing.T, dir string, source string, hoist bool, atomicCounters bool) (*PackageInstrumenter, string, []byte) {
	t.Helper()
	path := filepath.Join(dir, "p.go")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
	p := NewPackageInstrumenter("example.com/p")
	p.AtomicCounters = atomicCounters
	p.HoistRowPointer = hoist
	out := filepath.Join(dir, fmt.Sprintf("out-%v", hoist), "p.go")
	changed, err := p.InstrumentFile(path, out)
	require.NoError(t, err)
	require.True(t, changed)
	content, err := os.ReadFile(out)
	require.NoError(t, err)
	return p, path, content
}

// TestHoistRowPointer checks that each function body with probes declares its
// row pointer first, that every probe stores through the row pointer of its own
// body, that the blocks do not change, and that the output type-checks from
// go1.17, the first language version that has the row pointer's conversion.
// Without the row pointer, the output and the declarations type-check at
// go1.15.
func TestHoistRowPointer(t *testing.T) {
	for lang, want := range map[string]bool{"": true, "go1.17": true, "go1.27": true, "go1.16": false, "go1.15": false} {
		assert.Equal(t, want, LanguageAllowsRowPointer(lang), "language %q", lang)
	}
	for counterType, atomicCounters := range map[string]bool{"byte": false, "uint32": true} {
		t.Run(counterType, func(t *testing.T) {
			for name, source := range map[string]string{"hoist": hoistSource, "lines": linesSource} {
				t.Run(name, func(t *testing.T) {
					dir := t.TempDir()
					plain, _, plainContent := instrumentHoisted(t, dir, source, false, atomicCounters)
					p, _, content := instrumentHoisted(t, dir, source, true, atomicCounters)
					if testing.Verbose() {
						t.Log(string(content))
					}
					assert.Equal(t, plain.encodeMeta(), p.encodeMeta(), "the blocks must not change")

					fset := token.NewFileSet()
					file, err := parser.ParseFile(fset, "p.go", content, 0)
					require.NoError(t, err, string(content))
					probes := 0
					var bodies func(n ast.Node)
					bodies = func(n ast.Node) {
						ast.Inspect(n, func(n ast.Node) bool {
							var body *ast.BlockStmt
							switch n := n.(type) {
							case *ast.FuncDecl:
								body = n.Body
							case *ast.FuncLit:
								body = n.Body
							default:
								return true
							}
							if body == nil {
								return false
							}
							own := ownProbes(body)
							declared := len(body.List) > 0 && declaresRowPointer(body.List[0])
							assert.Equal(t, own > 0, declared, "body at %s: %d probes of its own", fset.Position(body.Pos()), own)
							probes += own
							for _, s := range body.List[min(1, len(body.List)):] {
								assert.False(t, declaresRowPointer(s), "second row pointer in the body at %s", fset.Position(body.Pos()))
							}
							for _, s := range body.List {
								bodies(s)
							}
							return false
						})
					}
					bodies(file)
					assert.Equal(t, len(p.blocks), probes)
					assert.NotContains(t, string(content), ".DDCoverageRow()*"+rowSizeConst+"+", "a probe still reads the row")

					dir = t.TempDir()
					instrumented := filepath.Join(dir, "p.go")
					require.NoError(t, os.WriteFile(instrumented, content, 0o644))
					declarations := filepath.Join(dir, "decls.go")
					require.NoError(t, os.WriteFile(declarations, []byte("package p\n\nconst __ddcov_N = 64\n\nconst __ddcov_M = 1024*__ddcov_N - 1\n\nvar __ddcov_X [__ddcov_M + 1]"+counterType+"\n"), 0o644))
					assert.NoError(t, checkWithRuntimeStub(t, instrumented, declarations), string(content))
					assert.ErrorContains(t, checkWithRuntimeStubAt(t, "go1.16", instrumented, declarations), "requires go1.17")

					dir = t.TempDir()
					instrumented = filepath.Join(dir, "p.go")
					require.NoError(t, os.WriteFile(instrumented, plainContent, 0o644))
					declarations = filepath.Join(dir, "decls.go")
					require.NoError(t, plain.WriteDeclarations(declarations))
					generated, err := os.ReadFile(declarations)
					require.NoError(t, err)
					assert.NoError(t, checkWithRuntimeStubAt(t, "go1.15", instrumented, declarations), string(plainContent)+string(generated))
				})
			}
		})
	}
}

// declaresRowPointer reports whether s declares the row pointer.
func declaresRowPointer(s ast.Stmt) bool {
	as, ok := s.(*ast.AssignStmt)
	if !ok || as.Tok != token.DEFINE || len(as.Lhs) != 1 {
		return false
	}
	id, ok := as.Lhs[0].(*ast.Ident)
	return ok && id.Name == rowPointerVar
}

// ownProbes counts the probes of body outside its function literals: stores
// through the row pointer.
func ownProbes(body *ast.BlockStmt) int {
	n := 0
	ast.Inspect(body, func(node ast.Node) bool {
		switch node := node.(type) {
		case *ast.FuncLit:
			return false
		case *ast.IndexExpr:
			if id, ok := node.X.(*ast.Ident); ok && id.Name == rowPointerVar {
				n++
			}
		}
		return true
	})
	return n
}

// TestHoistRowPointerKeepsPositions checks that the identifiers of the source
// keep their positions with hoisted row reads, and that the code probes add
// maps to the generated file.
func TestHoistRowPointerKeepsPositions(t *testing.T) {
	_, path, content := instrumentHoisted(t, t.TempDir(), hoistSource, true, false)
	idents := func(file *ast.File, fset *token.FileSet) []string {
		var result []string
		ast.Inspect(file, func(n ast.Node) bool {
			if spec, ok := n.(*ast.ImportSpec); ok {
				// The import of the probes goes on the line of the package clause.
				return spec.Name == nil || !strings.HasPrefix(spec.Name.Name, "__ddcov_")
			}
			id, ok := n.(*ast.Ident)
			if !ok {
				return true
			}
			pos := fset.Position(id.Pos())
			if pos.Filename == path {
				assert.False(t, strings.HasPrefix(id.Name, "__ddcov_"), "%s at %s", id.Name, pos)
				result = append(result, id.Name+"@"+pos.String())
			} else {
				assert.Equal(t, generatedFile, filepath.Base(pos.Filename), "%s at %s", id.Name, pos)
			}
			return true
		})
		return result
	}
	fset := token.NewFileSet()
	original, err := parser.ParseFile(fset, path, hoistSource, 0)
	require.NoError(t, err)
	instrumented, err := parser.ParseFile(fset, path+".out", content, 0)
	require.NoError(t, err, string(content))
	assert.Equal(t, idents(original, fset), idents(instrumented, fset))
}
