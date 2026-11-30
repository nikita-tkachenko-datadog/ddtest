package linecov

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"time"
)

// stripReport compares the line tables of a compilation with and without the
// test bodies that stripTestBodies removes.
type stripReport struct {
	Package   string `json:"package"`
	Files     int    `json:"files"`
	TestFiles int    `json:"testFiles"`
	// Bodies is the number of function bodies in the test files, Kept the
	// functions whose bodies stayed, and StrippedFiles the number of test files
	// with a copy.
	Bodies        int      `json:"bodies"`
	Kept          []string `json:"kept"`
	StrippedFiles int      `json:"strippedFiles"`
	// The processor time of the compilations, and the time and memory of
	// writing the copies, type checking included.
	FullCPUSeconds     float64 `json:"fullCpuSeconds"`
	StrippedCPUSeconds float64 `json:"strippedCpuSeconds"`
	StripSeconds       float64 `json:"stripSeconds"`
	StripHeapBytes     uint64  `json:"stripHeapBytes"`
	// Lines in one table and not the other, by file.
	Lost         map[string][]int `json:"lost,omitempty"`
	Extra        map[string][]int `json:"extra,omitempty"`
	LostVarInit  map[string][]int `json:"lostVarInit,omitempty"`
	ExtraVarInit map[string][]int `json:"extraVarInit,omitempty"`
	Error        string           `json:"error,omitempty"`
}

// verifyStripped compiles the files as they are and with the test bodies
// removed, writes a report of the differences to the directory that
// EnvStripReportDir names, and returns the line table of the files as they
// are.
func verifyStripped(compile func([]string) (LineTable, time.Duration, error), strip func() (strippedTestFiles, error), compileArgs []string, pkgPath string, dir string) (LineTable, error) {
	full, fullCPU, err := compile(compileArgs)
	if err != nil {
		return LineTable{}, err
	}
	files := commandFiles(compileArgs)
	report := stripReport{
		Package:        pkgPath,
		Files:          len(files),
		TestFiles:      len(slices.DeleteFunc(slices.Clone(files), func(f string) bool { return !isTestFile(f) })),
		FullCPUSeconds: fullCPU.Seconds(),
	}
	var before runtime.MemStats
	runtime.ReadMemStats(&before)
	start := time.Now()
	stripped, stripErr := strip()
	report.StripSeconds = time.Since(start).Seconds()
	var after runtime.MemStats
	runtime.ReadMemStats(&after)
	report.StripHeapBytes = after.TotalAlloc - before.TotalAlloc
	report.Bodies, report.Kept, report.StrippedFiles = stripped.Bodies, stripped.Kept, len(stripped.Copies)
	switch {
	case stripErr != nil:
		report.Error = stripErr.Error()
	case len(stripped.Copies) > 0:
		table, cpu, err := compile(replaceFiles(compileArgs, stripped.Copies))
		report.StrippedCPUSeconds = cpu.Seconds()
		if err != nil {
			report.Error = err.Error()
			break
		}
		report.Lost = lineDifference(full.Code, table.Code)
		report.Extra = lineDifference(table.Code, full.Code)
		report.LostVarInit = lineDifference(full.VarInit, table.VarInit)
		report.ExtraVarInit = lineDifference(table.VarInit, full.VarInit)
	}
	if reportDir := os.Getenv(EnvStripReportDir); reportDir != "" {
		writeJSON(reportDir, dir, report)
	}
	return full, nil
}

// variantsReport compares the line table of a compilation as it is with the
// tables of the cheaper compilations of strippedVariants: the refined one,
// and the table of the files that are not test files compiled alone, completed
// with the generic code of the generic-only compilation.
type variantsReport struct {
	Package        string  `json:"package"`
	Files          int     `json:"files"`
	TestFiles      int     `json:"testFiles"`
	FullCPUSeconds float64 `json:"fullCpuSeconds"`
	// StripSeconds is the time of type checking and writing every copy.
	StripSeconds float64 `json:"stripSeconds"`
	Error        string  `json:"error,omitempty"`

	Bodies               int              `json:"bodies"`
	RefinedKept          []string         `json:"refinedKept"`
	RefinedStrippedFiles int              `json:"refinedStrippedFiles"`
	RefinedCPUSeconds    float64          `json:"refinedCpuSeconds"`
	RefinedLost          map[string][]int `json:"refinedLost,omitempty"`
	RefinedExtra         map[string][]int `json:"refinedExtra,omitempty"`
	RefinedLostVarInit   map[string][]int `json:"refinedLostVarInit,omitempty"`
	RefinedExtraVarInit  map[string][]int `json:"refinedExtraVarInit,omitempty"`
	RefinedError         string           `json:"refinedError,omitempty"`

	PlainCPUSeconds          float64          `json:"plainCpuSeconds"`
	GenericOnlyCPUSeconds    float64          `json:"genericOnlyCpuSeconds"`
	NonTestBodies            int              `json:"nonTestBodies"`
	PlainGenericLost         map[string][]int `json:"plainGenericLost,omitempty"`
	PlainGenericExtra        map[string][]int `json:"plainGenericExtra,omitempty"`
	PlainGenericLostVarInit  map[string][]int `json:"plainGenericLostVarInit,omitempty"`
	PlainGenericExtraVarInit map[string][]int `json:"plainGenericExtraVarInit,omitempty"`
	PlainGenericError        string           `json:"plainGenericError,omitempty"`
}

// verifyVariants compiles the files as they are and in the ways of
// strippedVariants, writes a report of the differences and the processor
// times to the directory that EnvStripReportDir names, and returns the line
// table of the files as they are.
func verifyVariants(compile func([]string) (LineTable, time.Duration, error), variants func() (strippedVariants, error), compileArgs []string, pkgPath string, dir string) (LineTable, error) {
	full, fullCPU, err := compile(compileArgs)
	if err != nil {
		return LineTable{}, err
	}
	files := commandFiles(compileArgs)
	report := variantsReport{
		Package:        pkgPath,
		Files:          len(files),
		TestFiles:      len(slices.DeleteFunc(slices.Clone(files), func(f string) bool { return !isTestFile(f) })),
		FullCPUSeconds: fullCPU.Seconds(),
	}
	defer func() {
		if reportDir := os.Getenv(EnvStripReportDir); reportDir != "" {
			writeJSON(reportDir, dir, report)
		}
	}()
	if report.TestFiles == 0 {
		return full, nil
	}
	start := time.Now()
	v, err := variants()
	report.StripSeconds = time.Since(start).Seconds()
	if err != nil {
		report.Error = err.Error()
		return full, nil
	}
	report.Bodies, report.RefinedKept, report.RefinedStrippedFiles = v.Refined.Bodies, v.Refined.Kept, len(v.Refined.Copies)

	if len(v.Refined.Copies) == 0 {
		report.RefinedCPUSeconds = fullCPU.Seconds()
	} else if table, cpu, err := compile(replaceFiles(compileArgs, v.Refined.Copies)); err != nil {
		report.RefinedCPUSeconds = cpu.Seconds()
		report.RefinedError = err.Error()
	} else {
		report.RefinedCPUSeconds = cpu.Seconds()
		report.RefinedLost = lineDifference(full.Code, table.Code)
		report.RefinedExtra = lineDifference(table.Code, full.Code)
		report.RefinedLostVarInit = lineDifference(full.VarInit, table.VarInit)
		report.RefinedExtraVarInit = lineDifference(table.VarInit, full.VarInit)
	}

	if report.TestFiles == report.Files {
		return full, nil
	}
	report.NonTestBodies = v.NonTestBodies
	plain, plainCPU, err := compile(withoutTestFiles(compileArgs))
	report.PlainCPUSeconds = plainCPU.Seconds()
	if err != nil {
		report.PlainGenericError = "plain: " + err.Error()
		return full, nil
	}
	generic, genericCPU, err := compile(replaceFiles(compileArgs, v.GenericOnly))
	report.GenericOnlyCPUSeconds = genericCPU.Seconds()
	if err != nil {
		report.PlainGenericError = "generic only: " + err.Error()
		return full, nil
	}
	union := unionLines(plain.Code, genericCode(generic.Code, v.OwnFiles, v.GenericLines))
	report.PlainGenericLost = lineDifference(full.Code, union)
	report.PlainGenericExtra = lineDifference(union, full.Code)
	report.PlainGenericLostVarInit = lineDifference(full.VarInit, plain.VarInit)
	report.PlainGenericExtraVarInit = lineDifference(plain.VarInit, full.VarInit)
	return full, nil
}

// lineDifference returns the lines of a that b does not have, by file.
func lineDifference(a, b map[string][]int) map[string][]int {
	var diff map[string][]int
	for file, lines := range a {
		var missing []int
		for _, line := range lines {
			if _, found := slices.BinarySearch(b[file], line); !found {
				missing = append(missing, line)
			}
		}
		if len(missing) > 0 {
			if diff == nil {
				diff = map[string][]int{}
			}
			diff[file] = missing
		}
	}
	return diff
}

// tableDump is a line table with what identifies the compilation it comes
// from.
type tableDump struct {
	Package string `json:"package"`
	// Files are the absolute names of the compiled files, sorted.
	Files []string `json:"files"`
	// ImportConfig is the SHA-256 digest of the import configuration.
	ImportConfig string           `json:"importConfig"`
	Code         map[string][]int `json:"code"`
	VarInit      map[string][]int `json:"varInit"`
}

// dumpTable writes a line table to dumpDir.
func dumpTable(dumpDir string, table LineTable, compileArgs []string, pkgPath string, dir string) {
	dump := tableDump{Package: pkgPath, Code: table.Code, VarInit: table.VarInit}
	for _, file := range commandFiles(compileArgs) {
		if abs, err := filepath.Abs(file); err == nil {
			file = abs
		}
		dump.Files = append(dump.Files, file)
	}
	slices.Sort(dump.Files)
	for _, arg := range compileArgs {
		if path, found := strings.CutPrefix(arg, "-importcfg="); found {
			if data, err := os.ReadFile(path); err == nil {
				sum := sha256.Sum256(data)
				dump.ImportConfig = hex.EncodeToString(sum[:])
			}
		}
	}
	writeJSON(dumpDir, dir, dump)
}

// commandFiles returns the files of a compile command line, without the tool.
func commandFiles(args []string) []string {
	indexes := fileIndexes(args)
	files := make([]string, len(indexes))
	for i, index := range indexes {
		files[i] = args[index]
	}
	return files
}

// writeJSON writes value to a file of outDir named after the compilation's
// own directory, which is unique.
func writeJSON(outDir string, dir string, value any) {
	data, err := json.Marshal(value)
	if err != nil {
		return
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return
	}
	sum := sha256.Sum256([]byte(dir))
	_ = os.WriteFile(filepath.Join(outDir, hex.EncodeToString(sum[:8])+".json"), data, 0o644)
}
