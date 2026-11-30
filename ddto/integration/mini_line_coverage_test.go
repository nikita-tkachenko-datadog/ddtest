package integration

import (
	"path"
	"reflect"
	"slices"
	"strings"
	"testing"
)

// Each function in linecov.go runs for one test execution only: a top-level
// test, a subtest, a parallel test, an example, a fuzz target's root and its
// seeds.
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
`,
	"linecov_test.go": `package fixture_test

import (
	"fmt"
	"testing"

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
`,
}

// lineCoverageFunction returns the function of linecov.go that holds line:
// the function at index i takes lines 3+4i to 5+4i.
func lineCoverageFunction(line int) string {
	names := []string{"Top", "Sub", "Par", "Shown", "Prepared", "Seeded"}
	if line < 3 || (line-3)%4 == 3 || (line-3)/4 >= len(names) {
		return ""
	}
	return names[(line-3)/4]
}

// lineCoverageOwners returns the functions of linecov.go whose lines each
// coverage record holds, by test name, or by shared:<kind> for the records
// that the session shares.
func lineCoverageOwners(t *testing.T, c *miniWireCapture) map[string][]string {
	t.Helper()
	tests := map[uint64]string{}
	for _, e := range c.events {
		if e["type"] == "test" {
			v := e["content"].(map[string]any)
			tests[v["span_id"].(uint64)] = v["meta"].(map[string]any)["test.name"].(string)
		}
	}
	owners := map[string][]string{}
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
	return owners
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
		got, exec := runParityCase(t, dir, driver, parityCase{
			Args:   []string{"test", "--runtime=mini", "-count=1", "-v", "-run=" + pattern, "."},
			Policy: policySettings{Coverage: true},
			Env:    []string{"DD_TRACE_DEBUG=true"},
		})
		if exec.code != 0 {
			t.Fatalf("exit %d:\n%s\n%s", exec.code, exec.out, exec.stderr)
		}
		if !strings.Contains(exec.stderr, "line coverage installed=true") {
			t.Fatalf("the build has no line coverage:\n%s", exec.stderr)
		}
		return lineCoverageOwners(t, &got.miniWireCapture)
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
}
