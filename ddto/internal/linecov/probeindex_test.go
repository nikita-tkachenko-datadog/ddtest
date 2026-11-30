package linecov

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
)

// TestProbeIndexesDoNotAlias instruments packages whose row size is a power of
// two, and just above one, so that their counter array is exact or padded. For
// every row the runtime can give a goroutine and every probe of the package, it
// checks that the index of the probe is below the length of the counter array,
// so that the mask keeps it, and that no two pairs of a row and a probe share a
// counter.
func TestProbeIndexesDoNotAlias(t *testing.T) {
	for _, tc := range []struct {
		atomicCounters bool
		blocks         int
		rowSize        int
		arrayLen       int
	}{
		{atomicCounters: false, blocks: 128, rowSize: 128, arrayLen: 1 << 17},
		{atomicCounters: false, blocks: 129, rowSize: 192, arrayLen: 1 << 18},
		{atomicCounters: true, blocks: 32, rowSize: 32, arrayLen: 1 << 15},
		{atomicCounters: true, blocks: 33, rowSize: 48, arrayLen: 1 << 16},
	} {
		t.Run(fmt.Sprintf("atomic=%v/blocks=%d", tc.atomicCounters, tc.blocks), func(t *testing.T) {
			var source strings.Builder
			source.WriteString("package p\n")
			for i := range tc.blocks {
				fmt.Fprintf(&source, "\nfunc f%d(x int) int {\n\treturn x + %d\n}\n", i, i)
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "p.go")
			require.NoError(t, os.WriteFile(path, []byte(source.String()), 0o644))
			p := NewPackageInstrumenter("example.com/p")
			p.AtomicCounters = tc.atomicCounters
			out := filepath.Join(dir, "out", "p.go")
			changed, err := p.InstrumentFile(path, out)
			require.NoError(t, err)
			require.True(t, changed)
			require.Len(t, p.blocks, tc.blocks)

			declarationsPath := filepath.Join(dir, "out", "declarations.go")
			require.NoError(t, p.WriteDeclarations(declarationsPath))
			declarations, err := os.ReadFile(declarationsPath)
			require.NoError(t, err)
			require.NoError(t, checkWithRuntimeStub(t, declarationsPath, out), string(declarations))
			rowSize := constValue(t, declarations, rowSizeConst)
			mask := constValue(t, declarations, indexMaskVar)
			assert.Equal(t, tc.rowSize, rowSize)
			assert.Equal(t, tc.arrayLen, mask+1)
			assert.Zero(t, (mask+1)&mask, "the counter array length is a power of two")
			assert.GreaterOrEqual(t, mask+1, RowCount*rowSize)

			instrumented, err := os.ReadFile(out)
			require.NoError(t, err)
			probe := regexp.MustCompile(regexp.QuoteMeta(counterVar+"[("+runtimeImport+".DDCoverageRow()*"+rowSizeConst+"+") +
				`(\d+)` + regexp.QuoteMeta(")&"+indexMaskVar+"]"))
			var probes []int
			for _, m := range probe.FindAllSubmatch(instrumented, -1) {
				idx, err := strconv.Atoi(string(m[1]))
				require.NoError(t, err)
				probes = append(probes, idx)
			}
			slices.Sort(probes)
			want := make([]int, tc.blocks)
			for i := range want {
				want[i] = i
			}
			require.Equal(t, want, probes, "one probe per block, with the index of its block")

			used := make([]bool, mask+1)
			for row := range RowCount {
				for _, idx := range probes {
					index := row*rowSize + idx
					require.Equal(t, index, index&mask, "the mask keeps the index of row %d, probe %d", row, idx)
					require.False(t, used[index], "row %d, probe %d shares counter %d", row, idx, index)
					used[index] = true
				}
			}
		})
	}
}

// constValue returns the value of the integer constant name in a declarations
// file.
func constValue(t *testing.T, declarations []byte, name string) int {
	t.Helper()
	m := regexp.MustCompile(`(?m)^const ` + regexp.QuoteMeta(name) + ` = (\d+)$`).FindSubmatch(declarations)
	require.NotNil(t, m, "declarations declare %s:\n%s", name, declarations)
	value, err := strconv.Atoi(string(m[1]))
	require.NoError(t, err)
	return value
}
