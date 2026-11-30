package instrument

import (
	"go/ast"
	"go/parser"
	"go/token"
	"strings"
	"testing"
)

// tRunnerCalls returns the positions, after line directives, of the calls in
// tRunner's body of the functions named in names, and of its statements that
// lock t.mu.
func tRunnerCalls(t *testing.T, sources map[string][]byte, names ...string) (calls map[string][]token.Position, locks []token.Position) {
	t.Helper()
	calls = map[string][]token.Position{}
	for name, src := range sources {
		fs := token.NewFileSet()
		file, err := parser.ParseFile(fs, name, src, parser.SkipObjectResolution)
		if err != nil {
			t.Fatal(err)
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Recv != nil || fn.Name.Name != "tRunner" {
				continue
			}
			ast.Inspect(fn.Body, func(n ast.Node) bool {
				call, ok := n.(*ast.CallExpr)
				if !ok {
					return true
				}
				if id, ok := call.Fun.(*ast.Ident); ok {
					for _, want := range names {
						if id.Name == want {
							calls[want] = append(calls[want], fs.Position(call.Pos()))
						}
					}
				}
				if sel, ok := call.Fun.(*ast.SelectorExpr); ok && sel.Sel.Name == "Lock" {
					if inner, ok := sel.X.(*ast.SelectorExpr); ok && inner.Sel.Name == "mu" {
						locks = append(locks, fs.Position(call.Pos()))
					}
				}
				return true
			})
		}
	}
	return calls, locks
}

// The edit keeps both of tRunner's calls of a test function, Mini's body and
// testing's own, at the line and column of the call it replaces, and the lines
// after it in place: stacks, and testing's search for the frame that a log or
// failure reports, see tRunner where go test shows it.
func TestTransformTestBodyKeepsTRunnerLines(t *testing.T) {
	sources := toolchainTesting(t)
	native, nativeLocks := tRunnerCalls(t, sources, "fn")
	if len(native["fn"]) != 1 {
		t.Fatalf("toolchain tRunner calls fn at %v", native["fn"])
	}
	edited, err := TransformWithOptions(sources, TestingOptions{TestBody: true})
	if err != nil {
		t.Fatal(err)
	}
	if !edited.TestBody {
		t.Fatal("tRunner was not edited")
	}
	calls, locks := tRunnerCalls(t, edited.Files, "fn", "__dd_body", miniTestBodyHooks[2].Call)
	same := func(a, b token.Position) bool {
		return a.Filename == b.Filename && a.Line == b.Line && a.Column == b.Column
	}
	want := native["fn"][0]
	for _, name := range []string{"fn", "__dd_body"} {
		if len(calls[name]) != 1 || !same(calls[name][0], want) {
			t.Fatalf("edited tRunner calls %s at %v, want %v", name, calls[name], want)
		}
	}
	if len(calls[miniTestBodyHooks[2].Call]) != 1 {
		t.Fatalf("edited tRunner calls the hook at %v", calls[miniTestBodyHooks[2].Call])
	}
	// The edit adds one lock, in its deferred function; the lines after the
	// call stay in place.
	if len(nativeLocks) == 0 || len(locks) != len(nativeLocks)+1 || !same(locks[len(locks)-1], nativeLocks[len(nativeLocks)-1]) {
		t.Fatalf("t.mu locks moved: native %v, edited %v", nativeLocks, locks)
	}
	runCalls := 0
	for _, src := range edited.Files {
		body := string(src)
		runCalls += strings.Count(body, miniTestBodyHooks[0].Call+"(")
		if strings.Count(body, miniTestBodyHooks[0].Call+"(") != strings.Count(body, "defer "+miniTestBodyHooks[1].Call+"(") {
			t.Fatal("T.Run instruments a subtest without releasing it")
		}
		if strings.Contains(body, "__dd_civisibility_instrumentTestingTFunc(") {
			t.Fatal("T.Run still calls the hook without the body")
		}
	}
	if runCalls != 1 {
		t.Fatalf("T.Run calls the subtest hook %d times", runCalls)
	}
	hooks := MiniHooks(edited.ParallelStop, edited.Timeout, edited.ParallelWait, edited.TestBody)
	for _, h := range miniTestBodyHooks {
		if !strings.Contains(hooks, "func "+h.Call+"(") {
			t.Fatalf("the hooks lack %s", h.Call)
		}
	}
}

// Without the option, or with a tRunner of another shape, testing keeps the
// hook without the body, and neither tRunner nor the hooks change.
func TestTransformTestBodyOnlyForTheKnownTRunner(t *testing.T) {
	sources := toolchainTesting(t)
	changed := map[string][]byte{}
	for name, src := range sources {
		changed[name] = src
		if i := strings.Index(string(src), "\n\tfn(t)\n"); i >= 0 {
			changed[name] = []byte(string(src[:i]) + "\n\tfn(t)\n\t_ = t\n" + string(src[i+len("\n\tfn(t)\n"):]))
		}
	}
	for _, c := range []struct {
		name    string
		sources map[string][]byte
		option  bool
	}{{"without the option", sources, false}, {"another tRunner", changed, true}} {
		edited, err := TransformWithOptions(c.sources, TestingOptions{TestBody: c.option})
		if err != nil {
			t.Fatalf("%s: %v", c.name, err)
		}
		if edited.TestBody {
			t.Fatalf("%s: tRunner was edited", c.name)
		}
		for _, src := range edited.Files {
			body := string(src)
			if strings.Contains(body, "__dd_body") || strings.Contains(body, miniTestBodyHooks[0].Call) || strings.Contains(body, miniTestBodyHooks[1].Call) {
				t.Fatalf("%s: testing calls the test body hooks", c.name)
			}
		}
		if hooks := MiniHooks(edited.ParallelStop, edited.Timeout, edited.ParallelWait, edited.TestBody); strings.Contains(hooks, miniTestBodyHooks[2].Call) {
			t.Fatalf("%s: the hooks declare the test body hooks", c.name)
		}
	}
}
