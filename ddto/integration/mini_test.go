package integration

import (
	"encoding/json"
	"fmt"
	"go/version"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"testing"
)

func prepareMiniFixture(t *testing.T) (string, string) {
	t.Helper()
	return prepareMiniFixtureWithTempDir(t, t.TempDir)
}

func prepareMiniFixtureWithTempDir(t *testing.T, tempDir func() string) (string, string) {
	t.Helper()
	dir, driver := prepareFixtureWithTempDir(t, false, tempDir)
	root, err := filepath.Abs("..")
	if err != nil {
		t.Fatal(err)
	}
	for _, args := range [][]string{{"mod", "edit", "-require=github.com/DataDog/ddtest/ddto@v0.0.0"}, {"mod", "edit", "-replace=github.com/DataDog/ddtest/ddto=" + root}} {
		out, stderr, code := command(t, dir, testEnv(), "go", args...)
		if code != 0 {
			t.Fatalf("mini module: %s %s", out, stderr)
		}
	}
	// The frozen SDK reference requires Go 1.26. The minimum-toolchain tests
	// exercise Mini on its own, without upgrading the toolchain through that SDK.
	toolchain := strings.Fields(strings.TrimPrefix(runtime.Version(), "devel "))[0]
	if version.Compare(toolchain, "go1.26") < 0 {
		mod := "module example.com/dd-ci-testing-fixture\ngo 1.25.0\nrequire github.com/DataDog/ddtest/ddto v0.0.0\nreplace github.com/DataDog/ddtest/ddto => " + strconv.Quote(filepath.ToSlash(root)) + "\n"
		if err := os.WriteFile(filepath.Join(dir, "go.mod"), []byte(mod), 0600); err != nil {
			t.Fatal(err)
		}
	}
	// Keep the fixture neutral: each CLI backend injects its own runtime. An
	// existing SDK blank import would also link the full SDK into the mini build.
	fixture := filepath.Join(dir, "sample_test.go")
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	data = neutralMiniFixture(data)
	if err := os.WriteFile(fixture, data, 0600); err != nil {
		t.Fatal(err)
	}
	return dir, driver
}

// Git can check the fixture out with CRLF on Windows. Normalize its line
// endings before removing the runtime import; source line numbers stay intact.
func neutralMiniFixture(data []byte) []byte {
	text := strings.ReplaceAll(string(data), "\r\n", "\n")
	return []byte(strings.ReplaceAll(text, "\t_ \"github.com/DataDog/dd-trace-go/v2/civisibility\"\n", ""))
}
func TestMiniFixtureRuntimeImportLineEndings(t *testing.T) {
	source := "package fixture_test\nimport (\n\t_ \"github.com/DataDog/dd-trace-go/v2/civisibility\"\n\t\"testing\"\n)\n"
	want := strings.ReplaceAll(source, "\t_ \"github.com/DataDog/dd-trace-go/v2/civisibility\"\n", "")
	for _, ending := range []string{"\n", "\r\n"} {
		got := string(neutralMiniFixture([]byte(strings.ReplaceAll(source, "\n", ending))))
		if got != want {
			t.Fatalf("newline %q: got %q, want %q", ending, got, want)
		}
	}
}

// compileMini compiles the fixture with Mini alone, for checks that need no
// SDK, which Go 1.25 cannot build.
func compileMini(t *testing.T, dir, driver string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), executableName("fixture.test"))
	if out, stderr, code := command(t, dir, testEnv("DD_CIVISIBILITY_ENABLED=false"), driver, "test", "--runtime=mini", "-c", "-o", bin, "."); code != 0 {
		t.Fatalf("compile mini: %s\n%s", out, stderr)
	}
	return bin
}

func compileMiniPair(t *testing.T, dir, driver string, flags ...string) []string {
	t.Helper()
	return compileMiniPairWithTempDir(t, dir, driver, t.TempDir, flags...)
}

func compileMiniPairWithTempDir(t *testing.T, dir, driver string, tempDir func() string, flags ...string) []string {
	t.Helper()
	bins, builds := miniPairBuilds(dir, driver, tempDir, flags...)
	buildConcurrently(t, builds...)
	return bins
}

// miniPairBuilds describes the SDK and Mini compilations so callers can run
// them together with other independent builds, such as the reference.
func miniPairBuilds(dir, driver string, tempDir func() string, flags ...string) ([]string, []fixtureBuild) {
	var bins []string
	var builds []fixtureBuild
	for _, runtime := range []string{"sdk", "mini"} {
		bin := filepath.Join(tempDir(), executableName("fixture.test"))
		args := []string{"test", "--runtime=" + runtime, "-c", "-o", bin}
		args = append(args, flags...)
		args = append(args, ".")
		bins = append(bins, bin)
		builds = append(builds, fixtureBuild{name: "compile " + runtime, dir: dir, tool: driver, env: testEnv("DD_CIVISIBILITY_ENABLED=false"), args: args})
	}
	return bins, builds
}
func assertMiniEquivalent(t *testing.T, want, got execution) {
	t.Helper()
	if got.code != want.code || !reflect.DeepEqual(canonicalMiniEvents(got.events), canonicalMiniEvents(want.events)) {
		t.Fatalf("mini/SDK mismatch\nSDK exit=%d events=%v\nMINI exit=%d events=%v\nSDK stderr=%s\nMINI stderr=%s", want.code, want.events, got.code, got.events, want.stderr, got.stderr)
	}
}

// Relocation changes the library namespace and its source root. Canonicalize
// only those frames; retain application frames, library function names, file
// suffixes, line numbers, frame order, and every other event attribute.
func canonicalMiniEvents(events []string) []string {
	out := make([]string, 0, len(events))
	for _, encoded := range events {
		var event map[string]any
		if err := json.Unmarshal([]byte(encoded), &event); err != nil {
			panic(err)
		}
		if stack, ok := event["error.stack"].(string); ok {
			event["error.stack"] = canonicalMiniStack(stack)
		}
		data, err := json.Marshal(event)
		if err != nil {
			panic(err)
		}
		out = append(out, string(data))
	}
	sort.Strings(out)
	return out
}

// canonicalMiniStack canonicalizes a stack as utils.GetStacktrace writes it:
// a function line and a tab-indented location line for each frame, innermost
// first.
func canonicalMiniStack(stack string) string {
	lines := strings.Split(stack, "\n")
	sdkLines := map[int]bool{}
	for i, line := range lines {
		for _, prefix := range []string{"github.com/DataDog/dd-trace-go/v2/internal/civisibility/", "github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/"} {
			if strings.HasPrefix(line, prefix) {
				sdkLines[i] = strings.HasPrefix(prefix, "github.com/DataDog/dd-trace-go/")
				lines[i] = "ci-runtime/" + strings.TrimPrefix(line, prefix)
				if i+1 < len(lines) {
					for _, sourceRoot := range []string{"/internal/civisibility/", "/internal/thirdparty/dd-trace-go/civisibility/"} {
						if offset := strings.Index(lines[i+1], sourceRoot); offset >= 0 {
							lines[i+1] = "\tinternal/civisibility/" + lines[i+1][offset+len(sourceRoot):]
							if strings.HasPrefix(prefix, "github.com/DataDog/ddtest/ddto/") {
								function := strings.TrimPrefix(lines[i], "ci-runtime/")
								location := strings.TrimPrefix(lines[i+1], "\tinternal/civisibility/")
								lines[i+1] = "\tinternal/civisibility/" + canonicalMiniCallSite(function, location)
							}
							break
						}
					}
				}
			}
		}
	}
	var frames []stackFrame
	var starts []int
	for i := 0; i+1 < len(lines); i++ {
		if lines[i] != "" && !strings.HasPrefix(lines[i], "\t") && strings.HasPrefix(lines[i+1], "\t") {
			frames = append(frames, stackFrame{
				function: strings.TrimPrefix(lines[i], "ci-runtime/"),
				location: strings.TrimPrefix(lines[i+1], "\tinternal/civisibility/"),
				sdk:      sdkLines[i],
			})
			starts = append(starts, i)
			i++
		}
	}
	dropped := map[int]bool{}
	for frame, drop := range sdkSplitFrames(frames, false) {
		if drop {
			dropped[starts[frame]], dropped[starts[frame]+1] = true, true
		}
	}
	var kept []string
	for i, line := range lines {
		if !dropped[i] {
			kept = append(kept, line)
		}
	}
	return strings.Join(kept, "\n")
}

// These calls moved with cleanup-aware shutdown, the fuzz lifecycle port and
// the split of test functions. Match both the function and its exact
// location; other frames stay strict. miniCall and sdkCall are the calls at
// those lines.
//
// Where testing's tRunner or the retry runner's attempt owner (runner) calls
// an instrumented test function, the function runs up to the user's body and
// the runner calls the body itself. The SDK frames of the closures that call
// the body there (split) are not in Mini's stacks; see sdkSplitFrames. A
// site with splitAboveSplit is split only where it calls another split frame:
// runRetryAttemptBody calls the instrumented function in the parent, but the
// user's own test function in a process retry child, where Mini's stack keeps
// it too.
type adaptedCallSite struct {
	function, mini, miniCall, sdk, sdkCall string
	split, runner, splitAboveSplit         bool
}

var adaptedMiniCallSites = []adaptedCallSite{
	{function: "integrations/gotesting.applyAdditionalFeaturesToTestFunc.func2", mini: "integrations/gotesting/instrumentation.go:779", miniCall: "runTestWithRetry(&runTestWithRetryOptions{", sdk: "integrations/gotesting/instrumentation.go:775", sdkCall: "runTestWithRetry(&runTestWithRetryOptions{"},
	{function: "integrations/gotesting.runTestWithRetry", mini: "integrations/gotesting/instrumentation.go:1015", miniCall: "runRetryAttemptCapabilityFallback(options, \"selected_subtest_fresh_layout_unavailable\")", sdk: "integrations/gotesting/instrumentation.go:1011", sdkCall: "runRetryAttemptCapabilityFallback(options, \"selected_subtest_fresh_layout_unavailable\")"},
	{function: "integrations/gotesting.runRetryAttemptCapabilityFallback", mini: "integrations/gotesting/instrumentation.go:1142", miniCall: "options.targetFunc(options.t)", sdk: "integrations/gotesting/instrumentation.go:1138", sdkCall: "options.targetFunc(options.t)"},
	{function: "integrations/gotesting.(*M).executeInternalTest.func1", mini: "integrations/gotesting/testing.go:752", miniCall: "body(t)", sdk: "integrations/gotesting/testing.go:864", sdkCall: "testInfo.originalFunc(t)", split: true},
	{function: "integrations/gotesting.instrumentTestingTFuncWithSourceOptions.func1.1", mini: "integrations/gotesting/instrumentation_orchestrion.go:283", miniCall: "body(currentT)", sdk: "integrations/gotesting/instrumentation_orchestrion.go:424", sdkCall: "f(currentT)", split: true},
	{function: "integrations/gotesting.instrumentTestingTFuncWithSourceOptions.func1", mini: "integrations/gotesting/instrumentation_orchestrion.go:501", miniCall: "wrappedFunc(t)", sdk: "integrations/gotesting/instrumentation_orchestrion.go:430", sdkCall: "wrappedFunc(t)", split: true},
	{function: "integrations/gotesting.wrapWithAdditionalFeatureMetadata.func1", mini: "integrations/gotesting/instrumentation.go:617", miniCall: "f(t)", sdk: "integrations/gotesting/instrumentation.go:614", sdkCall: "f(t)", split: true},
	{function: "integrations/gotesting.runRetryAttemptBody", mini: "integrations/gotesting/retry_attempt_runner.go:494", miniCall: "target(t)", sdk: "integrations/gotesting/retry_attempt_runner.go:452", sdkCall: "target(t)", split: true, splitAboveSplit: true},
	{function: "integrations/gotesting.runFreshRetryAttemptOwner", mini: "integrations/gotesting/retry_attempt_runner.go:243", miniCall: "runRetryAttemptBody(attempt, t, target)", sdk: "integrations/gotesting/retry_attempt_runner.go:202", sdkCall: "runRetryAttemptBody(attempt, t, target)", runner: true},
	{function: "integrations/gotesting.runFreshRetryAttemptOwner", mini: "integrations/gotesting/retry_attempt_runner.go:235", miniCall: "body(t)", sdk: "integrations/gotesting/retry_attempt_runner.go:202", sdkCall: "runRetryAttemptBody(attempt, t, target)", runner: true},
}

// A stackFrame is a frame of a canonical stack, with its function and
// location relative to the runtime's namespace and source root. function is
// empty in a list of locations, such as Testify's assertion traces.
type stackFrame struct {
	function, location string
	// sdk is set for the pinned SDK's frames.
	sdk bool
}

// fuzzSeedBody is the closure through which instrumentTestingFuzzFunc calls a
// fuzz seed's function, in the SDK and in Mini.
const fuzzSeedBody = "integrations/gotesting.instrumentTestingFuzzFunc.func1.1"

// sdkSplitFrames reports which of frames, innermost first, are SDK frames
// that Mini's split of test functions removes: a split call site whose caller
// is a runner or another such frame. Mini's own frames stay, so an extra
// frame in Mini's stack still fails a comparison. endsAtRunner is for a list
// that ends at the frame a runner calls, as Testify's assertion traces stop
// before tRunner. No runner splits a fuzz seed, so a frame that calls a
// seed's body is not a split frame, even where the retry runner calls it.
func sdkSplitFrames(frames []stackFrame, endsAtRunner bool) []bool {
	split := func(i int, selected func(adaptedCallSite) bool) bool {
		callsSeedBody := i > 0 && frames[i-1].function == fuzzSeedBody
		return frames[i].sdk && !callsSeedBody && atSDKCallSite(frames[i], func(site adaptedCallSite) bool {
			return site.split && selected(site)
		})
	}
	drop := make([]bool, len(frames))
	for i := len(frames) - 1; i >= 0; i-- {
		calledByRunner := endsAtRunner
		if i+1 < len(frames) {
			calledByRunner = drop[i+1] || runnerFrame(frames[i+1])
		}
		callsSplitFrame := i > 0 && split(i-1, func(adaptedCallSite) bool { return true })
		drop[i] = calledByRunner && split(i, func(site adaptedCallSite) bool {
			return callsSplitFrame || !site.splitAboveSplit
		})
	}
	return drop
}

func runnerFrame(frame stackFrame) bool {
	return frame.function == "testing.tRunner" || atSDKCallSite(frame, func(site adaptedCallSite) bool { return site.runner })
}

// atSDKCallSite reports whether frame is at the SDK location of a call site
// that selected accepts.
func atSDKCallSite(frame stackFrame, selected func(adaptedCallSite) bool) bool {
	for _, site := range adaptedMiniCallSites {
		if selected(site) && frame.location == site.sdk && (frame.function == "" || frame.function == site.function) {
			return true
		}
	}
	return false
}

// Keep the strict exception table tied to actual user-body calls. A moved call
// must update this table; normalizing an adjacent arbitrary frame is not valid.
func TestAdaptedMiniBodyCallSitesMatchSource(t *testing.T) {
	out, stderr, code := command(t, filepath.Join("..", "testdata", "fixture"), testEnv("GOWORK=off"), "go", "list", "-m", "-json", "github.com/DataDog/dd-trace-go/v2")
	var module struct{ Dir, Version string }
	if code != 0 || json.Unmarshal([]byte(out), &module) != nil || module.Version != sdkVersion || module.Dir == "" {
		t.Fatalf("SDK source unavailable or unpinned: %s\n%s", out, stderr)
	}
	for _, site := range adaptedMiniCallSites {
		for _, source := range []struct{ root, location, call string }{
			{filepath.Join("..", "internal", "thirdparty", "dd-trace-go", "civisibility"), site.mini, site.miniCall},
			{filepath.Join(module.Dir, "internal", "civisibility"), site.sdk, site.sdkCall},
		} {
			name, number, ok := strings.Cut(source.location, ":")
			line, err := strconv.Atoi(number)
			if !ok || err != nil {
				t.Fatal(source.location)
			}
			data, err := os.ReadFile(filepath.Join(source.root, filepath.FromSlash(name)))
			if err != nil {
				t.Fatal(err)
			}
			lines := strings.Split(string(data), "\n")
			if line < 1 || line > len(lines) || strings.TrimSpace(lines[line-1]) != source.call {
				t.Fatalf("%s at %s no longer points to %s", source.location, source.root, source.call)
			}
		}
	}
}

func canonicalMiniCallSite(function, location string) string {
	for _, site := range adaptedMiniCallSites {
		if function == site.function && location == site.mini {
			return site.sdk
		}
	}
	return location
}

// Testify's Error Trace section contains file locations without function names.
// Only that section may use the exact source-only mapping.
func canonicalMiniAssertionLocation(location string) string {
	for _, site := range adaptedMiniCallSites {
		if location == site.mini {
			return site.sdk
		}
	}
	return location
}

func TestCanonicalMiniStackMapsOnlyAdaptedCallSite(t *testing.T) {
	sdk := "github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting.(*M).executeInternalTest.func1\n\t/sdk/internal/civisibility/integrations/gotesting/testing.go:864\nexample.com/app.TestFailure\n\t/work/app_test.go:17"
	mini := "github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/integrations/gotesting.(*M).executeInternalTest.func1\n\t/poc/internal/thirdparty/dd-trace-go/civisibility/integrations/gotesting/testing.go:752\nexample.com/app.TestFailure\n\t/work/app_test.go:17"
	want := canonicalMiniStack(sdk)
	if canonicalMiniStack(mini) != want {
		t.Fatal("adapted call site was not mapped to the pinned SDK")
	}
	for _, changed := range []string{strings.ReplaceAll(mini, "testing.go:752", "testing.go:753"), strings.ReplaceAll(mini, "app_test.go:17", "app_test.go:18"), strings.ReplaceAll(mini, "executeInternalTest.func1", "executeInternalTest.func2")} {
		if canonicalMiniStack(changed) == want {
			t.Fatal("canonicalization hid a different location or function")
		}
	}
}

// The SDK's split frames go where a runner calls them; Mini's frames stay.
func TestCanonicalMiniStackDropsSDKSplitFrames(t *testing.T) {
	sdkFrame := func(function, location string) string {
		return "github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting." + function + "\n\t/sdk/internal/civisibility/integrations/gotesting/" + location + "\n"
	}
	miniFrame := func(function, location string) string {
		return "github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/integrations/gotesting." + function + "\n\t/poc/internal/thirdparty/dd-trace-go/civisibility/integrations/gotesting/" + location + "\n"
	}
	test := "example.com/app.TestFailure\n\t/work/app_test.go:17\n"
	subtest := "example.com/app.TestFailure.func1\n\t/work/app_test.go:21\n"
	tRunner := "testing.tRunner\n\t/goroot/src/testing/testing.go:1792\n"
	goexit := "runtime.goexit\n\t/goroot/src/runtime/asm_arm64.s:1268\n"
	runSubtest := sdkFrame("instrumentTestingTFuncWithSourceOptions.func1.1", "instrumentation_orchestrion.go:424")
	instrumentedSubtest := sdkFrame("instrumentTestingTFuncWithSourceOptions.func1", "instrumentation_orchestrion.go:430")
	instrumentedTest := sdkFrame("(*M).executeInternalTest.func1", "testing.go:864")
	// A process retry child runs the user's test function below the attempt
	// body, in the SDK and in Mini.
	childAttempt := sdkFrame("runRetryAttemptBody", "retry_attempt_runner.go:452") + sdkFrame("runFreshRetryAttemptOwner", "retry_attempt_runner.go:202")
	for _, c := range []struct{ name, sdk, mini string }{
		{"test", test + instrumentedTest + tRunner + goexit, test + tRunner + goexit},
		{"subtest", subtest + runSubtest + instrumentedSubtest + tRunner, subtest + tRunner},
		{"metadata wrapper", subtest + runSubtest + sdkFrame("wrapWithAdditionalFeatureMetadata.func1", "instrumentation.go:614") + instrumentedSubtest + tRunner, subtest + tRunner},
		{"retry attempt", test + instrumentedTest + sdkFrame("runRetryAttemptBody", "retry_attempt_runner.go:452") + sdkFrame("runFreshRetryAttemptOwner", "retry_attempt_runner.go:202") + goexit,
			test + miniFrame("runFreshRetryAttemptOwner", "retry_attempt_runner.go:235") + goexit},
		{"process retry child", test + childAttempt + goexit,
			test + miniFrame("runRetryAttemptBody", "retry_attempt_runner.go:494") + miniFrame("runFreshRetryAttemptOwner", "retry_attempt_runner.go:243") + goexit},
		{"retry wrapper of a subtest",
			subtest + runSubtest + sdkFrame("runRetryAttemptCapabilityFallback", "instrumentation.go:1138") + sdkFrame("runTestWithRetry", "instrumentation.go:1011") + sdkFrame("applyAdditionalFeaturesToTestFunc.func2", "instrumentation.go:775") + instrumentedSubtest + tRunner,
			subtest + miniFrame("instrumentTestingTFuncWithSourceOptions.func1.1", "instrumentation_orchestrion.go:283") + miniFrame("runRetryAttemptCapabilityFallback", "instrumentation.go:1142") + miniFrame("runTestWithRetry", "instrumentation.go:1015") + miniFrame("applyAdditionalFeaturesToTestFunc.func2", "instrumentation.go:779") + tRunner},
	} {
		if got, want := canonicalMiniStack(c.mini), canonicalMiniStack(c.sdk); got != want {
			t.Errorf("%s: Mini's stack differs from the SDK's without its split frames:\n%s\n%s", c.name, got, want)
		}
	}
	unsplit := test + miniFrame("(*M).executeInternalTest.func1", "testing.go:752") + tRunner + goexit
	if canonicalMiniStack(unsplit) == canonicalMiniStack(test+instrumentedTest+tRunner+goexit) {
		t.Error("an extra frame of Mini's was hidden")
	}
	if canonicalMiniStack(test+miniFrame("runFreshRetryAttemptOwner", "retry_attempt_runner.go:235")+goexit) == canonicalMiniStack(test+childAttempt+goexit) {
		t.Error("dropped the attempt body frame of a process retry child")
	}
	// A fuzz seed's instrumented function is not called by a runner.
	seed := subtest + instrumentedSubtest + sdkFrame("instrumentTestingFuzzFunc.func1", "instrumentation_orchestrion.go:168") + tRunner
	if !strings.Contains(canonicalMiniStack(seed), "instrumentation_orchestrion.go:430") {
		t.Error("dropped an SDK frame that no runner calls")
	}
	// The retry runner calls a seed's instrumented function, which calls the
	// seed's body itself, in the SDK and in Mini.
	seedBody := "example.com/app.FuzzFailure.func1\n\t/work/app_test.go:30\nreflect.Value.call\n\t/goroot/src/reflect/value.go:586\nreflect.Value.Call\n\t/goroot/src/reflect/value.go:369\n"
	retriedSeed := seedBody + sdkFrame("instrumentTestingFuzzFunc.func1.1", "instrumentation_orchestrion.go:166") + runSubtest +
		sdkFrame("runRetryAttemptBody", "retry_attempt_runner.go:452") + sdkFrame("runFreshRetryAttemptOwner", "retry_attempt_runner.go:202") + goexit
	miniRetriedSeed := seedBody + miniFrame("instrumentTestingFuzzFunc.func1.1", "instrumentation_orchestrion.go:166") +
		miniFrame("instrumentTestingTFuncWithSourceOptions.func1.1", "instrumentation_orchestrion.go:283") +
		miniFrame("runRetryAttemptBody", "retry_attempt_runner.go:494") + miniFrame("runFreshRetryAttemptOwner", "retry_attempt_runner.go:243") + goexit
	if got, want := canonicalMiniStack(miniRetriedSeed), canonicalMiniStack(retriedSeed); got != want {
		t.Errorf("dropped the SDK's frames of a seed that the retry runner runs:\n%s\n%s", got, want)
	}
}

// Canonicalization must be limited to the relocated library namespace/root.
func TestCanonicalMiniStackRetainsApplicationFrames(t *testing.T) {
	sdk := "github.com/DataDog/dd-trace-go/v2/internal/civisibility/utils.CaptureError()\n\t/cache/sdk/internal/civisibility/utils/error.go:42\nexample.com/app.TestFailure()\n\t/work/app_test.go:17"
	mini := "github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/utils.CaptureError()\n\t/work/poc/internal/thirdparty/dd-trace-go/civisibility/utils/error.go:42\nexample.com/app.TestFailure()\n\t/work/app_test.go:17"
	want := canonicalMiniStack(sdk)
	if got := canonicalMiniStack(mini); got != want {
		t.Fatalf("relocation mismatch:\n%s\n%s", want, got)
	}
	if !strings.Contains(want, "example.com/app.TestFailure()\n\t/work/app_test.go:17") {
		t.Fatal("application frame changed")
	}
	if canonicalMiniStack(strings.ReplaceAll(mini, "error.go:42", "error.go:43")) == want {
		t.Fatal("library source line was hidden")
	}
}

func TestMiniTestingCompatibility(t *testing.T) {
	dir, driver := prepareMiniFixture(t)
	bins := compileMiniPair(t, dir, driver)
	cases := []struct {
		name string
		args []string
	}{
		{"pass", []string{"-test.v", "-test.run=^Test(Pass|Skip|Skipf|SkipNow|Cleanup|Context|Parallel|Nested)$"}},
		{"count-shuffle", []string{"-test.count=2", "-test.shuffle=42", "-test.run=^Test(Pass|Cleanup|Parallel|Context|Nested)$"}},
		// Fuzz/Examples use the PR-specific reference in TestFuzzExampleParity.
		{"list", []string{"-test.list=TestPass"}},
		{"error", []string{"-test.run=^TestFailures$/^Error$", "-mode=fail"}},
		{"errorf", []string{"-test.run=^TestFailures$/^Errorf$", "-mode=fail"}},
		{"fail", []string{"-test.run=^TestFailures$/^Fail$", "-mode=fail"}},
		{"failnow", []string{"-test.run=^TestFailures$/^FailNow$", "-mode=fail"}},
		{"fatalf", []string{"-test.run=^TestFailures$/^Fatalf$", "-mode=fail"}},
		{"fatal", []string{"-test.run=^TestFailures$/^Fatal$", "-mode=fail"}},
		{"helper", []string{"-test.run=^TestHelper$", "-mode=fail"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			for _, enabled := range []bool{false, true} {
				want := execute(t, dir, bins[0], tc.args, enabled, false)
				want.wireEvents = withPortedEmptySession(want.wireEvents)
				want.events = normalizedEvents(want.wireEvents)
				got := execute(t, dir, bins[1], tc.args, enabled, false)
				assertMiniEquivalent(t, want, got)
				assertMiniCIAttributes(t, want.wireEvents, got.wireEvents)
				if got.out != want.out {
					t.Fatalf("native output differs\nSDK:%s\nMINI:%s", want.out, got.out)
				}
				if enabled && tc.name != "list" && len(got.events) == 0 {
					t.Fatal("no actual CI events")
				}
			}
		})
	}
	t.Run("abnormal-exits", func(t *testing.T) {
		for _, mode := range []string{"panic", "goexit", "timeout"} {
			args := []string{"-test.run=^Test" + strings.ToUpper(mode[:1]) + mode[1:] + "$", "-mode=" + mode}
			if mode == "goexit" {
				args[0] = "-test.run=^TestGoexit$"
			}
			if mode == "timeout" {
				args = append(args, "-test.timeout=50ms")
			}
			for _, enabled := range []bool{false, true} {
				want := execute(t, dir, bins[0], args, enabled, false)
				got := execute(t, dir, bins[1], args, enabled, false)
				marker := map[string]string{"panic": "fixture panic", "goexit": "runtime.Goexit", "timeout": "test timed out"}[mode]
				if got.code == 0 || got.code != want.code || !strings.Contains(got.stderr, marker) {
					t.Fatalf("abnormal exit missing: %d/%d %s", got.code, want.code, got.stderr)
				}
				if mode == "timeout" && enabled {
					// The SDK loses the events of a process that testing's
					// -timeout ends; Mini sends them before testing panics.
					if len(want.events) != 0 || !reportsTimedOutTest(got.wireEvents, "TestTimeout") {
						t.Fatalf("timeout events: SDK %v, Mini %v", want.events, got.events)
					}
					continue
				}
				assertMiniEquivalent(t, want, got)
				assertMiniCIAttributes(t, want.wireEvents, got.wireEvents)
			}
		}
	})
	t.Run("benchmarks", func(t *testing.T) {
		args := []string{"-test.run=^$", "-test.bench=BenchmarkWork", "-test.benchtime=1x"}
		want := execute(t, dir, bins[0], args, true, false)
		got := execute(t, dir, bins[1], args, true, false)
		assertMiniEquivalent(t, want, got)
		if got.code != 0 || len(got.events) == 0 {
			t.Fatal("benchmark not instrumented")
		}
		// Patterns for sub-benchmark names select them as without ddto. The
		// pinned SDK renames the level that they match, so it ran no child
		// for the first and panicked for the second.
		for _, selection := range [][]string{{"-test.bench=^BenchmarkWork$/^child$"}, {"-test.bench=BenchmarkWork", "-test.skip=^BenchmarkWork$/^child$"}} {
			args := append([]string{"-test.run=^$", "-test.benchtime=1x"}, selection...)
			native := execute(t, dir, bins[1], args, false, false)
			got := execute(t, dir, bins[1], args, true, false)
			if got.code != native.code || strings.Contains(got.stderr, "panic") || strings.Contains(native.out, "BenchmarkWork/child") != strings.Contains(got.out, "BenchmarkWork/child") {
				t.Fatalf("%v: exit %d (native %d)\n%s\n%s", selection, got.code, native.code, got.out, got.stderr)
			}
		}
	})
	t.Run("process-retry", func(t *testing.T) {
		args := []string{"-test.run=^TestRetry$", "-mode=retry"}
		want := execute(t, dir, bins[0], args, true, true)
		got := execute(t, dir, bins[1], args, true, true)
		assertMiniEquivalent(t, want, got)
		if got.code != 0 || len(got.events) < 2 {
			t.Fatal("retry did not execute")
		}
	})
	for _, profile := range []string{"disabled", "quarantined", "attempt_to_fix", "efd", "itr"} {
		t.Run(profile, func(t *testing.T) {
			args := []string{"-test.run=^TestManaged$", "-mode=managed"}
			if profile == "attempt_to_fix" {
				args[1] = "-mode=fix"
			}
			if profile == "efd" {
				args = []string{"-test.run=^TestPass$"}
			}
			want := executeProfile(t, dir, bins[0], args, true, false, profile)
			got := executeProfile(t, dir, bins[1], args, true, false, profile)
			assertMiniEquivalent(t, want, got)
			assertMiniCIAttributes(t, want.wireEvents, got.wireEvents)
			if len(got.events) == 0 {
				t.Fatal("policy did not emit events")
			}
		})
	}
}
func TestMiniRaceAndCoverage(t *testing.T) {
	dir, driver := prepareMiniFixture(t)
	for _, flag := range []string{"-race", "-cover"} {
		t.Run(flag, func(t *testing.T) {
			flags := []string{flag}
			if flag == "-cover" {
				flags = append(flags, "-covermode=atomic", "-coverpkg=./...")
			}
			bins := compileMiniPair(t, dir, driver, flags...)
			args := []string{"-test.run=^Test(Pass|Cleanup|Context|Parallel|Nested)$"}
			want := execute(t, dir, bins[0], args, true, false)
			got := execute(t, dir, bins[1], args, true, false)
			assertMiniEquivalent(t, want, got)
			if got.code != 0 || len(got.events) == 0 || strings.Contains(got.stderr, "DATA RACE") {
				t.Fatalf("%s failed: %s", flag, got.stderr)
			}
		})
	}
}
func TestMiniPropagationExtractedBySDK(t *testing.T) {
	dir, _ := prepareMiniFixture(t)
	probe := filepath.Join(dir, "probe")
	if err := os.Mkdir(probe, 0700); err != nil {
		t.Fatal(err)
	}
	source := `package main
import (
 "context"
 "fmt"
 "github.com/DataDog/ddtest/ddto/propagation"
 "github.com/DataDog/dd-trace-go/v2/ddtrace/tracer"
)
func main(){
 parent,err:=propagation.New();if err!=nil{panic(err)}
 _=propagation.WithContext(context.Background(),parent)
 for _,format:=range []propagation.Format{propagation.W3C,propagation.Datadog}{
  carrier:=propagation.MapCarrier{};if err=propagation.Inject(parent,carrier,format);err!=nil{panic(err)}
  style:="tracecontext";if format==propagation.Datadog{style="datadog"}
  parser:=tracer.NewPropagator(&tracer.PropagatorConfig{ExtractStyle:style,InjectStyle:style,MaxTagsHeaderLen:512})
  extracted,err:=parser.Extract(tracer.TextMapCarrier(carrier));if err!=nil{panic(err)}
  if extracted.TraceIDBytes()!=parent.TraceID||extracted.SpanID()!=parent.SpanID{panic("lost remote parent identity")}
  fmt.Println(style,"accepted")
 }
}`
	if err := os.WriteFile(filepath.Join(probe, "main.go"), []byte(source), 0600); err != nil {
		t.Fatal(err)
	}
	out, stderr, code := command(t, dir, testEnv("DD_CIVISIBILITY_ENABLED=false"), "go", "run", "-mod=mod", "./probe")
	if code != 0 || !strings.Contains(out, "tracecontext accepted") || !strings.Contains(out, "datadog accepted") {
		t.Fatalf("SDK extraction: %d %s\n%s", code, out, stderr)
	}
}

func TestCanonicalMiniCallSitesRetainOtherLocations(t *testing.T) {
	for _, site := range []struct {
		function  string
		mini, sdk int
	}{
		{"instrumentTestingTFuncWithSourceOptions.func1.1", 283, 424},
		{"instrumentTestingTFuncWithSourceOptions.func1", 501, 430},
	} {
		function := "integrations/gotesting." + site.function
		location := fmt.Sprintf("integrations/gotesting/instrumentation_orchestrion.go:%d", site.mini)
		want := fmt.Sprintf("integrations/gotesting/instrumentation_orchestrion.go:%d", site.sdk)
		if got := canonicalMiniCallSite(function, location); got != want {
			t.Fatal(got, want)
		}
		if got := canonicalMiniCallSite(function+"Other", location); got != location {
			t.Fatal("changed function hidden")
		}
		if got := canonicalMiniCallSite(function, location+"0"); got != location+"0" {
			t.Fatal("changed line hidden")
		}
		sdk := "goroutine 1 [running]:\ngithub.com/DataDog/dd-trace-go/v2/internal/civisibility/" + function + "()\n\t/sdk/internal/civisibility/" + want + "\n"
		mini := "goroutine 1 [running]:\ngithub.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/" + function + "()\n\t/poc/internal/thirdparty/dd-trace-go/civisibility/" + location + "\n"
		if canonicalTestifyDiagnostic(sdk) != canonicalTestifyDiagnostic(mini) {
			t.Fatal("Testify diagnostic lost exact call-site mapping")
		}
		if canonicalTestifyDiagnostic(sdk) == canonicalTestifyDiagnostic(strings.ReplaceAll(mini, location, location+"0")) {
			t.Fatal("Testify diagnostic hid an unknown line")
		}
	}
}

func TestTestifyMovedCallSitesInFormattedDiagnostics(t *testing.T) {
	// Testify prints stacks with the test logger's indentation, and assertion
	// traces list source locations without function names.
	sdkPrefix := "/sdk/internal/civisibility/"
	miniPrefix := "/poc/internal/thirdparty/dd-trace-go/civisibility/"
	file := "integrations/gotesting/instrumentation_orchestrion.go:"
	sdk := "test panicked: fixture\n    goroutine 12 [running]:\n    github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting.instrumentTestingTFuncWithSourceOptions.func1(0x123)\n    \t" + sdkPrefix + file + "430 +0x123\n"
	mini := strings.ReplaceAll(sdk, "github.com/DataDog/dd-trace-go/v2/internal/civisibility/", "github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/")
	mini = strings.ReplaceAll(strings.ReplaceAll(mini, sdkPrefix, miniPrefix), file+"430", file+"501")
	if canonicalTestifyDiagnostic(sdk) != canonicalTestifyDiagnostic(mini) {
		t.Error("indented stack mapping lost")
	}
	retry := "integrations/gotesting/instrumentation.go:"
	sdk = "\n\tError Trace:\t/work/app_test.go:18\n\t            \t\t\t\t" + sdkPrefix + retry + "1011\n\tError:      \tfixture failed"
	mini = strings.ReplaceAll(strings.ReplaceAll(sdk, sdkPrefix, miniPrefix), retry+"1011", retry+"1015")
	if canonicalTestifyDiagnostic(sdk) != canonicalTestifyDiagnostic(mini) {
		t.Error("formatted assertion source mapping lost")
	}
	for _, changed := range []string{strings.ReplaceAll(mini, retry+"1015", retry+"1016"), strings.ReplaceAll(mini, "app_test.go:18", "app_test.go:19"), strings.ReplaceAll(mini, "fixture failed", "different failure")} {
		if canonicalTestifyDiagnostic(sdk) == canonicalTestifyDiagnostic(changed) {
			t.Error("formatted assertion erased a real difference")
		}
	}
	text := "message references " + miniPrefix + file + "501"
	if !strings.Contains(canonicalTestifyDiagnostic(text), file+"501") {
		t.Error("rewrote arbitrary message text")
	}
}

// The SDK's split frames go from Testify's stacks and assertion traces where
// a runner calls them; Mini's frames stay.
func TestTestifyDiagnosticsDropSDKSplitFrames(t *testing.T) {
	sdkFrame := func(function, line string) string {
		return "    github.com/DataDog/dd-trace-go/v2/internal/civisibility/integrations/gotesting." + function + "(0x123)\n    \t/sdk/internal/civisibility/integrations/gotesting/instrumentation_orchestrion.go:" + line + " +0x123\n"
	}
	miniFrame := func(function, line string) string {
		return "    github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/integrations/gotesting." + function + "(0x123)\n    \t/poc/internal/thirdparty/dd-trace-go/civisibility/integrations/gotesting/instrumentation_orchestrion.go:" + line + " +0x123\n"
	}
	head := "test panicked: fixture\n    goroutine 12 [running]:\n    example.com/app.TestFailure.func1(0x123)\n    \t/work/app_test.go:21 +0x1f\n"
	tail := "    testing.tRunner(0x1, 0x2)\n    \t/goroot/src/testing/testing.go:1792 +0x123\n    created by testing.(*T).Run in goroutine 1\n    \t/goroot/src/testing/testing.go:1851 +0x123\n"
	sdkStack := head + sdkFrame("instrumentTestingTFuncWithSourceOptions.func1.1", "424") + sdkFrame("instrumentTestingTFuncWithSourceOptions.func1", "430") + tail
	if got, want := canonicalTestifyDiagnostic(head+tail), canonicalTestifyDiagnostic(sdkStack); got != want {
		t.Errorf("Mini's stack differs from the SDK's without its split frames:\n%s\n%s", got, want)
	}
	unsplit := head + miniFrame("instrumentTestingTFuncWithSourceOptions.func1.1", "283") + miniFrame("instrumentTestingTFuncWithSourceOptions.func1", "501") + tail
	if canonicalTestifyDiagnostic(unsplit) == canonicalTestifyDiagnostic(sdkStack) {
		t.Error("Mini's frames were dropped from a stack")
	}

	traceLine := "\n\t            \t\t\t\t/sdk/internal/civisibility/integrations/gotesting/instrumentation_orchestrion.go:"
	sdkTrace := "\n\tError Trace:\t/work/app_test.go:21" + traceLine + "424" + traceLine + "430\n\tError:      \tfixture failed"
	miniTrace := "\n\tError Trace:\t/work/app_test.go:21\n\tError:      \tfixture failed"
	if got, want := canonicalTestifyDiagnostic(miniTrace), canonicalTestifyDiagnostic(sdkTrace); got != want {
		t.Errorf("Mini's assertion trace differs from the SDK's without its split frames:\n%q\n%q", got, want)
	}
	unsplitTrace := strings.NewReplacer("/sdk/internal/civisibility/", "/poc/internal/thirdparty/dd-trace-go/civisibility/", ".go:424", ".go:283", ".go:430", ".go:501").Replace(sdkTrace)
	if canonicalTestifyDiagnostic(unsplitTrace) == canonicalTestifyDiagnostic(sdkTrace) {
		t.Error("Mini's frames were dropped from an assertion trace")
	}
	// A fuzz seed's instrumented function is not called by a runner.
	seed := strings.Replace(sdkTrace, "\n\tError:", traceLine+"168\n\tError:", 1)
	if !strings.Contains(canonicalTestifyDiagnostic(seed), "instrumentation_orchestrion.go:430") {
		t.Error("dropped an SDK frame that no runner calls")
	}
}

// Testify's stack paging lists frames below the test function, depending on
// the stack's depth; only the CI runtime's lines among them are compared.
func TestTestifyTraceDropsPagingLines(t *testing.T) {
	line := func(location string) string { return "\n\t            \t\t\t\t" + location }
	sdkLine := func(number string) string {
		return line("/sdk/internal/civisibility/integrations/gotesting/instrumentation_orchestrion.go:" + number)
	}
	trace := func(lines ...string) string {
		return "\n\tError Trace:\t/work/app_test.go:18" + strings.Join(lines, "") + "\n\tError:      \tfixture failed"
	}
	goexit := line("/goroot/src/runtime/asm_arm64.s:1039")
	sdk := trace(sdkLine("424"), sdkLine("430"))
	for _, c := range []struct{ name, mini, sdk string }{
		{"runtime.goexit", trace(goexit), sdk},
		{"reflect and testify", trace(), trace(line("/goroot/src/reflect/value.go:581"), line("/mod/github.com/stretchr/testify@v1.11.1/suite/suite.go:115"), sdkLine("424"), sdkLine("430"))},
	} {
		if got, want := canonicalTestifyDiagnostic(c.mini), canonicalTestifyDiagnostic(c.sdk); got != want {
			t.Errorf("%s: %q\n%q", c.name, got, want)
		}
	}
	for _, changed := range []string{
		strings.Replace(trace(goexit), "app_test.go:18", "app_test.go:19", 1),
		trace(line("/poc/internal/thirdparty/dd-trace-go/civisibility/integrations/gotesting/retry_attempt_runner.go:235")),
		strings.Replace(trace(), "\tError Trace:\t", "\tError Trace:\t/work/helper.go:5"+line(""), 1),
	} {
		if canonicalTestifyDiagnostic(changed) == canonicalTestifyDiagnostic(sdk) {
			t.Errorf("hid a difference: %q", changed)
		}
	}
}

// reportsTimedOutTest reports whether events contain a session and name's
// test failed by testing's -timeout.
func reportsTimedOutTest(events []map[string]any, name string) bool {
	session, test := false, false
	for _, event := range events {
		content, _ := event["content"].(map[string]any)
		meta, _ := content["meta"].(map[string]any)
		switch event["type"] {
		case "test_session_end":
			session = meta["test.status"] == "fail"
		case "test":
			test = test || meta["test.name"] == name && meta["test.status"] == "fail" && meta["error.type"] == "timeout"
		}
	}
	return session && test
}
