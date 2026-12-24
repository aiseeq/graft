package gitx

import (
	"reflect"
	"testing"
)

func TestContentChangedDistinguishesMissingEmptyEntry(t *testing.T) {
	before := &Content{entries: map[string]string{"empty": ""}, paths: []string{"empty"}}
	after := &Content{entries: map[string]string{}, paths: nil}
	if got := after.Changed(before); !reflect.DeepEqual(got, []string{"empty"}) {
		t.Fatalf("Changed() = %v, want [empty]", got)
	}
}
