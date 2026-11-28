package app

import (
	"bytes"
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestStagedIntegrationMarkerMustBeRegularAtDeployEntrypoints(t *testing.T) {
	for _, kind := range []string{"directory", "non-empty directory", "symlink", "dangling symlink"} {
		t.Run(kind, func(t *testing.T) {
			f := newSyncPushFixture(t, false)
			deployRan := filepath.Join(f.root, "deploy-ran")
			t.Setenv("MARKER_DEPLOY_RAN", deployRan)
			t.Setenv("XDG_CACHE_HOME", filepath.Join(f.root, "cache"))
			writeIntegrationDeployFixture(t, f, true)

			marker := filepath.Join(f.work, ".git", "graft-deploy", "prod.integrations")
			if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
				t.Fatal(err)
			}
			switch kind {
			case "directory":
				if err := os.Mkdir(marker, 0o755); err != nil {
					t.Fatal(err)
				}
			case "non-empty directory":
				if err := os.Mkdir(marker, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(marker, "left"), []byte("synthetic\n"), 0o600); err != nil {
					t.Fatal(err)
				}
			case "dangling symlink":
				if err := os.Symlink(filepath.Join(f.root, "no-such-marker-target"), marker); err != nil {
					t.Fatal(err)
				}
			case "symlink":
				target := filepath.Join(f.root, "marker-target")
				if err := os.WriteFile(target, []byte("synthetic\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, marker); err != nil {
					t.Fatal(err)
				}
			}

			want := fmt.Sprintf("deploy prod: nothing was deployed: the integrations marker %s is not a regular file", marker)
			var checkOut bytes.Buffer
			checkErr := (&App{Dir: f.work, Stdout: &checkOut, Stderr: &bytes.Buffer{}}).DeployCheck(context.Background(), "prod", "")
			if checkErr == nil || !strings.Contains(checkOut.String(), "- "+want+"\n") {
				t.Fatalf("graft deploy check error=%v output=%q; want refusal line %q", checkErr, checkOut.String(), want)
			}

			var deployOut bytes.Buffer
			deployErr := (&App{Dir: f.work, Stdout: &deployOut, Stderr: &bytes.Buffer{}}).Deploy(context.Background(), DeployOptions{Target: "prod"})
			if deployErr == nil || !strings.Contains(deployErr.Error(), want) {
				t.Fatalf("graft deploy error=%v output=%q; want same refusal line %q", deployErr, deployOut.String(), want)
			}
			if _, err := os.Stat(deployRan); !os.IsNotExist(err) {
				t.Fatalf("deploy script ran despite marker refusal: stat error=%v", err)
			}
		})
	}
}

func TestNonStagedIntegrationIgnoresNonRegularMarker(t *testing.T) {
	for _, kind := range []string{"directory", "symlink"} {
		t.Run(kind, func(t *testing.T) {
			f := newSyncPushFixture(t, false)
			deployRan := filepath.Join(f.root, "deploy-ran")
			t.Setenv("MARKER_DEPLOY_RAN", deployRan)
			t.Setenv("XDG_CACHE_HOME", filepath.Join(f.root, "cache"))
			writeIntegrationDeployFixture(t, f, false)

			marker := filepath.Join(f.work, ".git", "graft-deploy", "prod.integrations")
			if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
				t.Fatal(err)
			}
			if kind == "directory" {
				if err := os.Mkdir(marker, 0o755); err != nil {
					t.Fatal(err)
				}
			} else {
				target := filepath.Join(f.root, "marker-target")
				if err := os.WriteFile(target, []byte("synthetic\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.Symlink(target, marker); err != nil {
					t.Fatal(err)
				}
			}

			var checkOut bytes.Buffer
			checkErr := (&App{Dir: f.work, Stdout: &checkOut, Stderr: &bytes.Buffer{}}).DeployCheck(context.Background(), "prod", "")
			if strings.Contains(checkOut.String(), "integrations marker") || (checkErr != nil && strings.Contains(checkErr.Error(), "integrations marker")) {
				t.Fatalf("non-staged deploy check refused marker: error=%v output=%q", checkErr, checkOut.String())
			}

			var deployOut bytes.Buffer
			deployErr := (&App{Dir: f.work, Stdout: &deployOut, Stderr: &bytes.Buffer{}}).Deploy(context.Background(), DeployOptions{Target: "prod"})
			if deployErr != nil {
				t.Fatalf("non-staged deploy refused marker: %v; output=%q", deployErr, deployOut.String())
			}
			if _, err := os.Stat(deployRan); err != nil {
				t.Fatalf("deploy script did not run: %v", err)
			}
		})
	}
}

func TestStagedIntegrationRegularMarkerRemainsAccepted(t *testing.T) {
	f := newSyncPushFixture(t, false)
	deployRan := filepath.Join(f.root, "deploy-ran")
	t.Setenv("MARKER_DEPLOY_RAN", deployRan)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(f.root, "cache"))
	writeIntegrationDeployFixture(t, f, true)
	marker := filepath.Join(f.work, ".git", "graft-deploy", "prod.integrations")
	if err := os.MkdirAll(filepath.Dir(marker), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(marker, []byte("synthetic\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	var checkOut bytes.Buffer
	checkErr := (&App{Dir: f.work, Stdout: &checkOut, Stderr: &bytes.Buffer{}}).DeployCheck(context.Background(), "prod", "")
	if checkErr != nil || strings.Contains(checkOut.String(), "integrations marker") {
		t.Fatalf("regular marker was refused by deploy check: error=%v output=%q", checkErr, checkOut.String())
	}

	var deployOut bytes.Buffer
	deployErr := (&App{Dir: f.work, Stdout: &deployOut, Stderr: &bytes.Buffer{}}).Deploy(context.Background(), DeployOptions{Target: "prod"})
	if deployErr == nil || strings.Contains(deployErr.Error(), "integrations marker") {
		t.Fatalf("regular marker did not follow the existing deploy path: error=%v output=%q", deployErr, deployOut.String())
	}
	if _, err := os.Stat(deployRan); err != nil {
		t.Fatalf("deploy script did not run with a regular marker: %v", err)
	}
}

func writeIntegrationDeployFixture(t *testing.T, f *syncPushFixture, staged bool) {
	t.Helper()
	command := "printf 'integration\\n'"
	running := ""
	if staged {
		command = "cat {staged}"
		running = "        running: /srv/app\n"
	}
	config := fmt.Sprintf(`schema: 1
version: {mode: file, file: VERSION}
envs:
  local: {}
deploy:
  remote: origin
  targets:
    test:
      env: local
      run: [sh, -c, "exit 0"]
      version: "printf 1.0.0"
    prod:
      env: local
      requires: test
      run: [sh, deploy.sh]
      integrations:
        command: %q
%s`, command, running)
	for path, contents := range map[string]string{
		".graft.yaml": config,
		"VERSION":     "1.0.0\n",
		"deploy.sh":   "#!/bin/sh\ntouch \"$MARKER_DEPLOY_RAN\"\n",
	} {
		if err := os.WriteFile(filepath.Join(f.work, path), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	f.git(f.work, "add", ".graft.yaml", "VERSION", "deploy.sh")
	f.git(f.work, "commit", "-q", "-m", "integration marker fixture")
	f.git(f.work, "push", "-q", "-u", "origin", "HEAD")
}
