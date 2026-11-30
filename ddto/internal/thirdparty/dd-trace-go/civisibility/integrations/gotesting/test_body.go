package gotesting

import (
	"runtime"
	"sync"
	"testing"
	"unsafe"
)

// A testBodySplit runs an instrumented test function up to the call of the
// user's body. It returns that body, nil when the test does not run it, and
// the function that finishes the test after the body: it gets what the
// body's panic recovered, or nil, and whether the body returned, and returns
// the value to panic with, or nil. finish is never nil.
//
// testing's tRunner, edited by ddtest instrument, and the retry runner call
// the body from their own frame, so the body's caller is the function that
// would call it without ddtest. Tests that count their frames or skip a fixed
// number of them then see the stack that go test gives them.
type testBodySplit func(t *testing.T) (body func(*testing.T), finish func(r any, returned bool) any)

// testBodyEntry is a split registered for an instrumented test function.
type testBodyEntry struct {
	// fn keeps the function alive, so that no other closure can get its
	// address while the entry exists.
	fn    func(*testing.T)
	split testBodySplit
	// once entries belong to one run of a subtest: the first taker removes it.
	once bool
}

// testBodies maps the address of an instrumented test function's closure to
// its testBodyEntry.
var testBodies sync.Map

// testFuncKey returns the address of f's closure, which identifies the
// instrumented function: each one is a distinct closure.
func testFuncKey(f func(*testing.T)) unsafe.Pointer {
	return *(*unsafe.Pointer)(unsafe.Pointer(&f))
}

// registerTestBody records split as f's.
func registerTestBody(f func(*testing.T), split testBodySplit, once bool) {
	testBodies.Store(testFuncKey(f), &testBodyEntry{fn: f, split: split, once: once})
}

// releaseTestBody removes f's once entry, if no runner took it. Other
// entries stay.
func releaseTestBody(f func(*testing.T)) {
	if f == nil {
		return
	}
	key := testFuncKey(f)
	if v, ok := testBodies.Load(key); ok && v.(*testBodyEntry).once {
		testBodies.CompareAndDelete(key, v)
	}
}

// registeredTestBody returns f's split, or nil, and whether it is a once
// entry. It leaves the entry registered.
func registeredTestBody(f func(*testing.T)) (split testBodySplit, once bool) {
	if f == nil {
		return nil, false
	}
	if v, ok := testBodies.Load(testFuncKey(f)); ok {
		entry := v.(*testBodyEntry)
		return entry.split, entry.once
	}
	return nil, false
}

// takeTestBody returns f's split, or nil. It removes a once entry.
func takeTestBody(f func(*testing.T)) testBodySplit {
	if f == nil {
		return nil
	}
	key := testFuncKey(f)
	v, ok := testBodies.Load(key)
	if !ok {
		return nil
	}
	entry := v.(*testBodyEntry)
	if entry.once && !testBodies.CompareAndDelete(key, v) {
		return nil
	}
	return entry.split
}

// splitTestFunc runs f up to its body when f has a split, as takeTestBody
// selects it. Otherwise it returns f as the body and a finish that only
// passes a panic on.
func splitTestFunc(t *testing.T, f func(*testing.T)) (body func(*testing.T), finish func(any, bool) any) {
	if split := takeTestBody(f); split != nil {
		return split(t)
	}
	return f, passTestPanic
}

// passTestPanic is the finish of a test function without a split: the panic
// goes on as it would through the function.
func passTestPanic(r any, _ bool) any {
	return r
}

// finishedTest is the finish of a test that its split has already finished.
func finishedTest(any, bool) any {
	return nil
}

// deferredCallStackSkip returns the number of frames that utils.GetStacktrace,
// called by the caller of this function, must skip to start at the panic or
// Goexit that is running deferred calls. The SDK calls GetStacktrace(1) from
// the deferred call itself. A finish can run below a runner's deferred call
// and a wrapper's finish, so a fixed count would keep their frames. Without a
// panic or Goexit in progress, it returns fallback.
func deferredCallStackSkip(fallback int) int {
	pcs := make([]uintptr, 64)
	frames := runtime.CallersFrames(pcs[:runtime.Callers(2, pcs)])
	for skip := 0; ; skip++ {
		frame, more := frames.Next()
		if frame.Function == "runtime.gopanic" || frame.Function == "runtime.Goexit" {
			return skip
		}
		if !more {
			return fallback
		}
	}
}

// withMetadataWrapperBody registers the split of wrapper, the closure that
// wrapWithAdditionalFeatureMetadata returns for f, when f has a split, and
// returns wrapper. The entry is a once entry when f's is.
func withMetadataWrapperBody(wrapper, f func(*testing.T), meta *additionalFeatureMetadata, suppressParentRetryMetadata, skipAfterRun bool) func(*testing.T) {
	if split, once := registeredTestBody(f); split != nil {
		registerTestBody(wrapper, func(t *testing.T) (func(*testing.T), func(any, bool) any) {
			return splitMetadataWrapper(t, f, meta, suppressParentRetryMetadata, skipAfterRun)
		}, once)
	}
	return wrapper
}

// splitMetadataWrapper is the split of the closure that
// wrapWithAdditionalFeatureMetadata returns: it does what the closure does
// before and after its call of f, around f's own split.
func splitMetadataWrapper(t *testing.T, f func(*testing.T), meta *additionalFeatureMetadata, suppressParentRetryMetadata, skipAfterRun bool) (func(*testing.T), func(any, bool) any) {
	execMeta := getTestMetadata(t)
	createdMetadata := false
	if execMeta == nil {
		execMeta = createTestMetadata(t, nil)
		createdMetadata = true
	}
	handedOff := false
	defer func() {
		if !handedOff && createdMetadata {
			deleteTestMetadata(t)
		}
	}()

	applyAdditionalFeatureMetadataToExecution(execMeta, meta)
	if suppressParentRetryMetadata {
		execMeta.suppressParentRetryMetadata = true
	}

	body, finishInner := splitTestFunc(t, f)
	handedOff = true
	return body, func(r any, returned bool) any {
		deletedMetadata := false
		defer func() {
			if createdMetadata && !deletedMetadata {
				deleteTestMetadata(t)
			}
		}()
		// The closure goes on after f only when f returns: the body returned
		// or f recovered its panic, and f's finish passed no panic on.
		if p := finishInner(r, returned); p != nil || r == nil && !returned {
			return p
		}
		if skipAfterRun || (execMeta.isDisabled && !execMeta.isAttemptToFix) {
			// As in the closure, the test event is already closed.
			execMeta.skipped.Store(1)
			if createdMetadata {
				deleteTestMetadata(t)
				deletedMetadata = true
			}
			t.SkipNow()
		}
		return nil
	}
}

// instrumentTestingTBody is the call that ddtest instrument puts in
// testing's tRunner in place of fn(t). For an instrumented test function, it
// runs the function up to its body and returns the body and the function
// that finishes it; tRunner calls both. For any other function it returns
// nil, nil, and tRunner calls fn as it would.
func instrumentTestingTBody(t *testing.T, fn func(*testing.T)) (func(*testing.T), func(any, bool) any) {
	split := takeTestBody(fn)
	if split == nil {
		return nil, nil
	}
	return split(t)
}

// instrumentTestingTRunBody is T.Run's call in a binary whose tRunner calls
// instrumentTestingTBody. It instruments f as instrumentTestingTFunc does,
// and registers the instrumented subtest's split for tRunner, once.
func instrumentTestingTRunBody(f func(*testing.T)) func(*testing.T) {
	handOff := &testBodyHandOff{}
	fn := instrumentTestingTFuncWithSourceOptions(f, nil, true, false, handOff)
	if handOff.fn != nil {
		registerTestBody(fn, handOff.split, true)
	}
	return fn
}

// A testBodyHandOff is the split of an instrumented subtest. The function
// itself runs up to the body and hands it over, so that its closures keep the
// names and lines that error stacks show when no runner splits it.
type testBodyHandOff struct {
	fn        func(*testing.T)
	requested bool
	body      func(*testing.T)
	finish    func(any, bool) any
}

// attach records fn as the function that h splits, and returns it.
func (h *testBodyHandOff) attach(fn func(*testing.T)) func(*testing.T) {
	if h != nil {
		h.fn = fn
	}
	return fn
}

// split runs h's function with a request for its body and returns what the
// function handed over.
func (h *testBodyHandOff) split(t *testing.T) (func(*testing.T), func(any, bool) any) {
	h.requested = true
	h.fn(t)
	body, finish := h.body, h.finish
	h.requested, h.body, h.finish = false, nil, nil
	if finish == nil {
		// The function did not take the request, so it ran the test itself.
		return nil, finishedTest
	}
	return body, finish
}

// take reports whether a split asked for the body, and clears the request.
func (h *testBodyHandOff) take() bool {
	if h == nil || !h.requested {
		return false
	}
	h.requested = false
	return true
}

// instrumentTestingTRunEnd is deferred by T.Run with the function that
// instrumentTestingTRunBody returned. tRunner has taken its split by then,
// unless T.Run returned before it started the subtest, as it does for a
// subtest that -run or -skip filters out.
func instrumentTestingTRunEnd(fn func(*testing.T)) {
	releaseTestBody(fn)
}
