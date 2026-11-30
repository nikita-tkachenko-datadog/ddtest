package linecov

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// readOneReport reads the only report of a directory.
func readOneReport(t *testing.T, dir string, report any) {
	t.Helper()
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Len(t, entries, 1)
	data, err := os.ReadFile(filepath.Join(dir, entries[0].Name()))
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(data, report))
}

func keptNames(kept []string) []string {
	var names []string
	for _, k := range kept {
		names = append(names, k[strings.LastIndexByte(k, ' ')+1:])
	}
	return names
}

// TestCompileLineTableVariants checks that the refined test files, and the
// table of the files that are not test files completed with the generic-only
// compilation, give the line table of the files as they are, for the package
// of TestCompileLineTableStripped.
func TestCompileLineTableVariants(t *testing.T) {
	compiler := goCompiler(t)
	dir := t.TempDir()
	importCfg := compileDependency(t, compiler, dir, "example.com/q", stripDependency)
	src := filepath.Join(dir, "src")
	require.NoError(t, os.MkdirAll(src, 0o755))
	// A build constraint must stay at the start of its line in the copies.
	generic := "//go:build !tinygo\n\n" + strings.Replace(stripDependency, "package q", "package p", 1)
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
	t.Setenv(EnvStripTestBodies, "verify2")
	t.Setenv(EnvStripReportDir, reports)
	full, err := CompileLineTable(context.Background(), args, "example.com/p", filepath.Join(dir, "table"), "", "", keep)
	require.NoError(t, err)
	var report variantsReport
	readOneReport(t, reports, &report)
	assert.Empty(t, report.Error)
	assert.Empty(t, report.RefinedError)
	assert.Empty(t, report.PlainGenericError)
	assert.Equal(t, 12, report.Bodies)
	// MakeIntList, Holder, Source and wrapper reach their instances from code
	// that stays, so the bodies that reach only those go.
	assert.ElementsMatch(t, []string{"TestGenericCall", "TestHelper", "helper", "TestInstanceTypeArgument"}, keptNames(report.RefinedKept))
	assert.Empty(t, report.RefinedLost)
	assert.Empty(t, report.RefinedExtra)
	assert.Equal(t, 3, report.NonTestBodies, "MakeIntList, Plain.Double and Cycle.Self")
	assert.Empty(t, report.PlainGenericLost)
	assert.Empty(t, report.PlainGenericExtra)
	assert.Empty(t, report.PlainGenericLostVarInit)
	assert.Empty(t, report.PlainGenericExtraVarInit)
	for _, marker := range []string{"map body", "len body", "push", "string body"} {
		assert.Contains(t, full.Code[genericFile], markedLine(t, generic, marker), marker)
	}
}

// deadInstances has generic code whose instances the rest of the package
// names only where the compiler compiles nothing for them: in generic code
// that has no instance, after a return, in branches and clauses that a
// constant rules out, in an unused local type, in a constant expression and in
// a blank function. A variable instantiates G8[int].
const deadInstances = `package p

import "unsafe"

const debug = false

func G1[T any]() int {
	return 1 // g1 body
}

func G2[T any]() int {
	return 2 // g2 body
}

func G3[T any]() int {
	return 3 // g3 body
}

func G4[T any]() int {
	return 4 // g4 body
}

func G5[T any]() int {
	return 5 // g5 body
}

func G6[T any]() int {
	return 6 // g6 body
}

func G7[T any]() int {
	return 7 // g7 body
}

func G8[T any]() int {
	return 8 // g8 body
}

type L1[T any] struct{ items []T }

func (l *L1[T]) Push(x T) { l.items = append(l.items, x) } // l1 push

type L2[T any] struct{ items []T }

func (l *L2[T]) Push(x T) { l.items = append(l.items, x) } // l2 push

type L3[T any] struct{ items []T }

func (l *L3[T]) Push(x T) { l.items = append(l.items, x) } // l3 push

func H[T any]() int { return G1[int]() }

type Box[T any] struct{ v T }

func (b Box[T]) Get() int { return G2[int]() }

type Pair[T any] struct {
	a T
	l L1[int]
}

func constantIf() int {
	if debug {
		return G3[int]()
	}
	return 0
}

func afterReturn() int {
	return 0
	return G4[int]()
}

func localType() {
	type unused struct{ l L2[int] }
}

func constantExpression() uintptr {
	return unsafe.Sizeof(L3[int]{})
}

func _() { G5[int]() }

func constantSwitch() int {
	switch debug {
	case true:
		return G6[int]()
	}
	return 0
}

func constantFor() {
	for debug {
		G7[int]()
	}
}

var _ = G8[int]
`

const deadInstanceTests = `package p

func TestGenericFunction() int { return G1[int]() }

func TestGenericMethod() int { return G2[int]() }

func TestGenericField() {
	var l L1[int]
	l.Push(1)
}

func TestConstantIf() int { return G3[int]() }

func TestAfterReturn() int { return G4[int]() }

func TestLocalType() {
	var l L2[int]
	l.Push(1)
}

func TestConstantExpression() {
	var l L3[int]
	l.Push(1)
}

func TestBlankFunction() int { return G5[int]() }

func TestConstantSwitch() int { return G6[int]() }

func TestConstantFor() int { return G7[int]() }

func TestReached() int { return G8[int]() }
`

// TestCompileLineTableRefinedDeadInstances checks that the refined test files
// keep the bodies that reach instances which the rest of the compilation names
// only where the compiler compiles nothing for them.
func TestCompileLineTableRefinedDeadInstances(t *testing.T) {
	compiler := goCompiler(t)
	dir := t.TempDir()
	file := filepath.Join(dir, "p.go")
	testFile := filepath.Join(dir, "p_test.go")
	require.NoError(t, os.WriteFile(file, []byte(deadInstances), 0o644))
	require.NoError(t, os.WriteFile(testFile, []byte(deadInstanceTests), 0o644))
	keep := func(name string) bool { return strings.HasPrefix(name, dir) && !isTestFile(name) }
	args := []string{compiler, "-o", filepath.Join(dir, "out", "_pkg_.a"), "-p", "example.com/p", "-pack", file, testFile}

	reports := filepath.Join(dir, "reports")
	t.Setenv(EnvStripTestBodies, "verify2")
	t.Setenv(EnvStripReportDir, reports)
	full, err := CompileLineTable(context.Background(), args, "example.com/p", filepath.Join(dir, "table"), "", "", keep)
	require.NoError(t, err)
	for _, marker := range []string{"g1 body", "g2 body", "g3 body", "g4 body", "g5 body", "g6 body", "g7 body", "g8 body", "l1 push", "l2 push", "l3 push"} {
		assert.Contains(t, full.Code[file], markedLine(t, deadInstances, marker), marker)
	}
	var report variantsReport
	readOneReport(t, reports, &report)
	assert.Empty(t, report.Error)
	assert.Empty(t, report.RefinedError)
	assert.ElementsMatch(t, []string{"TestGenericFunction", "TestGenericMethod", "TestGenericField", "TestConstantIf", "TestAfterReturn",
		"TestLocalType", "TestConstantExpression", "TestBlankFunction", "TestConstantSwitch", "TestConstantFor"}, keptNames(report.RefinedKept),
		"TestReached reaches only the instance that a variable of the package makes")
	assert.Empty(t, report.RefinedLost)
	assert.Empty(t, report.RefinedExtra)
	assert.Empty(t, report.PlainGenericLost)
	assert.Empty(t, report.PlainGenericExtra)
}

// TestCompileLineTableVariantsExternal checks the refined test files of an
// external test package: one body that reaches an instance is enough for the
// others that reach only the same one.
func TestCompileLineTableVariantsExternal(t *testing.T) {
	compiler := goCompiler(t)
	dir := t.TempDir()
	importCfg := compileDependency(t, compiler, dir, "example.com/q", stripDependency)
	testFile := filepath.Join(dir, "p_test.go")
	require.NoError(t, os.WriteFile(testFile, []byte(stripExternalTests), 0o644))
	keep := func(name string) bool { return strings.HasPrefix(name, dir) && !isTestFile(name) }
	args := []string{compiler, "-o", filepath.Join(dir, "out", "_pkg_.a"), "-p", "example.com/p_test", "-importcfg", importCfg, "-pack", testFile}

	reports := filepath.Join(dir, "reports")
	t.Setenv(EnvStripTestBodies, "verify2")
	t.Setenv(EnvStripReportDir, reports)
	full, err := CompileLineTable(context.Background(), args, "example.com/p_test", filepath.Join(dir, "table"), "", "", keep)
	require.NoError(t, err)
	depFile := filepath.Join(dir, "dep.go")
	for _, marker := range []string{"len body", "push", "string body"} {
		assert.Contains(t, full.Code[depFile], markedLine(t, stripDependency, marker), marker)
	}
	var report variantsReport
	readOneReport(t, reports, &report)
	assert.Empty(t, report.Error)
	assert.Empty(t, report.RefinedError)
	assert.Equal(t, []string{"TestHolder"}, keptNames(report.RefinedKept))
	assert.Equal(t, 1, report.RefinedStrippedFiles)
	assert.Empty(t, report.RefinedLost)
	assert.Empty(t, report.RefinedExtra)
	assert.Zero(t, report.PlainCPUSeconds, "an external test package has no files that are not test files")
}
