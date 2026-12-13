package app

import (
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestIgnoredGateOutputsKeepHit(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	counter := filepath.Join(t.TempDir(), "runs")
	step := Review1Step(counter, "mkdir -p bin && echo built > bin/tool && echo passed > .smoke-ok")
	app, repo := newGatePassAppFixture(t, gatePassShellConfig(step))
	r5Exclude(t, repo.Root, "/bin/\n/.smoke-ok")
	Review1Write(t, filepath.Join(repo.Root, "example.go"), "package p\nconst example = \"//go:embed assets/*\"\n")
	run := func(want int) {
		t.Helper()
		if err, n := Review1Gate(t, app, counter); err != nil || n != want {
			t.Fatalf("gate: err=%v runs=%d, want %d\n%s", err, n, want, app.stderr.String())
		}
	}
	run(1)
	run(0)
	Review1Write(t, filepath.Join(repo.Root, "bin/tool"), "rebuilt")
	Review1Write(t, filepath.Join(repo.Root, ".smoke-ok"), "new pass")
	run(0)
	Review1Write(t, filepath.Join(repo.Root, "bin/generated.go"), "package generated\n")
	run(1)
	run(1)
}

func TestIgnoredGoBuildInputs(t *testing.T) {
	repo, cfg, _, _ := newGatePassKeyFixture(t)
	cfg.Checks.IgnoredSources.Extensions = []string{"sql"}
	r5Exclude(t, repo.Root, "/bin/")
	for name := range strings.FieldsSeq("x.go x.c x.cc x.cpp x.cxx x.m x.h x.hh x.hpp x.hxx x.f x.F x.for x.f90 x.s x.S x.sx x.swig x.swigcxx x.syso go.mod go.sum go.work go.work.sum x.sql") {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(repo.Root, "bin/sub", name)
			Review1Write(t, path, "module example.invalid/project\n")
			defer os.Remove(path)
			if err := gatePassEligible(t.Context(), repo, cfg); !errors.Is(err, errGatePassIneligible) {
				t.Errorf("ignored %s with custom extensions: %v", name, err)
			}
		})
	}
}

func TestEmbedIgnoredSubtree(t *testing.T) {
	for _, dir := range []string{".", "pkg"} {
		t.Run(dir, func(t *testing.T) {
			repo, cfg, _, _ := newGatePassKeyFixture(t)
			r5Exclude(t, repo.Root, "assets/")
			source := filepath.Join(dir, "main.go")
			// Place the directive across the file copy buffer boundary.
			data := "package p\nimport _ \"embed\"\n"
			data += strings.Repeat(" ", 32*1024-len(data)-4) + "//go:embed assets/*\nvar text string\n"
			Review1Write(t, filepath.Join(repo.Root, source), data)
			runGateTestGit(t, repo.Root, "add", source)
			if dir != "." {
				Review1Write(t, filepath.Join(repo.Root, "pkg2/assets/input"), "outside")
			}
			if err := gatePassEligible(t.Context(), repo, cfg); err != nil {
				t.Fatalf("no ignored file under package: %v", err)
			}
			Review1Write(t, filepath.Join(repo.Root, dir, "assets/input"), "inside")
			if err := gatePassEligible(t.Context(), repo, cfg); !errors.Is(err, errGatePassIneligible) {
				t.Fatalf("ignored file under embedding package: %v", err)
			}
		})
	}
}

func TestIgnoredTargetOfGoSourceLink(t *testing.T) {
	repo, cfg, _, _ := newGatePassKeyFixture(t)
	r5Exclude(t, repo.Root, "/bin/")
	Review1Write(t, filepath.Join(repo.Root, "bin/input"), "package p\n")
	if err := os.Symlink("bin/input", filepath.Join(repo.Root, "source.go")); err != nil {
		t.Fatal(err)
	}
	if err := gatePassEligible(t.Context(), repo, cfg); !errors.Is(err, errGatePassIneligible) {
		t.Fatalf("source link to ignored file: %v", err)
	}
}
