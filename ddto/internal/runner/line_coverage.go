package runner

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	goversion "go/version"
	"io"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	"github.com/DataDog/ddtest/ddto/internal/instrument"
	"github.com/DataDog/ddtest/ddto/internal/linecov"
	"github.com/DataDog/ddtest/ddto/internal/toolwrap"
)

// Line coverage: the repository's packages compile with probes that mark the
// blocks that each test runs, and Mini reports the lines of each test. ddto
// adds a marker file to each package, which keys the package's compiles in
// the build cache and tells ddto's tool to instrument them. The runtime gives
// each goroutine its row of counters (instrument.TransformLineCoverageRuntime).

const (
	// The markers of a package, of its internal test files and of its
	// external test package.
	lineCoverageMarkerFile      = toolwrap.LineCoverageMarker + ".go"
	lineCoverageTestMarkerFile  = toolwrap.LineCoverageMarker + "_test.go"
	lineCoverageXTestMarkerFile = toolwrap.LineCoverageMarker + "_x_test.go"
	// lineCoverageRuntimeFile is the file that line coverage adds to the
	// runtime.
	lineCoverageRuntimeFile = "zz_ddtest_linecov_runtime.go"
	// lineCoverageDir is the directory, next to a compile's output, where the
	// tool writes the instrumented sources.
	lineCoverageDir = "linecov"
)

// LineCoverageEntry is what ddto's tool needs to instrument the compiles of
// the repository's packages.
type LineCoverageEntry struct {
	// Roots hold the repository's files, but for those in Excluded, such as
	// the module cache.
	Roots, Excluded []string
	// ModulePath and ModuleDir are the main module's: a package compiles the
	// generic code of the module's other packages that it instantiates.
	ModulePath, ModuleDir string
	// ShareDir is where the compiles of the same files share their line
	// table.
	ShareDir string
	// GoVersion is the toolchain's, which decides how response files quote
	// arguments.
	GoVersion string
}

// lineCoverageSummary is what a build with line coverage instruments.
type lineCoverageSummary struct {
	packages, markers int
}

// prepareLineCoverage edits the runtime and adds a marker to each package of
// the repository that the build with tests lists, as prepareFileCoverage
// selects them. It returns the tool's plan, or why the build goes without line
// coverage; the overlay changes only once every check passes. key is
// lineCoverageKey's.
func prepareLineCoverage(tested []goPackage, roots, excluded []string, replacements map[string]string, temp, goVersion, key string) (*LineCoverageEntry, lineCoverageSummary, string, error) {
	var summary lineCoverageSummary
	inside := func(dir string, roots []string) bool {
		for _, root := range roots {
			if rel, err := filepath.Rel(root, dir); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
				return true
			}
		}
		return false
	}
	for _, p := range tested {
		// A plugin built without the probes would not load: Go checks that
		// the packages that it shares with the test binary are the same.
		if base, _, _ := strings.Cut(p.ImportPath, " ["); base == "plugin" {
			return nil, summary, "plugin", nil
		}
	}
	runtimePackage := findPackage(tested, "runtime")
	if runtimePackage == nil {
		return nil, summary, "the runtime package not listed", nil
	}
	sources, err := packageSources(runtimePackage, replacements)
	if err != nil {
		return nil, summary, err.Error(), nil
	}
	edited, err := instrument.TransformLineCoverageRuntime(sources)
	if err != nil {
		return nil, summary, err.Error(), nil
	}
	added := map[string]string{filepath.Join(runtimePackage.Dir, lineCoverageRuntimeFile): instrument.LineCoverageRuntimeHook}
	testsBuilt := map[string]bool{}
	for _, p := range tested {
		if p.ForTest != "" {
			testsBuilt[p.ForTest] = true
		}
	}
	var packages []goPackage
	seen := map[string]bool{}
	for _, p := range tested {
		base, _, _ := strings.Cut(p.ImportPath, " [")
		if isTestMain(p) || p.ForTest != "" && base == p.ForTest+"_test" || seen[base] {
			continue
		}
		seen[base] = true
		p.ImportPath = base
		packages = append(packages, p)
	}
	markers := map[string]string{}
	for _, p := range packages {
		// Main packages compile with -p main, test mains included, and get no
		// probes.
		if p.Standard || p.Error != nil || p.Dir == "" || p.Name == "" || p.Name == "main" ||
			p.ImportPath == miniModule || strings.HasPrefix(p.ImportPath, miniModule+"/") || !inside(p.Dir, roots) || inside(p.Dir, excluded) {
			continue
		}
		summary.packages++
		regular := len(p.GoFiles)+len(p.CgoFiles) > 0
		if regular {
			markers[filepath.Join(p.Dir, lineCoverageMarkerFile)] = lineCoverageMarker(p.Name, key)
		}
		if !testsBuilt[p.ImportPath] {
			continue
		}
		// The test variant of a regular package compiles its marker.
		if len(p.TestGoFiles) > 0 && !regular {
			markers[filepath.Join(p.Dir, lineCoverageTestMarkerFile)] = lineCoverageMarker(p.Name, key)
		}
		if len(p.XTestGoFiles) > 0 {
			markers[filepath.Join(p.Dir, lineCoverageXTestMarkerFile)] = lineCoverageMarker(p.Name+"_test", key)
		}
	}
	for logical := range markers {
		added[logical] = markers[logical]
	}
	for logical := range added {
		if _, exists := replacements[logical]; exists {
			return nil, summary, "generated file in the overlay: " + logical, nil
		}
		if _, err := os.Lstat(logical); err == nil {
			return nil, summary, "generated file already exists: " + logical, nil
		}
		// Embed patterns resolve through the overlay: a marker that one
		// matched would change what a package embeds.
		for _, p := range packages {
			for _, patterns := range [][]string{p.EmbedPatterns, p.TestEmbedPatterns, p.XTestEmbedPatterns} {
				for _, pattern := range patterns {
					if runtime.GOOS == "windows" && strings.Contains(pattern, `\`) {
						return nil, summary, fmt.Sprintf("%s's embed pattern %q has a backslash", p.ImportPath, pattern), nil
					}
				}
				if pattern := matchingEmbedPattern(p.Dir, patterns, logical); pattern != "" {
					return nil, summary, fmt.Sprintf("%s's embed pattern %q would match %s", p.ImportPath, pattern, logical), nil
				}
			}
		}
	}
	dir := filepath.Join(temp, "linecov")
	if err := os.MkdirAll(filepath.Join(dir, "share"), 0o700); err != nil {
		return nil, summary, "", err
	}
	for logical, src := range edited {
		backing := filepath.Join(dir, "runtime-"+filepath.Base(logical))
		if err := os.WriteFile(backing, src, 0o600); err != nil {
			return nil, summary, "", err
		}
		replacements[logical] = backing
	}
	// The tool finds a compile's marker by its name, which the backing keeps.
	for i, logical := range slices.Sorted(maps.Keys(added)) {
		backing := filepath.Join(dir, strconv.Itoa(i), filepath.Base(logical))
		if err := os.MkdirAll(filepath.Dir(backing), 0o700); err != nil {
			return nil, summary, "", err
		}
		if err := os.WriteFile(backing, []byte(added[logical]), 0o600); err != nil {
			return nil, summary, "", err
		}
		replacements[logical] = backing
	}
	summary.markers = len(markers)
	entry := &LineCoverageEntry{Roots: roots, Excluded: excluded, ShareDir: filepath.Join(dir, "share"), GoVersion: goVersion}
	for _, p := range tested {
		if p.Module != nil && p.Module.Main && p.Module.Dir != "" && (entry.ModuleDir == "" || inside(p.Dir, []string{p.Module.Dir}) && len(p.Module.Dir) > len(entry.ModuleDir)) {
			entry.ModulePath, entry.ModuleDir = p.Module.Path, p.Module.Dir
		}
	}
	return entry, summary, "", nil
}

// lineCoverageMarker returns the marker of a package named name. Its imports
// give the compile the packages that probes use; key changes the build cache
// keys of the instrumented packages when the ddto executable changes, as it may
// instrument them differently.
func lineCoverageMarker(name, key string) string {
	return "// Code generated by the Test Optimization CLI. DO NOT EDIT.\n\n// line coverage " + key + "\n\npackage " + name +
		"\n\nimport (\n\t_ \"runtime\"\n\t_ \"sync/atomic\"\n)\n"
}

// lineCoverageKey identifies the ddto executable: its Go build ID, or the
// digest of its content.
func lineCoverageKey() (string, error) {
	path, err := os.Executable()
	if err != nil {
		return "", err
	}
	f, err := os.Open(path)
	if err != nil {
		return "", err
	}
	defer f.Close()
	// The linker writes the build ID near the start of the text.
	head := make([]byte, 64<<10)
	n, err := io.ReadFull(f, head)
	if err != nil && !errors.Is(err, io.ErrUnexpectedEOF) && !errors.Is(err, io.EOF) {
		return "", err
	}
	const prefix = "\xff Go build ID: \""
	if i := bytes.Index(head[:n], []byte(prefix)); i >= 0 {
		rest := head[i+len(prefix) : n]
		if j := bytes.IndexByte(rest, '"'); j > 0 {
			return "build ID " + string(rest[:j]), nil
		}
	}
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	digest := sha256.New()
	if _, err := io.Copy(digest, f); err != nil {
		return "", err
	}
	return "sha256 " + hex.EncodeToString(digest.Sum(nil)), nil
}

// isLineCoverageMarker reports whether a compile's source file is a marker,
// or what go made of one, such as cover's copy.
func isLineCoverageMarker(path string) bool {
	return strings.HasPrefix(filepath.Base(path), toolwrap.LineCoverageMarker)
}

// expandedCommand is a tool's command line, tool first, with response files
// expanded.
type expandedCommand struct {
	args []string
	// response reports that go passed the arguments in a response file, as it
	// does when they are long; quoted that the file quotes them, as Go 1.27's
	// does.
	response, quoted bool
}

// expandToolCommand expands the response files of a tool's command line, tool
// first, for a toolchain of goVersion.
func expandToolCommand(args []string, goVersion string) (expandedCommand, error) {
	lang := goversion.Lang(goVersion)
	cmd := expandedCommand{quoted: lang == "" || goversion.Compare(lang, "go1.27") >= 0}
	for i, arg := range args {
		if i == 0 || !strings.HasPrefix(arg, "@") {
			cmd.args = append(cmd.args, arg)
			continue
		}
		data, err := os.ReadFile(arg[1:])
		if err != nil {
			return cmd, err
		}
		cmd.args = append(cmd.args, parseResponseFile(data, cmd.quoted)...)
		cmd.response = true
	}
	return cmd, nil
}

// parseResponseFile returns the arguments of a response file: quoted as
// objabi.ParseArgs reads them, or one per line with backslash escapes, as the
// tools of Go 1.26 and earlier read them.
func parseResponseFile(data []byte, quoted bool) []string {
	if !quoted {
		lines := strings.Split(strings.TrimSpace(strings.ReplaceAll(string(data), "\r", "")), "\n")
		for i, line := range lines {
			lines[i] = strings.NewReplacer(`\\`, `\`, `\n`, "\n").Replace(line)
		}
		return lines
	}
	var args []string
	var arg strings.Builder
	has, single, double := false, false, false
	for i := 0; i < len(data); i++ {
		c := data[i]
		switch {
		case single:
			if c == '\'' {
				single = false
			} else {
				arg.WriteByte(c)
			}
		case double:
			if c == '\\' && i+1 < len(data) {
				switch next := data[i+1]; next {
				case '\\', '"', '$', '`':
					arg.WriteByte(next)
					i++
				case '\n':
					i++
				case '\r':
					if i+2 < len(data) && data[i+2] == '\n' {
						i += 2
					} else {
						arg.WriteByte(c)
					}
				default:
					arg.WriteByte(c)
				}
			} else if c == '"' {
				double = false
			} else {
				arg.WriteByte(c)
			}
		case c == ' ' || c == '\t' || c == '\n' || c == '\r':
			if arg.Len() > 0 || has {
				args = append(args, arg.String())
				arg.Reset()
				has = false
			}
		case c == '\'':
			single, has = true, true
		case c == '"':
			double, has = true, true
		case c == '\\':
			if i+1 < len(data) {
				if data[i+1] == '\n' {
					i++
					continue
				}
				if data[i+1] == '\r' && i+2 < len(data) && data[i+2] == '\n' {
					i += 2
					continue
				}
				arg.WriteByte(data[i+1])
				has = true
				i++
			}
		default:
			arg.WriteByte(c)
		}
	}
	if arg.Len() > 0 || has {
		args = append(args, arg.String())
	}
	return args
}

// encodeResponseArg encodes an argument of a response file, as go writes them.
func encodeResponseArg(arg string, quoted bool) string {
	if !quoted {
		return strings.NewReplacer(`\`, `\\`, "\n", `\n`).Replace(arg)
	}
	if arg == "" {
		return `""`
	}
	if !strings.ContainsAny(arg, " \t\n\r'\"\\$`") {
		return arg
	}
	return `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`, `$`, `\$`, "`", "\\`").Replace(arg) + `"`
}

// commandLine returns the command line that runs args, with a response file
// in dir when go passed one.
func (c expandedCommand) commandLine(args []string, dir string) ([]string, error) {
	if !c.response {
		return args, nil
	}
	var buf bytes.Buffer
	for _, arg := range args[1:] {
		buf.WriteString(encodeResponseArg(arg, c.quoted))
		buf.WriteByte('\n')
	}
	f, err := os.CreateTemp(dir, "args-*")
	if err != nil {
		return nil, err
	}
	_, err = f.Write(buf.Bytes())
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	return []string{args[0], "@" + f.Name()}, nil
}

// sourceStart returns the index of the first source file of a compile command
// line: go puts them last.
func sourceStart(args []string) int {
	start := len(args)
	for start > 1 && strings.HasSuffix(args[start-1], ".go") {
		start--
	}
	return start
}

// toolFlag returns the value of a tool's flag, given as -name value or
// -name=value before end, and the index of the argument that holds it.
func toolFlag(args []string, end int, name string) (value string, index int, ok bool) {
	for i := 1; i < end; i++ {
		if args[i] == name && i+1 < end {
			return args[i+1], i + 1, true
		}
		if v, found := strings.CutPrefix(args[i], name+"="); found {
			return v, i, true
		}
	}
	return "", -1, false
}

// lineCoverageRefusal returns why the build goes without line coverage
// before any package is listed, or "".
func lineCoverageRefusal(plan *Plan, opts options, vendorProvided bool) string {
	switch {
	case !plan.mini:
		return "the SDK runtime"
	case opts.fileCoverage:
		return "--experimental-file-coverage is set"
	case plan.orchestrion:
		return "Orchestrion's -toolexec"
	case vendorProvided:
		// The vendored packages compile from ddto's cache, outside the
		// repository.
		return "the CLI provides the vendored dependencies from its cache"
	}
	return ""
}

// runLineCoverageTool runs a link, or a compile that has a marker, of a build
// with line coverage. It reports false for the other tool invocations, which
// it leaves to the caller.
func runLineCoverageTool(ctx context.Context, plan Overlay, args []string, stdin io.Reader, stdout, stderr io.Writer) (code int, handled bool) {
	entry := plan.LineCoverage
	tool := strings.TrimSuffix(filepath.Base(args[0]), ".exe")
	if tool != "link" && (tool != "compile" || !toolwrap.IsLineCoverageCompile(args)) {
		return 0, false
	}
	cmd, err := expandToolCommand(args, entry.GoVersion)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2, true
	}
	if tool == "link" {
		return runLineCoverageLink(ctx, cmd, stdin, stdout, stderr), true
	}
	if !slices.ContainsFunc(cmd.args[sourceStart(cmd.args):], isLineCoverageMarker) {
		return 0, false
	}
	logical := make(map[string]string, len(plan.Replace))
	for path, backing := range plan.Replace {
		if backing != "" {
			logical[filepath.Clean(backing)] = path
		}
	}
	return runLineCoverageCompile(ctx, entry, logical, cmd, args, stdin, stdout, stderr), true
}

// runLineCoverageLink gives the linker the line tables that the archives of
// the link hold, in a response file: the line table of one package can be
// longer than an argument may be.
func runLineCoverageLink(ctx context.Context, cmd expandedCommand, stdin io.Reader, stdout, stderr io.Writer) int {
	args := cmd.args
	importcfg, _, ok := toolFlag(args, len(args), "-importcfg")
	if !ok {
		return runChainedTool(ctx, args, stdin, stdout, stderr)
	}
	data, err := os.ReadFile(importcfg)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	var flags []string
	for _, line := range strings.Split(string(data), "\n") {
		spec, found := strings.CutPrefix(strings.TrimSpace(line), "packagefile ")
		if !found {
			continue
		}
		_, archive, found := strings.Cut(spec, "=")
		if !found {
			continue
		}
		flag, err := linecov.LinkerFlagFromArchive(archive)
		if err != nil {
			fmt.Fprintf(stderr, "reading the line table of %s: %v\n", archive, err)
			return 2
		}
		if flag != "" {
			flags = append(flags, flag)
		}
	}
	if len(flags) == 0 {
		return runChainedTool(ctx, args, stdin, stdout, stderr)
	}
	slices.Sort(flags)
	path := filepath.Join(filepath.Dir(importcfg), "linecov.flags")
	var buf bytes.Buffer
	for _, flag := range flags {
		buf.WriteString(encodeResponseArg(flag, cmd.quoted))
		buf.WriteByte('\n')
	}
	if err := os.WriteFile(path, buf.Bytes(), 0o600); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	linked, err := cmd.commandLine(slices.Insert(slices.Clone(args), 1, "@"+path), filepath.Dir(importcfg))
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	return runChainedTool(ctx, linked, stdin, stdout, stderr)
}

// runLineCoverageCompile adds probes to the repository files of a compile
// that has a marker, and compiles them with the declarations of their
// counters. The line table comes from a compile of the files as they are,
// which runs while the instrumented files compile; the archive keeps it for
// the link (runLineCoverageLink). original is the command line as go gave it.
func runLineCoverageCompile(ctx context.Context, entry *LineCoverageEntry, logical map[string]string, cmd expandedCommand, original []string, stdin io.Reader, stdout, stderr io.Writer) int {
	args := slices.Clone(cmd.args)
	start := sourceStart(args)
	files := args[start:]
	pkgPath, _, _ := toolFlag(args, start, "-p")
	output, _, _ := toolFlag(args, start, "-o")
	if pkgPath == "" || pkgPath == "main" || output == "" {
		return runChainedTool(ctx, original, stdin, stdout, stderr)
	}
	excluded := append(linecov.ExcludedRoots(args[0]), entry.Excluded...)
	isRepoFile := func(name string) bool {
		if excluded.Contains(name) {
			return false
		}
		for _, root := range entry.Roots {
			if linecov.IsRepoFile(root, name) {
				return true
			}
		}
		return false
	}
	// Test files get no probes and have no lines that count, as with go test
	// -cover. A package of test files still compiles the generic functions of
	// the packages that it tests that it instantiates.
	isCoveredFile := func(name string) bool {
		return isRepoFile(name) && !strings.HasSuffix(name, "_test.go")
	}
	dir := filepath.Join(filepath.Dir(output), lineCoverageDir)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}
	var covered []int
	testFile := ""
	for i := start; i < len(args); i++ {
		file := args[i]
		if isLineCoverageMarker(file) {
			continue
		}
		name, replaced := logical[filepath.Clean(file)]
		if !replaced {
			name = linecov.SourceName(file)
		}
		switch {
		case isCoveredFile(name):
			if replaced {
				// A file of the caller's overlay: the instrumented copy keeps
				// the name of the file that it replaces.
				src, err := os.ReadFile(file)
				if err != nil {
					fmt.Fprintln(stderr, err)
					return 2
				}
				named := filepath.Join(dir, fmt.Sprintf("overlay_%d_%s", i, filepath.Base(name)))
				if err := os.WriteFile(named, append([]byte("//line "+name+":1:1\n"), src...), 0o644); err != nil {
					fmt.Fprintln(stderr, err)
					return 2
				}
				args[i] = named
			}
			covered = append(covered, i)
		case isRepoFile(name):
			testFile = file
		}
	}
	if len(covered) == 0 && testFile == "" {
		return runChainedTool(ctx, original, stdin, stdout, stderr)
	}

	// The line table compile reads the command line as go gave it, with a
	// copy of the import configuration.
	tableCtx, cancelTable := context.WithCancel(ctx)
	defer cancelTable()
	waitTable := linecov.StartLineTable(tableCtx, cmd.args, pkgPath, filepath.Join(dir, "linetable"),
		entry.ModulePath, entry.ModuleDir, isCoveredFile, linecov.DirShare(entry.ShareDir))
	var (
		table    linecov.LineTable
		tableID  string
		tableErr error
		waited   bool
	)
	waitForTable := func(cancel bool) {
		if waited {
			return
		}
		if cancel {
			cancelTable()
		}
		table, tableID, tableErr = waitTable()
		waited = true
	}
	defer waitForTable(true)
	fail := func(err error) int {
		fmt.Fprintln(stderr, err)
		return 2
	}

	instrumenter := linecov.NewPackageInstrumenter(pkgPath)
	instrumenter.AtomicCounters = slices.Contains(args[1:start], "-race")
	// Modules older than go1.17 get the probes that read the row themselves.
	language, _, _ := toolFlag(args, start, "-lang")
	instrumenter.HoistRowPointer = linecov.LanguageAllowsRowPointer(language)
	// With -coveragecfg, the files are cover's output, as go test -cover
	// gives them.
	nativeCfg, cfgIndex, native := toolFlag(args, start, "-coveragecfg")
	if native {
		// Without the statements of cover, the blocks count the statements
		// of the package alone; a failure leaves cover's in them.
		_ = instrumenter.IgnoreCoverStatements(nativeCfg)
	}
	firstFile := ""
	if len(files) > 0 {
		firstFile = args[start]
	}
	for n, i := range covered {
		// Base names are unique within a package, but for generated files
		// that come from different directories: the index keeps them apart.
		outPath := filepath.Join(dir, fmt.Sprintf("%d_%s", n, filepath.Base(args[i])))
		changed, err := instrumenter.InstrumentFile(args[i], outPath)
		if err != nil {
			return fail(fmt.Errorf("instrumenting %q for line coverage: %w", args[i], err))
		}
		if changed {
			args[i] = outPath
		}
	}
	filesOnly := instrumenter.BlockCount() == 0
	if len(covered) == 0 {
		name, err := linecov.PackageName(testFile)
		if err != nil {
			return fail(fmt.Errorf("reading the package name of %q: %w", testFile, err))
		}
		instrumenter.SetPackageName(name)
	}
	// The compiler configuration goes first, as it decides what the
	// declarations hold.
	cfgPath := filepath.Join(dir, "linecov.cfg")
	switch {
	case filesOnly:
	case native:
		merged, err := instrumenter.MergeCompilerConfig(nativeCfg, cfgPath, pkgPath, firstFile)
		if err != nil {
			return fail(fmt.Errorf("merging the line coverage compiler configuration with %q: %w", nativeCfg, err))
		}
		if merged {
			if args[cfgIndex] == nativeCfg {
				args[cfgIndex] = cfgPath
			} else {
				args[cfgIndex] = "-coveragecfg=" + cfgPath
			}
		}
	default:
		if err := instrumenter.WriteCompilerConfig(cfgPath); err != nil {
			return fail(fmt.Errorf("writing the line coverage compiler configuration: %w", err))
		}
		args = slices.Insert(args, start, "-coveragecfg="+cfgPath)
		start++
	}
	instrumenter.DeferLineTable(true)
	declarations := filepath.Join(dir, "linecov_declarations.go")
	if err := instrumenter.WriteDeclarations(declarations); err != nil {
		return fail(fmt.Errorf("writing the line coverage declarations: %w", err))
	}
	// First, so that the registration of go test -cover's data that it may
	// hold runs before any other code of the package.
	args = slices.Insert(args, start, declarations)
	compile, err := cmd.commandLine(args, dir)
	if err != nil {
		return fail(err)
	}
	if code := runChainedTool(ctx, compile, stdin, stdout, stderr); code != 0 {
		return code
	}
	waitForTable(false)
	if tableErr != nil {
		// The package compiled, but the line table compile failed: the
		// declarations get the line table of the instrumented package,
		// which the binary's line table holds.
		instrumenter.DeferLineTable(false)
		if err := instrumenter.WriteDeclarations(declarations); err != nil {
			return fail(fmt.Errorf("writing the line coverage declarations: %w", err))
		}
		// A package variable that an inlined call initializes, such as
		// errors.New, would otherwise become static data, without code in
		// the binary's line table.
		args = slices.Insert(args, 1, "-d=inlstaticinit=0")
		if compile, err = cmd.commandLine(args, dir); err != nil {
			return fail(err)
		}
		return runChainedTool(ctx, compile, stdin, stdout, stderr)
	}
	instrumenter.SetLineTable(table)
	if err := linecov.AppendTableMember(output, pkgPath, instrumenter.LineTableData()); err != nil {
		return fail(fmt.Errorf("adding the line table to the archive: %w", err))
	}
	if tableID != "" {
		if err := linecov.AppendIDMember(output, tableID); err != nil {
			return fail(fmt.Errorf("adding the line table ID to the archive: %w", err))
		}
	}
	return 0
}
