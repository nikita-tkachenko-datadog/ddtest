package gotesting

import (
	"runtime"
	"strings"
	"testing"

	"github.com/DataDog/ddtest/ddto/internal/testassert/require"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/utils"
)

// A once entry belongs to its first taker. A permanent entry stays, and
// releaseTestBody removes only once entries.
func TestTestBodyRegistry(t *testing.T) {
	split := func(*testing.T) (func(*testing.T), func(any, bool) any) { return nil, finishedTest }
	once := func(*testing.T) {}
	permanent := func(*testing.T) {}
	t.Cleanup(func() {
		testBodies.Delete(testFuncKey(once))
		testBodies.Delete(testFuncKey(permanent))
	})
	registerTestBody(once, split, true)
	registerTestBody(permanent, split, false)
	if takeTestBody(once) == nil || takeTestBody(once) != nil {
		t.Fatal("a once entry was not taken exactly once")
	}
	if takeTestBody(permanent) == nil || takeTestBody(permanent) == nil {
		t.Fatal("a taker removed a permanent entry")
	}
	registerTestBody(once, split, true)
	releaseTestBody(once)
	releaseTestBody(permanent)
	if takeTestBody(once) != nil {
		t.Fatal("releaseTestBody kept a once entry")
	}
	if takeTestBody(permanent) == nil {
		t.Fatal("releaseTestBody removed a permanent entry")
	}
	plain := func(*testing.T) {}
	if body, finish := splitTestFunc(t, plain); body == nil || finish("panic", false) != "panic" {
		t.Fatal("a function without a split must be its own body, and its finish must pass the panic on")
	}
}

//go:noinline
func panicForStackTest() {
	panic("fixture")
}

// A finish that runs below a wrapper's finish and a runner's deferred call
// starts its stack where the panic or Goexit started, as the SDK's deferred
// call does.
func TestDeferredCallStackSkipStartsAtThePanic(t *testing.T) {
	var stack string
	finish := func() { stack = utils.GetStacktrace(deferredCallStackSkip(2)) }
	wrapperFinish := func() { finish() }
	func() {
		defer func() { _ = recover() }()
		defer func() { wrapperFinish() }()
		panicForStackTest()
	}()
	if first, _, _ := strings.Cut(stack, "\n"); !strings.HasSuffix(first, ".panicForStackTest") {
		t.Fatalf("the stack does not start at the panic:\n%s", stack)
	}

	goexitStack := make(chan string, 1)
	go func() {
		defer func() { goexitStack <- utils.GetStacktrace(deferredCallStackSkip(2)) }()
		runtime.Goexit()
	}()
	if first, _, _ := strings.Cut(<-goexitStack, "\n"); first != "runtime.Goexit" {
		t.Fatalf("the stack does not start at Goexit: %q", first)
	}

	if skip := deferredCallStackSkip(7); skip != 7 {
		t.Fatalf("without a panic or Goexit, got %d frames to skip instead of the fallback", skip)
	}
}

// The attempt owner records the same outcome when it calls the body that a
// target's split returns as when runRetryAttemptBody calls the target.
func TestFreshRetryAttemptOwnerRunsSplitBodies(t *testing.T) {
	panicToken := &struct{ value string }{"panic-token"}
	type outcome struct {
		failed, skipped, finished, done bool
		completion                      retryAttemptCompletionPhase
		checkpoint                      retryAttemptFailureCheckpointPhase
		terminals                       []retryAttemptTerminalKind
		cleanup                         retryAttemptCleanupObservation
		panicData, cleanupPanicData     any
	}
	run := func(t *testing.T, target func(*testing.T)) outcome {
		t.Helper()
		attempt, result, reason := runFreshRetryAttempt(t, target)
		require.Empty(t, reason)
		require.NotNil(t, attempt)
		defer attempt.cancelContexts()
		return outcome{result.failed, result.skipped, result.finished, result.done, result.completionPhase, result.failureCheckpointPhase,
			retryAttemptTerminalKinds(result.terminalTrace), result.cleanupObservation, result.panicData, result.cleanupPanicData}
	}
	for name, target := range map[string]func(*testing.T){
		"Fail":          func(local *testing.T) { local.Fail() },
		"FailNow":       func(local *testing.T) { local.FailNow() },
		"SkipNow":       func(local *testing.T) { local.SkipNow() },
		"bare Goexit":   func(*testing.T) { runtime.Goexit() },
		"panic":         func(*testing.T) { panic(panicToken) },
		"cleanup panic": func(local *testing.T) { local.Cleanup(func() { panic(panicToken) }) },
	} {
		t.Run(name, func(t *testing.T) {
			want := run(t, target)
			split := func(local *testing.T) { target(local) }
			registerTestBody(split, func(*testing.T) (func(*testing.T), func(any, bool) any) { return target, passTestPanic }, true)
			defer releaseTestBody(split)
			got := run(t, split)
			require.Nil(t, takeTestBody(split), "the attempt owner did not take the split")
			require.Equal(t, want, got)
			require.False(t, t.Failed(), "attempt failure must not mutate the original test")
		})
	}
}
