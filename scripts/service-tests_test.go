package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestServiceTests(t *testing.T) {
	dir := t.TempDir()
	files := map[string]string{
		"helpers_test.go": `package example
func admin() string { return os.Getenv("GRAFT_TEST_PG_DSN") }
func source() string { return admin() }
func TestMain(m *testing.M) { cleanup(admin()) }
`,
		"example_test.go": `package example
func TestDatabase(t *testing.T) { use(source(), source()) }
func TestContainer(t *testing.T) {
	if os.Getenv("GRAFT_TEST_DOCKER") != "1" { t.Skip() }
}
func TestOrdinary(t *testing.T) { t.Log("GRAFT_TEST_PG_DSN", os.Getenv("OTHER")) }
`,
	}
	for name, source := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(source), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	got := serviceTests(dir, []string{"example_test.go", "helpers_test.go"})
	slices.Sort(got)
	if want := []string{"TestContainer", "TestDatabase"}; !slices.Equal(got, want) {
		t.Fatalf("service tests = %v, want %v", got, want)
	}
}
