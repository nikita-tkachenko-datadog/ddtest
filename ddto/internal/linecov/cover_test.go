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

// coverSource has the constructs where the statements of cmd/cover change the
// line table or the blocks.
const coverSource = `package p

type Level int8

const (
	Debug Level = iota - 1
	Info
	Warn
)

func (l Level) String() string {
	switch l {
	case Debug: // string debug
		return "debug" // string debug return
	case Info:
		return "info"
	case Warn:
		return "warn"
	default:
		return "unknown"
	}
}

func (l Level) Enabled(x Level) bool { // enabled
	return x >= l
}

func long(
	a int,
	b int,
) int { // long brace
	if a > b {
		return a
	} else if a < 0 {
		return -a
	} else { // else
		return b
	}
}

func clauses(x any) int {
	var n int
	switch v := x.(type) {
	case int:
		n = v
	case string:
	default: // default
		n = -1
	}
	return n
}

func loop(xs []int) (sum int) {
	for _, x := range xs {
		if x < 0 {
			continue
		}

		sum += x
	}
	return sum
}

func label(x int) int {
	if x > 10 {
		goto done
	}
	x++
done: // label
	x *= 2
	return x
}

func local() int {
	type pair struct{ a, b int } // local type
	p := pair{1, 2}
	return p.a + p.b
}

func sel(a chan int) int {
	select {
	case v := <-a:
		return v
	default:
	}
	return 0
}

var F = func() int { // literal
	return 1
}
`

const testCoverPrefix = "goCover_0123456789ab_"

// coverOutput is the output of cmd/cover for one file, as `go test -cover`
// compiles it.
type coverOutput struct {
	source    string // the file cmd/cover read
	variables string // the file of its variables
	annotated string // the file with its statements
	config    string // the -coveragecfg file
	importCfg string
}

// annotate runs cmd/cover on source the way `go test -cover` does.
func annotate(t *testing.T, dir string, source string, mode string, granularity string) coverOutput {
	t.Helper()
	compiler := goCompiler(t)
	src := filepath.Join(dir, "src", "p")
	out := filepath.Join(dir, "cover")
	require.NoError(t, os.MkdirAll(src, 0o755))
	require.NoError(t, os.MkdirAll(out, 0o755))
	c := coverOutput{
		source:    filepath.Join(src, "p.go"),
		variables: filepath.Join(out, "covervars.go"),
		annotated: filepath.Join(out, "p.cover.go"),
		config:    filepath.Join(out, "coveragecfg"),
		importCfg: filepath.Join(dir, "importcfg"),
	}
	require.NoError(t, os.WriteFile(c.source, []byte(source), 0o644))
	pkgCfg, err := json.Marshal(map[string]any{
		"OutConfig": c.config, "PkgPath": "example.com/p", "PkgName": "p",
		"Granularity": granularity, "ModulePath": "example.com/p",
	})
	require.NoError(t, err)
	pkgCfgPath := filepath.Join(out, "pkgcfg.txt")
	require.NoError(t, os.WriteFile(pkgCfgPath, pkgCfg, 0o644))
	outFiles := filepath.Join(out, "coveroutfiles.txt")
	require.NoError(t, os.WriteFile(outFiles, []byte(c.variables+"\n"+c.annotated+"\n"), 0o644))
	cover := filepath.Join(filepath.Dir(compiler), "cover")
	output, err := exec.Command(cover, "-pkgcfg", pkgCfgPath, "-mode", mode, "-var", testCoverPrefix,
		"-outfilelist", outFiles, c.source).CombinedOutput()
	require.NoError(t, err, "%s", output)
	exports, err := exec.Command("go", "list", "-export", "-f", "packagefile {{.ImportPath}}={{.Export}}", "sync/atomic").Output()
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(c.importCfg, exports, 0o644))
	return c
}

var coverModes = []struct{ name, mode, granularity string }{
	{"set", "set", "perblock"},
	{"count", "count", "perblock"},
	{"atomic", "atomic", "perblock"},
	{"set perfunc", "set", "perfunc"},
}

// TestCompileLineTableCoverOutput checks that the line table of the output of
// cmd/cover is the line table of the file it read.
func TestCompileLineTableCoverOutput(t *testing.T) {
	compiler := goCompiler(t)
	for _, tc := range coverModes {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c := annotate(t, dir, coverSource, tc.mode, tc.granularity)
			keep := func(name string) bool { return name == c.source }
			ctx := context.Background()

			plainArgs := []string{compiler, "-o", filepath.Join(dir, "plain", "_pkg_.a"), "-p", "example.com/p",
				"-importcfg", c.importCfg, "-pack", c.source}
			plain, err := CompileLineTable(ctx, plainArgs, "example.com/p", filepath.Join(dir, "plain"), "", "", keep)
			require.NoError(t, err)
			require.NotEmpty(t, plain.Code[c.source])

			coverArgs := []string{compiler, "-o", filepath.Join(dir, "covered", "_pkg_.a"), "-p", "example.com/p",
				"-coveragecfg", c.config, "-importcfg", c.importCfg, "-pack", c.variables, c.annotated}
			covered, err := CompileLineTable(ctx, coverArgs, "example.com/p", filepath.Join(dir, "covered"), "", "", keep)
			require.NoError(t, err)
			assert.Equal(t, plain, covered)

			// The files as they are have more lines, such as the header of a
			// function without a frame, with the stores of the registration hook.
			asTheyAre, _ := lineTableArgs(coverArgs[1:], filepath.Join(dir, "as-they-are"))
			require.NoError(t, os.MkdirAll(filepath.Join(dir, "as-they-are"), 0o755))
			raw, _, err := compileListing(ctx, compiler, asTheyAre, "example.com/p", newNameResolver("", "", "").resolve, keep)
			require.NoError(t, err)
			enabled := markedLine(t, coverSource, "enabled")
			assert.NotContains(t, plain.Code[c.source], enabled)
			assert.Contains(t, raw.Code[c.source], enabled)

			t.Run("shared", func(t *testing.T) {
				share := &memoryShare{tables: map[string]LineTable{}}
				shared, _, err := CompileSharedLineTable(ctx, coverArgs, "example.com/p", filepath.Join(dir, "shared"), "", "", keep, share)
				require.NoError(t, err)
				assert.Equal(t, plain, shared)
			})
		})
	}
}

// TestInstrumentFileCoverOutput checks that the blocks of the output of
// cmd/cover are the blocks of the file it read, and that the output keeps
// the statements of cmd/cover.
func TestInstrumentFileCoverOutput(t *testing.T) {
	for _, tc := range coverModes {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			c := annotate(t, dir, coverSource, tc.mode, tc.granularity)

			plain := NewPackageInstrumenter("example.com/p")
			_, err := plain.InstrumentFile(c.source, filepath.Join(dir, "out", "plain.go"))
			require.NoError(t, err)

			covered := NewPackageInstrumenter("example.com/p")
			covered.AtomicCounters = tc.mode == "atomic"
			require.NoError(t, covered.IgnoreCoverStatements(c.config))
			out := filepath.Join(dir, "out", "p.go")
			changed, err := covered.InstrumentFile(c.annotated, out)
			require.NoError(t, err)
			require.True(t, changed)
			assert.Equal(t, plain.files, covered.files)
			assert.Equal(t, plain.blocks, covered.blocks)
			assert.Equal(t, plain.initLines, covered.initLines)
			assert.Equal(t, plain.varInit, covered.varInit)

			annotated, err := os.ReadFile(c.annotated)
			require.NoError(t, err)
			instrumented, err := os.ReadFile(out)
			require.NoError(t, err)
			assert.Equal(t, strings.Count(string(annotated), testCoverPrefix), strings.Count(string(instrumented), testCoverPrefix))
			declarations := filepath.Join(dir, "out", "declarations.go")
			require.NoError(t, covered.WriteDeclarations(declarations))
			assert.NoError(t, checkWithRuntimeStub(t, declarations, c.variables, out))

			// Counted in the blocks, the statements start the block of the
			// default clause on its line.
			counted := NewPackageInstrumenter("example.com/p")
			_, err = counted.InstrumentFile(c.annotated, filepath.Join(dir, "out", "counted.go"))
			require.NoError(t, err)
			if tc.granularity == "perblock" {
				defaultLine := markedLine(t, coverSource, "default")
				assert.False(t, startsBlock(plain, defaultLine))
				assert.True(t, startsBlock(counted, defaultLine))
			}
		})
	}
}

func startsBlock(p *PackageInstrumenter, line int) bool {
	for _, b := range p.blocks {
		if !b.noRange && b.startLine == line {
			return true
		}
	}
	return false
}

func TestWithoutCoverStatements(t *testing.T) {
	ctx := context.Background()
	dir := t.TempDir()
	cfg, err := json.Marshal(coverFixupConfig{
		MetaVar: testCoverPrefix + "M", PkgIdVar: testCoverPrefix + "P", CounterPrefix: testCoverPrefix,
		CounterMode: "set", CounterGranularity: "perblock", MetaHash: "89ee74fe0d37b023233cc61693f96334", Strategy: "normal",
	})
	require.NoError(t, err)
	cfgPath := filepath.Join(dir, "coveragecfg")
	require.NoError(t, os.WriteFile(cfgPath, cfg, 0o644))
	variables := filepath.Join(dir, "covervars.go")
	require.NoError(t, os.WriteFile(variables, []byte(`package p

var goCover_0123456789ab_P uint32
var goCover_0123456789ab__0 [5]uint32
var goCover_0123456789ab_M = [...]byte{
 0x1, 0x2,
}
`), 0o644))
	write := func(name string, source string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
		return path
	}
	known := write("a.cover.go", "//line /r/a.go:1:1\npackage p\n\nfunc a() {goCover_0123456789ab__0[0] = 1 ; goCover_0123456789ab__0[1] = goCover_0123456789ab_P ; goCover_0123456789ab__0[2] = 0 ; goCover_0123456789ab__0[3] = 1;\n\tprintln()\n}\n")
	plain := write("b.go", "package p\n\nfunc b() {}\n")
	table := filepath.Join(dir, "table")

	t.Run("no -coveragecfg", func(t *testing.T) {
		args := []string{"-l", "-S", "-o", "/t/o", "-p=example.com/p", known, plain}
		assert.Equal(t, args, withoutCoverStatements(ctx, args, table))
	})

	t.Run("statements known", func(t *testing.T) {
		for _, flag := range [][]string{{"-coveragecfg=" + cfgPath}, {"-coveragecfg", cfgPath}} {
			args := append(append([]string{"-l", "-S", "-o", "/t/o"}, flag...), "-p=example.com/p", variables, known, plain)
			out := withoutCoverStatements(ctx, args, table)
			require.Equal(t, []string{"-l", "-S", "-o", "/t/o", "-p=example.com/p", filepath.Join(table, "1_a.cover.go"), plain}, out)
			blanked, err := os.ReadFile(out[5])
			require.NoError(t, err)
			original, _ := os.ReadFile(known)
			assert.Len(t, blanked, len(original))
			assert.Equal(t, strings.Count(string(original), "\n"), strings.Count(string(blanked), "\n"))
			assert.NotContains(t, string(blanked), testCoverPrefix)
			assert.NotContains(t, string(blanked), ";")
			assert.True(t, strings.HasPrefix(string(blanked), "//line /r/a.go:1:1\npackage p\n\nfunc a() {"))
			assert.Contains(t, string(blanked), "\tprintln()\n}\n")
		}
	})

	t.Run("statement unknown", func(t *testing.T) {
		unknown := write("c.cover.go", "//line /r/c.go:1:1\npackage p\n\nfunc c() {goCover_0123456789ab__0[4] = 1;\n\tgoCover_0123456789ab__0[4] += 1\n}\n")
		args := []string{"-coveragecfg=" + cfgPath, "-p=example.com/p", variables, unknown}
		out := withoutCoverStatements(ctx, args, table)
		// The variables stay, for the statement the copy keeps.
		require.Equal(t, []string{"-p=example.com/p", variables, filepath.Join(table, "1_c.cover.go")}, out)
		blanked, err := os.ReadFile(out[2])
		require.NoError(t, err)
		assert.Equal(t, 1, strings.Count(string(blanked), testCoverPrefix))
	})

	t.Run("unreadable configuration", func(t *testing.T) {
		args := []string{"-coveragecfg=" + filepath.Join(dir, "missing"), "-p=example.com/p", variables, known}
		assert.Equal(t, args, withoutCoverStatements(ctx, args, table))
	})
}

func TestCoverStatementsRemoveLabels(t *testing.T) {
	const source = `package p

func f(x int) int {
	if x > 0 {
		goto a
	}
a: goCover_0123456789ab__0[3] = 1;b: goCover_0123456789ab__0[4] = 1;x++
	goto c
c:goCover_0123456789ab__0[5] = 1;;
	return x
}
`
	dir := t.TempDir()
	path := filepath.Join(dir, "p.go")
	require.NoError(t, os.WriteFile(path, []byte(source), 0o644))
	plain := strings.NewReplacer("goCover_0123456789ab__0[3] = 1;", "", "goCover_0123456789ab__0[4] = 1;", "", "goCover_0123456789ab__0[5] = 1;", "").Replace(source)
	plainPath := filepath.Join(dir, "plain.go")
	require.NoError(t, os.WriteFile(plainPath, []byte(plain), 0o644))

	want := NewPackageInstrumenter("example.com/p")
	_, err := want.InstrumentFile(plainPath, filepath.Join(dir, "out", "plain.go"))
	require.NoError(t, err)
	got := NewPackageInstrumenter("example.com/p")
	got.coverStatements = &coverStatements{prefix: testCoverPrefix}
	_, err = got.InstrumentFile(path, filepath.Join(dir, "out", "p.go"))
	require.NoError(t, err)
	assert.Equal(t, want.blocks, got.blocks)
}
