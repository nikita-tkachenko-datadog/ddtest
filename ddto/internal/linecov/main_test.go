package linecov

import (
	"errors"
	"fmt"
	"os"
	"os/exec"
	"testing"
	"time"
)

// When the test binary runs with gateEnv set, it waits for the file gateEnv
// names to exist, then runs the compiler that compilerEnv names with its own
// arguments. Tests run it in place of the compiler, to decide when the
// compiler starts reading its inputs.
const (
	gateEnv     = "LINECOV_TEST_GATE"
	compilerEnv = "LINECOV_TEST_COMPILER"
)

func TestMain(m *testing.M) {
	if gate := os.Getenv(gateEnv); gate != "" {
		os.Exit(runGatedCompiler(gate, os.Getenv(compilerEnv), os.Args[1:]))
	}
	os.Exit(m.Run())
}

func runGatedCompiler(gate string, compiler string, args []string) int {
	for deadline := time.Now().Add(time.Minute); ; time.Sleep(10 * time.Millisecond) {
		if _, err := os.Stat(gate); err == nil {
			break
		}
		if time.Now().After(deadline) {
			fmt.Fprintln(os.Stderr, "the gate did not open")
			return 3
		}
	}
	cmd := exec.Command(compiler, args...)
	cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
	if err := cmd.Run(); err != nil {
		if exitErr := (*exec.ExitError)(nil); errors.As(err, &exitErr) {
			return exitErr.ExitCode()
		}
		fmt.Fprintln(os.Stderr, err)
		return 3
	}
	return 0
}
