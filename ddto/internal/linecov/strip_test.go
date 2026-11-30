package linecov

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// stripDependency is a package of generic code that the test files of
// stripPackage use in all the ways that make a compilation generate the code
// of generic functions.
const stripDependency = `package q

func Map[T, U any](xs []T, f func(T) U) []U {
	out := make([]U, 0, len(xs)) // map body
	for _, x := range xs {
		out = append(out, f(x))
	}
	return out
}

type List[T any] struct{ items []T }

func (l *List[T]) Push(x T) { l.items = append(l.items, x) } // push

func (l *List[T]) Len() int {
	return len(l.items) // len body
}

func (l *List[T]) String() string {
	return "list" // string body
}

func MakeIntList() *List[int] { return &List[int]{} }

type Plain struct{ N int }

func (p Plain) Double() int { return p.N * 2 }

// Holder is not generic, but holds an instance.
type Holder struct {
	l    *List[byte]
	next *Holder
}

// Source reaches the instance through the signature of its method.
type Source interface{ Holder() *Holder }

// Cycle refers to itself, and reaches no instance.
type Cycle struct {
	next *Cycle
	list []Cycle
}

func (c *Cycle) Self() *Cycle { return c }
`

const stripPackage = `package p

import "example.com/q"

var Plain = q.Plain{N: 1}
`

const stripTests = `package p

import (
	"fmt"
	"slices"
	str "strings"
	. "unicode"

	"example.com/q"
)

type wrapper struct{ l q.List[int8] }

func TestPlain() {
	fmt.Println(str.ToUpper("a"), IsUpper('A'), Plain.Double())
	if Plain.N > 0 {
		return
	}
}

func TestSort() {
	xs := []int{3, 1, 2}
	slices.Sort(xs)
}

func TestGenericCall() {
	_ = q.Map([]int{1}, func(x int) string { return "" })
}

func TestMethodOfInstance() {
	l := q.MakeIntList()
	_ = l.Len()
}

func TestConversion() {
	fmt.Println(q.MakeIntList())
}

func TestHelper() {
	helper(1.5)
}

func helper[T any](x T) {
	var l q.List[T]
	l.Push(x)
}

func TestLocalType() {
	var x any = wrapper{}
	_ = x
}

func TestInstanceTypeArgument() {
	_ = slices.Contains([]*q.List[uint]{}, nil)
}

func TestHolder() {
	var h *q.Holder
	_ = h
}

func TestSource() {
	f := func(s q.Source) {}
	_ = f
}

func TestCycle() {
	var c q.Cycle
	_ = c.Self()
}
`

func TestStripTestBodies(t *testing.T) {
	compiler := goCompiler(t)
	dir := t.TempDir()
	importCfg := compileDependency(t, compiler, dir, "example.com/q", stripDependency)

	src := filepath.Join(dir, "src")
	require.NoError(t, os.MkdirAll(src, 0o755))
	pkgFile := filepath.Join(src, "p.go")
	testFile := filepath.Join(src, "p_test.go")
	require.NoError(t, os.WriteFile(pkgFile, []byte(stripPackage), 0o644))
	require.NoError(t, os.WriteFile(testFile, []byte(stripTests), 0o644))

	args, _ := lineTableArgs([]string{"-o", filepath.Join(dir, "out", "_pkg_.a"), "-p", "example.com/p", "-lang=go1.24",
		"-importcfg", importCfg, "-pack", pkgFile, testFile}, filepath.Join(dir, "table"))
	stripped, err := stripTestBodies(context.Background(), args, "example.com/p", "", filepath.Join(dir, "stripped"))
	require.NoError(t, err)

	require.Contains(t, stripped.Copies, testFile)
	copyPath := stripped.Copies[testFile]
	assert.NotContains(t, stripped.Copies, pkgFile, "files that are not test files have no copy")
	assert.Equal(t, 12, stripped.Bodies)
	var kept []string
	for _, k := range stripped.Kept {
		kept = append(kept, k[strings.LastIndexByte(k, ' ')+1:])
	}
	assert.ElementsMatch(t, []string{"TestGenericCall", "TestMethodOfInstance", "TestConversion", "TestHelper", "helper", "TestLocalType",
		"TestInstanceTypeArgument", "TestHolder", "TestSource"}, kept)

	data, err := os.ReadFile(copyPath)
	require.NoError(t, err)
	copied := string(data)
	assert.Equal(t, strings.Count(stripTests, "\n"), strings.Count(copied, "\n"), "the lines do not move")
	assert.Contains(t, copied, "func TestPlain() { panic(0)\n\n\n\n\n}")
	assert.Contains(t, copied, "func TestSort() { panic(0)\n\n\n}")
	// Imports that only removed bodies use become blank imports.
	assert.Contains(t, copied, "\t_ \"strings\"\n")
	assert.Contains(t, copied, "\t_ \"unicode\"\n")
	assert.Contains(t, copied, "\t\"fmt\"\n", "TestConversion still uses fmt")
	assert.Contains(t, copied, "\t\"slices\"\n", "TestInstanceTypeArgument still uses slices")

	// The copy compiles.
	output, err := exec.Command(compiler, "-o", filepath.Join(dir, "check.a"), "-p", "example.com/p", "-importcfg", importCfg,
		"-pack", pkgFile, copyPath).CombinedOutput()
	require.NoError(t, err, "%s", output)

	t.Run("no test files", func(t *testing.T) {
		args, _ := lineTableArgs([]string{"-p", "example.com/p", "-importcfg", importCfg, pkgFile}, filepath.Join(dir, "table"))
		stripped, err := stripTestBodies(context.Background(), args, "example.com/p", "", filepath.Join(dir, "none"))
		require.NoError(t, err)
		assert.Empty(t, stripped.Copies)
	})

	t.Run("type error", func(t *testing.T) {
		bad := filepath.Join(src, "bad_test.go")
		require.NoError(t, os.WriteFile(bad, []byte("package p\n\nfunc TestBad() { undefined() }\n"), 0o644))
		args, _ := lineTableArgs([]string{"-p", "example.com/p", "-importcfg", importCfg, pkgFile, bad}, filepath.Join(dir, "table"))
		_, err := stripTestBodies(context.Background(), args, "example.com/p", "", filepath.Join(dir, "bad"))
		assert.ErrorContains(t, err, "undefined")
	})
}

// TestCompileLineTableStripped checks that the line table is the same with
// and without the test bodies that stripTestBodies removes, for a package
// whose test files make the compilation generate generic code that only they
// use.
func TestCompileLineTableStripped(t *testing.T) {
	compiler := goCompiler(t)
	dir := t.TempDir()
	importCfg := compileDependency(t, compiler, dir, "example.com/q", stripDependency)
	src := filepath.Join(dir, "src")
	require.NoError(t, os.MkdirAll(src, 0o755))
	// The generic code is in a file of the package itself, so that its lines
	// count.
	generic := strings.Replace(stripDependency, "package q", "package p", 1)
	genericFile := filepath.Join(src, "generic.go")
	testFile := filepath.Join(src, "p_test.go")
	tests := strings.NewReplacer("q.Map", "Map", "q.List", "List", "q.MakeIntList", "MakeIntList", "q.Holder", "Holder", "q.Source", "Source",
		"q.Cycle", "Cycle", "\t\"example.com/q\"\n", "").Replace(stripTests)
	tests = strings.Replace(tests, "Plain.Double()", "Plain{N: 1}.Double()", 1)
	tests = strings.Replace(tests, "Plain.N > 0", "len(\"\") > 0", 1)
	require.NoError(t, os.WriteFile(genericFile, []byte(generic), 0o644))
	require.NoError(t, os.WriteFile(testFile, []byte(tests), 0o644))
	keep := func(name string) bool { return strings.HasPrefix(name, src) && !isTestFile(name) }
	args := []string{compiler, "-o", filepath.Join(dir, "out", "_pkg_.a"), "-p", "example.com/p", "-importcfg", importCfg, "-pack", genericFile, testFile}

	reports := filepath.Join(dir, "reports")
	t.Setenv(EnvStripTestBodies, "verify")
	t.Setenv(EnvStripReportDir, reports)
	full, err := CompileLineTable(context.Background(), args, "example.com/p", filepath.Join(dir, "table"), "", "", keep)
	require.NoError(t, err)
	entries, err := os.ReadDir(reports)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	data, err := os.ReadFile(filepath.Join(reports, entries[0].Name()))
	require.NoError(t, err)
	var report stripReport
	require.NoError(t, json.Unmarshal(data, &report))
	assert.Empty(t, report.Error)
	assert.Equal(t, 1, report.StrippedFiles)
	assert.Empty(t, report.Lost)
	assert.Empty(t, report.Extra)
	for _, marker := range []string{"map body", "len body", "push", "string body"} {
		assert.Contains(t, full.Code[genericFile], markedLine(t, generic, marker), marker)
	}

	t.Setenv(EnvStripTestBodies, "")
	stripped, err := CompileLineTable(context.Background(), args, "example.com/p", filepath.Join(dir, "table2"), "", "", keep)
	require.NoError(t, err)
	assert.Equal(t, full, stripped)

	t.Setenv(EnvStripTestBodies, "mentions")
	mentions, err := CompileLineTable(context.Background(), args, "example.com/p", filepath.Join(dir, "table3"), "", "", keep)
	require.NoError(t, err)
	assert.Equal(t, full, mentions)
}

// TestStripRefinedTestBodies checks which bodies stripRefinedTestBodies keeps:
// the first to reach each instance of generic code that the rest of the
// compilation does not reach.
func TestStripRefinedTestBodies(t *testing.T) {
	compiler := goCompiler(t)
	dir := t.TempDir()
	importCfg := compileDependency(t, compiler, dir, "example.com/q", stripDependency)

	src := filepath.Join(dir, "src")
	require.NoError(t, os.MkdirAll(src, 0o755))
	pkgFile := filepath.Join(src, "p.go")
	testFile := filepath.Join(src, "p_test.go")
	require.NoError(t, os.WriteFile(pkgFile, []byte(stripPackage), 0o644))
	require.NoError(t, os.WriteFile(testFile, []byte(stripTests), 0o644))

	args, _ := lineTableArgs([]string{"-o", filepath.Join(dir, "out", "_pkg_.a"), "-p", "example.com/p", "-lang=go1.24",
		"-importcfg", importCfg, "-pack", pkgFile, testFile}, filepath.Join(dir, "table"))
	stripped, err := stripRefinedTestBodies(context.Background(), args, "example.com/p", "", filepath.Join(dir, "stripped"))
	require.NoError(t, err)

	require.Contains(t, stripped.Copies, testFile)
	assert.NotContains(t, stripped.Copies, pkgFile, "files that are not test files have no copy")
	assert.Equal(t, 12, stripped.Bodies)
	// TestConversion reaches only List[int], which TestMethodOfInstance reaches
	// first; TestLocalType only List[int8], which the declaration of wrapper
	// reaches; TestSource only List[byte], which TestHolder reaches first.
	assert.ElementsMatch(t, []string{"TestGenericCall", "TestMethodOfInstance", "TestHelper", "helper", "TestInstanceTypeArgument", "TestHolder"},
		keptNames(stripped.Kept))

	// The copy compiles.
	output, err := exec.Command(compiler, "-o", filepath.Join(dir, "check.a"), "-p", "example.com/p", "-importcfg", importCfg,
		"-pack", pkgFile, stripped.Copies[testFile]).CombinedOutput()
	require.NoError(t, err, "%s", output)
}

// stripExternalTests is an external test package whose bodies reach an
// instance of a generic type of another package only through a type that is
// not generic.
const stripExternalTests = `package p_test

import "example.com/q"

func TestHolder() {
	var h *q.Holder
	_ = h
}

func TestSource() {
	f := func(s q.Source) {}
	_ = f
}

func TestPlain() {
	_ = q.Plain{N: 1}.Double()
}
`

// TestCompileLineTableStrippedExternal checks that the line table of an
// external test package keeps the methods of an instance of a generic type of
// another package, which the compiler generates because the tests refer to a
// type that holds the instance.
func TestCompileLineTableStrippedExternal(t *testing.T) {
	compiler := goCompiler(t)
	dir := t.TempDir()
	importCfg := compileDependency(t, compiler, dir, "example.com/q", stripDependency)
	testFile := filepath.Join(dir, "p_test.go")
	require.NoError(t, os.WriteFile(testFile, []byte(stripExternalTests), 0o644))
	keep := func(name string) bool { return strings.HasPrefix(name, dir) && !isTestFile(name) }
	args := []string{compiler, "-o", filepath.Join(dir, "out", "_pkg_.a"), "-p", "example.com/p_test", "-importcfg", importCfg, "-pack", testFile}

	reports := filepath.Join(dir, "reports")
	t.Setenv(EnvStripTestBodies, "verify")
	t.Setenv(EnvStripReportDir, reports)
	full, err := CompileLineTable(context.Background(), args, "example.com/p_test", filepath.Join(dir, "table"), "", "", keep)
	require.NoError(t, err)
	depFile := filepath.Join(dir, "dep.go")
	for _, marker := range []string{"len body", "push", "string body"} {
		assert.Contains(t, full.Code[depFile], markedLine(t, stripDependency, marker), marker)
	}
	entries, err := os.ReadDir(reports)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	data, err := os.ReadFile(filepath.Join(reports, entries[0].Name()))
	require.NoError(t, err)
	var report stripReport
	require.NoError(t, json.Unmarshal(data, &report))
	assert.Empty(t, report.Error)
	assert.Equal(t, 1, report.StrippedFiles, "TestPlain's body goes")
	assert.Empty(t, report.Lost)
	assert.Empty(t, report.Extra)

	t.Setenv(EnvStripTestBodies, "")
	stripped, err := CompileLineTable(context.Background(), args, "example.com/p_test", filepath.Join(dir, "table2"), "", "", keep)
	require.NoError(t, err)
	assert.Equal(t, full, stripped)
}

func goCompiler(t *testing.T) string {
	t.Helper()
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	toolDir, err := exec.Command(goTool, "env", "GOTOOLDIR").Output()
	require.NoError(t, err)
	return filepath.Join(strings.TrimSpace(string(toolDir)), "compile")
}

// compileDependency compiles a package, and returns an import configuration
// that lists it along with the packages of the standard library that the
// tests import.
func compileDependency(t *testing.T, compiler string, dir string, pkgPath string, source string) string {
	t.Helper()
	file := filepath.Join(dir, "dep.go")
	require.NoError(t, os.WriteFile(file, []byte(source), 0o644))
	archive := filepath.Join(dir, "dep.a")
	output, err := exec.Command(compiler, "-o", archive, "-p", pkgPath, "-pack", file).CombinedOutput()
	require.NoError(t, err, "%s", output)
	lines := []string{"packagefile " + pkgPath + "=" + archive}
	std, err := exec.Command("go", "list", "-export", "-f", "{{.ImportPath}}={{.Export}}", "fmt", "slices", "strings", "unicode").Output()
	require.NoError(t, err)
	for _, line := range strings.Fields(string(std)) {
		lines = append(lines, "packagefile "+line)
	}
	importCfg := filepath.Join(dir, "importcfg")
	require.NoError(t, os.WriteFile(importCfg, []byte(strings.Join(lines, "\n")+"\n"), 0o644))
	return importCfg
}
