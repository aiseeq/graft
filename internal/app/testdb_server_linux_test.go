//go:build linux

package app

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestServerOnAMissingSocket: a container of that name created with a port
// runs and is ready, but no socket is there: graft testdb server says how to
// make it anew and prints no directory for a step to fail on.
func TestServerOnAMissingSocket(t *testing.T) {
	bin := t.TempDir()
	script := `#!/bin/sh
case $1 in
inspect) echo '[{"State":{"Running":true,"Pid":1},"Config":{"Cmd":["postgres"]},"HostConfig":{"NetworkMode":"bridge"}}]' ;;
exec) ;;
*) exit 9 ;;
esac
`
	if err := os.WriteFile(filepath.Join(bin, "docker"), []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	var out, log bytes.Buffer
	password := "p" + "w"
	server := fmt.Sprintf(`{"image":"postgres:16-alpine","container":"projecta-test","socket":true,"database":"projecta_test","user":"projecta","password":%q}`, password)
	err := (&App{Dir: t.TempDir(), Stdout: &out, Stderr: &log}).TestDBServer(t.Context(), strings.NewReader(server))
	if err == nil || !strings.Contains(err.Error(), "does not answer on") || !strings.Contains(err.Error(), "docker rm -f -v projecta-test on ") || out.Len() > 0 {
		t.Errorf("error %v, stdout %q; want where the server does not answer, how to make it anew and no address\n%s", err, out.String(), log.String())
	}
}
