package linecov

import (
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// TestDeferredLineTable builds a program whose package registers its metadata
// with declarations written after DeferLineTable, and checks that it registers
// the same metadata as declarations that hold the line table, when the linker
// sets the line table variable from a response file. The line table is longer
// than Linux allows a command-line argument to be (128 KiB). As in a build
// with orchestrion, a -toolexec program gives the linker the response file:
// the go command refuses to pass one itself.
func TestDeferredLineTable(t *testing.T) {
	goTool, err := exec.LookPath("go")
	if err != nil {
		t.Skip("no go command")
	}
	if runtime.GOOS == "windows" {
		t.Skip("the -toolexec program is a shell script")
	}
	const source = `package p

var V = f()

func f() int {
	return 1
}
`
	const mainSource = `package main

import (
	"encoding/hex"
	"fmt"

	"example.com/m/fakert"
	_ "example.com/m/p"
)

func main() {
	fmt.Print(hex.EncodeToString([]byte(fakert.Metas["example.com/m/p"])))
}
`
	const fakeRuntime = `package fakert

import "unsafe"

var Metas = map[string]string{}

func DDCoverageRegister(counters *byte, numBlocks int, rowSize int, pkgPath string, meta string, funcs []any) bool {
	Metas[pkgPath] = meta
	return true
}

func DDCoverageRow() uint { return 0 }

func DDCoverageAddMeta(p unsafe.Pointer, dlen uint32, hash [16]byte, pkgpath string, pkgid int, cmode uint8, cgran uint8) uint32 {
	return 0
}
`
	dir := t.TempDir()
	write := func(name string, content string) string {
		path := filepath.Join(dir, name)
		require.NoError(t, os.MkdirAll(filepath.Dir(path), 0o755))
		require.NoError(t, os.WriteFile(path, []byte(content), 0o644))
		return path
	}
	write("go.mod", "module example.com/m\n\ngo 1.23\n")
	write("main.go", mainSource)
	write("fakert/fakert.go", fakeRuntime)
	path := write("src/p.go", source)

	p := NewPackageInstrumenter("example.com/m/p")
	instrumented := filepath.Join(dir, "p", "p.go")
	changed, err := p.InstrumentFile(path, instrumented)
	require.NoError(t, err)
	require.True(t, changed)
	// The probes call the runtime too.
	content, err := os.ReadFile(instrumented)
	require.NoError(t, err)
	content = []byte(strings.Replace(string(content), runtimeImport+` "runtime"`, runtimeImport+` "example.com/m/fakert"`, 1))
	require.NoError(t, os.WriteFile(instrumented, content, 0o644))
	withoutTable := p.encodeMeta()
	p.DeferLineTable(true)
	declarations := filepath.Join(dir, "p", "declarations.go")
	require.NoError(t, p.WriteDeclarations(declarations))
	content, err = os.ReadFile(declarations)
	require.NoError(t, err)
	assert.NotContains(t, string(content), funcsVar)
	content = []byte(strings.Replace(string(content), `"runtime"`, `"example.com/m/fakert"`, 1))
	require.NoError(t, os.WriteFile(declarations, content, 0o644))

	big := make([]int, 100_000)
	for i := range big {
		big[i] = i + 1
	}
	p.SetLineTable(LineTable{
		Code:    map[string][]int{path: {3, 6}, "/other/big.go": big},
		VarInit: map[string][]int{path: {3}},
	})
	withTable := p.encodeMeta()
	data := p.LineTableData()
	require.Greater(t, len(data), 128<<10)
	flags := write("linecov.flags", LinkerFlag("example.com/m/p", data)+"\n")

	toolexec := write("toolexec.sh", `#!/bin/sh
tool="$1"
shift
case "$(basename "$tool")" in
link)
	for arg in "$@"; do
		if [ "$arg" = "-V=full" ]; then
			exec "$tool" "$@"
		fi
	done
	exec "$tool" "@$LINECOV_FLAGS" "$@"
	;;
esac
exec "$tool" "$@"
`)
	require.NoError(t, os.Chmod(toolexec, 0o755))

	build := func(withFlags bool) string {
		// The -toolexec program does not change the version of the linker, so
		// the go command would take the binary of the other build as up to date.
		bin := filepath.Join(dir, fmt.Sprintf("bin-%v", withFlags))
		args := []string{"build", "-o", bin}
		if withFlags {
			args = append(args, "-toolexec="+toolexec)
		}
		cmd := exec.Command(goTool, append(args, ".")...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GOWORK=off", "GOFLAGS=-mod=mod", "LINECOV_FLAGS="+flags)
		out, err := cmd.CombinedOutput()
		require.NoError(t, err, string(out))
		out, err = exec.Command(bin).Output()
		require.NoError(t, err)
		meta, err := hex.DecodeString(string(out))
		require.NoError(t, err)
		return string(meta)
	}
	// Hexadecimal, so that a difference shows where it is.
	assert.Equal(t, hex.EncodeToString([]byte(withTable)), hex.EncodeToString([]byte(build(true))))
	assert.Equal(t, hex.EncodeToString([]byte(withoutTable)), hex.EncodeToString([]byte(build(false))))
}

// TestTableMember checks that the line table member of an archive is found
// after other members, that an archive without it has no linker flag, and that
// the linker links an archive that holds it.
func TestTableMember(t *testing.T) {
	dir := t.TempDir()
	archive := filepath.Join(dir, "a.a")
	require.NoError(t, os.WriteFile(archive, []byte("!<arch>\n"), 0o644))
	require.NoError(t, appendMember(archive, "__.PKGDEF", []byte("odd")))

	flag, err := LinkerFlagFromArchive(archive)
	require.NoError(t, err)
	assert.Empty(t, flag)

	require.NoError(t, AppendTableMember(archive, "example.com/p", "0100"))
	flag, err = LinkerFlagFromArchive(archive)
	require.NoError(t, err)
	assert.Equal(t, "-X=example.com/p."+tableVar+"=0100", flag)

	malformed := filepath.Join(dir, "malformed.a")
	require.NoError(t, os.WriteFile(malformed, []byte("!<arch>\n"), 0o644))
	require.NoError(t, AppendTableMember(malformed, "example.com/p", "0x1"))
	_, err = LinkerFlagFromArchive(malformed)
	assert.ErrorContains(t, err, "malformed")

	t.Run("link", func(t *testing.T) {
		goTool, err := exec.LookPath("go")
		if err != nil {
			t.Skip("no go command")
		}
		toolDir, err := exec.Command(goTool, "env", "GOTOOLDIR").Output()
		require.NoError(t, err)
		tools := strings.TrimSpace(string(toolDir))
		exports, err := exec.Command(goTool, "list", "-export", "-deps",
			"-f", "{{if .Export}}packagefile {{.ImportPath}}={{.Export}}{{end}}", "runtime").Output()
		require.NoError(t, err)
		importcfg := filepath.Join(dir, "importcfg")
		require.NoError(t, os.WriteFile(importcfg, exports, 0o644))

		main := filepath.Join(dir, "main.go")
		require.NoError(t, os.WriteFile(main, []byte("package main\n\nvar "+tableVar+" = \"00\"\n\nfunc main() { println("+tableVar+") }\n"), 0o644))
		pkg := filepath.Join(dir, "main.a")
		out, err := exec.Command(filepath.Join(tools, "compile"), "-p", "main", "-importcfg", importcfg, "-o", pkg, "-pack", main).CombinedOutput()
		require.NoError(t, err, string(out))
		require.NoError(t, AppendTableMember(pkg, "main", "0100"))
		flag, err := LinkerFlagFromArchive(pkg)
		require.NoError(t, err)

		bin := filepath.Join(dir, "main")
		out, err = exec.Command(filepath.Join(tools, "link"), "-importcfg", importcfg, flag, "-o", bin, pkg).CombinedOutput()
		require.NoError(t, err, string(out))
		out, err = exec.Command(bin).CombinedOutput()
		require.NoError(t, err)
		assert.Equal(t, "0100\n", string(out))
	})
}
