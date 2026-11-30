package instrument

import (
	"bytes"
	"encoding/json"
	"go/build"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/ddto/internal/linecov"
)

// TestLineCoverageRuntimeKeepsLines checks that the line coverage edits apply
// to this toolchain's runtime and keep each line where it was.
func TestLineCoverageRuntimeKeepsLines(t *testing.T) {
	_, sources := toolchainSources(t, "runtime")
	edited, err := TransformLineCoverageRuntime(sources)
	if err != nil {
		t.Fatalf("%v; review the line coverage edits of the runtime", err)
	}
	attached := 0
	for name, src := range edited {
		original := strings.Split(string(sources[name]), "\n")
		got := strings.Split(string(src), "\n")
		if len(got) != len(original)+1 || got[0] != "//line "+name+":1" {
			t.Fatalf("%s: %d lines, want the line directive and %d", name, len(got), len(original))
		}
		for i, line := range original {
			if edits := got[i+1]; !strings.Contains(edits, "ddcov") && edits != line {
				t.Fatalf("%s:%d: %q became %q", name, i+1, line, edits)
			}
		}
		attached += strings.Count(string(src), "ddcovAttach(newproc1(")
	}
	if want := bytes.Count(bytes.Join(mapValues(sources), nil), []byte("= newproc1(")); attached != want {
		t.Fatalf("%d calls of newproc1 attach a slot, want %d", attached, want)
	}
}

func mapValues(m map[string][]byte) [][]byte {
	values := make([][]byte, 0, len(m))
	for _, v := range m {
		values = append(values, v)
	}
	return values
}

// TestLineCoverageRuntimeRefuses checks that a runtime without a declaration
// that line coverage uses gets a refusal that names it.
func TestLineCoverageRuntimeRefuses(t *testing.T) {
	_, sources := toolchainSources(t, "runtime")
	for name, src := range sources {
		if bytes.Contains(src, []byte("\nfunc forEachGRace(")) {
			sources[name] = bytes.Replace(src, []byte("\nfunc forEachGRace("), []byte("\nfunc forEachGRaceRenamed("), 1)
		}
	}
	_, err := TransformLineCoverageRuntime(sources)
	if err == nil || err.Error() != "the runtime lacks func forEachGRace(func(*g))" {
		t.Fatalf("got %v, want the refusal that names forEachGRace", err)
	}
}

// TestLineCoverageRowMask checks that the runtime keeps the rows of goroutines
// below linecov.RowCount, the number of rows of the counter arrays of probes.
func TestLineCoverageRowMask(t *testing.T) {
	m := regexp.MustCompile(`ddcovRowMask\s*=\s*(\d+)`).FindStringSubmatch(LineCoverageRuntimeHook)
	if m == nil {
		t.Fatal("the hook declares no ddcovRowMask")
	}
	mask, err := strconv.Atoi(m[1])
	if err != nil {
		t.Fatal(err)
	}
	if mask != linecov.RowCount-1 || linecov.RowCount&mask != 0 {
		t.Fatalf("ddcovRowMask is %d, want %d, one below a power of two", mask, linecov.RowCount-1)
	}
}

// TestLineCoverageRuntimeSlots builds a program with the line coverage
// runtime and checks the slots of goroutines: a goroutine starts with its
// creator's slot and releases it when it exits; a retarget moves the others
// off a slot; registered packages and the line table read back.
func TestLineCoverageRuntimeSlots(t *testing.T) {
	if testing.Short() {
		t.Skip("builds the runtime")
	}
	dir := t.TempDir()
	pkgDir, sources := toolchainSources(t, "runtime")
	edited, err := TransformLineCoverageRuntime(sources)
	if err != nil {
		t.Fatal(err)
	}
	overlay := map[string]string{}
	write := func(path, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	for name, src := range edited {
		backing := filepath.Join(dir, "overlay", filepath.Base(name))
		write(backing, string(src))
		overlay[name] = backing
	}
	hook := filepath.Join(dir, "overlay", "zz_hook.go")
	write(hook, LineCoverageRuntimeHook)
	overlay[filepath.Join(pkgDir, "zz_ddtest_linecov.go")] = hook
	write(filepath.Join(dir, "src", "go.mod"), "module example.com/slots\n\ngo 1.25\n")
	write(filepath.Join(dir, "src", "main.go"), `package main

import (
	"fmt"
	"os"
	"runtime"
	"strings"
	"time"
	_ "unsafe"
)

//go:linkname slot __dd_linecov_slot.V2
var slot func() uint32

//go:linkname setSlot __dd_linecov_set_slot.V2
var setSlot func(uint32) uint32

//go:linkname refs __dd_linecov_refs.V2
var refs func(uint32) int32

//go:linkname retarget __dd_linecov_retarget.V2
var retarget func(uint32) (int, bool)

//go:linkname pkg __dd_linecov_package.V1
var pkg func(int) (*byte, int, int, string, string, bool)

//go:linkname lines __dd_linecov_lines.V1
var lines func(func(string) bool, func(string, string, int32, bool))

var counters [64]byte

var registered = runtime.DDCoverageRegister(&counters[0], 3, 8, "example.com/slots", "meta", nil)

func check(what string, got, want any) {
	if fmt.Sprint(got) != fmt.Sprint(want) {
		fmt.Printf("%s: got %v, want %v\n", what, got, want)
		os.Exit(1)
	}
}

// waitRefs waits for the goroutines that exit to release slot s.
func waitRefs(s uint32, want int32) {
	for i := 0; refs(s) != want && i < 5000; i++ {
		time.Sleep(time.Millisecond)
	}
	check(fmt.Sprintf("refs of slot %d", s), refs(s), want)
}

func main() {
	check("first slot", slot(), 0)
	check("previous slot", setSlot(5), 0)
	check("row", runtime.DDCoverageRow()>>3, 5)
	check("refs", refs(5), 1)
	started, release := make(chan uint32), make(chan struct{})
	for range 3 {
		go func() {
			go func() {
				started <- slot()
				<-release
			}()
			started <- slot()
			<-release
		}()
	}
	for range 6 {
		check("slot of a goroutine", <-started, 5)
	}
	check("refs with goroutines", refs(5), 7)
	moved, _ := retarget(5)
	check("moved", moved, 6)
	check("refs after the retarget", refs(5), 1)
	close(release)
	check("previous slot", setSlot(7), 5)
	check("refs after the switch", refs(5), 0)
	done := make(chan struct{})
	go func() { close(done) }()
	<-done
	setSlot(0)
	waitRefs(7, 0)

	counters, blocks, rowSize, path, meta, ok := pkg(0)
	check("package", fmt.Sprintf("%v %d %d %s %s %v", counters != nil, blocks, rowSize, path, meta, ok), "true 3 8 example.com/slots meta true")
	_, _, _, _, _, ok = pkg(1)
	check("second package", ok, false)

	_, _, line, _ := runtime.Caller(0)
	found := false
	lines(func(file string) bool { return strings.HasSuffix(file, "/main.go") }, func(fn, file string, l int32, inlined bool) {
		if fn == "main.main" && int(l) == line {
			found = true
		}
	})
	check("line of main.main", found, true)
	check("registered", registered, true)
	fmt.Println("ok")
}
`)
	data, err := json.Marshal(map[string]any{"Replace": overlay})
	if err != nil {
		t.Fatal(err)
	}
	overlayFile := filepath.Join(dir, "overlay.json")
	write(overlayFile, string(data))
	for _, race := range []bool{false, true} {
		args := []string{"run", "-overlay=" + overlayFile}
		if race {
			args = append(args, "-race")
		}
		cmd := exec.Command(filepath.Join(build.Default.GOROOT, "bin", "go"), append(args, ".")...)
		cmd.Dir = filepath.Join(dir, "src")
		cmd.Env = append(os.Environ(), "GOFLAGS=", "GOWORK=off", "GOTOOLCHAIN=local", "GOMODCACHE="+filepath.Join(dir, "modcache"))
		out, err := cmd.CombinedOutput()
		if err != nil || strings.TrimSpace(string(out)) != "ok" {
			t.Fatalf("race=%v: %v\n%s", race, err, out)
		}
	}
}
