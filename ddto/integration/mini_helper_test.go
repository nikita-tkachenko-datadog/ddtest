package integration

import (
	"path"
	"path/filepath"
	"strings"
	"testing"
)

// A test that calls t.Helper itself reports, through its logs, cleanups,
// skips and subtests, the locations that go test reports: tRunner calls the
// test's body, so testing walks the same frames. With retries, the retry
// runner's attempt owner calls the body, and the report stops at its frame,
// as ADAPTATIONS.md describes.
func TestMiniHelperMarksKeepLocations(t *testing.T) {
	driver := sharedDriver(t, "..")
	dir := t.TempDir()
	writeBuildFixture(t, dir, map[string]string{
		"go.mod": "module example.com/helperfixture\ngo 1.25\n",
		"helper_test.go": `package helperfixture

import "testing"

func TestSelfHelper(t *testing.T) {
	t.Helper()
	t.Log("self")
}

func TestSelfHelperCleanup(t *testing.T) {
	t.Helper()
	t.Cleanup(func() {
		t.Helper()
		t.Log("cleanup")
	})
}

func TestSelfHelperSkip(t *testing.T) {
	t.Helper()
	t.Skip("skipped")
}

func TestSelfHelperSubtest(t *testing.T) {
	t.Helper()
	t.Run("sub", func(t *testing.T) {
		t.Helper()
		t.Log("sub")
	})
}

func logHelper(t *testing.T) { t.Helper(); t.Log("helper") }

func TestHelperCall(t *testing.T) { logHelper(t) }
`,
	})
	bin := filepath.Join(t.TempDir(), executableName("fixture.test"))
	out, stderr, code := command(t, dir, testEnv("DD_CIVISIBILITY_ENABLED=false", "GOWORK=off"), driver, "test", "-c", "-o", bin, ".")
	if code != 0 {
		t.Fatalf("compile: %s\n%s", out, stderr)
	}
	plainBin := filepath.Join(t.TempDir(), executableName("plain.test"))
	out, stderr, code = command(t, dir, testEnv("GOWORK=off"), "go", "test", "-c", "-o", plainBin, ".")
	if code != 0 {
		t.Fatalf("plain compile: %s\n%s", out, stderr)
	}
	out, stderr, code = command(t, dir, testEnv("GOWORK=off"), plainBin, "-test.v")
	if code != 0 {
		t.Fatalf("plain run: %s\n%s", out, stderr)
	}
	plain := map[string]string{"self": "", "cleanup": "", "skipped": "", "sub": "", "helper": ""}
	for _, line := range strings.Split(out, "\n") {
		location, message, ok := strings.Cut(strings.TrimSpace(line), ": ")
		if _, known := plain[message]; ok && known && strings.HasPrefix(location, "helper_test.go:") {
			plain[message] = location
		}
	}
	for message, location := range plain {
		if location == "" {
			t.Fatalf("plain go test reported no location for %q\n%s", message, out)
		}
	}
	owner := ""
	for _, site := range adaptedMiniCallSites {
		if site.function == "integrations/gotesting.runFreshRetryAttemptOwner" && site.miniCall == "body(t)" {
			owner = path.Base(site.mini)
		}
	}
	if owner == "" {
		t.Fatal("no adapted call site for the attempt owner's call of a body")
	}
	for _, tc := range []struct {
		name  string
		retry bool
		want  map[string]string
	}{
		{"direct", false, plain},
		{"retry-wrapper", true, map[string]string{"self": owner, "cleanup": owner, "skipped": owner, "sub": owner, "helper": plain["helper"]}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := executeProfile(t, dir, bin, []string{"-test.v"}, true, tc.retry, "")
			if got.code != 0 || len(got.events) == 0 {
				t.Fatalf("exit %d with %d events\n%s\n%s", got.code, len(got.events), got.out, got.stderr)
			}
			for message, location := range tc.want {
				if want := "    " + location + ": " + message + "\n"; !strings.Contains(got.out, want) {
					t.Fatalf("missing %q\n%s", want, got.out)
				}
			}
		})
	}
}
