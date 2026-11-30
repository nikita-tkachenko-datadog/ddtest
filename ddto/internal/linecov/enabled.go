// Package linecov instruments the packages of the repository under test so
// that the test runtime can report the lines each test executed. Every block of
// code gets a probe that marks the block in the row of the executing
// goroutine's coverage slot; the runtime keeps the slot in the goroutine and
// passes it on to the goroutines it starts.
package linecov

import (
	"os"
	"path/filepath"
	"strings"
)

// RepoRoot returns the root directory of the repository that contains the
// module at goModDir: the nearest directory holding a .git entry, or goModDir
// itself.
func RepoRoot(goModDir string) string {
	for dir := goModDir; ; {
		if _, err := os.Lstat(filepath.Join(dir, ".git")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return goModDir
		}
		dir = parent
	}
}

// IsRepoFile reports whether the source file at path is repository code: it is
// under repoRoot, and not in a vendor directory.
func IsRepoFile(repoRoot string, path string) bool {
	rel, err := filepath.Rel(repoRoot, path)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return false
	}
	for _, elem := range strings.Split(filepath.ToSlash(rel), "/") {
		if elem == "vendor" {
			return false
		}
	}
	return true
}

// Roots is a list of directories.
type Roots []string

// Contains reports whether path is in one of the directories.
func (r Roots) Contains(path string) bool {
	for _, root := range r {
		if root == "" {
			continue
		}
		if rel, err := filepath.Rel(root, path); err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator)) && !filepath.IsAbs(rel) {
			return true
		}
	}
	return false
}

// ExcludedRoots returns the directories whose files are never repository code,
// even when they are under the repository root: the GOROOT of the compiler at
// compilerPath ($GOROOT/pkg/tool/$GOOS_$GOARCH/compile), and the module cache.
func ExcludedRoots(compilerPath string) Roots {
	goRoot := filepath.Dir(filepath.Dir(filepath.Dir(filepath.Dir(compilerPath))))
	return Roots{goRoot, moduleCacheDir()}
}

// moduleCacheDir returns the module cache directory, the way the go command
// determines it.
func moduleCacheDir() string {
	if dir := os.Getenv("GOMODCACHE"); dir != "" {
		return dir
	}
	goPath := os.Getenv("GOPATH")
	if goPath == "" {
		home, err := os.UserHomeDir()
		if err != nil || home == "" {
			return ""
		}
		goPath = filepath.Join(home, "go")
	}
	return filepath.Join(filepath.SplitList(goPath)[0], "pkg", "mod")
}

// SourceName returns the name of the file the source at path belongs to: the
// name in its leading `//line <name>:1:1` directive when it has one, such as
// `go tool cover` outputs, and path otherwise.
func SourceName(path string) string {
	f, err := os.Open(path)
	if err != nil {
		return path
	}
	defer f.Close()
	var buf [4096]byte
	n, _ := f.Read(buf[:])
	name, _ := splitLineDirective(buf[:n])
	if name == "" {
		name = path
	}
	if abs, err := filepath.Abs(name); err == nil {
		return abs
	}
	return name
}
