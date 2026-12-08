package main

import (
	"archive/zip"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/gittest"
)

// proxyModule is one version of a module the test proxy serves: its go.mod
// and the source of its one package.
type proxyModule struct {
	path, version, src string
	goVersion          string
	toolchain          string
	retract            string
	// latestOnly serves the version only as @latest, with an empty list:
	// a module without tags, whose latest is a pseudo-version.
	latestOnly bool
	// noLatest serves this version for existing requirements but omits it from
	// the version list, simulating an unavailable latest lookup for that module.
	noLatest   bool
	invalidZip bool
}

// goProxy writes a GOPROXY=file:// tree serving mods and returns its URL.
func goProxy(t *testing.T, mods ...proxyModule) string {
	t.Helper()
	dir := t.TempDir()
	lists := map[string][]string{}
	for _, m := range mods {
		v := filepath.Join(dir, filepath.FromSlash(m.path), "@v")
		goVersion := m.goVersion
		if goVersion == "" {
			goVersion = "1.21"
		}
		gomod := "module " + m.path + "\n\ngo " + goVersion + "\n"
		if m.toolchain != "" {
			gomod += "toolchain " + m.toolchain + "\n"
		}
		if m.retract != "" {
			gomod += "retract " + m.retract + "\n"
		}
		writeFile(t, filepath.Join(v, m.version+".mod"), gomod)
		writeFile(t, filepath.Join(v, m.version+".info"), fmt.Sprintf(`{"Version":%q,"Time":"2026-01-02T00:00:00Z"}`, m.version))
		zf, err := os.Create(filepath.Join(v, m.version+".zip"))
		if err != nil {
			t.Fatal(err)
		}
		if m.invalidZip {
			if _, err := zf.Write([]byte("invalid module archive")); err != nil {
				t.Fatal(err)
			}
			if err := zf.Close(); err != nil {
				t.Fatal(err)
			}
			if !m.latestOnly {
				lists[m.path] = append(lists[m.path], m.version)
			}
			continue
		}
		zw := zip.NewWriter(zf)
		for name, content := range map[string]string{"go.mod": gomod, "lib.go": m.src} {
			w, err := zw.Create(m.path + "@" + m.version + "/" + name)
			if err != nil {
				t.Fatal(err)
			}
			if _, err := w.Write([]byte(content)); err != nil {
				t.Fatal(err)
			}
		}
		if err := zw.Close(); err != nil {
			t.Fatal(err)
		}
		if err := zf.Close(); err != nil {
			t.Fatal(err)
		}
		if m.latestOnly {
			writeFile(t, filepath.Join(dir, filepath.FromSlash(m.path), "@latest"), fmt.Sprintf(`{"Version":%q,"Time":"2026-01-02T00:00:00Z"}`, m.version))
			if _, ok := lists[m.path]; !ok {
				lists[m.path] = nil
			}
			continue
		}
		if m.noLatest {
			if _, ok := lists[m.path]; !ok {
				lists[m.path] = nil
			}
			continue
		}
		lists[m.path] = append(lists[m.path], m.version)
	}
	for path, versions := range lists {
		list := ""
		if len(versions) > 0 {
			list = strings.Join(versions, "\n") + "\n"
		}
		writeFile(t, filepath.Join(dir, filepath.FromSlash(path), "@v", "list"), list)
	}
	return "file://" + filepath.ToSlash(dir)
}

const (
	ownLib        = "example.com/own/lib"
	ownUntagged   = "example.com/own/untagged"
	ownLocal      = "example.com/own/local"
	otherDep      = "example.com/other/dep"
	oldPseudo     = "v0.0.0-20260101000000-111111111111"
	newPseudo     = "v0.0.0-20260102000000-222222222222"
	latestConfig  = "modules: {latest: [example.com/own/]}\n"
	foreignConfig = "modules: {foreign_go: true}\n"
)

// modulesProxy serves an own library whose v0.2.0 adds New and drops Old, an
// own module without tags, and a foreign dependency with a newer release.
func modulesProxy(t *testing.T) string {
	return goProxy(t,
		proxyModule{path: ownLib, version: "v0.1.0", src: "package lib\n\nfunc Old() int { return 1 }\n"},
		proxyModule{path: ownLib, version: "v0.2.0", src: "package lib\n\nfunc New() int { return 2 }\n"},
		proxyModule{path: ownUntagged, version: oldPseudo, src: "package untagged\n\nconst A = 1\n", latestOnly: true},
		proxyModule{path: ownUntagged, version: newPseudo, src: "package untagged\n\nconst A, B = 1, 2\n", latestOnly: true},
		proxyModule{path: otherDep, version: "v1.0.0", src: "package dep\n\nconst X = 1\n"},
		proxyModule{path: otherDep, version: "v1.1.0", src: "package dep\n\nconst X, Y = 1, 2\n"},
	)
}

func modulesProxyWithoutForeignLatest(t *testing.T) string {
	return goProxy(t,
		proxyModule{path: ownLib, version: "v0.1.0", src: "package lib\n\nfunc Old() int { return 1 }\n"},
		proxyModule{path: ownLib, version: "v0.2.0", src: "package lib\n\nfunc New() int { return 2 }\n"},
		proxyModule{path: ownUntagged, version: oldPseudo, src: "package untagged\n\nconst A = 1\n", latestOnly: true},
		proxyModule{path: ownUntagged, version: newPseudo, src: "package untagged\n\nconst A, B = 1, 2\n", latestOnly: true},
		proxyModule{path: otherDep, version: "v1.0.0", src: "package dep\n\nconst X = 1\n", noLatest: true},
	)
}

// consumerGoMod requires the own library and the foreign dependency at their
// old releases, the untagged module at its old commit, and an own module
// replaced by a directory of the repository, which no proxy has.
func consumerGoMod(module string) string {
	return "module " + module + "\n\ngo 1.21\n\nrequire (\n" +
		"\t" + ownLib + " v0.1.0\n" +
		"\t" + ownUntagged + " " + oldPseudo + "\n" +
		"\t" + ownLocal + " v0.0.0-00010101000000-000000000000\n" +
		"\t" + otherDep + " v1.0.0\n)\n\n" +
		"replace " + ownLocal + " => ./local\n"
}

// consumerMain uses lib's call, so the gate's go vet passes only at the
// release that has it.
func consumerMain(call string) string {
	return "package main\n\nimport (\n\t\"" + otherDep + "\"\n\t\"" + ownLib + "\"\n\t\"" + ownLocal + "\"\n\t\"" + ownUntagged + "\"\n)\n\n" +
		"func main() { println(lib." + call + "(), untagged.A, local.Z, dep.X) }\n"
}

// modulesRepo is a Go project with a second module in tool/, its go.sum made
// at the old versions, with userConfig as the graft user config ("" for
// none) and the environment going to the proxy at goproxy.
func modulesRepo(t *testing.T, goproxy, userConfig, call string) *fixture {
	t.Helper()
	f := vetRepo(t, "", map[string]string{
		"go.mod":         consumerGoMod("example.com/consumer"),
		"main.go":        consumerMain(call),
		"local/go.mod":   "module " + ownLocal + "\n\ngo 1.21\n",
		"local/local.go": "package local\n\nconst Z = 0\n",
		"tool/go.mod":    "module example.com/consumer/tool\n\ngo 1.21\n\nrequire " + ownLib + " v0.1.0\n",
		"tool/main.go":   "package main\n\nimport \"" + ownLib + "\"\n\nfunc main() { println(lib." + call + "()) }\n",
	})
	cfgDir := t.TempDir()
	writeUserConfig(t, cfgDir, userConfig)
	f.env = append(f.env, "XDG_CONFIG_HOME="+cfgDir, "APPDATA="+cfgDir,
		"GOPROXY="+goproxy, "GOSUMDB=off", "GOPRIVATE=", "GONOPROXY=", "GONOSUMDB=", "GOFLAGS=-modcacherw",
		"GOMODCACHE="+filepath.Join(t.TempDir(), "modcache"))
	// go.sum at the old versions, as the project had it.
	for _, dir := range []string{f.work, filepath.Join(f.work, "tool")} {
		if out, code := f.exec(dir, "", "go", "mod", "download", "all"); code != 0 {
			t.Fatalf("go mod download in %s: exit %d\n%s", dir, code, out)
		}
	}
	return f
}

func requireLine(t *testing.T, gomod, module string) string {
	t.Helper()
	for line := range strings.SplitSeq(gomod, "\n") {
		if fields := strings.Fields(line); len(fields) >= 2 && fields[0] == module || len(fields) >= 3 && fields[0] == "require" && fields[1] == module {
			return strings.TrimSpace(line)
		}
	}
	t.Fatalf("no require of %s in:\n%s", module, gomod)
	return ""
}

// TestLightCommitLeavesModulesAtTheirStagedVersions: module raising belongs
// to the full gate, so a light commit preserves the checked module files.
func TestLightCommitLeavesModulesAtTheirStagedVersions(t *testing.T) {
	skipGoToolchainInShort(t)
	f := modulesRepo(t, modulesProxy(t), latestConfig, "New")
	out, code := f.graft("", "commit", "-m", "feat: x")
	if code != 0 {
		t.Fatalf("commit: exit %d\n%s", code, out)
	}
	if strings.Contains(out, "raised modules:") {
		t.Errorf("light commit raised modules:\n%s", out)
	}
	root := f.git("show", "HEAD:go.mod")
	for module, want := range map[string]string{ownLib: "v0.1.0", ownUntagged: oldPseudo, otherDep: "v1.0.0", ownLocal: "v0.0.0-00010101000000-000000000000"} {
		if line := requireLine(t, root, module); !strings.HasSuffix(line, " "+want) {
			t.Errorf("committed go.mod: %q, want %s", line, want)
		}
	}
	if !strings.Contains(root, "replace "+ownLocal+" => ./local") {
		t.Errorf("the replace is gone:\n%s", root)
	}
	if line := requireLine(t, f.git("show", "HEAD:tool/go.mod"), ownLib); !strings.HasSuffix(line, " v0.1.0") {
		t.Errorf("committed tool/go.mod: %q", line)
	}
	sum := f.git("show", "HEAD:go.sum")
	if !strings.Contains(sum, ownLib+" v0.1.0 ") || strings.Contains(sum, ownLib+" v0.2.0 ") {
		t.Errorf("go.sum changed during light commit:\n%s", sum)
	}
	if status := f.git("status", "--porcelain"); status != "" {
		t.Errorf("left uncommitted:\n%s", status)
	}

	// At the latest already: nothing to say, nothing changes.
	f.write("main.go", consumerMain("New")+"\n// again\n")
	out = f.mustGraft("commit", "-m", "feat: y")
	if strings.Contains(out, " -> ") {
		t.Errorf("raised again:\n%s", out)
	}
}

// TestGateRaisesOwnModulesToTheirLatest: the gate, where raising lives since
// a commit no longer raises, raises the own modules of every go.mod to their
// latest, a tagged one and an untagged one to its newest pseudo-version, and
// tidies go.sum; a foreign module and a replaced one stay. The raise is left
// in the work tree for the next commit. At the latest already, a gate says
// nothing and changes nothing.
func TestGateRaisesOwnModulesToTheirLatest(t *testing.T) {
	skipGoToolchainInShort(t)
	f := modulesRepo(t, modulesProxy(t), latestConfig, "New")
	statusBefore := f.git("status", "--porcelain", "--untracked-files=all")
	filesBefore := map[string]string{}
	for _, path := range []string{"main.go", "app.yaml", ".graft.yaml"} {
		filesBefore[path] = f.read(path)
	}
	out, code := f.graft("", "gate")
	if code != 0 {
		t.Fatalf("gate: exit %d\n%s", code, out)
	}
	for _, want := range []string{
		"graft: go.mod: raised modules: " + ownLib + " v0.1.0 -> v0.2.0, " + ownUntagged + " " + oldPseudo + " -> " + newPseudo,
		"graft: tool/go.mod: raised modules: " + ownLib + " v0.1.0 -> v0.2.0",
	} {
		if !strings.Contains(out, want) {
			t.Errorf("no %q in:\n%s", want, out)
		}
	}
	root := f.read("go.mod")
	for module, want := range map[string]string{ownLib: "v0.2.0", ownUntagged: newPseudo, otherDep: "v1.0.0", ownLocal: "v0.0.0-00010101000000-000000000000"} {
		if line := requireLine(t, root, module); !strings.HasSuffix(line, " "+want) {
			t.Errorf("raised go.mod: %q, want %s", line, want)
		}
	}
	if !strings.Contains(root, "replace "+ownLocal+" => ./local") {
		t.Errorf("the replace is gone:\n%s", root)
	}
	if line := requireLine(t, f.read("tool/go.mod"), ownLib); !strings.HasSuffix(line, " v0.2.0") {
		t.Errorf("raised tool/go.mod: %q", line)
	}
	sum := f.read("go.sum")
	if !strings.Contains(sum, ownLib+" v0.2.0 ") || strings.Contains(sum, ownLib+" v0.1.0 ") {
		t.Errorf("go.sum is not tidied to v0.2.0:\n%s", sum)
	}
	if after := f.git("status", "--porcelain", "--untracked-files=all"); after != statusBefore {
		t.Errorf("the gate changed the tree's file list:\nbefore\n%s\nafter\n%s", statusBefore, after)
	}
	for _, path := range []string{"main.go", "app.yaml", ".graft.yaml"} {
		if got := f.read(path); got != filesBefore[path] {
			t.Errorf("the gate changed %s beyond the module files", path)
		}
	}

	// At the latest already: nothing to say, nothing changes.
	before := f.read("go.mod") + f.read("go.sum") + f.read("tool/go.mod")
	out = f.mustGraft("gate")
	if strings.Contains(out, " -> ") {
		t.Errorf("raised again:\n%s", out)
	}
	if after := f.read("go.mod") + f.read("go.sum") + f.read("tool/go.mod"); after != before {
		t.Errorf("a gate at the latest changed the module files")
	}
}

// TestGateRaisesOwnModules: graft gate run by hand checks what a commit
// would: the own modules at their latest, left raised in the work tree.
func TestGateRaisesOwnModules(t *testing.T) {
	skipGoToolchainInShort(t)
	f := modulesRepo(t, modulesProxy(t), latestConfig, "New")
	f.write(".graft.yaml", strings.Replace(f.read(".graft.yaml"), "gate:\n", "tools:\n  fake: {go_install: "+ownLib+"/cmd/fake@v0.1.0}\ngate:\n", 1))
	out, code := f.graft("", "gate")
	if code != 0 {
		t.Fatalf("gate: exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "graft: warning: tool fake pins our module "+ownLib+"/cmd/fake; remove @vX… from go_install in .graft.yaml; modules.latest keeps our tools at the latest version") {
		t.Errorf("gate lacks tool pin warning:\n%s", out)
	}
	if line := requireLine(t, f.read("go.mod"), ownLib); !strings.HasSuffix(line, " v0.2.0") {
		t.Errorf("go.mod after the gate: %q", line)
	}
}

// TestOwnModulesStayWithoutTheSetting: without modules.latest the gate, which
// raises the modules since a commit no longer does, leaves every go.mod alone.
func TestOwnModulesStayWithoutTheSetting(t *testing.T) {
	skipGoToolchainInShort(t)
	f := modulesRepo(t, modulesProxy(t), "", "Old")
	out := f.mustGraft("gate")
	if strings.Contains(out, " -> ") {
		t.Errorf("raised without the setting:\n%s", out)
	}
	if line := requireLine(t, f.read("go.mod"), ownLib); !strings.HasSuffix(line, " v0.1.0") {
		t.Errorf("go.mod after the gate: %q", line)
	}
}

// TestBrokenLatestFailsTheGateAndStaysRaised: a latest release the project
// does not build with fails the gate, which raises the modules since a
// commit no longer does; graft does not go back to the old one, the work tree
// keeps the raised go.mod for the fix.
func TestBrokenLatestFailsTheGateAndStaysRaised(t *testing.T) {
	skipGoToolchainInShort(t)
	f := modulesRepo(t, modulesProxy(t), latestConfig, "Old")
	out, code := f.graft("", "gate")
	if code == 0 {
		t.Fatalf("a gate that does not build at the latest lib passed:\n%s", out)
	}
	if !strings.Contains(out, "graft: go.mod: raised modules: "+ownLib+" v0.1.0 -> v0.2.0") || !strings.Contains(out, "gate failed") {
		t.Errorf("output:\n%s", out)
	}
	if n := f.commitCount(); n != 0 {
		t.Errorf("%d commits made", n)
	}
	if line := requireLine(t, f.read("go.mod"), ownLib); !strings.HasSuffix(line, " v0.2.0") {
		t.Errorf("go.mod went back: %q", line)
	}
}

// TestUnreachableProxyWarnsAndGates: when the latest versions cannot be
// learned (offline), the gate, which raises the modules since a commit no
// longer does, goes on at the versions it has, with a warning naming the
// module.
func TestUnreachableProxyWarnsAndGates(t *testing.T) {
	skipGoToolchainInShort(t)
	f := modulesRepo(t, modulesProxy(t), latestConfig, "Old")
	f.env = append(f.env, "GOPROXY=off")
	out, code := f.graft("", "gate")
	if code != 0 {
		t.Fatalf("gate offline: exit %d\n%s", code, out)
	}
	if !strings.Contains(out, "graft: warning: go.mod: ") || !strings.Contains(out, ownLib) {
		t.Errorf("no warning naming %s:\n%s", ownLib, out)
	}
	if line := requireLine(t, f.read("go.mod"), ownLib); !strings.HasSuffix(line, " v0.1.0") {
		t.Errorf("go.mod after the gate: %q", line)
	}
}

func TestForeignGoRaisesWithoutModulesLatest(t *testing.T) {
	skipGoToolchainInShort(t)
	f := modulesRepo(t, modulesProxy(t), foreignConfig, "New")
	out := f.mustGraft("gate")
	if !strings.Contains(out, otherDep+" v1.0.0 -> v1.1.0") {
		t.Errorf("foreign raise was not reported:\n%s", out)
	}
	root := f.read("go.mod")
	if line := requireLine(t, root, otherDep); !strings.HasSuffix(line, " v1.1.0") {
		t.Errorf("foreign dependency: %q", line)
	}
	if line := requireLine(t, root, ownLib); !strings.HasSuffix(line, " v0.2.0") {
		t.Errorf("foreign_go did not raise the module without modules.latest: %q", line)
	}
}

func TestForeignGoDisabledLeavesDependencyAlone(t *testing.T) {
	skipGoToolchainInShort(t)
	f := modulesRepo(t, modulesProxy(t), latestConfig, "New")
	f.mustGraft("gate")
	root := f.read("go.mod")
	if line := requireLine(t, root, otherDep); !strings.HasSuffix(line, " v1.0.0") {
		t.Errorf("foreign dependency raised without foreign_go: %q", line)
	}
	if line := requireLine(t, root, ownLib); !strings.HasSuffix(line, " v0.2.0") {
		t.Errorf("configured own dependency was not raised with foreign_go disabled: %q", line)
	}
}

func TestForeignGoSkipsIncompatibleMajor(t *testing.T) {
	skipGoToolchainInShort(t)
	proxy := goProxy(t,
		proxyModule{path: ownLib, version: "v0.1.0", src: "package lib\nfunc Old() int { return 1 }\n"},
		proxyModule{path: ownLib, version: "v0.2.0", src: "package lib\nfunc New() int { return 2 }\n"},
		proxyModule{path: ownUntagged, version: oldPseudo, src: "package untagged\nconst A = 1\n", latestOnly: true},
		proxyModule{path: otherDep, version: "v1.0.0", src: "package dep\nconst X = 1\n"},
		proxyModule{path: otherDep, version: "v2.0.0+incompatible", src: "package dep\nconst X = 1\n"},
	)
	f := modulesRepo(t, proxy, foreignConfig, "New")
	if err := os.RemoveAll(filepath.Join(f.work, "tool")); err != nil {
		t.Fatal(err)
	}
	out := f.mustGraft("gate")
	if strings.Contains(out, otherDep+" v1.0.0 ->") {
		t.Errorf("incompatible major was raised:\n%s", out)
	}
	if line := requireLine(t, f.read("go.mod"), otherDep); !strings.HasSuffix(line, " v1.0.0") {
		t.Errorf("incompatible major changed requirement: %q", line)
	}
}

func TestForeignGoDoesNotRaiseRetractedLatest(t *testing.T) {
	skipGoToolchainInShort(t)
	proxy := goProxy(t,
		proxyModule{path: ownLib, version: "v0.1.0", src: "package lib\nfunc Old() int { return 1 }\n"},
		proxyModule{path: ownUntagged, version: oldPseudo, src: "package untagged\nconst A = 1\n", latestOnly: true},
		proxyModule{path: otherDep, version: "v1.0.0", src: "package dep\nconst X = 1\n"},
		proxyModule{path: otherDep, version: "v1.1.0", src: "package dep\nconst X, Y = 1, 2\n", retract: "v1.1.0"},
	)
	f := modulesRepo(t, proxy, foreignConfig, "Old")
	mod := strings.Replace(f.read("go.mod"), otherDep+" v1.0.0", otherDep+" v1.1.0", 1)
	f.write("go.mod", mod)
	if out, code := f.exec(f.work, "", "go", "mod", "download", "all"); code != 0 {
		t.Fatalf("download current retracted version: exit %d\n%s", code, out)
	}
	out := f.mustGraft("gate")
	if strings.Contains(out, otherDep+" v1.1.0 -> v1.0.0") {
		t.Errorf("retracted current version was downgraded:\n%s", out)
	}
	if line := requireLine(t, f.read("go.mod"), otherDep); !strings.HasSuffix(line, " v1.1.0") {
		t.Errorf("retracted current version was not retained: %q", line)
	}
}

func TestForeignGoFailureRollsBackOnlyForeignStep(t *testing.T) {
	skipGoToolchainInShort(t)
	proxy := goProxy(t,
		proxyModule{path: ownLib, version: "v0.1.0", src: "package lib\nfunc Old() int { return 1 }\n"},
		proxyModule{path: ownLib, version: "v0.2.0", src: "package lib\nfunc New() int { return 2 }\n"},
		proxyModule{path: ownUntagged, version: oldPseudo, src: "package untagged\nconst A = 1\n", latestOnly: true},
		proxyModule{path: ownUntagged, version: newPseudo, src: "package untagged\nconst A, B = 1, 2\n", latestOnly: true},
		proxyModule{path: otherDep, version: "v1.0.0", src: "package dep\nconst X = 1\n"},
		proxyModule{path: otherDep, version: "v1.1.0", src: "package dep\nconst X = 1\n", invalidZip: true},
	)
	control := modulesRepo(t, proxy, latestConfig, "New")
	control.mustGraft("gate")
	wantMod, wantSum := control.read("go.mod"), control.read("go.sum")
	f := modulesRepo(t, proxy, "modules:\n  latest: [example.com/own/]\n  foreign_go: true\n", "New")
	out := f.mustGraft("gate")
	if !strings.Contains(out, "foreign modules "+otherDep+" were rolled back") {
		t.Errorf("missing foreign rollback warning naming module:\n%s", out)
	}
	if got := f.read("go.mod"); got != wantMod {
		t.Errorf("go.mod differs from own-only result\n got:\n%s\nwant:\n%s", got, wantMod)
	}
	if got := f.read("go.sum"); got != wantSum {
		t.Errorf("go.sum differs from own-only result\n got:\n%s\nwant:\n%s", got, wantSum)
	}
}

func TestForeignGoVendorSkipsWithWarning(t *testing.T) {
	skipGoToolchainInShort(t)
	f := modulesRepo(t, modulesProxy(t), foreignConfig, "Old")
	if out, code := f.exec(f.work, "", "go", "mod", "vendor"); code != 0 {
		t.Fatalf("go mod vendor: exit %d\n%s", code, out)
	}
	if out, code := f.exec(filepath.Join(f.work, "tool"), "", "go", "mod", "vendor"); code != 0 {
		t.Fatalf("tool go mod vendor: exit %d\n%s", code, out)
	}
	out := f.mustGraft("gate")
	if !strings.Contains(out, "foreign Go module raises skipped because vendor/modules.txt is present") {
		t.Errorf("vendor skip was not reported:\n%s", out)
	}
	if line := requireLine(t, f.read("go.mod"), otherDep); !strings.HasSuffix(line, " v1.0.0") {
		t.Errorf("vendor dependency raised: %q", line)
	}
}

func TestForeignGoDirectiveChangeRollsBack(t *testing.T) {
	skipGoToolchainInShort(t)
	proxy := goProxy(t,
		proxyModule{path: ownLib, version: "v0.1.0", src: "package lib\nfunc Old() int { return 1 }\n"},
		proxyModule{path: ownLib, version: "v0.2.0", src: "package lib\nfunc New() int { return 2 }\n"},
		proxyModule{path: ownUntagged, version: oldPseudo, src: "package untagged\nconst A = 1\n", latestOnly: true},
		proxyModule{path: ownUntagged, version: newPseudo, src: "package untagged\nconst A, B = 1, 2\n", latestOnly: true},
		proxyModule{path: otherDep, version: "v1.0.0", src: "package dep\nconst X = 1\n"},
		proxyModule{path: otherDep, version: "v1.1.0", src: "package dep\nconst X = 1\n", goVersion: "1.22"},
	)
	f := modulesRepo(t, proxy, foreignConfig, "Old")
	if err := os.RemoveAll(filepath.Join(f.work, "tool")); err != nil {
		t.Fatal(err)
	}
	wantMod, wantSum := f.read("go.mod"), f.read("go.sum")
	out := f.mustGraft("gate")
	if !strings.Contains(out, "rolled back because go/toolchain directive changed") {
		t.Errorf("directive change was not reported:\n%s", out)
	}
	if got := f.read("go.mod"); got != wantMod {
		t.Errorf("go.mod was not restored byte for byte")
	}
	if got := f.read("go.sum"); got != wantSum {
		t.Errorf("go.sum was not restored byte for byte")
	}
}

func TestForeignGoOfflineWarnsAndGates(t *testing.T) {
	skipGoToolchainInShort(t)
	proxy := modulesProxyWithoutForeignLatest(t)
	f := modulesRepo(t, proxy, "modules: {latest: [example.com/own/], foreign_go: true}\n", "New")
	wantMod := f.read("go.mod")
	out := f.mustGraft("gate")
	if !strings.Contains(out, "foreign module latest version is unknown") || !strings.Contains(out, otherDep) {
		t.Errorf("offline warning did not name dependency:\n%s", out)
	}
	if got := f.read("go.mod"); got == wantMod {
		t.Errorf("configured own dependency did not raise before offline foreign lookup:\n%s", got)
	}
	if line := requireLine(t, f.read("go.mod"), ownLib); !strings.HasSuffix(line, " v0.2.0") {
		t.Errorf("own raise was not retained: %q", line)
	}
	if line := requireLine(t, f.read("go.mod"), otherDep); !strings.HasSuffix(line, " v1.0.0") {
		t.Errorf("foreign dependency changed while offline: %q", line)
	}
}

func TestForeignGoGOPROXYOffPreservesOwnRaise(t *testing.T) {
	skipGoToolchainInShort(t)
	f := modulesRepo(t, modulesProxy(t), latestConfig, "New")
	out := f.mustGraft("gate")
	if !strings.Contains(out, ownLib+" v0.1.0 -> v0.2.0") {
		t.Fatalf("own raise did not happen before the offline gate:\n%s", out)
	}
	cfgDir := t.TempDir()
	writeUserConfig(t, cfgDir, "modules: {latest: [example.com/own/], foreign_go: true}\n")
	f.env = append(f.env, "XDG_CONFIG_HOME="+cfgDir, "GOPROXY=off")
	out = f.mustGraft("gate")
	if !strings.Contains(out, "foreign module latest version is unknown") || !strings.Contains(out, otherDep) {
		t.Errorf("GOPROXY=off warning did not name foreign dependency:\n%s", out)
	}
	root := f.read("go.mod")
	if line := requireLine(t, root, ownLib); !strings.HasSuffix(line, " v0.2.0") {
		t.Errorf("own raise was not preserved offline: %q", line)
	}
	if line := requireLine(t, root, otherDep); !strings.HasSuffix(line, " v1.0.0") {
		t.Errorf("foreign dependency changed offline: %q", line)
	}
}

// TestToolsInstallTakesOwnToolsAtLatest: graft tools install installs a tool
// of an own module at its latest release, whatever version go_install names;
// the version stays the oldest the project works with.
func TestToolsInstallTakesOwnToolsAtLatest(t *testing.T) {
	const tool = "example.com/own/fake"
	proxy := goProxy(t,
		proxyModule{path: tool, version: "v0.1.0", src: "package main\n\nfunc main() {}\n"},
		proxyModule{path: tool, version: "v0.2.0", src: "package main\n\nfunc main() { println(2) }\n"},
	)
	f := newRepo(t, map[string]string{
		".graft.yaml": fileModeConfig + gateStep("ok") + "tools:\n  fake: {go_install: " + tool + "@v0.1.0}\n",
		"VERSION":     "1.2.3\n", "web/package.json": "{\n  \"version\": \"1.2.3\"\n}\n", "app.yaml": "name: app\nversion: \"1.2.3\"\n",
	}, "origin")
	bin, cfgDir := t.TempDir(), t.TempDir()
	writeUserConfig(t, cfgDir, latestConfig+"tools: {bin_dir: "+yamlQuote(bin)+"}\n")
	f.env = append(f.env, "XDG_CONFIG_HOME="+cfgDir, "APPDATA="+cfgDir,
		"GOPROXY="+proxy, "GOSUMDB=off", "GOPRIVATE=", "GONOPROXY=", "GONOSUMDB=", "GOFLAGS=-modcacherw",
		"GOMODCACHE="+filepath.Join(t.TempDir(), "modcache"),
		"PATH="+bin+string(os.PathListSeparator)+binDir+string(os.PathListSeparator)+os.Getenv("PATH"))
	out, _ := f.graft("", "tools")
	wantWarning := "graft: warning: tool fake pins our module " + tool + "; remove @vX… from go_install in .graft.yaml; modules.latest keeps our tools at the latest version"
	if !strings.Contains(out, wantWarning) {
		t.Errorf("tools lacks pin warning:\n%s", out)
	}
	if out, code := f.graft("", "tools", "install"); code != 0 {
		t.Fatalf("tools install: exit %d\n%s", code, out)
	} else if !strings.Contains(out, wantWarning) {
		t.Errorf("tools install lacks pin warning:\n%s", out)
	}
	exe := "fake"

	out, code := f.exec(f.work, "", "go", "version", "-m", filepath.Join(bin, exe))
	if code != 0 || !strings.Contains(out, tool+"\tv0.2.0") {
		t.Errorf("installed build (exit %d):\n%s", code, out)
	}
	writeUserConfig(t, cfgDir, "modules: {latest: [example.com/foreign/]}\ntools: {bin_dir: "+yamlQuote(bin)+"}\n")
	out, _ = f.graft("", "tools")
	if strings.Contains(out, "pins our module") {
		t.Errorf("foreign module prefix warned:\n%s", out)
	}
	out, code = f.graft("", "tools", "install")
	if code != 0 || strings.Contains(out, "pins our module") {
		t.Errorf("foreign module prefix: exit %d\n%s", code, out)
	}
}

// TestReleaseBranchKeepsItsModules: a commit and a gate on a
// version.build_branches branch leave the own modules where they are: the
// branch carries an approved candidate, and a raise would ship a change
// outside the approval. The code still builds only at the old release.
func TestReleaseBranchKeepsItsModules(t *testing.T) {
	skipGoToolchainInShort(t)
	f := modulesRepo(t, modulesProxy(t), "modules:\n  latest: [example.com/own/]\n  foreign_go: true\n", "Old")
	f.write(".graft.yaml", strings.Replace(f.read(".graft.yaml"), "  mode: file\n", "  mode: file\n  build_branches: ['release/*']\n", 1))
	f.git("checkout", "-q", "-b", "release/1.2")
	// The gate raises the modules, a commit no longer does: the line is
	// the gate's, and the commit after it takes the modules as they stay.
	out := f.mustGraft("gate")
	if !strings.Contains(out, "graft: modules.latest: release/1.2 keeps its module versions (version.build_branches); the trunk raises them") {
		t.Errorf("no line on the held modules:\n%s", out)
	}
	if strings.Contains(out, " -> v0.2.0") {
		t.Errorf("raised on a release branch:\n%s", out)
	}
	f.mustGraft("commit", "-m", "fix: x")
	for _, name := range []string{"go.mod", "tool/go.mod"} {
		if line := requireLine(t, f.git("show", "HEAD:"+name), ownLib); !strings.HasSuffix(line, " v0.1.0") {
			t.Errorf("committed %s: %q", name, line)
		}
	}
	if line := requireLine(t, f.git("show", "HEAD:go.mod"), otherDep); !strings.HasSuffix(line, " v1.0.0") {
		t.Errorf("foreign dependency changed on release branch: %q", line)
	}
	if out, code := f.graft("", "gate"); code != 0 || strings.Contains(out, " -> v0.2.0") {
		t.Errorf("gate on a release branch: exit %d\n%s", code, out)
	}
	if line := requireLine(t, f.read("go.mod"), ownLib); !strings.HasSuffix(line, " v0.1.0") {
		t.Errorf("go.mod after the gate: %q", line)
	}
}

// TestHoldBranchesKeepsItsModules: a commit and a gate on a
// modules.hold_branches branch leave the own modules where they are, without
// the side effects of deploy.hotfix or version.build_branches.
func TestHoldBranchesKeepsItsModules(t *testing.T) {
	skipGoToolchainInShort(t)
	f := modulesRepo(t, modulesProxy(t), "modules:\n  latest: [example.com/own/]\n  foreign_go: true\n", "Old")
	f.write(".graft.yaml", f.read(".graft.yaml")+"\nmodules:\n  hold_branches: ['fix/*-hotfix']\n")
	f.git("checkout", "-q", "-b", "fix/PROJ-123-hotfix")
	// The gate raises the modules, a commit no longer does: the line is
	// the gate's, and the commit after it takes the modules as they stay.
	out := f.mustGraft("gate")
	f.mustGraft("commit", "-m", "fix: x")
	if !strings.Contains(out, "graft: modules.latest: fix/PROJ-123-hotfix keeps its module versions (modules.hold_branches); the trunk raises them") {
		t.Errorf("no line on the held modules:\n%s", out)
	}
	for _, name := range []string{"go.mod", "tool/go.mod"} {
		if line := requireLine(t, f.git("show", "HEAD:"+name), ownLib); !strings.HasSuffix(line, " v0.1.0") {
			t.Errorf("committed %s: %q", name, line)
		}
	}
	if line := requireLine(t, f.git("show", "HEAD:go.mod"), otherDep); !strings.HasSuffix(line, " v1.0.0") {
		t.Errorf("foreign dependency changed on held branch: %q", line)
	}
	if strings.Contains(out, " -> v0.2.0") {
		t.Errorf("raised on a held branch:\n%s", out)
	}
	if out, code := f.graft("", "gate"); code != 0 || strings.Contains(out, " -> v0.2.0") {
		t.Errorf("gate on a held branch: exit %d\n%s", code, out)
	}
	if line := requireLine(t, f.read("go.mod"), ownLib); !strings.HasSuffix(line, " v0.1.0") {
		t.Errorf("go.mod after the gate: %q", line)
	}
}

func TestLightCommitLeavesPinnedNPMGitDependency(t *testing.T) {
	skipNPMInShort(t)
	f := newRepo(t, map[string]string{
		".graft.yaml": `schema: 1
version: {mode: none}
gate: []
`,
		"package.json": `{
  "name": "consumer",
  "dependencies": {
    "@scope/shared": "git+ssh://git@example.org/projectA/dep.git#v0.1.0",
    "outside": "git+ssh://git@example.org/other/dep.git#v0.1.0",
    "branch": "git+ssh://git@example.org/projectA/dep.git#main"
  }
}
`,
	})
	dep, source := filepath.Join(f.base, "dep.git"), filepath.Join(f.base, "dep-source")
	f.run(f.base, "git", "init", "--bare", "-q", dep)
	f.run(f.base, "git", "init", "-q", source)
	f.run(source, "git", "config", "user.name", "Test")
	f.run(source, "git", "config", "user.email", "test@example.org")
	writeFile(t, filepath.Join(source, "package.json"), `{"name":"dep","version":"0.1.0"}`)
	f.run(source, "git", "add", "package.json")
	f.run(source, "git", "commit", "-q", "-m", "first")
	f.run(source, "git", "tag", "v0.1.0")
	writeFile(t, filepath.Join(source, "package.json"), `{"name":"dep","version":"0.2.0"}`)
	f.run(source, "git", "commit", "-qam", "second")
	f.run(source, "git", "tag", "v0.2.0")

	f.run(f.base, "git", "--git-dir="+dep, "fetch", "-q", source, "+refs/*:refs/*")
	config := filepath.Join(f.base, "gitconfig")
	if err := gittest.WriteGlobalConfig(config, fmt.Sprintf("[user]\n\tname = Test\n\temail = test@example.org\n[url %q]\n\tinsteadOf = ssh://git@example.org/projectA/dep.git\n[url %q]\n\tinsteadOf = ssh://git@example.org/other/dep.git\n", filepath.ToSlash(dep), filepath.ToSlash(dep))); err != nil {
		t.Fatal(err)
	}
	userDir := filepath.Join(f.base, "userconfig")
	writeUserConfig(t, userDir, "modules: {latest: [example.org/projectA/], foreign_go: true}\n")
	f.env = append(f.env, "GIT_CONFIG_GLOBAL="+config, "GIT_CONFIG_NOSYSTEM=1", "XDG_CONFIG_HOME="+userDir, "APPDATA="+userDir)
	if out, code := f.exec(f.work, "", "npm", "install", "--package-lock-only", "--ignore-scripts", "--no-audit", "--no-fund"); code != 0 {
		t.Fatalf("initial npm lock: exit %d\n%s", code, out)
	}
	oldLock := f.read("package-lock.json")
	originalPackage := f.read("package.json")
	newCommit := strings.TrimSpace(f.run(f.base, "git", "--git-dir="+dep, "rev-parse", "refs/tags/v0.2.0^{commit}"))
	if oldLock == "" {
		t.Fatalf("initial lock does not pin the old release: %s", oldLock)
	}
	out, code := f.graft("", "commit", "-m", "feat: raise dependency")
	if code != 0 {
		t.Fatalf("commit: exit %d\n%s", code, out)
	}
	if got := f.read("package.json"); got != originalPackage {
		t.Errorf("light commit changed package.json:\n%s", got)
	}
	if strings.Contains(out, "graft: package.json: @scope/shared") {
		t.Errorf("light commit raised a package dependency:\n%s", out)
	}
	lock := f.read("package-lock.json")
	if lock != oldLock {
		t.Errorf("light commit changed package-lock.json:\n%s", lock)
	}
	// The gate, where raising lives since a commit no longer raises, raises
	// the pinned tag and the lock with it.
	out, code = f.graft("", "gate")
	if code != 0 {
		t.Fatalf("gate: exit %d\n%s", code, out)
	}
	if got, want := f.read("package.json"), strings.Replace(originalPackage, "#v0.1.0", "#v0.2.0", 1); got != want {
		t.Errorf("package.json changed beyond the raised tag:\n%s", got)
	}
	if !strings.Contains(out, "graft: package.json: @scope/shared v0.1.0 -> v0.2.0") {
		t.Errorf("raise was not logged:\n%s", out)
	}
	if lock := f.read("package-lock.json"); !strings.Contains(lock, newCommit) {
		t.Errorf("lock does not resolve the new commit %s:\n%s", newCommit, lock)
	}
	for _, unchanged := range []string{"git+ssh://git@example.org/other/dep.git#v0.1.0", "git+ssh://git@example.org/projectA/dep.git#main"} {
		if !strings.Contains(f.read("package.json"), unchanged) {
			t.Errorf("unexpectedly changed %q:\n%s", unchanged, f.read("package.json"))
		}
	}
	f.write(".graft.yaml", `schema: 1
version: {mode: file, build_branches: ['hotfix/*']}
gate: []
`)
	f.write("VERSION", "1.0.0\n")
	f.git("checkout", "-q", "-b", "hotfix/1")
	f.write("package.json", strings.Replace(f.read("package.json"), "#v0.2.0", "#v0.1.0", 1))
	out, code = f.graft("", "gate")
	if code != 0 || !strings.Contains(f.read("package.json"), "#v0.1.0") {
		t.Errorf("hotfix gate raised the dependency: exit %d\n%s\n%s", code, out, f.read("package.json"))
	}

	// Without npm a raise that needs the lock fails and names the dependency.

	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	onlyGit := filepath.Join(f.base, "only-git")
	if err := os.MkdirAll(onlyGit, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(gitPath, filepath.Join(onlyGit, "git")); err != nil {
		t.Fatal(err)
	}
	f.git("checkout", "-q", "-b", "trunk-again")
	f.write(".graft.yaml", "schema: 1\nversion: {mode: none}\ngate: []\n")
	saved := f.env
	f.env = append(slices.Clone(f.env), "PATH="+onlyGit)
	out, code = f.graft("", "gate")
	f.env = saved
	if code == 0 || !strings.Contains(out, "npm is required to raise @scope/shared v0.1.0 -> v0.2.0") {
		t.Errorf("gate without npm: exit %d\n%s", code, out)
	}
}
