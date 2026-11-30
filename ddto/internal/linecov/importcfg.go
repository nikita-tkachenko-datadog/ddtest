package linecov

import (
	"fmt"
	"io"
	"os"
)

// importConfig holds the packagefile and importmap entries of a compiler's
// import configuration.
type importConfig struct {
	PackageFile map[string]string
	ImportMap   map[string]string
}

// parseImportConfig reads the import configuration at path.
func parseImportConfig(path string) (importConfig, error) {
	packageFiles, importMap, err := readImportConfig(path)
	if err != nil {
		return importConfig{}, err
	}
	return importConfig{PackageFile: packageFiles, ImportMap: importMap}, nil
}

// Lookup opens the archive of the package with the given import path, after
// the import map, as an importer's lookup function.
func (c importConfig) Lookup(path string) (io.ReadCloser, error) {
	lookup := path
	if mapped, ok := c.ImportMap[lookup]; ok {
		lookup = mapped
	}
	file := c.PackageFile[lookup]
	if file == "" {
		err := fmt.Errorf("no package file found for %q", lookup)
		if lookup != path {
			err = fmt.Errorf("mapped from %q: %w", path, err)
		}
		return nil, err
	}
	return os.Open(file)
}
