package gotesting

import (
	"testing"

	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/integrations"
	"github.com/DataDog/ddtest/ddto/internal/thirdparty/dd-trace-go/civisibility/integrations/gotesting/coverage"
)

// openLineCoverageWindow opens the line coverage window of the test execution
// that t runs, when the execution collects coverage. The window closes in a
// cleanup that t registers before the test body runs, so it runs after the
// body's cleanups and after the subtests end.
func openLineCoverageWindow(t *testing.T, suite integrations.TestSuite, test integrations.Test, execMeta *testExecutionMetadata) {
	if !shouldCollectExecutionCoverage(true, execMeta) {
		return
	}
	if window := coverage.OpenLineCoverageWindow(); window != nil {
		t.Cleanup(func() { window.Close(suite.SuiteID(), test.TestID()) })
	}
}

// instrumentTestingParallelWait releases the line coverage slot of the test
// while it waits in t.Parallel, and returns the function that takes a slot
// again when the wait ends.
func instrumentTestingParallelWait(*testing.T) (resume func()) {
	return coverage.PauseLineCoverageWindow()
}
