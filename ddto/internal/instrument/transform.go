// The hook advice follows dd-trace-go main@870449702d0a0cea26a6223eefe2f0a198069d79, Apache-2.0.
package instrument

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"sort"
	"strconv"
	"strings"
)

type edit struct {
	start, end int
	text       string
}

// TestingSources contains rewritten files and optional hooks discovered in the
// same AST pass. Callers must use the matching hooks when building the overlay.
type TestingSources struct {
	Files        map[string][]byte
	ParallelStop bool
	// Timeout reports that testing's -timeout alarm calls TimeoutHook's
	// function before it panics.
	Timeout bool
	// ParallelWait reports that T.Parallel calls the line coverage hook
	// before the test waits, and the function that it returns once the wait
	// ends: see MiniHooks.
	ParallelWait bool
	// TestBody reports that tRunner and T.Run call the test body hooks: see
	// TestingOptions.TestBody.
	TestBody bool
}

// Transform validates every required hook before returning rewritten sources.
// Logical filenames are retained in line directives for diagnostics and stacks.
func Transform(files map[string][]byte) (TestingSources, error) {
	return transform(files, false, false, false, false)
}

// TransformWithFuzz adds the F.Fuzz hook supported by both selected runtimes.
func TransformWithFuzz(files map[string][]byte) (TestingSources, error) {
	return transform(files, true, false, false, false)
}

// TransformWithTimeout also edits testing's -timeout alarm for TimeoutHook,
// when the alarm has the expected shape: see TestingSources.Timeout.
func TransformWithTimeout(files map[string][]byte) (TestingSources, error) {
	return transform(files, true, true, false, false)
}

// TestingOptions selects the optional edits of TransformWithOptions.
type TestingOptions struct {
	// Timeout edits testing's -timeout alarm, as TransformWithTimeout does.
	Timeout bool
	// ParallelWait edits T.Parallel for line coverage: see
	// TestingSources.ParallelWait.
	ParallelWait bool
	// TestBody makes tRunner call the body of an instrumented test from its
	// own frame, as it calls a test that is not instrumented, so that the
	// test's stack is the one that go test gives it: T.Run instruments
	// subtests for it. It applies when tRunner has the expected shape: see
	// TestingSources.TestBody and tRunnerBodyEdit.
	TestBody bool
}

// TransformWithOptions adds the F.Fuzz hook, as TransformWithFuzz does, and
// the edits that opts selects.
func TransformWithOptions(files map[string][]byte, opts TestingOptions) (TestingSources, error) {
	return transform(files, true, opts.Timeout, opts.ParallelWait, opts.TestBody)
}

type parsedFile struct {
	fs   *token.FileSet
	file *ast.File
}

func transform(files map[string][]byte, fuzz, timeout, parallelWait, testBody bool) (TestingSources, error) {
	names := make([]string, 0, len(files))
	for name := range files {
		names = append(names, name)
	}
	sort.Strings(names)
	counts := map[string]int{}
	output := map[string][]byte{}
	parallelStop, alarmEdited := false, false
	parsed := map[string]parsedFile{}
	for _, name := range names {
		src := files[name]
		if bytes.Contains(src, []byte("__dd_civisibility_")) {
			return TestingSources{}, fmt.Errorf("%s: already instrumented", name)
		}
		fs := token.NewFileSet()
		// Edits use declaration offsets and the original source bytes. Comment
		// nodes are unused; scanner line directives still update the FileSet.
		file, err := parser.ParseFile(fs, name, src, parser.SkipObjectResolution)
		if err != nil {
			return TestingSources{}, err
		}
		parsed[name] = parsedFile{fs, file}
	}
	// T.Run's edit depends on whether tRunner's applies, so find it first.
	var bodyEdit *edit
	bodyFile := ""
	if testBody {
		for _, name := range names {
			for _, decl := range parsed[name].file.Decls {
				if fn, ok := decl.(*ast.FuncDecl); ok && fn.Recv == nil && fn.Name.Name == "tRunner" && fn.Body != nil {
					if bodyEdit != nil {
						return TestingSources{}, fmt.Errorf("ambiguous testing hook tRunner")
					}
					if e, ok := tRunnerBodyEdit(parsed[name].fs, name, files[name], fn); ok {
						bodyEdit, bodyFile = &e, name
					} else {
						bodyFile = name
					}
				}
			}
		}
		testBody = bodyEdit != nil
	}
	for _, name := range names {
		src := files[name]
		fs, file := parsed[name].fs, parsed[name].file
		parallelStop = parallelStop || declaresParallelStop(file)
		var edits []edit
		if testBody && name == bodyFile {
			edits = append(edits, *bodyEdit)
			counts["tRunner"]++
		}
		for _, decl := range file.Decls {
			fn, ok := decl.(*ast.FuncDecl)
			if !ok || fn.Body == nil || fn.Recv == nil {
				continue
			}
			receiver := ""
			if star, ok := fn.Recv.List[0].Type.(*ast.StarExpr); ok {
				if id, ok := star.X.(*ast.Ident); ok {
					receiver = id.Name
				}
			}
			key := receiver + "." + fn.Name.Name
			prefix := ""
			recv := ""
			if len(fn.Recv.List[0].Names) == 1 {
				recv = fn.Recv.List[0].Names[0].Name
			}
			arg := func(index int) (string, error) {
				var args []string
				for _, field := range fn.Type.Params.List {
					for _, id := range field.Names {
						args = append(args, id.Name)
					}
				}
				if index >= len(args) {
					return "", fmt.Errorf("%s: unsupported arguments of %s", name, key)
				}
				return args[index], nil
			}
			switch key {
			case "M.Run":
				if fn.Type.Results == nil || len(fn.Type.Results.List) != 1 {
					return TestingSources{}, fmt.Errorf("unsupported M.Run result")
				}
				result := fn.Type.Results.List[0]
				typ, ok := result.Type.(*ast.Ident)
				if !ok || typ.Name != "int" {
					return TestingSources{}, fmt.Errorf("unsupported M.Run result type")
				}
				resultName := "__dd_ci_result"
				if len(result.Names) == 1 {
					resultName = result.Names[0].Name
				} else {
					edits = append(edits, edit{fs.Position(fn.Type.Results.Pos()).Offset, fs.Position(fn.Type.Results.End()).Offset, "(" + resultName + " int)"})
				}
				// A TestMain that returns without os.Exit exits with
				// m.exitCode, which Go's generated main reads: it gets the
				// same status as M.Run's result.
				// Without a runtime, as in a binary that does not link Mini,
				// the hook returns no exit function and M.Run runs as native.
				prefix = fmt.Sprintf(`__dd_ci_proceed, __dd_ci_exit := __dd_civisibility_instrumentTestingMWithControl(%[1]s)
if __dd_ci_exit != nil {
if !__dd_ci_proceed { %[1]s.exitCode = __dd_ci_exit(1); return %[1]s.exitCode }
defer func() {
 if __dd_ci_panic := recover(); __dd_ci_panic != nil {
  _ = __dd_ci_exit(__dd_civisibility_instrumentTestingMAbnormalExitCode())
  panic(__dd_ci_panic)
 }
 %[2]s = __dd_ci_exit(%[2]s)
 %[1]s.exitCode = %[2]s
}()
}`, recv, resultName)
			case "T.Run":
				f, err := arg(1)
				if err != nil {
					return TestingSources{}, err
				}
				prefix = f + " = __dd_civisibility_instrumentTestingTFunc(" + f + ")"
				if testBody {
					// tRunner's hook takes the subtest's split; the deferred
					// release removes it when T.Run returns before tRunner
					// starts, as for a subtest that -run filters out.
					prefix = f + " = " + miniTestBodyHooks[0].Call + "(" + f + ")\ndefer " + miniTestBodyHooks[1].Call + "(" + f + ")"
				}
			case "F.Fuzz":
				if !fuzz {
					continue
				}
				f, err := arg(0)
				if err != nil {
					return TestingSources{}, err
				}
				prefix = f + " = __dd_civisibility_instrumentTestingFuzzFunc(" + f + ")"
			case "B.Run":
				n, err := arg(0)
				if err != nil {
					return TestingSources{}, err
				}
				f, err := arg(1)
				if err != nil {
					return TestingSources{}, err
				}
				prefix = fmt.Sprintf("%s, %s = __dd_civisibility_instrumentTestingBFunc(%s, %s, %s)", n, f, recv, n, f)
			case "common.Fail", "common.FailNow":
				prefix = fmt.Sprintf("__dd_civisibility_instrumentSetErrorInfo(%s, %q, %q, 0)", recv, fn.Name.Name, "failed test")
			case "common.SkipNow":
				prefix = "__dd_civisibility_instrumentSkipNow(" + recv + ")"
			case "T.Parallel":
				prefix = "if __dd_civisibility_instrumentTestingParallel(" + recv + ") { return }"
				if parallelWait {
					prefix += "\ndefer " + miniParallelWaitHook.Call + "(" + recv + ")()"
				}
			case "common.Error", "common.Fatal", "common.Skip", "common.Errorf", "common.Fatalf", "common.Skipf":
				callName := "Sprintln"
				if strings.HasSuffix(fn.Name.Name, "f") {
					callName = "Sprintf"
				}
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					sel, ok := call.Fun.(*ast.SelectorExpr)
					if !ok {
						return true
					}
					id, ok := sel.X.(*ast.Ident)
					if !ok || id.Name != "fmt" || sel.Sel.Name != callName {
						return true
					}
					start, end := fs.Position(call.Pos()).Offset, fs.Position(call.End()).Offset
					capture := fmt.Sprintf("__dd_civisibility_instrumentCaptureFormattedError(%s, %s, ", recv, strconv.Quote(fn.Name.Name))
					suffix := ", 0)"
					if strings.HasPrefix(fn.Name.Name, "Skip") {
						capture = fmt.Sprintf("__dd_civisibility_instrumentCaptureFormattedSkip(%s, %s, ", recv, strconv.Quote(fn.Name.Name))
						suffix = ")"
					}
					edits = append(edits, edit{start, end, capture + string(src[start:end]) + suffix})
					counts[key]++
					return false
				})
				continue
			case "M.startAlarm":
				// The alarm panics once; wrapping that panic's argument keeps
				// the line, which the timeout's stack shows.
				if !timeout {
					continue
				}
				var alarm []edit
				ast.Inspect(fn.Body, func(n ast.Node) bool {
					call, ok := n.(*ast.CallExpr)
					if !ok {
						return true
					}
					if id, ok := call.Fun.(*ast.Ident); ok && id.Name == "panic" && len(call.Args) == 1 {
						start, end := fs.Position(call.Args[0].Pos()).Offset, fs.Position(call.Args[0].End()).Offset
						alarm = append(alarm, edit{start, end, "__dd_civisibility_instrumentTestTimeout(" + string(src[start:end]) + ")"})
					}
					return true
				})
				if len(alarm) == 1 && !alarmEdited {
					edits = append(edits, alarm[0])
					alarmEdited = true
				}
				continue
			default:
				continue
			}
			if recv == "" {
				return TestingSources{}, fmt.Errorf("%s: unsupported receiver of %s", name, key)
			}
			counts[key]++
			pos := fs.Position(fn.Body.Lbrace + 1)
			text := "\n" + prefix + "\n//line " + name + ":" + strconv.Itoa(pos.Line) + ":" + strconv.Itoa(pos.Column) + "\n"
			edits = append(edits, edit{pos.Offset, pos.Offset, text})
		}
		if len(edits) == 0 {
			continue
		}
		sort.Slice(edits, func(i, j int) bool { return edits[i].start < edits[j].start })
		var buf bytes.Buffer
		header := "//line " + name + ":1\n"
		size := len(src) + len(header)
		for _, e := range edits {
			size += len(e.text) - (e.end - e.start)
		}
		buf.Grow(size)
		buf.WriteString(header)
		cursor := 0
		for _, e := range edits {
			if e.start < cursor {
				return TestingSources{}, fmt.Errorf("%s: overlapping edits", name)
			}
			buf.Write(src[cursor:e.start])
			buf.WriteString(e.text)
			cursor = e.end
		}
		buf.Write(src[cursor:])
		output[name] = buf.Bytes()
	}
	required := []string{"M.Run", "T.Run", "B.Run", "common.Fail", "common.FailNow", "common.SkipNow", "T.Parallel", "common.Error", "common.Fatal", "common.Skip", "common.Errorf", "common.Fatalf", "common.Skipf"}
	if fuzz {
		required = append(required, "F.Fuzz")
	}
	if testBody {
		required = append(required, "tRunner")
	}
	for _, key := range required {
		if counts[key] == 0 {
			return TestingSources{}, fmt.Errorf("missing testing hook %s", key)
		}
		if counts[key] != 1 {
			return TestingSources{}, fmt.Errorf("ambiguous testing hook %s: %d matches", key, counts[key])
		}
	}
	return TestingSources{Files: output, ParallelStop: parallelStop, Timeout: alarmEdited, ParallelWait: parallelWait, TestBody: testBody}, nil
}

// tRunnerBodyEdit returns the edit that replaces tRunner's call of its test
// function, fn(t), when tRunner calls it once among its statements and then
// marks t finished, as Go 1.25 to 1.27 do; ok is false otherwise. For an
// instrumented test, the hook runs the test up to its body and returns the
// body and the function that finishes the test, and tRunner calls the body
// from its own frame, as it calls fn. Otherwise tRunner calls fn. Line
// directives keep both calls at the original call's line and column, which
// stacks and testing's helper search report. When the body panics or exits,
// the deferred function finishes the test; the value it returns is the panic
// that goes on, and when it stops the panic, tRunner's test is finished, as
// it is when fn returns.
func tRunnerBodyEdit(fs *token.FileSet, name string, src []byte, fn *ast.FuncDecl) (e edit, ok bool) {
	var params []string
	for _, field := range fn.Type.Params.List {
		for _, id := range field.Names {
			params = append(params, id.Name)
		}
	}
	if len(params) != 2 {
		return edit{}, false
	}
	t, f := params[0], params[1]
	text := func(n ast.Node) string {
		return string(src[fs.Position(n.Pos()).Offset:fs.Position(n.End()).Offset])
	}
	call := -1
	for i, stmt := range fn.Body.List {
		if _, isExpr := stmt.(*ast.ExprStmt); isExpr && text(stmt) == f+"("+t+")" {
			if call >= 0 {
				return edit{}, false
			}
			call = i
		}
	}
	finished := []string{t + ".mu.Lock()", t + ".finished = true", t + ".mu.Unlock()"}
	if call < 0 || len(fn.Body.List) != call+1+len(finished) {
		return edit{}, false
	}
	for i, want := range finished {
		if text(fn.Body.List[call+1+i]) != want {
			return edit{}, false
		}
	}
	stmt := fn.Body.List[call]
	start, end := fs.Position(stmt.Pos()), fs.Position(stmt.End())
	at := func(p token.Position) string { return name + ":" + strconv.Itoa(p.Line) + ":" + strconv.Itoa(p.Column) }
	replacement := fmt.Sprintf(`if __dd_body, __dd_finish := %[1]s(%[2]s, %[3]s); __dd_finish != nil { __dd_state := 0; defer func() { if __dd_state != 0 { return }; __dd_state = 2; __dd_r := recover(); if __dd_p := __dd_finish(__dd_r, false); __dd_p != nil { panic(__dd_p) }; if __dd_r != nil { %[4]s; %[5]s; %[6]s } }(); if __dd_body != nil {
//line %[7]s
__dd_body(%[2]s)
/*line %[8]s*/}; __dd_state = 1; if __dd_p := __dd_finish(nil, true); __dd_p != nil { panic(__dd_p) }; __dd_state = 2 } else {
//line %[7]s
%[3]s(%[2]s)
/*line %[8]s*/}`, miniTestBodyHooks[2].Call, t, f, finished[0], finished[1], finished[2], at(start), at(end))
	return edit{start.Offset, end.Offset, replacement}, true
}
