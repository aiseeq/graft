package services

import (
	"os"
	"testing"

	"github.com/aiseeq/graft/v2/internal/testutil"
)

func TestMain(m *testing.M) {
	user, err := testutil.IsolateUser()
	if err != nil {
		panic(err)
	}
	code := m.Run()
	if err := user(); err != nil {
		panic(err)
	}
	os.Exit(code)
}
