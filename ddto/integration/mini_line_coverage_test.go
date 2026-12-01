package integration

import (
	"fmt"
	"os"
	"path"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/ddto/internal/toolwrap"
)

// leasableLineCoverageSlots is the number of coverage slots that tests lease:
// all but slot 0, which collects the work of no test. linecov_test.go's
// TestHold and its 126 subtests keep them all.
const leasableLineCoverageSlots = 127

// parallelSubtests is the number of parallel subtests in each of
// linecov_test.go's TestParallelShared and TestParallelClosures.
const parallelSubtests = 8

// parallelFunctions are the functions of linecov.go that the parallel subtests
// run, one each: SharedN for TestParallelShared/sN and ClosureN for
// TestParallelClosures/cN.
var parallelFunctions = func() []string {
	var names []string
	for _, prefix := range []string{"Shared", "Closure"} {
		for i := range parallelSubtests {
			names = append(names, fmt.Sprintf("%s%d", prefix, i))
		}
	}
	return names
}()

// lineCoverageFunctions are linecov.go's functions in file order.
var lineCoverageFunctions = append([]string{"Top", "Sub", "Par", "Shown", "Prepared", "Seeded"}, parallelFunctions...)

// Each function in linecov.go runs for one test execution only: a top-level
// test, a subtest, a parallel test, an example, a fuzz target's root and its
// seeds, and each parallel subtest.
var lineCoverageFixture = map[string]string{
	"linecov.go": `package fixture

func Top() int {
	return 1
}

func Sub() int {
	return 2
}

func Par() int {
	return 3
}

func Shown() int {
	return 4
}

func Prepared() int {
	return 5
}

func Seeded(n int) int {
	return n
}
` + parallelFixtureFunctions(),
	"linecov_test.go": `package fixture_test

import (
	"fmt"
	"sync/atomic"
	"testing"
	"time"

	fixture "example.com/dd-ci-testing-fixture"
)

func TestLineTop(t *testing.T) {
	fixture.Top()
	t.Run("sub", func(t *testing.T) { fixture.Sub() })
}

func TestLinePar(t *testing.T) {
	t.Parallel()
	fixture.Par()
}

func ExampleShown() {
	fmt.Println(fixture.Shown())
	// Output: 4
}

func FuzzLine(f *testing.F) {
	fixture.Prepared()
	f.Add(1)
	f.Add(2)
	f.Fuzz(func(t *testing.T, n int) { fixture.Seeded(n) })
}

// TestHold and each of its subtests leave a goroutine that blocks until the
// process exits, and so keeps the test's coverage slot.
func TestHold(t *testing.T) {
	go func() { select {} }()
	for i := range 126 {
		t.Run(fmt.Sprint(i), func(t *testing.T) { go func() { select {} }() })
	}
}

// gate holds each parallel subtest of a group until every one of them runs,
// or two seconds pass, so that their bodies overlap.
type gate struct {
	left atomic.Int32
	all  chan struct{}
}

func newGate(n int32) *gate {
	g := &gate{all: make(chan struct{})}
	g.left.Store(n)
	return g
}

func (g *gate) pass() {
	if g.left.Add(-1) == 0 {
		close(g.all)
	}
	select {
	case <-g.all:
	case <-time.After(2 * time.Second):
	}
}

var sharedGate *gate

var sharedFunctions = map[string]func() int{
	"TestParallelShared/s0": fixture.Shared0,
	"TestParallelShared/s1": fixture.Shared1,
	"TestParallelShared/s2": fixture.Shared2,
	"TestParallelShared/s3": fixture.Shared3,
	"TestParallelShared/s4": fixture.Shared4,
	"TestParallelShared/s5": fixture.Shared5,
	"TestParallelShared/s6": fixture.Shared6,
	"TestParallelShared/s7": fixture.Shared7,
}

// sharedSubtest is the one function value that every subtest of
// TestParallelShared runs; each subtest runs its own function of linecov.go.
func sharedSubtest(t *testing.T) {
	t.Parallel()
	sharedGate.pass()
	sharedFunctions[t.Name()]()
}

func TestParallelShared(t *testing.T) {
	sharedGate = newGate(8)
	for i := 0; i < 8; i++ {
		t.Run(fmt.Sprintf("s%d", i), sharedSubtest)
	}
}

func TestParallelClosures(t *testing.T) {
	g := newGate(8)
	functions := []func() int{
		fixture.Closure0, fixture.Closure1, fixture.Closure2, fixture.Closure3,
		fixture.Closure4, fixture.Closure5, fixture.Closure6, fixture.Closure7,
	}
	for i := range functions {
		f := functions[i]
		t.Run(fmt.Sprintf("c%d", i), func(t *testing.T) {
			t.Parallel()
			g.pass()
			f()
		})
	}
}
`,
}

// parallelFixtureFunctions returns linecov.go's functions for the parallel
// subtests, in the layout that lineCoverageFunction reads.
func parallelFixtureFunctions() string {
	var b strings.Builder
	for i, name := range parallelFunctions {
		fmt.Fprintf(&b, "\nfunc %s() int {\n\treturn %d\n}\n", name, 10+i)
	}
	return b.String()
}

// lineCoverageFunction returns the function of linecov.go that holds line:
// the function at index i takes lines 3+4i to 5+4i.
func lineCoverageFunction(line int) string {
	names := lineCoverageFunctions
	if line < 3 || (line-3)%4 == 3 || (line-3)/4 >= len(names) {
		return ""
	}
	return names[(line-3)/4]
}

// lineCoverageOwners returns the functions of linecov.go whose lines each
// coverage record holds, by test name, or by shared:<kind> for the records
// that the session shares, and the number of coverage records of each name.
func lineCoverageOwners(t *testing.T, c *miniWireCapture) (map[string][]string, map[string]int) {
	t.Helper()
	tests := map[uint64]string{}
	for _, e := range c.events {
		if e["type"] == "test" {
			v := e["content"].(map[string]any)
			tests[v["span_id"].(uint64)] = v["meta"].(map[string]any)["test.name"].(string)
		}
	}
	owners, records := map[string][]string{}, map[string]int{}
	for _, record := range c.coverages {
		var name string
		if shared, ok := record["shared"].(string); ok {
			name = "shared:" + shared
		} else if id, ok := record["span_id"].(uint64); ok {
			name = tests[id]
		}
		if name == "" {
			t.Fatalf("coverage record of no test: %v", record)
		}
		records[name]++
		for _, f := range record["files"].([]any) {
			file := f.(map[string]any)
			if path.Base(file["filename"].(string)) != "linecov.go" {
				continue
			}
			bitmap, _ := file["bitmap"].([]byte)
			if bitmap == nil {
				t.Fatalf("%s: linecov.go without a line bitmap: %v", name, file)
			}
			// Bit 7-j of byte i stands for line 8i+j+1.
			for i, b := range bitmap {
				for j := range 8 {
					fn := lineCoverageFunction(8*i + j + 1)
					if b&(0x80>>j) != 0 && fn != "" && !slices.Contains(owners[name], fn) {
						owners[name] = append(owners[name], fn)
					}
				}
			}
		}
	}
	for name := range owners {
		slices.Sort(owners[name])
	}
	return owners, records
}

// runLineCoverage runs the fixture's tests that pattern selects, with the
// settings enabling code coverage and the go test flags given, and returns
// what lineCoverageOwners reads from what the run sent.
func runLineCoverage(t *testing.T, dir, driver, pattern string, flags ...string) (map[string][]string, map[string]int) {
	t.Helper()
	return lineCoverageOwners(t, runLineCoverageCapture(t, dir, driver, pattern, flags...))
}

// runLineCoverageCapture runs the fixture's tests as runLineCoverage does, and
// returns what the run sent.
func runLineCoverageCapture(t *testing.T, dir, driver, pattern string, flags ...string) *miniWireCapture {
	t.Helper()
	args := append([]string{"test", "--runtime=mini", "-count=1", "-v", "-run=" + pattern}, flags...)
	got, exec := runParityCase(t, dir, driver, parityCase{
		Args:   append(args, "."),
		Policy: policySettings{Coverage: true},
		Env:    []string{"DD_TRACE_DEBUG=true"},
	})
	if exec.code != 0 {
		t.Fatalf("exit %d:\n%s\n%s", exec.code, exec.out, exec.stderr)
	}
	if !strings.Contains(exec.stderr, "line coverage installed=true") {
		t.Fatalf("the build has no line coverage:\n%s", exec.stderr)
	}
	return &got.miniWireCapture
}

// When the settings enable code coverage, each test execution reports the
// lines that ran for it, with no other switch: a subtest's lines are not its
// parent's, a parallel test keeps its own, an example's are its own, and a
// fuzz target's root holds what its body runs outside the seeds, which have
// a record each. The lines of these functions are in no shared record. When
// -run selects one seed, the root's body still runs, for the root.
func TestMiniLineCoverage(t *testing.T) {
	dir, driver := prepareMiniFixture(t)
	writeBuildFixture(t, dir, lineCoverageFixture)
	prepareParityGit(t, dir)
	run := func(pattern string) map[string][]string {
		t.Helper()
		owners, _ := runLineCoverage(t, dir, driver, pattern)
		return owners
	}
	want := map[string][]string{
		"TestLineTop":     {"Top"},
		"TestLineTop/sub": {"Sub"},
		"TestLinePar":     {"Par"},
		"ExampleShown":    {"Shown"},
		"FuzzLine":        {"Prepared"},
		"FuzzLine/seed#0": {"Seeded"},
		"FuzzLine/seed#1": {"Seeded"},
	}
	if got := run("^(TestLine|ExampleShown|FuzzLine)"); !reflect.DeepEqual(got, want) {
		t.Errorf("owners of linecov.go's functions:\n got %v\nwant %v", got, want)
	}
	want = map[string][]string{"FuzzLine": {"Prepared"}, "FuzzLine/seed#1": {"Seeded"}}
	if got := run("^FuzzLine$/^seed#1$"); !reflect.DeepEqual(got, want) {
		t.Errorf("with one seed selected:\n got %v\nwant %v", got, want)
	}
	// With go test's own coverage, cover reads through the overlay the marker
	// that ddto adds to each package, and the profile names the fixture's
	// files only.
	profile := filepath.Join(t.TempDir(), "cover.out")
	want = map[string][]string{"TestLineTop": {"Top"}, "TestLineTop/sub": {"Sub"}, "TestLinePar": {"Par"}}
	if got, _ := runLineCoverage(t, dir, driver, "^TestLine", "-covermode=atomic", "-coverpkg=./...", "-coverprofile="+profile); !reflect.DeepEqual(got, want) {
		t.Errorf("with go test's coverage:\n got %v\nwant %v", got, want)
	}
	data, err := os.ReadFile(profile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), "/linecov.go:") || strings.Contains(string(data), toolwrap.LineCoverageMarker) {
		t.Errorf("go test's coverage profile:\n%s", data)
	}
}

// Parallel subtests that run at the same time under -race each report their
// own lines, in one record under their own name: eight subtests started with
// one shared function value, and eight with a closure each. The subtests of a
// group wait for one another before each runs its function of linecov.go.
func TestMiniLineCoverageParallelSubtests(t *testing.T) {
	dir, driver := prepareMiniFixture(t)
	writeBuildFixture(t, dir, lineCoverageFixture)
	prepareParityGit(t, dir)
	owners, records := runLineCoverage(t, dir, driver, "^TestParallel(Shared|Closures)$",
		"-race", fmt.Sprintf("-parallel=%d", parallelSubtests))
	want := map[string][]string{}
	for i := range parallelSubtests {
		want[fmt.Sprintf("TestParallelShared/s%d", i)] = []string{fmt.Sprintf("Shared%d", i)}
		want[fmt.Sprintf("TestParallelClosures/c%d", i)] = []string{fmt.Sprintf("Closure%d", i)}
	}
	if !reflect.DeepEqual(owners, want) {
		t.Errorf("owners of linecov.go's functions:\n got %v\nwant %v", owners, want)
	}
	for name := range want {
		if records[name] != 1 {
			t.Errorf("%s: %d coverage records, want 1", name, records[name])
		}
	}
}

// An execution that finds every coverage slot held runs without one: it has
// no coverage record, its event says why, its lines go to the record that the
// session shares, and the session counts it. The goroutines that TestHold and
// its subtests leave keep every slot, so the fuzz target's root, its seeds and
// the example, which run after the tests, find none.
func TestMiniLineCoverageWithoutSlot(t *testing.T) {
	dir, driver := prepareMiniFixture(t)
	writeBuildFixture(t, dir, lineCoverageFixture)
	prepareParityGit(t, dir)
	capture := runLineCoverageCapture(t, dir, driver, "^(TestHold|ExampleShown|FuzzLine)$")
	owners, records := lineCoverageOwners(t, capture)
	withoutSlot := []string{"ExampleShown", "FuzzLine", "FuzzLine/seed#0", "FuzzLine/seed#1"}
	for _, name := range withoutSlot {
		if records[name] != 0 {
			t.Errorf("%s: %d coverage records, want none", name, records[name])
		}
	}
	held := 0
	for name, n := range records {
		if name == "TestHold" || strings.HasPrefix(name, "TestHold/") {
			held += n
		}
	}
	if held != leasableLineCoverageSlots {
		t.Errorf("TestHold and its subtests: %d coverage records, want %d", held, leasableLineCoverageSlots)
	}
	if got, want := owners["shared:unowned"], []string{"Prepared", "Seeded", "Shown"}; !reflect.DeepEqual(got, want) {
		t.Errorf("functions in the unowned shared record: %v, want %v", got, want)
	}
	reasons := map[string]any{}
	var sessionCount any
	for _, e := range capture.events {
		content, _ := e["content"].(map[string]any)
		switch e["type"] {
		case "test":
			meta := content["meta"].(map[string]any)
			reasons[meta["test.name"].(string)] = meta["test.code_coverage.missing_reason"]
		case "test_session_end":
			metrics, _ := content["metrics"].(map[string]any)
			sessionCount = metrics["test.code_coverage.tests_without_slot"]
		}
	}
	for _, name := range withoutSlot {
		if _, ok := reasons[name]; !ok {
			t.Errorf("%s: no test event", name)
		}
	}
	for name, reason := range reasons {
		var want any
		if slices.Contains(withoutSlot, name) {
			want = "no_slot"
		}
		if reason != want {
			t.Errorf("%s: test.code_coverage.missing_reason %v, want %v", name, reason, want)
		}
	}
	if sessionCount != float64(len(withoutSlot)) {
		t.Errorf("session's test.code_coverage.tests_without_slot %v, want %d", sessionCount, len(withoutSlot))
	}
}
