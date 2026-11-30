package linecov

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"go/parser"
	"go/token"
	"io"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// A build compiles a package alone, and again for each test binary that needs
// it compiled differently: with its test files for its own tests, and against
// the test variant of a dependency for the tests of that dependency. The files
// that are not test files, compiled with the same flags against export data
// that gives them the same code, have the same line table (tableKey): the
// first compilation of a build that needs it compiles it, and the others get
// it from the job server.
//
// Test files only add declarations to a package, and of those, only methods of
// generic types change what an importer compiles: the compiler generates every
// method of the instances it reads. The export data of a package compiled with
// test files that declare no such method gives the line tables of its
// importers what the export data of the package compiled alone does, and both
// archives get the same ID in IDMember. An archive without an ID is identified
// by its path.

const (
	// EnvShareTables selects whether the line table compilations of a build
	// share their results through the job server, when EnvStripTestBodies is
	// unset or "on". Unset or "on", they do; "off", they do not; "verify" shares
	// them and also compiles the files as they are, writes a report of the
	// differences to the directory EnvStripReportDir names, and returns the line
	// table of the files as they are.
	EnvShareTables = "DDTEST_INSTRUMENT_LINECOV_SHARE"

	// IDMember is the name of the archive member that identifies the export
	// data of a package for the line tables of the packages that import it.
	// The linker skips it, as it does TableMember.
	IDMember = "linecov.id"
)

// TableShare shares line tables between the compilations of a build.
type TableShare interface {
	// Start returns the line table that another compilation computed for key,
	// waiting for it if needed. When no other compilation started computing
	// it, Start returns a nil table and a function that the caller must call
	// once, with the line table it computes or the error it gets.
	Start(ctx context.Context, pkgPath string, key string) (*LineTable, func(LineTable, error), error)
	// Wait returns the line table that another compilation computed or
	// computes for key, waiting for it if needed, and nil when none started.
	Wait(ctx context.Context, pkgPath string, key string) (*LineTable, error)
}

// DirShare returns a TableShare over the files of dir, which the compilations
// of one build share: the first compilation of a key computes its line table,
// and the others wait for the file that it writes.
func DirShare(dir string) TableShare {
	return dirShare{dir: dir}
}

type dirShare struct {
	dir string
}

// shareWait bounds how long a compilation waits for another's line table; it
// then computes the table itself.
var shareWait = 5 * time.Minute

// paths returns the files of key: the lock that the computing compilation
// creates, the table it writes, and the error it writes instead.
func (s dirShare) paths(pkgPath string, key string) (lock, table, failed string) {
	sum := sha256.Sum256([]byte(pkgPath + "\x00" + key))
	base := filepath.Join(s.dir, hex.EncodeToString(sum[:16]))
	return base + ".lock", base + ".json", base + ".err"
}

func (s dirShare) Start(ctx context.Context, pkgPath string, key string) (*LineTable, func(LineTable, error), error) {
	if err := os.MkdirAll(s.dir, 0o755); err != nil {
		return nil, nil, err
	}
	lock, table, failed := s.paths(pkgPath, key)
	file, err := os.OpenFile(lock, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o644)
	if err == nil {
		_ = file.Close()
		finish := func(computed LineTable, tableErr error) {
			if tableErr == nil {
				tableErr = writeTableFile(table, computed)
			}
			if tableErr != nil {
				_ = writeFileAtomically(failed, []byte(tableErr.Error()))
			}
		}
		return nil, finish, nil
	}
	if !errors.Is(err, fs.ErrExist) {
		return nil, nil, err
	}
	computed, err := s.wait(ctx, table, failed)
	return computed, nil, err
}

func (s dirShare) Wait(ctx context.Context, pkgPath string, key string) (*LineTable, error) {
	lock, table, failed := s.paths(pkgPath, key)
	if _, err := os.Stat(lock); err != nil {
		return nil, nil
	}
	return s.wait(ctx, table, failed)
}

// wait waits for the table file or the error file of a key.
func (s dirShare) wait(ctx context.Context, table string, failed string) (*LineTable, error) {
	deadline := time.Now().Add(shareWait)
	delay := time.Millisecond
	for {
		if _, err := os.Stat(table); err == nil {
			return readTableFile(table)
		}
		if data, err := os.ReadFile(failed); err == nil {
			return nil, fmt.Errorf("the compilation that computed the shared line table failed: %s", data)
		}
		if time.Now().After(deadline) {
			return nil, errors.New("timed out waiting for the shared line table")
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(delay):
		}
		delay = min(2*delay, 20*time.Millisecond)
	}
}

// writeFileAtomically writes data to a new file at path through a temporary
// file in the same directory, so that readers see the whole file or none.
func writeFileAtomically(path string, data []byte) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	temp, err := os.CreateTemp(filepath.Dir(path), filepath.Base(path)+".tmp-*")
	if err != nil {
		return err
	}
	_, err = temp.Write(data)
	if closeErr := temp.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		err = os.Rename(temp.Name(), path)
	}
	if err != nil {
		_ = os.Remove(temp.Name())
	}
	return err
}

func writeTableFile(path string, table LineTable) error {
	data, err := json.Marshal(table)
	if err != nil {
		return err
	}
	return writeFileAtomically(path, data)
}

func readTableFile(path string) (*LineTable, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var table LineTable
	if err := json.Unmarshal(data, &table); err != nil {
		return nil, fmt.Errorf("reading the shared line table %q: %w", path, err)
	}
	return &table, nil
}

// CompileSharedLineTable is CompileLineTable with the line table shared with
// the other compilations of the build through share, which may be nil. It
// also returns the ID of the archive that the compilation writes, for
// IDMember, or "" when the archive must have none.
func CompileSharedLineTable(ctx context.Context, args []string, pkgPath string, dir string, modulePath string, moduleDir string, keep func(name string) bool, share TableShare) (LineTable, string, error) {
	mode := os.Getenv(EnvShareTables)
	if strip := os.Getenv(EnvStripTestBodies); share == nil || mode == "off" || (strip != "" && strip != "on") {
		table, err := CompileLineTable(ctx, args, pkgPath, dir, modulePath, moduleDir, keep)
		return table, "", err
	}
	if len(args) < 2 {
		return LineTable{}, "", errors.New("no compile command")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return LineTable{}, "", err
	}
	compileArgs, trimpath := lineTableArgs(args[1:], dir)
	compileArgs = withoutCoverStatements(ctx, compileArgs, filepath.Join(dir, "cover"))
	resolver := newNameResolver(trimpath, modulePath, moduleDir)
	s := &sharedTable{
		ctx:         ctx,
		share:       share,
		pkgPath:     pkgPath,
		modulePath:  modulePath,
		dir:         dir,
		compileArgs: compileArgs,
		compileFunc: func(compileArgs []string) (LineTable, time.Duration, error) {
			return compileListing(ctx, args[0], compileArgs, pkgPath, resolver.resolve, keep)
		},
	}
	files := commandFiles(compileArgs)
	s.report = shareReport{Package: pkgPath, Files: len(files)}
	for _, file := range files {
		if isTestFile(file) {
			s.report.TestFiles++
		}
	}

	table, id, err := s.run(args)
	s.report.ID = id != ""
	if err != nil {
		s.report.Error = err.Error()
	}
	if mode == "verify" {
		table, err = s.verify(table, err)
	}
	if err == nil {
		if dumpDir := os.Getenv(EnvTableDumpDir); dumpDir != "" {
			dumpTable(dumpDir, table, compileArgs, pkgPath, dir)
		}
	}
	return table, id, err
}

// sharedTable computes the line table of one compilation, sharing what it can.
type sharedTable struct {
	ctx         context.Context
	share       TableShare
	pkgPath     string
	modulePath  string
	dir         string
	compileArgs []string
	compileFunc func([]string) (LineTable, time.Duration, error)
	report      shareReport
}

// shareReport says how a compilation got its line table, for the "verify"
// mode of EnvShareTables.
type shareReport struct {
	Package   string `json:"package"`
	Files     int    `json:"files"`
	TestFiles int    `json:"testFiles"`
	// How is how the table was made: see sharedTable.run.
	How string `json:"how"`
	Key string `json:"key,omitempty"`
	// ID is set when the archive gets an ID.
	ID                 bool     `json:"id"`
	Kept               []string `json:"kept,omitempty"`
	GenericTestMethods bool     `json:"genericTestMethods,omitempty"`
	// The processor time of the compilations, by what they compiled, and the
	// time of the analysis of the test files, type checking included.
	CPUSeconds      map[string]float64 `json:"cpuSeconds,omitempty"`
	AnalysisSeconds float64            `json:"analysisSeconds,omitempty"`
	// The line table of the files as they are, and the lines in one table and
	// not the other, by file.
	FullCPUSeconds float64          `json:"fullCpuSeconds,omitempty"`
	Lost           map[string][]int `json:"lost,omitempty"`
	Extra          map[string][]int `json:"extra,omitempty"`
	LostVarInit    map[string][]int `json:"lostVarInit,omitempty"`
	ExtraVarInit   map[string][]int `json:"extraVarInit,omitempty"`
	Error          string           `json:"error,omitempty"`
	VerifyError    string           `json:"verifyError,omitempty"`
}

func (s *sharedTable) compile(what string, compileArgs []string) (LineTable, error) {
	table, cpu, err := s.compileFunc(compileArgs)
	if s.report.CPUSeconds == nil {
		s.report.CPUSeconds = map[string]float64{}
	}
	s.report.CPUSeconds[what] += cpu.Seconds()
	return table, err
}

// run returns the line table of the compilation and the ID of its archive.
// The table comes, by kind of compilation:
//   - with no test file: from the job server, or compiled and handed to it;
//   - with test files and files that are not: the table of the files that are
//     not test files, from the job server or compiled and handed to it, which
//     is the table when the test files add nothing, and otherwise completed
//     with the generic code of a compilation of the generic code only;
//   - with test files only: empty when they reach no instance, and otherwise
//     compiled with the refined strip.
//
// Without a key, or when the analysis of the test files or a compilation
// fails, it compiles the files with the refined strip, or as they are.
func (s *sharedTable) run(args []string) (LineTable, string, error) {
	key, err := tableKey(args)
	switch {
	case err != nil:
		debugf("no key to share the line table: %v", err)
		s.report.How = "no key: " + err.Error()
		return s.refined()
	case key == "":
		s.report.How = "no key"
		return s.refined()
	}
	s.report.Key = key

	if s.report.TestFiles == 0 {
		table, how, err := s.shared(key, func() (LineTable, error) { return s.compile("files", s.compileArgs) })
		s.report.How = how
		return table, key, err
	}

	start := time.Now()
	a, err := analyzeVariants(s.ctx, s.compileArgs, s.pkgPath, s.modulePath, filepath.Join(s.dir, "variants"))
	s.report.AnalysisSeconds = time.Since(start).Seconds()
	if err != nil || a == nil {
		if err == nil {
			err = errors.New("no analysis")
		}
		debugf("compiling the line table with the test bodies: %v", err)
		s.report.How = "analysis failed: " + err.Error()
		table, err := s.compile("files", s.compileArgs)
		return table, "", err
	}
	s.report.Kept, s.report.GenericTestMethods = a.Refined.Kept, a.GenericTestMethods

	if s.report.TestFiles == s.report.Files {
		// An external test package: its archive is imported by the test's main
		// package only.
		if a.TestFilesAddNothing {
			s.report.How = "test files only, no instance"
			return LineTable{}, "", nil
		}
		s.report.How = "test files only, refined"
		table, err := s.compileRefined(a.Refined)
		return table, "", err
	}

	id := key
	if a.GenericTestMethods {
		id = ""
	}
	plainArgs := withoutTestFiles(s.compileArgs)
	var (
		plain LineTable
		how   string
	)
	if waited, err := s.share.Wait(s.ctx, s.pkgPath, key); err == nil && waited != nil {
		plain, how = *waited, "waited"
	} else {
		plain, how, err = s.shared(key, func() (LineTable, error) { return s.compile("plain", plainArgs) })
		if err != nil {
			s.report.How = "plain table failed, refined: " + err.Error()
			table, err := s.compileRefined(a.Refined)
			return table, id, err
		}
	}
	if a.TestFilesAddNothing {
		s.report.How = how + ", test files add nothing"
		return plain, id, nil
	}
	if err := a.writeGenericOnly(); err != nil {
		s.report.How = how + ", generic-only copies failed, refined: " + err.Error()
		table, err := s.compileRefined(a.Refined)
		return table, id, err
	}
	generic, err := s.compile("generic only", replaceFiles(s.compileArgs, a.GenericOnly))
	if err != nil {
		s.report.How = how + ", generic-only compilation failed, refined: " + err.Error()
		table, err := s.compileRefined(a.Refined)
		return table, id, err
	}
	s.report.How = how + ", completed with the generic-only compilation"
	return LineTable{
		Code:    unionLines(plain.Code, genericCode(generic.Code, a.OwnFiles, a.GenericLines)),
		VarInit: plain.VarInit,
	}, id, nil
}

// shared returns the table for key from the job server, or computes it and
// hands it to the job server, or computes it alone when the job server or the
// compilation that computed it failed. It also says which it did.
func (s *sharedTable) shared(key string, compute func() (LineTable, error)) (LineTable, string, error) {
	table, finish, err := s.share.Start(s.ctx, s.pkgPath, key)
	switch {
	case err != nil:
		debugf("compiling the line table without sharing it: %v", err)
		computed, err := compute()
		return computed, "computed alone (" + err2string(err) + ")", err
	case finish == nil:
		return *table, "shared", nil
	}
	computed, computeErr := LineTable{}, errors.New("the line table compilation did not finish")
	defer func() { finish(computed, computeErr) }()
	computed, computeErr = compute()
	return computed, "computed and shared", computeErr
}

func err2string(err error) string {
	if err == nil {
		return "no error"
	}
	return err.Error()
}

// refined compiles the files with the test bodies that cannot change the line
// table removed, or as they are when that fails; the archive gets no ID.
func (s *sharedTable) refined() (LineTable, string, error) {
	table, err := compileStripped(s.ctx, func(args []string) (LineTable, time.Duration, error) {
		table, err := s.compile("refined", args)
		return table, 0, err
	}, func() (strippedTestFiles, error) {
		return stripRefinedTestBodies(s.ctx, s.compileArgs, s.pkgPath, s.modulePath, filepath.Join(s.dir, "stripped"))
	}, s.compileArgs)
	return table, "", err
}

// compileRefined compiles the files with the copies of refined, or as they
// are when that fails.
func (s *sharedTable) compileRefined(refined strippedTestFiles) (LineTable, error) {
	if len(refined.Copies) > 0 {
		table, err := s.compile("refined", replaceFiles(s.compileArgs, refined.Copies))
		if err == nil {
			return table, nil
		}
		debugf("compiling the line table with the test bodies: %v", err)
	}
	return s.compile("files", s.compileArgs)
}

// verify compiles the files as they are, writes the report with the
// differences to the directory EnvStripReportDir names, and returns the line
// table of the files as they are.
func (s *sharedTable) verify(table LineTable, tableErr error) (LineTable, error) {
	defer func() {
		if reportDir := os.Getenv(EnvStripReportDir); reportDir != "" {
			writeJSON(reportDir, s.dir, s.report)
		}
	}()
	full, cpu, err := s.compileFunc(s.compileArgs)
	s.report.FullCPUSeconds = cpu.Seconds()
	if err != nil {
		s.report.VerifyError = err.Error()
		return table, tableErr
	}
	if tableErr == nil {
		s.report.Lost = lineDifference(full.Code, table.Code)
		s.report.Extra = lineDifference(table.Code, full.Code)
		s.report.LostVarInit = lineDifference(full.VarInit, table.VarInit)
		s.report.ExtraVarInit = lineDifference(table.VarInit, full.VarInit)
	}
	return full, nil
}

// tableKey returns the key of the line table of the files of a compile command
// line (tool first) that are not test files: a digest of the compiler, the
// flags that can change the code it generates, the names and contents of the
// files, and the IDs of the archives of the packages they import (archiveID).
// It returns "" when the command line has a flag whose effect the key does not
// capture.
func tableKey(args []string) (string, error) {
	h := sha256.New()
	write := func(parts ...string) {
		for _, part := range parts {
			fmt.Fprintf(h, "%d:%s;", len(part), part)
		}
	}
	write("linecov table v1", args[0])
	importCfg := ""
	var files []string
	rest := args[1:]
	for i := 0; i < len(rest); i++ {
		arg := rest[i]
		if arg == "--" {
			files = append(files, rest[i+1:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			files = append(files, arg)
			continue
		}
		name, value, hasValue := strings.Cut(arg, "=")
		name = "-" + strings.TrimLeft(name, "-")
		if compileValueFlags[name] && !hasValue && i+1 < len(rest) {
			i++
			value, hasValue = rest[i], true
		}
		switch name {
		case "-o", "-asmhdr", "-linkobj", "-buildid", "-c", "-l", "-S", "-dwarf",
			"-json", "-bench", "-cpuprofile", "-memprofile", "-memprofilerate",
			"-blockprofile", "-mutexprofile", "-trace", "-traceprofile":
			// Outputs, and flags that lineTableArgs replaces or drops.
			continue
		case "-trimpath":
			// The names in the listing are resolved whatever it rewrites.
			continue
		case "-importcfg":
			importCfg = value
			continue
		case "-coveragecfg":
			return "", nil
		case "-embedcfg", "-symabis", "-pgoprofile":
			data, err := os.ReadFile(value)
			if err != nil {
				return "", err
			}
			sum := sha256.Sum256(data)
			write(name, hex.EncodeToString(sum[:]))
			continue
		}
		if hasValue {
			write(name + "=" + value)
		} else {
			write(name)
		}
	}

	imports := map[string]bool{}
	fset := token.NewFileSet()
	for _, file := range files {
		if isTestFile(file) {
			continue
		}
		src, err := os.ReadFile(file)
		if err != nil {
			return "", err
		}
		sum := sha256.Sum256(src)
		write("file", file, hex.EncodeToString(sum[:]))
		f, err := parser.ParseFile(fset, file, src, parser.ImportsOnly)
		if err != nil {
			return "", err
		}
		for _, spec := range f.Imports {
			path, err := strconv.Unquote(spec.Path.Value)
			if err != nil {
				return "", err
			}
			imports[path] = true
		}
	}

	packageFiles, importMap, err := readImportConfig(importCfg)
	if err != nil {
		return "", err
	}
	for _, path := range slices.Sorted(maps.Keys(imports)) {
		resolved := path
		if mapped, found := importMap[path]; found {
			resolved = mapped
		}
		archive, found := packageFiles[resolved]
		if !found {
			write("import", path, resolved, "")
			continue
		}
		id, err := archiveID(archive)
		if err != nil {
			return "", err
		}
		write("import", path, resolved, id)
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// readImportConfig returns the packagefile and importmap entries of an import
// configuration.
func readImportConfig(path string) (map[string]string, map[string]string, error) {
	packageFiles, importMap := map[string]string{}, map[string]string{}
	if path == "" {
		return packageFiles, importMap, nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, nil, err
	}
	scanner := bufio.NewScanner(bytes.NewReader(data))
	scanner.Buffer(make([]byte, 0, 64*1024), len(data)+1)
	for scanner.Scan() {
		verb, rest, _ := strings.Cut(strings.TrimSpace(scanner.Text()), " ")
		before, after, found := strings.Cut(rest, "=")
		if !found {
			continue
		}
		switch verb {
		case "packagefile":
			packageFiles[before] = after
		case "importmap":
			importMap[before] = after
		}
	}
	return packageFiles, importMap, scanner.Err()
}

// archiveID returns the ID that the archive at path holds in IDMember, or one
// made of its path when it holds none.
func archiveID(path string) (string, error) {
	id, found, err := readArchiveMember(path, IDMember)
	if err != nil {
		return "", err
	}
	if !found {
		return "file:" + path, nil
	}
	return "id:" + string(id), nil
}

// AppendIDMember appends to the archive at path the member that holds id.
func AppendIDMember(path string, id string) error {
	return appendMember(path, IDMember, []byte(id))
}

// readArchiveMember returns the content of the member of an archive with the
// given name. Files that are not archives have no member.
func readArchiveMember(path string, name string) ([]byte, bool, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, false, err
	}
	defer file.Close()
	var magic [8]byte
	if _, err := io.ReadFull(file, magic[:]); err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return nil, false, nil
		}
		return nil, false, err
	}
	if string(magic[:]) != "!<arch>\n" {
		return nil, false, nil
	}
	var header [60]byte
	for {
		if _, err := io.ReadFull(file, header[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil, false, nil
			}
			return nil, false, fmt.Errorf("reading archive %q: %w", path, err)
		}
		size, err := strconv.ParseInt(strings.TrimSpace(string(header[48:58])), 10, 64)
		if err != nil || size < 0 {
			return nil, false, fmt.Errorf("reading archive %q: malformed member size %q", path, header[48:58])
		}
		if strings.TrimRight(string(header[:16]), " ") == name {
			data := make([]byte, size)
			if _, err := io.ReadFull(file, data); err != nil {
				return nil, false, fmt.Errorf("reading %s of %q: %w", name, path, err)
			}
			return data, true, nil
		}
		// Members start at even offsets.
		if _, err := file.Seek(size+size%2, io.SeekCurrent); err != nil {
			return nil, false, fmt.Errorf("reading archive %q: %w", path, err)
		}
	}
}
