package linecov

import (
	"errors"
	"fmt"
	"os"
	"strings"
)

// TableMember is the name of the archive member that holds the line table of
// a package compiled after DeferLineTable. The linker skips archive members
// with names shorter than 16 bytes that do not end in .o or .syso.
const TableMember = "linecov.table"

// AppendTableMember appends to the archive at path the member that holds the
// line table data of the package compiled with -p pkgPath, from LineTableData.
func AppendTableMember(path string, pkgPath string, data string) error {
	return appendMember(path, TableMember, []byte(pkgPath+"\n"+data))
}

// appendMember appends a member to the archive at path.
func appendMember(path string, name string, content []byte) (err error) {
	if len(name) > 16 {
		return fmt.Errorf("archive member name %q is longer than 16 bytes", name)
	}
	file, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		return fmt.Errorf("opening archive: %w", err)
	}
	defer func() { err = errors.Join(err, file.Close()) }()
	// The header of a common ar member: name, date, owner, group, mode, size
	// and the two magic bytes; the data is padded to an even size.
	header := fmt.Sprintf("%-16s%-12d%-6d%-6d%-8o%-10d`\n", name, 0, 0, 0, 0o644, len(content))
	data := append([]byte(header), content...)
	if len(content)%2 != 0 {
		data = append(data, '\n')
	}
	if _, err := file.Write(data); err != nil {
		return fmt.Errorf("writing %s: %w", name, err)
	}
	return nil
}

// LinkerFlagFromArchive returns the linker flag that sets the line table of
// the package of the archive at path, or "" when the archive has no line table
// member.
func LinkerFlagFromArchive(path string) (string, error) {
	content, found, err := readArchiveMember(path, TableMember)
	if err != nil || !found {
		return "", err
	}
	pkgPath, data, _ := strings.Cut(string(content), "\n")
	if pkgPath == "" || !isLowerHex(data) {
		return "", fmt.Errorf("malformed %s in %q", TableMember, path)
	}
	return LinkerFlag(pkgPath, data), nil
}

// isLowerHex reports whether s is a non-empty encoding of bytes in lower case
// hexadecimal digits.
func isLowerHex(s string) bool {
	if s == "" || len(s)%2 != 0 {
		return false
	}
	for i := 0; i < len(s); i++ {
		if c := s[i]; (c < '0' || c > '9') && (c < 'a' || c > 'f') {
			return false
		}
	}
	return true
}
