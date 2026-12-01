package linecov

import (
	"go/ast"
	goversion "go/version"
	"strconv"
)

// rowPointerVar is the variable that holds the row of the calling goroutine in
// a function body whose probes store through it.
const rowPointerVar = "__ddcov_p"

// rowPointerLanguage is the first language version with the conversion of a
// slice to an array pointer, which declares the row pointer.
const rowPointerLanguage = "go1.17"

// LanguageAllowsRowPointer reports whether a compile at language version lang,
// the value of its -lang flag, can hoist row reads. A compile without -lang,
// given as "", has the toolchain's version.
func LanguageAllowsRowPointer(lang string) bool {
	return lang == "" || goversion.Compare(lang, rowPointerLanguage) >= 0
}

// rowPointer is the row pointer of a function body being visited: the queued
// edit that declares it at the top of the body, and the number of probes that
// store through it.
type rowPointer struct {
	decl   int
	probes int
}

// beginRowPointer starts the row pointer of a function body, when the package
// hoists row reads. The declaration is queued before any probe of the body, so
// that it comes first among the insertions at the top of the body.
func (f *fileVisitor) beginRowPointer(body *ast.BlockStmt) {
	if !f.pkg.HoistRowPointer {
		return
	}
	at := f.offset(body.Lbrace + 1)
	f.rowPointers = append(f.rowPointers, &rowPointer{decl: f.edit.insertPlaceholder(at)})
}

// endRowPointer ends the row pointer of the function body started last. The
// body declares it only if one of its own probes uses it; probes in function
// literals use their own.
func (f *fileVisitor) endRowPointer(body *ast.BlockStmt) {
	if !f.pkg.HoistRowPointer {
		return
	}
	last := len(f.rowPointers) - 1
	rp := f.rowPointers[last]
	f.rowPointers = f.rowPointers[:last]
	if rp.probes > 0 {
		f.edit.setText(rp.decl, f.generatedText(body.Lbrace+1, f.pkg.rowPointerStatement()+";"))
	}
}

// probeStatement returns the probe statement of block idx: a store through
// the row pointer of the function body being visited when the package hoists
// row reads, a store at the row read by the probe itself otherwise.
func (f *fileVisitor) probeStatement(idx int) string {
	if n := len(f.rowPointers); n > 0 {
		f.rowPointers[n-1].probes++
		return f.pkg.hoistedProbeStatement(idx)
	}
	return f.pkg.probeStatement(idx)
}

// rowPointerStatement returns the statement that declares the row pointer: the
// row of the calling goroutine's slot and lane, read once. Rows are below
// RowCount, so the row starts at a multiple of the row size below the mask and
// holds at least a row's worth of counters: the conversion never panics.
func (p *PackageInstrumenter) rowPointerStatement() string {
	return rowPointerVar + " := (*[" + rowSizeConst + "]" + p.counterType() + ")(" + counterVar + "[(" +
		runtimeImport + ".DDCoverageRow()*" + rowSizeConst + ")&" + indexMaskVar + ":])"
}

// hoistedProbeStatement returns the statement that marks block idx as executed
// in the row the function body read when it started. The index is a constant
// below the row size, so the store needs no bounds check.
func (p *PackageInstrumenter) hoistedProbeStatement(idx int) string {
	counter := rowPointerVar + "[" + strconv.Itoa(idx) + "]"
	if p.AtomicCounters {
		return atomicImport + ".StoreUint32(&" + counter + ", 1)"
	}
	return counter + " = 1"
}

// insertPlaceholder queues an empty insertion at pos and returns its index in
// the queue, for setText. Insertions at one position keep the order they were
// queued in.
func (b *editBuffer) insertPlaceholder(pos int) int {
	b.Insert(pos, "")
	return len(b.q) - 1
}

// setText sets the text of the queued edit at index i, before Bytes is called.
func (b *editBuffer) setText(i int, text string) {
	b.q[i].new = text
}
