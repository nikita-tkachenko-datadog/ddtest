package gotesting

import (
	"testing"

	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/integrations"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/integrations/gotesting/coverage"
)

// openLineCoverageWindow opens the line coverage window of the test execution
// that tb runs, when the execution collects coverage. The window closes in a
// cleanup that tb registers before the test body runs, so it runs after the
// body's cleanups and after the subtests end.
func openLineCoverageWindow(tb testing.TB, suite integrations.TestSuite, test integrations.Test, execMeta *testExecutionMetadata) {
	if window := openExecutionLineCoverageWindow(execMeta); window != nil {
		tb.Cleanup(func() { window.Close(suite.SuiteID(), test.TestID()) })
	}
}

// openExecutionLineCoverageWindow opens the line coverage window of a test
// execution on the calling goroutine. It returns nil when the execution does
// not collect coverage, or when line coverage is off.
func openExecutionLineCoverageWindow(execMeta *testExecutionMetadata) *coverage.LineCoverageWindow {
	if !shouldCollectExecutionCoverage(true, execMeta) {
		return nil
	}
	return coverage.OpenLineCoverageWindow()
}

// instrumentTestingParallelWait releases the line coverage slot of the test
// while it waits in t.Parallel, and returns the function that takes a slot
// again when the wait ends.
func instrumentTestingParallelWait(*testing.T) (resume func()) {
	return coverage.PauseLineCoverageWindow()
}
