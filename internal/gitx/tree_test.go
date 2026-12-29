package gitx

import "testing"

func TestTreeEntries(t *testing.T) {
	const oid = "0123456789012345678901234567890123456789"
	out := "100644 blob " + oid + "\tspace and\ttab\x00120000 blob " + oid + "\tlink\x00160000 commit " + oid + "\tmodule\x00"
	got, err := TreeEntries(out)
	if err != nil || len(got) != 3 {
		t.Fatalf("TreeEntries: %#v, %v", got, err)
	}
	if got[0].Path != "space and\ttab" || got[1].Mode != "120000" || got[2].Type != "commit" {
		t.Fatalf("entries = %#v", got)
	}
	if entries, err := TreeEntries(""); err != nil || len(entries) != 0 {
		t.Errorf("empty: %#v, %v", entries, err)
	}
	if _, err := TreeEntries("100644 tag " + oid + "\tbad"); err == nil {
		t.Error("invalid type accepted")
	}
}
