package instrument

import (
	"strings"
	"testing"
)

// Only a build with line coverage edits T.Parallel to give up the test's slot
// while it waits: once, after the early return of a test that does not wait.
func TestTransformParallelWait(t *testing.T) {
	sources := toolchainTesting(t)
	for _, parallelWait := range []bool{false, true} {
		edited, err := TransformWithOptions(sources, TestingOptions{ParallelWait: parallelWait})
		if err != nil {
			t.Fatal(err)
		}
		if edited.ParallelWait != parallelWait {
			t.Fatalf("parallel wait %t: reported %t", parallelWait, edited.ParallelWait)
		}
		calls := 0
		for _, src := range edited.Files {
			body := string(src)
			calls += strings.Count(body, "defer "+miniParallelWaitHook.Call+"(")
			if i := strings.Index(body, "defer "+miniParallelWaitHook.Call+"("); i >= 0 && !strings.Contains(body[max(0, i-200):i], "if __dd_civisibility_instrumentTestingParallel(") {
				t.Fatalf("the parallel wait is not right after the early return:\n%s", body[max(0, i-200):i+100])
			}
		}
		want := 0
		if parallelWait {
			want = 1
		}
		if calls != want {
			t.Fatalf("parallel wait %t: %d deferred hook calls, want %d", parallelWait, calls, want)
		}
		hooks := MiniHooks(edited.ParallelStop, edited.Timeout, edited.ParallelWait, edited.TestBody)
		if got := strings.Contains(hooks, miniParallelWaitHook.Call); got != parallelWait {
			t.Fatalf("parallel wait %t: hooks declare it: %t", parallelWait, got)
		}
	}
}
