package linecov

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
)

// memoryShare is a TableShare for one process.
type memoryShare struct {
	mu     sync.Mutex
	tables map[string]LineTable
}

func (m *memoryShare) Start(_ context.Context, _ string, key string) (*LineTable, func(LineTable, error), error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if table, found := m.tables[key]; found {
		return &table, nil, nil
	}
	return nil, func(table LineTable, err error) {
		m.mu.Lock()
		defer m.mu.Unlock()
		if err == nil {
			m.tables[key] = table
		}
	}, nil
}

func (m *memoryShare) Wait(_ context.Context, _ string, key string) (*LineTable, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if table, found := m.tables[key]; found {
		return &table, nil
	}
	return nil, nil
}

const shareDependency = `package q

func Map[T, U any](s []T, f func(T) U) []U {
	out := make([]U, 0, len(s)) // map body
	for _, v := range s {
		out = append(out, f(v))
	}
	return out
}

func Filter[T any](s []T, f func(T) bool) []T {
	var out []T
	for _, v := range s {
		if f(v) { // filter body
			out = append(out, v)
		}
	}
	return out
}

func Plain() int {
	return 1
}
`

const sharePackage = `package p

import "example.com/q"

type Box[T any] struct{ v T }

func (b *Box[T]) Get() T {
	return b.v
}

func Double(xs []int) []int {
	return q.Map(xs, func(x int) int { return 2 * x })
}

func One() int {
	return q.Plain()
}
`

// shareFixture compiles the dependency of sharePackage, and writes
// sharePackage and the given test files to a directory of their own.
type shareFixture struct {
	compiler  string
	dir       string
	src       string
	importCfg string
	pkgFile   string
	keep      func(string) bool
}

func newShareFixture(t *testing.T) *shareFixture {
	t.Helper()
	compiler := goCompiler(t)
	dir := t.TempDir()
	f := &shareFixture{
		compiler:  compiler,
		dir:       dir,
		src:       filepath.Join(dir, "src"),
		importCfg: compileDependency(t, compiler, dir, "example.com/q", shareDependency),
	}
	require.NoError(t, os.MkdirAll(f.src, 0o755))
	f.pkgFile = f.write(t, "p.go", sharePackage)
	f.keep = func(name string) bool {
		return (strings.HasPrefix(name, f.src) || name == filepath.Join(dir, "dep.go")) && !isTestFile(name)
	}
	return f
}

func (f *shareFixture) write(t *testing.T, name string, content string) string {
	t.Helper()
	path := filepath.Join(f.src, name)
	require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
	return path
}

func (f *shareFixture) args(out string, pkgPath string, importCfg string, files ...string) []string {
	return append([]string{f.compiler, "-o", filepath.Join(f.dir, out, "_pkg_.a"), "-p", pkgPath, "-importcfg", importCfg, "-pack"}, files...)
}

// compile returns the shared line table of a compilation, its archive ID and
// its report.
func (f *shareFixture) compile(t *testing.T, share TableShare, out string, pkgPath string, importCfg string, files ...string) (LineTable, string, shareReport) {
	t.Helper()
	reports := filepath.Join(f.dir, out, "reports")
	t.Setenv(EnvShareTables, "verify")
	t.Setenv(EnvStripReportDir, reports)
	table, id, err := CompileSharedLineTable(context.Background(), f.args(out, pkgPath, importCfg, files...), pkgPath,
		filepath.Join(f.dir, out, "table"), "", "", f.keep, share)
	require.NoError(t, err)
	var report shareReport
	readOneReport(t, reports, &report)
	assert.Empty(t, report.Error)
	assert.Empty(t, report.VerifyError)
	assert.Empty(t, report.Lost, "the shared line table lost lines")
	assert.Empty(t, report.Extra, "the shared line table has extra lines")
	assert.Empty(t, report.LostVarInit)
	assert.Empty(t, report.ExtraVarInit)
	return table, id, report
}

func TestCompileSharedLineTable(t *testing.T) {
	f := newShareFixture(t)
	share := &memoryShare{tables: map[string]LineTable{}}

	plain, plainID, report := f.compile(t, share, "plain", "example.com/p", f.importCfg, f.pkgFile)
	assert.Equal(t, "computed and shared", report.How)
	assert.NotEmpty(t, plainID)
	assert.Len(t, share.tables, 1)
	assert.Contains(t, plain.Code[filepath.Join(f.dir, "dep.go")], markedLine(t, shareDependency, "map body"), "Double instantiates q.Map")

	t.Run("same files", func(t *testing.T) {
		table, id, report := f.compile(t, share, "again", "example.com/p", f.importCfg, f.pkgFile)
		assert.Equal(t, "shared", report.How)
		assert.Equal(t, plainID, id)
		assert.Equal(t, plain, table)
	})

	t.Run("test files that add nothing", func(t *testing.T) {
		test := f.write(t, "nothing_test.go", `package p

var calls = One()

func TestDouble() int {
	return len(Double([]int{1})) + calls
}
`)
		table, id, report := f.compile(t, share, "nothing", "example.com/p", f.importCfg, f.pkgFile, test)
		assert.Equal(t, "waited, test files add nothing", report.How)
		assert.NotContains(t, report.CPUSeconds, "generic only")
		assert.Equal(t, plainID, id, "the test files add no method of a generic type")
		assert.Equal(t, plain.Code, table.Code)
	})

	t.Run("test files with an instance of their own", func(t *testing.T) {
		test := f.write(t, "instance_test.go", `package p

import "example.com/q"

func TestFilter() int {
	return len(q.Filter([]string{"a"}, func(s string) bool { return s != "" }))
}
`)
		table, id, report := f.compile(t, share, "instance", "example.com/p", f.importCfg, f.pkgFile, test)
		assert.Equal(t, "waited, completed with the generic-only compilation", report.How)
		assert.Equal(t, []string{"TestFilter"}, keptNames(report.Kept))
		assert.Equal(t, plainID, id)
		assert.Contains(t, table.Code[filepath.Join(f.dir, "dep.go")], markedLine(t, shareDependency, "filter body"), "only the test instantiates q.Filter")
	})

	t.Run("test files with a method of a generic type", func(t *testing.T) {
		test := f.write(t, "method_test.go", `package p

func (b *Box[T]) set(v T) {
	b.v = v
}
`)
		_, id, report := f.compile(t, share, "method", "example.com/p", f.importCfg, f.pkgFile, test)
		assert.True(t, report.GenericTestMethods)
		assert.Empty(t, id, "importers compile the method for the instances of Box they read")
	})
}

// TestCompileSharedLineTableFirstTestVariant checks that a compilation with
// test files that add nothing hands the table of the other files to the job
// server, for the compilation of the package alone.
func TestCompileSharedLineTableFirstTestVariant(t *testing.T) {
	f := newShareFixture(t)
	share := &memoryShare{tables: map[string]LineTable{}}
	test := f.write(t, "p_test.go", `package p

func TestOne() bool {
	return One() == 1
}
`)
	withTests, _, report := f.compile(t, share, "tests", "example.com/p", f.importCfg, f.pkgFile, test)
	assert.Equal(t, "computed and shared, test files add nothing", report.How)
	assert.Contains(t, report.CPUSeconds, "plain")

	plain, _, report := f.compile(t, share, "plain", "example.com/p", f.importCfg, f.pkgFile)
	assert.Equal(t, "shared", report.How)
	assert.Equal(t, withTests, plain)
}

// TestCompileSharedLineTableVariants checks that the compilations of the same
// files against archives with the same ID share their line table, and that
// those against an archive with another ID or without one do not.
func TestCompileSharedLineTableVariants(t *testing.T) {
	f := newShareFixture(t)
	share := &memoryShare{tables: map[string]LineTable{}}
	archive := filepath.Join(f.dir, "dep.a")
	data, err := os.ReadFile(archive)
	require.NoError(t, err)
	importCfg := func(name string, id string) string {
		copyPath := filepath.Join(f.dir, name+".a")
		require.NoError(t, os.WriteFile(copyPath, data, 0o644))
		if id != "" {
			require.NoError(t, AppendIDMember(copyPath, id))
		}
		cfg, err := os.ReadFile(f.importCfg)
		require.NoError(t, err)
		path := filepath.Join(f.dir, name+".importcfg")
		require.NoError(t, os.WriteFile(path, []byte(strings.Replace(string(cfg), "="+archive+"\n", "="+copyPath+"\n", 1)), 0o644))
		return path
	}

	_, _, report := f.compile(t, share, "a", "example.com/p", importCfg("a", "x"), f.pkgFile)
	assert.Equal(t, "computed and shared", report.How)
	_, _, report = f.compile(t, share, "b", "example.com/p", importCfg("b", "x"), f.pkgFile)
	assert.Equal(t, "shared", report.How, "the same ID")
	_, _, report = f.compile(t, share, "c", "example.com/p", importCfg("c", "y"), f.pkgFile)
	assert.Equal(t, "computed and shared", report.How, "another ID")
	_, _, report = f.compile(t, share, "d", "example.com/p", importCfg("d", ""), f.pkgFile)
	assert.Equal(t, "computed and shared", report.How, "no ID: the archive is identified by its path")
	_, _, report = f.compile(t, share, "e", "example.com/p", importCfg("e", ""), f.pkgFile)
	assert.Equal(t, "computed and shared", report.How, "no ID, another path")
}

func TestCompileSharedLineTableExternalTests(t *testing.T) {
	f := newShareFixture(t)
	share := &memoryShare{tables: map[string]LineTable{}}
	// The external tests import the package.
	archive := filepath.Join(f.dir, "p.a")
	output, err := exec.Command(f.compiler, "-o", archive, "-p", "example.com/p", "-importcfg", f.importCfg, "-pack", f.pkgFile).CombinedOutput()
	require.NoError(t, err, "%s", output)
	cfg, err := os.ReadFile(f.importCfg)
	require.NoError(t, err)
	importCfg := filepath.Join(f.dir, "xtest.importcfg")
	require.NoError(t, os.WriteFile(importCfg, append(cfg, []byte("packagefile example.com/p="+archive+"\n")...), 0o644))

	t.Run("no instance", func(t *testing.T) {
		test := f.write(t, "none_test.go", `package p_test

import "example.com/p"

func TestOne() bool {
	return p.One() == 1
}
`)
		table, id, report := f.compile(t, share, "none", "example.com/p_test", importCfg, test)
		assert.Equal(t, "test files only, no instance", report.How)
		assert.Empty(t, report.CPUSeconds, "no compilation")
		assert.Empty(t, table.Code)
		assert.Empty(t, id)
	})

	t.Run("an instance", func(t *testing.T) {
		test := f.write(t, "some_test.go", `package p_test

import "example.com/p"

func TestGet() bool {
	var b p.Box[string]
	return b.Get() == ""
}
`)
		table, _, report := f.compile(t, share, "some", "example.com/p_test", importCfg, test)
		assert.Equal(t, "test files only, refined", report.How)
		assert.NotEmpty(t, table.Code[f.pkgFile], "Box[string].Get")
	})
}

func TestTableKey(t *testing.T) {
	f := newShareFixture(t)
	test := f.write(t, "p_test.go", "package p\n")
	key := func(t *testing.T, args ...string) string {
		t.Helper()
		k, err := tableKey(args)
		require.NoError(t, err)
		return k
	}
	base := key(t, f.args("a", "example.com/p", f.importCfg, f.pkgFile)...)
	require.NotEmpty(t, base)

	assert.Equal(t, base, key(t, f.args("b", "example.com/p", f.importCfg, f.pkgFile, test)...), "test files and outputs do not count")
	assert.Equal(t, base, key(t, append(f.args("a", "example.com/p", f.importCfg), "-trimpath", f.dir+"=>", "-buildid", "x/y", f.pkgFile)...))
	assert.NotEqual(t, base, key(t, append(f.args("a", "example.com/p", f.importCfg), "-race", f.pkgFile)...), "a flag that changes the code")
	assert.NotEqual(t, base, key(t, f.args("a", "example.com/r", f.importCfg, f.pkgFile)...), "another package path")
	assert.Empty(t, key(t, append(f.args("a", "example.com/p", f.importCfg), "-coveragecfg", filepath.Join(f.dir, "cfg"), f.pkgFile)...))

	f.write(t, "p.go", strings.Replace(sharePackage, "2 * x", "3 * x", 1))
	assert.NotEqual(t, base, key(t, f.args("a", "example.com/p", f.importCfg, f.pkgFile)...), "another content")
}

func TestArchiveMembers(t *testing.T) {
	compiler := goCompiler(t)
	dir := t.TempDir()
	compileDependency(t, compiler, dir, "example.com/q", shareDependency)
	archive := filepath.Join(dir, "dep.a")

	id, err := archiveID(archive)
	require.NoError(t, err)
	assert.Equal(t, "file:"+archive, id)

	// Both members have an odd size, so the reader must skip the padding.
	require.NoError(t, AppendTableMember(archive, "example.com/qq", "00"))
	require.NoError(t, AppendIDMember(archive, "odd"))
	id, err = archiveID(archive)
	require.NoError(t, err)
	assert.Equal(t, "id:odd", id)
	flag, err := LinkerFlagFromArchive(archive)
	require.NoError(t, err)
	assert.Equal(t, LinkerFlag("example.com/qq", "00"), flag)

	notArchive := filepath.Join(dir, "plain.txt")
	require.NoError(t, os.WriteFile(notArchive, []byte("text"), 0o644))
	id, err = archiveID(notArchive)
	require.NoError(t, err)
	assert.Equal(t, "file:"+notArchive, id)
}

func TestTableFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "table.json")
	table := LineTable{Code: map[string][]int{"/a.go": {1, 3}}, VarInit: map[string][]int{"/a.go": {2}}}
	require.NoError(t, writeTableFile(path, table))
	read, err := readTableFile(path)
	require.NoError(t, err)
	assert.Equal(t, table, *read)
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	assert.True(t, json.Valid(data))
}
