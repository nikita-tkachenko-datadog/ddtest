package instrument

import (
	"go/ast"
	"go/token"
)

// Line coverage reports the lines that each test runs. The compiler wrapper
// adds probes to the repository's packages, which mark blocks in rows of
// counters, and the runtime edits below give each goroutine a row:
//   - a row is a slot and a lane. Mini leases a slot to each running test
//     and sets it on the test's goroutine; slot 0 collects the work of no
//     test;
//   - a goroutine starts with its creator's slot, in a lane of its own, so
//     that goroutines of one test that run the same code rarely store into
//     one cache line;
//   - when a test ends, Mini moves the goroutines that still carry its slot
//     to slot 0, then reads and clears the rows of the slot's lanes.

// lineCoverageRuntimeAPI is what TransformLineCoverageRuntime and
// LineCoverageRuntimeHook use in the runtime.
var lineCoverageRuntimeAPI = []string{
	"field g.goid uint64",
	"field g.m *m",
	"field g.asyncSafePoint bool",
	"field m.curg *g",
	"field moduledata.cutab []uint32",
	"field moduledata.filetab []byte",
	"field moduledata.ftab []functab",
	"field moduledata.pclntable []byte",
	"field moduledata.pctab []byte",
	"field functab.funcoff uint32",
	"embed funcInfo *_func",
	"field funcInfo.datap *moduledata",
	"field _func.cuOffset uint32",
	"field _func.npcdata uint32",
	"field _func.pcfile uint32",
	"field _func.pcln uint32",
	"field _func.startLine int32",
	"field inlinedCall.nameOff int32",
	"const _Grunning",
	"const _Grunnable",
	"const _Gpreempted",
	"const _Gscan",
	"const GOARCH",
	"func getg() *g",
	"func isSystemGoroutine(*g, bool) bool",
	"func newproc1(*funcval, *g, uintptr, bool, waitReason) *g",
	"func gdestroy(*g)",
	"func forEachGRace(func(*g))",
	"func readgstatus(*g) uint32",
	"func addCovMeta(unsafe.Pointer, uint32, [16]byte, string, int, uint8, uint8) uint32",
	"func activeModules() []*moduledata",
	"func (funcInfo) valid() bool",
	"func (funcInfo) entry() uintptr",
	"func (*moduledata) funcName(int32) string",
	"func funcname(funcInfo) string",
	"func funcfile(funcInfo, int32) string",
	"func funcdata(funcInfo, uint8) unsafe.Pointer",
	"func pcdatastart(funcInfo, uint32) uint32",
	"func step([]byte, *uintptr, *int32, bool) ([]byte, bool)",
	"func gostringnocopy(*byte) string",
}

// LineCoverageRuntimeHook is the runtime file that line coverage adds:
//   - DDCoverageRow, which probes call, returns the current goroutine's row;
//   - DDCoverageRegister and DDCoverageAddMeta, which the registration file
//     of each instrumented package calls during its initialization;
//   - ddcovAttach and ddcovDetach, which the edits call when a goroutine
//     starts and exits;
//   - the variables that Mini reads through linkname directives: they set
//     and read slots, move goroutines off a slot, list the instrumented
//     packages and walk the line table.
const LineCoverageRuntimeHook = `package runtime

import (
	ddcovabi "internal/abi"
	ddcovatomic "internal/runtime/atomic"
	ddcovunsafe "unsafe"
)

// A row is a slot and a lane: the low ddcovLaneBits bits are the lane.
// ddcovRowMask is the row count minus one: rows stay below the row count
// that the counter arrays of probes are sized for.
const (
	ddcovLaneBits = 3
	ddcovLaneMask = 1<<ddcovLaneBits - 1
	ddcovRowMask  = 1023
	ddcovSlotMask = ddcovRowMask >> ddcovLaneBits
)

// ddcovRefs counts, for each slot, the live goroutines that carry it.
var ddcovRefs [ddcovSlotMask + 1]ddcovatomic.Int32

// ddcovPackage describes the coverage counters of one package.
type ddcovPackage struct {
	counters  *byte
	numBlocks int
	rowSize   int
	pkgPath   string
	meta      string
	// funcs holds the functions of the package, so that the linker keeps
	// their out-of-line copies even where every call was inlined.
	funcs []any
}

// ddcovPackages lists the instrumented packages, in initialization order.
var ddcovPackages []ddcovPackage

// DDCoverageRow returns the row of counters of the calling goroutine,
// as a uint so that probes use it as an index without a conversion.
func DDCoverageRow() uint {
	return uint(getg().ddcovRow)
}

// ddcovLane returns the lane of gp. Goroutines that one goroutine starts
// one after another get consecutive IDs, and so different lanes.
func ddcovLane(gp *g) uint32 {
	return uint32(gp.goid) & ddcovLaneMask
}

// DDCoverageRegister records the coverage counters of an instrumented
// package. Packages call it during initialization, which runs on a single
// goroutine.
func DDCoverageRegister(counters *byte, numBlocks int, rowSize int, pkgPath string, meta string, funcs []any) bool {
	ddcovPackages = append(ddcovPackages, ddcovPackage{counters, numBlocks, rowSize, pkgPath, meta, funcs})
	return true
}

// DDCoverageAddMeta registers the go test -cover data of a package, as
// the compiler does with addCovMeta for packages without line coverage.
func DDCoverageAddMeta(p ddcovunsafe.Pointer, dlen uint32, hash [16]byte, pkgpath string, pkgid int, cmode uint8, cgran uint8) uint32 {
	return addCovMeta(p, dlen, hash, pkgpath, pkgid, cmode, cgran)
}

// ddcovAttach gives a new goroutine the slot of the goroutine that starts
// it. It runs on g0, right after newproc1 and before newg can run, where
// m.curg is the parent. Goroutines the runtime starts for itself
// (finalizers, cleanups, signal handling) keep slot 0, as their work
// belongs to no test.
func ddcovAttach(newg *g) *g {
	ddcovatomic.Store(&newg.ddcovRow, 0)
	parent := getg().m.curg
	if parent == nil || isSystemGoroutine(newg, false) {
		return newg
	}
	lane := ddcovLane(newg)
	slot := ddcovatomic.Load(&parent.ddcovRow) >> ddcovLaneBits
	if slot == 0 {
		ddcovatomic.Store(&newg.ddcovRow, lane)
		return newg
	}
	ddcovRefs[slot&ddcovSlotMask].Add(1)
	row := slot<<ddcovLaneBits | lane
	ddcovatomic.Store(&newg.ddcovRow, row)
	// newg is already in allgs, so a retarget of slot running now may have
	// scanned newg before the store above. If the parent was moved off
	// slot, undo; otherwise the reference count shows newg to the next
	// retarget.
	if ddcovatomic.Load(&parent.ddcovRow)>>ddcovLaneBits != slot && ddcovatomic.Cas(&newg.ddcovRow, row, lane) {
		ddcovRefs[slot&ddcovSlotMask].Add(-1)
	}
	return newg
}

// ddcovDetach releases the slot of a goroutine that exits.
func ddcovDetach(gp *g) {
	if slot := ddcovatomic.Xchg(&gp.ddcovRow, 0) >> ddcovLaneBits; slot != 0 {
		ddcovRefs[slot&ddcovSlotMask].Add(-1)
	}
}

// __dd_linecov_slot returns the slot of the calling goroutine.
//
//go:linkname __dd_linecov_slot __dd_linecov_slot.V2
var __dd_linecov_slot = func() uint32 {
	return ddcovatomic.Load(&getg().ddcovRow) >> ddcovLaneBits
}

// __dd_linecov_set_slot sets the slot of the calling goroutine, and returns
// its previous slot.
//
//go:linkname __dd_linecov_set_slot __dd_linecov_set_slot.V2
var __dd_linecov_set_slot = func(slot uint32) uint32 {
	gp := getg()
	old := ddcovatomic.Xchg(&gp.ddcovRow, (slot&ddcovSlotMask)<<ddcovLaneBits|ddcovLane(gp)) >> ddcovLaneBits
	if old != 0 {
		ddcovRefs[old&ddcovSlotMask].Add(-1)
	}
	if slot != 0 {
		ddcovRefs[slot&ddcovSlotMask].Add(1)
	}
	return old
}

// __dd_linecov_refs returns the number of live goroutines that carry slot.
//
//go:linkname __dd_linecov_refs __dd_linecov_refs.V2
var __dd_linecov_refs = func(slot uint32) int32 {
	return ddcovRefs[slot&ddcovSlotMask].Load()
}

// __dd_linecov_retarget moves the goroutines other than the caller that
// carry slot from to slot 0. It returns how many moved, and whether one of
// them was running or stopped at an asynchronous safe point, and so may
// still store into the rows of slot from.
//
//go:linkname __dd_linecov_retarget __dd_linecov_retarget.V2
var __dd_linecov_retarget = func(from uint32) (moved int, running bool) {
	self := getg()
	forEachGRace(func(gp *g) {
		if gp == self {
			return
		}
		// A goroutine keeps its lane, in slot 0.
		row := ddcovatomic.Load(&gp.ddcovRow)
		if row>>ddcovLaneBits != from || !ddcovatomic.Cas(&gp.ddcovRow, row, row&ddcovLaneMask) {
			return
		}
		ddcovRefs[from&ddcovSlotMask].Add(-1)
		moved++
		switch readgstatus(gp) &^ _Gscan {
		case _Grunning, _Gpreempted:
			running = true
		case _Grunnable:
			if gp.asyncSafePoint {
				running = true
			}
		}
	})
	return moved, running
}

// __dd_linecov_package returns the coverage counters of the i-th
// instrumented package.
//
//go:linkname __dd_linecov_package __dd_linecov_package.V1
var __dd_linecov_package = func(i int) (counters *byte, numBlocks int, rowSize int, pkgPath string, meta string, ok bool) {
	if i < 0 || i >= len(ddcovPackages) {
		return nil, 0, 0, "", "", false
	}
	p := &ddcovPackages[i]
	return p.counters, p.numBlocks, p.rowSize, p.pkgPath, p.meta, true
}

// __dd_linecov_lines reports the lines the line table maps code to, in
// the files wantFile accepts. For each run of instructions of a function
// that map to one line, it calls line with the name of the function, the
// file and the line, and whether the instructions come from a function
// inlined into it. It also reports the header line of each function that
// inlines calls other than those of probes (see ddcovFuncLines).
//
//go:linkname __dd_linecov_lines __dd_linecov_lines.V1
var __dd_linecov_lines = func(wantFile func(file string) bool, line func(funcName string, file string, line int32, inlined bool)) {
	for _, datap := range activeModules() {
		// wanted caches the answers of wantFile by cutab index: 0 when not
		// asked yet, 1 for wanted files, 2 for the others.
		wanted := make([]uint8, len(datap.cutab))
		for i := 0; i < len(datap.ftab)-1; i++ {
			f := funcInfo{(*_func)(ddcovunsafe.Pointer(&datap.pclntable[datap.ftab[i].funcoff])), datap}
			if f.valid() && ddcovHasWantedFile(f, wanted, wantFile) {
				ddcovFuncLines(f, wanted, wantFile, line)
			}
		}
	}
}

// ddcovPCRuns iterates over the runs of a pc-value table: ranges of
// program counters that have one value.
type ddcovPCRuns struct {
	p     []byte
	entry uintptr
	// end is the end of the current run; the run starts where the
	// previous one ended.
	end uintptr
	val int32
	ok  bool
}

func (r *ddcovPCRuns) init(f funcInfo, off uint32) {
	r.entry = f.entry()
	r.end = r.entry
	r.val = -1
	r.ok = off != 0
	if r.ok {
		r.p = f.datap.pctab[off:]
		r.next()
	}
}

func (r *ddcovPCRuns) next() {
	r.p, r.ok = step(r.p, &r.end, &r.val, r.end == r.entry)
}

// ddcovWantedFile reports whether wantFile accepts the file fileno of the
// compilation unit of f.
func ddcovWantedFile(f funcInfo, fileno int32, wanted []uint8, wantFile func(string) bool) bool {
	if fileno < 0 {
		return false
	}
	i := f.cuOffset + uint32(fileno)
	if int(i) >= len(wanted) {
		return false
	}
	if wanted[i] == 0 {
		wanted[i] = 2
		if fileoff := f.datap.cutab[i]; fileoff != ^uint32(0) && wantFile(gostringnocopy(&f.datap.filetab[fileoff])) {
			wanted[i] = 1
		}
	}
	return wanted[i] == 1
}

// ddcovHasWantedFile reports whether code of f maps to a wanted file.
func ddcovHasWantedFile(f funcInfo, wanted []uint8, wantFile func(string) bool) bool {
	var files ddcovPCRuns
	for files.init(f, f.pcfile); files.ok; files.next() {
		if ddcovWantedFile(f, files.val, wanted, wantFile) {
			return true
		}
	}
	return false
}

// ddcovEntryNop reports whether the first instruction of f, which ends at
// end, is the nop the compiler puts at the entry of a frameless function
// whose first instruction comes from an inlined function, such as the
// slot load of a probe. The nop maps to the header line, which holds no
// code of the function.
func ddcovEntryNop(f funcInfo, end uintptr, line int32, inl ddcovPCRuns) bool {
	if line != f.startLine || inl.val >= 0 {
		return false
	}
	entry := f.entry()
	switch GOARCH {
	case "arm64":
		if end-entry != 4 || *(*uint32)(ddcovunsafe.Pointer(entry)) != 0xd503201f {
			return false
		}
	case "amd64", "386":
		if end-entry != 1 || *(*byte)(ddcovunsafe.Pointer(entry)) != 0x90 {
			return false
		}
	default:
		return false
	}
	if inl.end > end {
		return false // The next instruction is not inlined.
	}
	inl.next()
	return inl.ok && inl.val >= 0
}

// ddcovIsProbeHelper reports whether the function inlined at index i of
// the inline tree of f is the one coverage probes call.
func ddcovIsProbeHelper(f funcInfo, inlTree *[1 << 20]inlinedCall, i int32) bool {
	return f.datap.funcName(inlTree[i].nameOff) == "runtime.DDCoverageRow"
}

// ddcovFuncLines reports the lines of f; see __dd_linecov_lines. A function
// that inlines calls other than those of probes gets its header line
// reported too: when the calls are not inlined, the function has a frame,
// and its prologue maps to the header.
func ddcovFuncLines(f funcInfo, wanted []uint8, wantFile func(string) bool, line func(string, string, int32, bool)) {
	var files, lines, inl ddcovPCRuns
	files.init(f, f.pcfile)
	lines.init(f, f.pcln)
	var inlTree *[1 << 20]inlinedCall
	if ddcovabi.PCDATA_InlTreeIndex < f.npcdata {
		if p := funcdata(f, ddcovabi.FUNCDATA_InlTree); p != nil {
			inlTree = (*[1 << 20]inlinedCall)(p)
			inl.init(f, pcdatastart(f, ddcovabi.PCDATA_InlTreeIndex))
		}
	}
	name := ""
	pc := f.entry()
	lastFile, lastLine, lastInlined := int32(-1), int32(-1), false
	// ownFile is the file of the first code of f that is not inlined.
	ownFile, inlinesCalls := int32(-1), false
	for files.ok && lines.ok {
		end := min(files.end, lines.end)
		inlined := false
		if inl.ok {
			end = min(end, inl.end)
			inlined = inl.val >= 0
		}
		if end > pc {
			if !inlined && ownFile < 0 && lines.val > 0 {
				ownFile = files.val
			} else if inlined && !inlinesCalls && !ddcovIsProbeHelper(f, inlTree, inl.val) {
				inlinesCalls = true
			}
		}
		if end > pc && lines.val > 0 && ddcovWantedFile(f, files.val, wanted, wantFile) &&
			(files.val != lastFile || lines.val != lastLine || inlined != lastInlined) &&
			!(pc == f.entry() && ddcovEntryNop(f, end, lines.val, inl)) {
			if name == "" {
				name = funcname(f)
			}
			line(name, funcfile(f, files.val), lines.val, inlined)
			lastFile, lastLine, lastInlined = files.val, lines.val, inlined
		}
		pc = end
		if files.end == end {
			files.next()
		}
		if lines.end == end {
			lines.next()
		}
		if inl.ok && inl.end == end {
			inl.next()
		}
	}
	if inlinesCalls && ownFile >= 0 && f.startLine > 0 && ddcovWantedFile(f, ownFile, wanted, wantFile) {
		if name == "" {
			name = funcname(f)
		}
		line(name, funcfile(f, ownFile), f.startLine, false)
	}
}
`

// TransformLineCoverageRuntime checks that the runtime, given as the sources
// that the build compiles, has what line coverage uses, and returns the files
// that it edits:
//   - g gains its row, after its last field;
//   - every call of newproc1 gives the new goroutine its creator's slot;
//   - gdestroy releases the slot of the goroutine that exits.
//
// The edits stay on their lines, so the runtime keeps its positions.
func TransformLineCoverageRuntime(files map[string][]byte) (map[string][]byte, error) {
	if err := declarationsError(files, lineCoverageRuntimeAPI, "the runtime lacks %s"); err != nil {
		return nil, err
	}
	return editFiles(files, "runtime", func(fs *token.FileSet, file *ast.File, add func(at int, text string), found map[string]int) {
		offset := func(p token.Pos) int { return fs.Position(p).Offset }
		for _, decl := range file.Decls {
			switch decl := decl.(type) {
			case *ast.GenDecl:
				for _, spec := range decl.Specs {
					ts, ok := spec.(*ast.TypeSpec)
					if !ok || ts.Name.Name != "g" {
						continue
					}
					if st, ok := ts.Type.(*ast.StructType); ok && len(st.Fields.List) > 0 {
						add(offset(st.Fields.List[len(st.Fields.List)-1].End()), "; ddcovRow uint32")
						found["g"]++
					}
				}
			case *ast.FuncDecl:
				if decl.Body == nil {
					continue
				}
				name := funcName(decl)
				if params := paramNames(decl.Type); name == "gdestroy" && len(params) == 1 {
					add(offset(decl.Body.Lbrace)+1, " ddcovDetach("+params[0]+");")
					found[name]++
				}
				// Every call, so that no goroutine misses its creator's slot;
				// newproc's is the one that go statements reach.
				ast.Inspect(decl.Body, func(n ast.Node) bool {
					if call, ok := n.(*ast.CallExpr); ok && isIdent(call.Fun, "newproc1") {
						add(offset(call.Pos()), "ddcovAttach(")
						add(offset(call.End()), ")")
						if name == "newproc" {
							found[name]++
						}
					}
					return true
				})
			}
		}
	}, map[string]int{"g": 1, "gdestroy": 1, "newproc": 1})
}
