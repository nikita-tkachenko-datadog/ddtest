package runner

import "github.com/DataDog/ddtest/ddto/internal/instrument"

// Runtime selects the test event implementation. Mini is the default.
type Runtime string

const (
	SDK  Runtime = "sdk"
	Mini Runtime = "mini"
)

// hooksForRuntime returns testing's hooks. parallelStop reports that testing
// declares the counter Mini's in-process retries must balance, timeout that
// its -timeout alarm calls Mini's, and parallelWait that T.Parallel calls
// Mini's line coverage hook.
func hooksForRuntime(runtime Runtime, parallelStop, timeout, parallelWait bool) string {
	if runtime == Mini {
		return instrument.MiniHooks(parallelStop, timeout, parallelWait)
	}
	return instrument.Hooks + instrument.FuzzHook
}
