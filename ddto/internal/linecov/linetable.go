package linecov

import (
	"bufio"
	"bytes"
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"
)

// LineTable is, by file, the lines that the line table of a package maps code
// to when the package is compiled without coverage probes and without
// inlining. Probes and inlining change the code the compiler generates: a
// branch that the compiler would turn into a conditional move stays a branch
// when a probe is in it, and a function inlined at all its calls has no
// prologue left on its header line. The lines that count are those of the
// plain build.
type LineTable struct {
	// Code are the lines code maps to.
	Code map[string][]int
	// VarInit are the lines of the code that initialises the package
	// variables, which runs at package initialization.
	VarInit map[string][]int
}

// compileValueFlags are the compiler flags that take a value, which may be the
// next argument.
var compileValueFlags = map[string]bool{
	"-D": true, "-I": true, "-asmhdr": true, "-bench": true, "-blockprofile": true,
	"-buildid": true, "-c": true, "-coveragecfg": true, "-cpuprofile": true,
	"-d": true, "-embedcfg": true, "-env": true, "-gendwarfinl": true,
	"-goversion": true, "-importcfg": true, "-installsuffix": true, "-json": true,
	"-lang": true, "-linkobj": true, "-memprofile": true, "-memprofilerate": true,
	"-mutexprofile": true, "-o": true, "-p": true, "-pgoprofile": true,
	"-spectre": true, "-symabis": true, "-trace": true, "-traceprofile": true,
	"-trimpath": true,
}

const (
	// EnvStripTestBodies selects what the line table compilation does with the
	// function bodies of test files. Unset or "on", it compiles copies of the
	// test files without the bodies that cannot change the line table (see
	// stripRefinedTestBodies), and the files as they are if that fails.
	// "mentions" does the same with the copies of stripTestBodies, which keep
	// every body that refers to generic code. "off" compiles the files as they
	// are. "verify" compiles as they are and as unset does, writes a report of
	// the differences to the directory EnvStripReportDir names, and returns the
	// line table of the files as they are. "verify2" does the same for the
	// cheaper compilations of strippedVariants.
	EnvStripTestBodies = "DDTEST_INSTRUMENT_LINECOV_STRIP"
	// EnvStripReportDir is the directory for the reports of the "verify" and
	// "verify2" modes of EnvStripTestBodies.
	EnvStripReportDir = "DDTEST_INSTRUMENT_LINECOV_STRIP_REPORT_DIR"
	// EnvTableDumpDir, when set, names a directory where every line table is
	// written, with the package, its files and a digest of its import
	// configuration.
	EnvTableDumpDir = "DDTEST_INSTRUMENT_LINECOV_TABLE_DUMP_DIR"
)

// CompileLineTable compiles the files of a compile command again, without
// probes and without inlining, and returns the line table of the result for
// the files keep accepts. args is the compile command line as cmd/go wrote it,
// tool first, before any change; pkgPath is the package's import path, as
// passed with -p. The compilation runs in the current directory, like the
// original one, and writes its outputs to dir. Lines of other packages of the
// module at moduleDir, whose path is modulePath, are resolved too: a package
// compiles the generic functions of others that it instantiates. The output of
// cmd/cover is compiled without the statements it adds; see
// withoutCoverStatements.
func CompileLineTable(ctx context.Context, args []string, pkgPath string, dir string, modulePath string, moduleDir string, keep func(name string) bool) (LineTable, error) {
	if len(args) < 2 {
		return LineTable{}, fmt.Errorf("no compile command")
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return LineTable{}, err
	}
	compileArgs, trimpath := lineTableArgs(args[1:], dir)
	compileArgs = withoutCoverStatements(ctx, compileArgs, filepath.Join(dir, "cover"))
	resolver := newNameResolver(trimpath, modulePath, moduleDir)
	compile := func(compileArgs []string) (LineTable, time.Duration, error) {
		return compileListing(ctx, args[0], compileArgs, pkgPath, resolver.resolve, keep)
	}
	strip := func() (strippedTestFiles, error) {
		return stripRefinedTestBodies(ctx, compileArgs, pkgPath, modulePath, filepath.Join(dir, "stripped"))
	}

	var (
		table LineTable
		err   error
	)
	switch os.Getenv(EnvStripTestBodies) {
	case "off":
		table, _, err = compile(compileArgs)
	case "verify":
		table, err = verifyStripped(compile, strip, compileArgs, pkgPath, dir)
	case "verify2":
		variants := func() (strippedVariants, error) {
			return stripVariants(ctx, compileArgs, pkgPath, modulePath, filepath.Join(dir, "variants"), true)
		}
		table, err = verifyVariants(compile, variants, compileArgs, pkgPath, dir)
	case "mentions":
		mentions := func() (strippedTestFiles, error) {
			return stripTestBodies(ctx, compileArgs, pkgPath, modulePath, filepath.Join(dir, "stripped"))
		}
		table, err = compileStripped(ctx, compile, mentions, compileArgs)
	default:
		table, err = compileStripped(ctx, compile, strip, compileArgs)
	}
	if err == nil {
		if dumpDir := os.Getenv(EnvTableDumpDir); dumpDir != "" {
			dumpTable(dumpDir, table, compileArgs, pkgPath, dir)
		}
	}
	return table, err
}

// compileStripped compiles the files with the test bodies that cannot change
// the line table removed, or as they are when that fails.
func compileStripped(ctx context.Context, compile func([]string) (LineTable, time.Duration, error), strip func() (strippedTestFiles, error), compileArgs []string) (LineTable, error) {
	stripped, err := strip()
	switch {
	case err != nil:
		debugf("compiling the line table with the test bodies: %v", err)
	case len(stripped.Copies) > 0:
		table, _, err := compile(replaceFiles(compileArgs, stripped.Copies))
		if err == nil {
			return table, nil
		}
		debugf("compiling the line table with the test bodies: %v", err)
	}
	table, _, err := compile(compileArgs)
	return table, err
}

// replaceFiles returns a copy of a compile command line, without the tool,
// with the files that replacements maps replaced.
func replaceFiles(args []string, replacements map[string]string) []string {
	out := slices.Clone(args)
	for _, i := range fileIndexes(out) {
		if replacement, ok := replacements[out[i]]; ok {
			out[i] = replacement
		}
	}
	return out
}

// fileIndexes returns the indexes of the files of a compile command line,
// without the tool.
func fileIndexes(args []string) []int {
	var indexes []int
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			for j := i + 1; j < len(args); j++ {
				indexes = append(indexes, j)
			}
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			indexes = append(indexes, i)
			continue
		}
		name, _, hasValue := strings.Cut(arg, "=")
		if !hasValue && compileValueFlags["-"+strings.TrimLeft(name, "-")] {
			i++
		}
	}
	return indexes
}

// compileListing runs a compile command that lists the code it generates, and
// returns the line table of the listing, and the processor time of the
// compiler.
func compileListing(ctx context.Context, tool string, compileArgs []string, pkgPath string, resolve func(rel string, orig string) string, keep func(name string) bool) (LineTable, time.Duration, error) {
	cmd := exec.CommandContext(ctx, tool, compileArgs...)
	stderr := &limitedBuffer{limit: 4096}
	cmd.Stderr = stderr
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return LineTable{}, 0, err
	}
	if err := cmd.Start(); err != nil {
		return LineTable{}, 0, err
	}
	// The compiler reports errors on its standard output, where a compilation
	// that fails early prints nothing else.
	stdoutStart := &limitedBuffer{limit: 4096}
	listing := io.TeeReader(stdout, stdoutStart)
	table, parseErr := parseListing(listing, pkgPath, resolve, keep)
	// Read what the parser left, so that the compiler does not block writing it.
	_, _ = io.Copy(io.Discard, stdout)
	waitErr := cmd.Wait()
	var cpu time.Duration
	if cmd.ProcessState != nil {
		cpu = cmd.ProcessState.UserTime() + cmd.ProcessState.SystemTime()
	}
	if waitErr != nil {
		output := stderr.buf.Bytes()
		if len(bytes.TrimSpace(output)) == 0 {
			output = stdoutStart.buf.Bytes()
		}
		return LineTable{}, cpu, fmt.Errorf("compiling without probes: %w: %s", waitErr, bytes.TrimSpace(output))
	}
	if parseErr != nil {
		return LineTable{}, cpu, fmt.Errorf("reading the code listing: %w", parseErr)
	}
	return table, cpu, nil
}

// StartLineTable runs CompileSharedLineTable in the background, and returns a
// function that waits for its results. The compilation reads a copy of the
// import configuration, made before StartLineTable returns: the caller may
// then replace the file at the original path, while the compiler starts.
func StartLineTable(ctx context.Context, args []string, pkgPath string, dir string, modulePath string, moduleDir string, keep func(name string) bool, share TableShare) func() (LineTable, string, error) {
	var (
		table LineTable
		id    string
		err   error
		done  = make(chan struct{})
	)
	tableArgs, copyErr := copyImportConfig(args, dir)
	go func() {
		defer close(done)
		if copyErr != nil {
			err = copyErr
			return
		}
		table, id, err = CompileSharedLineTable(ctx, tableArgs, pkgPath, dir, modulePath, moduleDir, keep, share)
	}()
	return func() (LineTable, string, error) {
		<-done
		return table, id, err
	}
}

// copyImportConfig copies the import configuration that a compile command
// line (tool first) names into dir, and returns a copy of the command line
// that names the copy instead.
func copyImportConfig(args []string, dir string) ([]string, error) {
	out := slices.Clone(args)
	for i := 1; i < len(out); i++ {
		arg := out[i]
		if arg == "--" || !strings.HasPrefix(arg, "-") || arg == "-" {
			break
		}
		name, value, inline := strings.Cut(arg, "=")
		name = "-" + strings.TrimLeft(name, "-")
		if !inline {
			if !compileValueFlags[name] || i+1 >= len(out) {
				continue
			}
			i++
			value = out[i]
		}
		if name != "-importcfg" {
			continue
		}
		data, err := os.ReadFile(value)
		if err != nil {
			return nil, fmt.Errorf("copying the import configuration: %w", err)
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		copyPath := filepath.Join(dir, "importcfg")
		if err := os.WriteFile(copyPath, data, 0o644); err != nil {
			return nil, fmt.Errorf("copying the import configuration: %w", err)
		}
		if inline {
			out[i] = name + "=" + copyPath
		} else {
			out[i] = copyPath
		}
		return out, nil
	}
	return out, nil
}

// lineTableArgs returns the arguments for compiling the files of a compile
// command line again (args, tool excluded), without inlining, with the
// generated code listed on the standard output, and with the outputs written
// to dir. It also returns the -trimpath rewrites of the command line.
func lineTableArgs(args []string, dir string) ([]string, string) {
	// First, as the flag parser stops at the first file. A second -l turns
	// inlining back on, so the command line's own -l and -S are dropped. The
	// listing is the same without debug information, which takes time to make;
	// the command line's own -dwarf is dropped too.
	out := make([]string, 0, len(args)+3)
	out = append(out, "-l", "-S", "-dwarf=false")
	trimpath := ""
	for i := 0; i < len(args); i++ {
		arg := args[i]
		if arg == "--" {
			out = append(out, args[i:]...)
			break
		}
		if !strings.HasPrefix(arg, "-") || arg == "-" {
			out = append(out, arg)
			continue
		}
		name, value, hasValue := strings.Cut(arg, "=")
		name = "-" + strings.TrimLeft(name, "-")
		if compileValueFlags[name] && !hasValue && i+1 < len(args) {
			i++
			value, hasValue = args[i], true
		}
		switch name {
		case "-l", "-S", "-dwarf":
			continue
		case "-o", "-asmhdr", "-linkobj":
			out = append(out, name, filepath.Join(dir, name[1:]))
			continue
		case "-json", "-bench", "-cpuprofile", "-memprofile", "-memprofilerate",
			"-blockprofile", "-mutexprofile", "-trace", "-traceprofile":
			// Outputs of the original compilation.
			continue
		case "-trimpath":
			trimpath = value
		}
		if hasValue {
			out = append(out, name+"="+value)
		} else {
			out = append(out, name)
		}
	}
	return out, trimpath
}

// listingParser reads the listing of the code that the compiler prints with
// -S, and builds the line table of that code the way the compiler does
// (funcpctab and pctofileline in cmd/internal/obj): each instruction takes the
// file and line of its position, except a TEXT or NOP pseudo-instruction, or
// one at line 0, which keeps those of the instruction before it. Only the
// instructions that take space in the code count.
type listingParser struct {
	resolve    func(rel string, orig string) string
	keep       func(name string) bool
	initPrefix string // name prefix of the functions that initialise package variables
	code       map[string]map[int]bool
	varInit    map[string]map[int]bool
	kept       map[string]bool
	fn         funcState

	// The last position resolved, and its result.
	posText string
	pos     filePos
	rawLine int // the line of the position in its source file
}

// funcState is the state of the function being read.
type funcState struct {
	inFunc  bool
	size    int64
	isInit  bool
	started bool
	pc      int64   // of the last instruction read
	value   filePos // in effect from pc
	current filePos // after the instructions read
}

// filePos is a file and line of the line table; file is empty when unknown.
type filePos struct {
	file string
	line int
}

func parseListing(r io.Reader, pkgPath string, resolve func(rel string, orig string) string, keep func(name string) bool) (LineTable, error) {
	p := listingParser{
		resolve:    resolve,
		keep:       keep,
		initPrefix: pathToPrefix(pkgPath) + ".",
		code:       map[string]map[int]bool{},
		varInit:    map[string]map[int]bool{},
		kept:       map[string]bool{},
	}
	scanner := bufio.NewScanner(r)
	scanner.Buffer(make([]byte, 0, 64*1024), 16*1024*1024)
	for scanner.Scan() {
		if err := p.line(scanner.Text()); err != nil {
			return LineTable{}, err
		}
	}
	if err := scanner.Err(); err != nil {
		return LineTable{}, err
	}
	p.endFunc()
	return LineTable{Code: sortedLines(p.code), VarInit: sortedLines(p.varInit)}, nil
}

func (p *listingParser) line(text string) error {
	if text == "" {
		return nil
	}
	if text[0] != '\t' && text[0] != ' ' {
		// The header of a symbol: "<name> STEXT [attributes] size=<n> args=...".
		p.endFunc()
		name, rest, isText := strings.Cut(text, " STEXT ")
		if !isText {
			return nil
		}
		_, sizeText, found := strings.Cut(rest, "size=")
		if !found {
			return fmt.Errorf("no size in %q", text)
		}
		sizeText, _, _ = strings.Cut(sizeText, " ")
		size, err := strconv.ParseInt(sizeText, 10, 64)
		if err != nil {
			return fmt.Errorf("size in %q: %w", text, err)
		}
		p.fn = funcState{inFunc: true, size: size, isInit: p.isVarInitFunc(name)}
		return nil
	}
	fn := &p.fn
	if !fn.inFunc || !strings.HasPrefix(text, "\t0x") {
		return nil
	}
	// An instruction, "\t0x<pc> <pc> (<position>)\t<instruction>", or a line of
	// the dump of the code, "\t0x<offset> <bytes>".
	fields := text[3:]
	_, fields, found := strings.Cut(fields, " ")
	if !found {
		return nil
	}
	pcText, fields, found := strings.Cut(fields, " (")
	if !found || pcText == "" || strings.Trim(pcText, "0123456789") != "" {
		return nil
	}
	pc, err := strconv.ParseInt(pcText, 10, 64)
	if err != nil {
		return err
	}
	posText, instruction, found := strings.Cut(fields, ")\t")
	if !found {
		return fmt.Errorf("no position in %q", text)
	}
	op, _, _ := strings.Cut(instruction, "\t")
	if pc < fn.pc {
		return fmt.Errorf("instructions out of order at %q", text)
	}
	if fn.started && pc > fn.pc {
		p.add(fn.value)
	}
	if op != "TEXT" && op != "NOP" {
		if pos, rawLine := p.position(posText); rawLine != 0 {
			fn.current = pos
		}
	}
	fn.started, fn.pc, fn.value = true, pc, fn.current
	return nil
}

// endFunc records the last instruction of the function being read.
func (p *listingParser) endFunc() {
	if fn := &p.fn; fn.inFunc && fn.started && fn.size > fn.pc {
		p.add(fn.value)
	}
	p.fn = funcState{}
}

func (p *listingParser) add(pos filePos) {
	if pos.file == "" || pos.line <= 0 {
		return
	}
	kept, found := p.kept[pos.file]
	if !found {
		kept = p.keep(pos.file)
		p.kept[pos.file] = kept
	}
	if !kept {
		return
	}
	addLine(p.code, pos.file, pos.line)
	if p.fn.isInit {
		addLine(p.varInit, pos.file, pos.line)
	}
}

func addLine(lines map[string]map[int]bool, file string, line int) {
	set := lines[file]
	if set == nil {
		set = map[int]bool{}
		lines[file] = set
	}
	set[line] = true
}

// position returns the file and line of the line table for a position of the
// listing, "<file>:<line>", or "<file>:<line>[<source file>:<source line>]"
// for a position that a //line directive maps, and the line of the position
// in its source file. It returns line 0 for an unknown position, "?".
func (p *listingParser) position(text string) (filePos, int) {
	if text == p.posText {
		return p.pos, p.rawLine
	}
	pos, rawLine := filePos{}, 0
	rel, orig := text, ""
	if strings.HasSuffix(text, "]") {
		if i := strings.LastIndexByte(text, '['); i >= 0 {
			rel, orig = text[:i], text[i+1:len(text)-1]
		}
	}
	relName, relLine, ok := splitFileLine(rel)
	if ok {
		rawLine = relLine
		origName := ""
		if orig != "" {
			origName, rawLine, ok = splitFileLine(orig)
		}
		if ok {
			pos = filePos{file: p.resolve(relName, origName), line: relLine}
		} else {
			rawLine = 0
		}
	}
	p.posText, p.pos, p.rawLine = text, pos, rawLine
	return pos, rawLine
}

// splitFileLine splits "<file>:<line>".
func splitFileLine(text string) (string, int, bool) {
	i := strings.LastIndexByte(text, ':')
	if i <= 0 {
		return "", 0, false
	}
	line, err := strconv.Atoi(text[i+1:])
	if err != nil || line < 0 {
		return "", 0, false
	}
	return text[:i], line, true
}

// isVarInitFunc reports whether name is a function that the compiler generates
// for the package variable initialisers: <pkg>.init, or <pkg>.map.init.<n> for
// large map literals. The user's init functions are <pkg>.init.<n>.
func (p *listingParser) isVarInitFunc(name string) bool {
	rest, found := strings.CutPrefix(name, p.initPrefix)
	if !found {
		return false
	}
	if rest == "init" {
		return true
	}
	n, found := strings.CutPrefix(rest, "map.init.")
	return found && n != "" && strings.Trim(n, "0123456789") == ""
}

func sortedLines(lines map[string]map[int]bool) map[string][]int {
	result := make(map[string][]int, len(lines))
	for file, set := range lines {
		list := make([]int, 0, len(set))
		for line := range set {
			list = append(list, line)
		}
		slices.Sort(list)
		result[file] = list
	}
	return result
}

// pathToPrefix returns the prefix of the symbols of the package with the
// import path, as cmd/internal/objabi.PathToPrefix does: control characters,
// space, '%', '"', bytes from 0x7f, and dots in the last path element are
// escaped as %xx.
func pathToPrefix(path string) string {
	slash := strings.LastIndexByte(path, '/')
	var b strings.Builder
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c <= ' ' || (c == '.' && i > slash) || c == '%' || c == '"' || c >= 0x7f {
			fmt.Fprintf(&b, "%%%02x", c)
		} else {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// nameResolver turns the file names of the listing into the names of the
// block table: absolute, without -trimpath rewrites, and with the names of
// //line directives resolved against the directory of the file they are in,
// as go/scanner does.
type nameResolver struct {
	// rewrites are the -trimpath rewrites that can be undone: a prefix, and
	// the non-empty text that replaces it.
	rewrites   [][2]string
	modulePath string
	moduleDir  string
}

func newNameResolver(trimpath string, modulePath string, moduleDir string) *nameResolver {
	r := &nameResolver{modulePath: modulePath, moduleDir: moduleDir}
	for _, rewrite := range strings.Split(trimpath, ";") {
		if from, to, found := strings.Cut(rewrite, "=>"); found && from != "" && to != "" {
			r.rewrites = append(r.rewrites, [2]string{from, to})
		}
	}
	return r
}

// resolve returns the name for a file of the listing: rel, or for a position
// that a //line directive maps, rel as the directive writes it and orig, the
// file the directive is in.
func (r *nameResolver) resolve(rel string, orig string) string {
	if orig == "" {
		return r.file(rel)
	}
	if filepath.IsAbs(rel) {
		return filepath.Clean(rel)
	}
	return filepath.Join(filepath.Dir(r.file(orig)), rel)
}

// file returns the name for a source file of the listing, which the compiler
// writes absolute, after the -trimpath rewrites of its command line. A file of
// another package of the module has the rewrites of that package's own
// compilation, which map its directory to its import path.
func (r *nameResolver) file(name string) string {
	if filepath.IsAbs(name) {
		return filepath.Clean(name)
	}
	for _, rewrite := range r.rewrites {
		if rest, found := cutPathPrefix(name, rewrite[1]); found {
			return filepath.Join(rewrite[0], rest)
		}
	}
	if r.modulePath != "" {
		if rest, found := cutPathPrefix(name, r.modulePath); found {
			return filepath.Join(r.moduleDir, rest)
		}
	}
	return name
}

// cutPathPrefix returns the rest of path after prefix, when prefix is a
// sequence of whole elements at its start.
func cutPathPrefix(path string, prefix string) (string, bool) {
	rest, found := strings.CutPrefix(path, prefix)
	if !found {
		return "", false
	}
	if rest == "" {
		return rest, true
	}
	if rest[0] == '/' || rest[0] == filepath.Separator {
		return rest[1:], true
	}
	return "", false
}

// ModulePath returns the path of the module whose go.mod is in dir, or an
// empty string when it cannot be read.
func ModulePath(dir string) string {
	data, err := os.ReadFile(filepath.Join(dir, "go.mod"))
	if err != nil {
		return ""
	}
	return parseModulePath(data)
}

// parseModulePath returns the path in a go.mod file's module directive, as
// modfile.ModulePath does, or an empty string.
func parseModulePath(data []byte) string {
	for len(data) > 0 {
		line := data
		if i := bytes.IndexByte(data, '\n'); i >= 0 {
			line, data = data[:i], data[i+1:]
		} else {
			data = nil
		}
		line = bytes.TrimSpace(line)
		if i := bytes.Index(line, []byte("//")); i >= 0 {
			line = bytes.TrimSpace(line[:i])
		}
		rest, ok := bytes.CutPrefix(line, []byte("module"))
		if !ok || len(rest) == 0 || (rest[0] != ' ' && rest[0] != '\t' && rest[0] != '"' && rest[0] != '`') {
			continue
		}
		rest = bytes.TrimSpace(rest)
		if len(rest) >= 2 && (rest[0] == '"' || rest[0] == '`') {
			if path, err := strconv.Unquote(string(rest)); err == nil {
				return path
			}
			return ""
		}
		return string(rest)
	}
	return ""
}

// limitedBuffer keeps the first bytes written to it.
type limitedBuffer struct {
	buf   bytes.Buffer
	limit int
}

func (b *limitedBuffer) Write(data []byte) (int, error) {
	if room := b.limit - b.buf.Len(); room > 0 {
		b.buf.Write(data[:min(room, len(data))])
	}
	return len(data), nil
}
