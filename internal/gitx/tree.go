package gitx

import (
	"fmt"
	"strings"
)

// TreeEntry is one path recorded by git ls-tree.
type TreeEntry struct {
	Mode string
	Type string
	OID  string
	Path string
}

// TreeEntries parses NUL-delimited git ls-tree output.
func TreeEntries(out string) ([]TreeEntry, error) {
	var entries []TreeEntry
	for record := range strings.SplitSeq(out, "\x00") {
		if record == "" {
			continue
		}
		meta, path, ok := strings.Cut(record, "\t")
		fields := strings.Fields(meta)
		if !ok || len(fields) != 3 {
			return nil, fmt.Errorf("malformed tree entry %q", record)
		}
		if fields[1] != "blob" && fields[1] != "tree" && fields[1] != "commit" {
			return nil, fmt.Errorf("unexpected tree entry type %q in %q", fields[1], record)
		}
		entries = append(entries, TreeEntry{Mode: fields[0], Type: fields[1], OID: fields[2], Path: path})
	}
	return entries, nil
}
