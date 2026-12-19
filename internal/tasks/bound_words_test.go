package tasks

import (
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
)

func TestBoundConservativeWords(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(home, ".cache"))
	root := t.TempDir()
	bin := t.TempDir()
	glint := filepath.Join(bin, "glint")
	if err := os.WriteFile(glint, []byte("glint fixture\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin)
	glint, err := filepath.Abs(glint)
	if err != nil {
		t.Fatal(err)
	}
	files := map[string]string{
		"run.js":         "const cp = require('child_process');\ncp.execSync('docker compose up');\n",
		"run2.js":        "// don't touch\nconst cp = require('child_process');\ncp.execSync('echo start');\ncp.execSync('docker compose up');\n",
		"run3.js":        "require('child_process').execSync(\"echo x && docker ps\");\n",
		"run4.js":        "require('child_process').execSync(\"cd x;docker ps\");\n",
		"tools/run":      "#!/usr/bin/env python3\nimport subprocess\nsubprocess.run([\"docker\", \"ps\"])\n",
		"tools/r2":       "#!/usr/bin/env python3\nimport os\nos.system(\"echo hi; docker ps\")\n",
		"deploy.pl":      "system(\"psql -c 'select 1'\");\n",
		"deploy.rb":      "system('docker ps')\n",
		"if.sh":          "#!/bin/sh\nif docker info >/dev/null; then :; fi\n",
		"ver.sh":         "#!/bin/sh\nVERSION=\"$(git describe)\"\necho $VERSION\n",
		"sudo.sh":        "#!/bin/sh\n$SUDO systemctl restart x\n",
		"nohup.sh":       "#!/bin/sh\nnohup docker compose up -d\n",
		"bashc.sh":       "#!/bin/sh\nbash -c 'docker ps'\n",
		"while.sh":       "#!/bin/sh\nwhile ! pg_isready; do sleep 1; done\nuntil psql -c 'select 1'; do sleep 1; done\n",
		"say.py":         "print('run graft fmt')\n",
		"cont.sh":        "#!/bin/sh\ndocker \\\n  ps\n",
		"tools/check.sh": "#!/bin/sh\ngo test ./cmd/worker/\n",
		"check2.sh":      "#!/bin/sh\ngo test ./...\n./bin/worker run\n",
		"check3.sh":      "#!/bin/sh\ngo vet ./...\n../tools/docker ps\n",
		"check4.sh":      "#!/bin/sh\nglint check ./...\n./bin/graft fmt\n",
		"usage.sh":       "#!/bin/sh\ncat <<EOF\nIt's a tool\nEOF\necho start\ndocker compose up -d\n",
		"usage2.sh":      "#!/bin/sh\n# usage: it's simple\necho start\ndocker compose up -d\n",
		"multi.sh":       "#!/bin/sh\nbash -c '\n  echo start\n  docker compose up\n'\n",
		"pipe.sh":        "#!/bin/sh\necho 'docker ps' | sh\n",
		"dep.pl":         "system(\"echo x; psql -c 1\");\n",
		"dep.rb":         "system(\"echo x && docker ps\")\n",
	}
	for path, content := range files {
		full := filepath.Join(root, path)
		if err := os.MkdirAll(filepath.Dir(full), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(full, []byte(content), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	runner := &Runner{Root: root, Config: &config.Config{}, Stderr: io.Discard, remoteHeavy: &config.RemoteHeavy{Host: "hostA"}, glintCopies: map[string]glintCopyCheck{"hostA\x00" + glint: {ok: true}}}
	cases := []struct {
		kind, shell string
		argv        []string
		want        bool
	}{
		{kind: "shell", shell: "true; docker ps", want: true},
		{kind: "shell", shell: "true && docker ps", want: true},
		{kind: "shell", shell: "false || docker ps", want: true},
		{kind: "shell", shell: "true | docker ps", want: true},
		{kind: "shell", shell: "true & docker ps", want: true},
		{kind: "shell", shell: "true\ndocker ps", want: true},
		{kind: "shell", shell: "(docker ps)", want: true},
		{kind: "shell", shell: "{ docker ps; }", want: true},
		{kind: "shell", shell: "`docker ps`", want: true},
		{kind: "shell", shell: "x=$(docker ps)", want: true},
		{kind: "shell", shell: "echo $(docker ps)", want: true},
		{kind: "shell", shell: "echo \"$(docker ps)\"", want: true},
		{kind: "shell", shell: "echo \"`docker ps`\"", want: true},
		{kind: "shell", shell: "echo \"not formatted, run graft fmt\"", want: true},
		{kind: "shell", shell: "x=\"$(git rev-parse HEAD)\"", want: true},
		{kind: "shell", shell: "v=$(git describe)", want: true},
		{kind: "shell", shell: "if true; then docker ps; fi", want: true},
		{kind: "shell", shell: "for x in a; do docker ps; done", want: true},
		{kind: "shell", shell: "if true; then :; else docker ps; fi", want: true},
		{kind: "shell", shell: "! docker ps", want: true},
		{kind: "shell", shell: "if docker ps; then :; fi", want: true},
		{kind: "shell", shell: "while docker ps; do :; done", want: true},
		{kind: "shell", shell: "until psql -c x; do :; done", want: true},
		{kind: "shell", shell: "if ! docker ps; then :; fi", want: true},
		{kind: "shell", shell: "while read x; do docker rm $x; done", want: true},
		{kind: "shell", shell: "f() { docker ps; }; f", want: true},
		{kind: "shell", shell: "function f { docker ps; }", want: true},
		{kind: "shell", shell: "bash <<EOF\ndocker ps\nEOF", want: true},
		{kind: "shell", shell: "cat <<EOF\nrun docker ps\nEOF", want: true},
		{kind: "shell", shell: "case $x in a) docker ps ;; esac", want: true},
		{kind: "shell", shell: "case $x in\n  a) docker ps ;;\nesac", want: true},
		{kind: "shell", shell: "sudo true", want: true},
		{kind: "shell", shell: "timeout 5 sudo docker ps", want: true},
		{kind: "shell", shell: "env docker ps", want: true},
		{kind: "shell", shell: "env -i PATH=/usr/bin docker ps", want: true},
		{kind: "shell", shell: "exec docker ps", want: true},
		{kind: "shell", shell: "command docker ps", want: true},
		{kind: "shell", shell: "command -v docker", want: true},
		{kind: "shell", shell: "time docker ps", want: true},
		{kind: "shell", shell: "time -p docker ps", want: true},
		{kind: "shell", shell: "nice docker ps", want: true},
		{kind: "shell", shell: "nice -n 5 docker ps", want: true},
		{kind: "shell", shell: "ionice -c3 docker ps", want: true},
		{kind: "shell", shell: "ionice -c 3 nice -n 19 docker ps", want: true},
		{kind: "shell", shell: "timeout 5 docker ps", want: true},
		{kind: "shell", shell: "timeout -s KILL 5 docker ps", want: true},
		{kind: "shell", shell: "timeout 5 ssh pc true", want: true},
		{kind: "shell", shell: "xargs -r docker rm", want: true},
		{kind: "shell", shell: "xargs -r rsync", want: true},
		{kind: "shell", shell: "xargs -I{} docker rm {}", want: true},
		{kind: "shell", shell: "xargs -0 -n1 docker rm", want: true},
		{kind: "shell", shell: "nohup docker ps", want: true},
		{kind: "shell", shell: "setsid docker ps", want: true},
		{kind: "shell", shell: "stdbuf -oL docker ps", want: true},
		{kind: "shell", shell: "flock .lock docker ps", want: true},
		{kind: "shell", shell: "flock -x .lock docker ps", want: true},
		{kind: "shell", shell: "bash -c 'docker ps'", want: true},
		{kind: "shell", shell: "sh -c \"docker ps\"", want: true},
		{kind: "shell", shell: "eval \"docker ps\"", want: true},
		{kind: "shell", shell: "eval docker ps", want: true},
		{kind: "shell", shell: "A=1 B=2 docker ps", want: true},
		{kind: "shell", shell: "PGPASSWORD=x psql -c 'select 1'", want: true},
		{kind: "shell", shell: "$SUDO docker ps", want: true},
		{kind: "shell", shell: "${SUDO} docker ps", want: true},
		{kind: "shell", shell: "docker \\\n  ps", want: true},
		{kind: "shell", shell: "echo hi && \\\n  docker ps", want: true},
		{kind: "shell", shell: "git status", want: true},
		{kind: "shell", shell: "systemctl --user restart x", want: true},
		{kind: "shell", shell: "journalctl -u x", want: true},
		{kind: "shell", shell: "/usr/bin/docker ps", want: true},
		{kind: "shell", shell: "\"docker\" ps", want: true},
		{kind: "shell", shell: "./bin/worker run", want: true},
		{kind: "shell", shell: "worker run", want: true},
		{kind: "shell", shell: "graft exec --heavy -- go test ./...", want: true},
		{kind: "shell", shell: "find . -exec docker rm {} \\;", want: true},
		{kind: "shell", shell: "watch docker ps", want: true},
		{kind: "shell", shell: "strace docker ps", want: true},
		{kind: "shell", shell: "parallel docker ::: a", want: true},
		{kind: "shell", shell: "script -qc 'docker ps' /dev/null", want: true},
		{kind: "shell", shell: "su -c 'docker ps'", want: true},
		{kind: "shell", shell: "doas docker ps", want: true},
		{kind: "shell", shell: "taskset -c 0 docker ps", want: true},
		{kind: "shell", shell: "chrt -i 0 docker ps", want: true},
		{kind: "shell", shell: "unbuffer docker ps", want: true},
		{kind: "shell", shell: "exec -a name docker ps", want: true},
		{kind: "shell", shell: "[ -x x ] && docker ps", want: true},
		{kind: "shell", shell: "test -f x || docker ps", want: true},
		{kind: "shell", shell: "docker ps 2>&1 | tee x.log", want: true},
		{kind: "shell", shell: "go test ./... 2>&1 | tee out.log", want: true},
		{kind: "shell", shell: "echo x | sudo tee /etc/x", want: true},
		{kind: "shell", shell: "diff <(docker ps) x", want: true},
		{kind: "shell", shell: "coproc docker ps", want: true},
		{kind: "shell", shell: "exec 3>&1; docker ps", want: true},
		{kind: "shell", shell: "go build ./cmd/x", want: true},
		{kind: "shell", shell: "go generate ./...", want: true},
		{kind: "shell", shell: "go run ./cmd/x", want: true},
		{kind: "shell", shell: "cd sub && go build ./cmd/x", want: true},
		{kind: "shell", shell: "go build ./... && go vet ./...", want: false},
		{kind: "shell", shell: "go build -p 4 ./... ; echo done", want: false},
		{kind: "shell", shell: "go build $FLAGS ./...", want: true},
		{kind: "shell", shell: "go build -o bin/ ./...", want: true},
		{kind: "shell", shell: "go build ./... && go build ./cmd/x", want: true},
		{kind: "shell", shell: "GOFLAGS=-mod=mod go build ./cmd/x", want: true},
		{kind: "shell", shell: "env GOOS=linux go build ./cmd/x", want: true},
		{kind: "shell", shell: "time go build ./cmd/x", want: true},
		{kind: "shell", shell: "timeout 60 go build ./cmd/x", want: true},
		{kind: "shell", shell: "nohup go build ./cmd/x", want: true},
		{kind: "shell", shell: "echo git", want: true},
		{kind: "shell", shell: "printf docker", want: true},
		{kind: "shell", shell: "echo \"not formatted, run graft fmt\"", want: true},
		{kind: "shell", shell: "echo run graft fmt", want: true},
		{kind: "shell", shell: "go test -count=1 ./cmd/worker/", want: false},
		{kind: "shell", shell: "glint check ./cmd/worker/", want: false},
		{kind: "shell", shell: "go test ./... && docker ps", want: true},
		{kind: "shell", shell: "ls ./cmd/docker/", want: true},
		{kind: "shell", shell: "grep -r docker .", want: true},
		{kind: "shell", shell: "echo done; echo docker", want: true},
		{kind: "shell", shell: "tee out.log < x", want: true},
		{kind: "shell", shell: "true | tee -a out.log", want: true},
		{kind: "argv", argv: []string{"timeout", "5", "ssh", "pc", "true"}, want: true},
		{kind: "argv", argv: []string{"timeout", "5", "docker", "ps"}, want: true},
		{kind: "argv", argv: []string{"nice", "-n", "10", "docker", "ps"}, want: true},
		{kind: "argv", argv: []string{"ionice", "-c3", "docker", "ps"}, want: true},
		{kind: "argv", argv: []string{"xargs", "-r", "rsync"}, want: true},
		{kind: "argv", argv: []string{"env", "A=1", "docker", "ps"}, want: true},
		{kind: "argv", argv: []string{"env", "sh", "-c", "docker ps"}, want: true},
		{kind: "argv", argv: []string{"time", "docker", "ps"}, want: true},
		{kind: "argv", argv: []string{"nohup", "docker", "ps"}, want: true},
		{kind: "argv", argv: []string{"setsid", "docker", "ps"}, want: true},
		{kind: "argv", argv: []string{"stdbuf", "-oL", "docker", "ps"}, want: true},
		{kind: "argv", argv: []string{"flock", ".lock", "docker", "ps"}, want: true},
		{kind: "argv", argv: []string{"timeout", "60", "go", "build", "./cmd/x"}, want: true},
		{kind: "argv", argv: []string{"nohup", "go", "build", "./cmd/x"}, want: true},
		{kind: "argv", argv: []string{"python3", "-c", "import subprocess; subprocess.run(['docker','ps'])"}, want: true},
		{kind: "argv", argv: []string{"node", "-e", "require('child_process').execSync('docker ps')"}, want: true},
		{kind: "argv", argv: []string{"perl", "-e", "system('docker ps')"}, want: true},
		{kind: "argv", argv: []string{"bash", "-c", "if docker ps; then :; fi"}, want: true},
		{kind: "argv", argv: []string{"sh", "-c", "nohup docker ps"}, want: true},
		{kind: "argv", argv: []string{"sh", "-c", "x=\"$(git describe)\""}, want: true},
		{kind: "argv", argv: []string{"go", "-C", "sub", "test", "./..."}, want: false},
		{kind: "argv", argv: []string{"go", "-C=sub", "build", "./cmd/x"}, want: true},
		{kind: "argv", argv: []string{"go", "-C", "sub", "build", "./cmd/x"}, want: true},
		{kind: "argv", argv: []string{"go", "-modfile=x", "test", "./..."}, want: true},
		{kind: "argv", argv: []string{"go", "-C", "../other", "test", "./..."}, want: false},
		{kind: "argv", argv: []string{"go", "-C", "sub", "test", "-coverprofile=c.out", "./..."}, want: true},
		{kind: "argv", argv: []string{"go", "-C", "sub", "fix", "-diff", "./..."}, want: false},
		{kind: "argv", argv: []string{"go", "-C", "sub"}, want: false},
		{kind: "argv", argv: []string{"find", ".", "-exec", "docker", "rm", "{}", ";"}, want: true},
		{kind: "argv", argv: []string{"echo", "git"}, want: true},
		{kind: "argv", argv: []string{"printf", "docker"}, want: true},
		{kind: "argv", argv: []string{"glint", "check", "./cmd/worker/"}, want: false},
		{kind: "argv", argv: []string{"go", "test", "./cmd/worker/"}, want: false},
		{kind: "argv", argv: []string{"go", "test", "-exec", "./x/docker", "./..."}, want: true},
		{kind: "argv", argv: []string{"go", "test", "-toolexec", "./x/worker", "./..."}, want: true},
		{kind: "argv", argv: []string{"watch", "docker", "ps"}, want: true},
		{kind: "argv", argv: []string{"strace", "docker", "ps"}, want: true},
		{kind: "argv", argv: []string{"node", "run.js"}, want: true},
		{kind: "argv", argv: []string{"python3", "tools/run"}, want: true},
		{kind: "argv", argv: []string{"perl", "deploy.pl"}, want: true},
		{kind: "argv", argv: []string{"ruby", "deploy.rb"}, want: true},
		{kind: "argv", argv: []string{"sh", "if.sh"}, want: true},
		{kind: "argv", argv: []string{"sh", "ver.sh"}, want: true},
		{kind: "argv", argv: []string{"sh", "sudo.sh"}, want: true},
		{kind: "argv", argv: []string{"sh", "nohup.sh"}, want: true},
		{kind: "argv", argv: []string{"sh", "bashc.sh"}, want: true},
		{kind: "argv", argv: []string{"sh", "while.sh"}, want: true},
		{kind: "argv", argv: []string{"python3", "say.py"}, want: true},
		{kind: "argv", argv: []string{"sh", "cont.sh"}, want: true},
		{kind: "argv", argv: []string{"sh", "check2.sh"}, want: true},
		{kind: "argv", argv: []string{"sh", "check3.sh"}, want: true},
		{kind: "argv", argv: []string{"sh", "check4.sh"}, want: true},
		{kind: "argv", argv: []string{"sh", "tools/check.sh"}, want: false},
		{kind: "argv", argv: []string{"./tools/run"}, want: true},
		{kind: "shell", shell: "go test ./... && ./tools/docker ps", want: true},
		{kind: "shell", shell: "go test -exec ./x/docker ./...", want: true},
		{kind: "shell", shell: "go test -toolexec ./x/worker ./...", want: true},
		{kind: "shell", shell: "go test -exec ./x/true ./...", want: false},
		{kind: "shell", shell: "go test -toolexec ./x/true ./...", want: false},
		{kind: "shell", shell: "go vet -vettool ./x/docker ./...", want: true},
		{kind: "shell", shell: "go vet -vettool=./x/docker ./...", want: true},
		{kind: "shell", shell: "go test ./... -args ./bin/docker", want: true},
		{kind: "shell", shell: "go test ./...\n./bin/worker run", want: true},
		{kind: "shell", shell: "go vet ./...\n./bin/graft check", want: true},
		{kind: "shell", shell: "glint check ./...\n./bin/worker run", want: true},
		{kind: "shell", shell: "go test ./...\n../tools/docker ps", want: true},
		{kind: "shell", shell: "go list ./...\n./bin/ssh pc", want: true},
		{kind: "shell", shell: "go test -count=1 -run 'TestA|TestB' ./cmd/worker/", want: true},
		{kind: "shell", shell: "go test ./cmd/worker/ " + "\\\n" + " ./bin/worker", want: true},
		{kind: "shell", shell: "echo ./cmd/worker", want: true},
		{kind: "shell", shell: "echo pkg.../worker", want: true},
		{kind: "shell", shell: "go test ../worker", want: false},
		{kind: "shell", shell: "go test pkg.../worker", want: false},
		{kind: "shell", shell: "glint vet ./.../worker", want: false},
		{kind: "shell", shell: "./tools/go ./cmd/worker", want: true},
		{kind: "shell", shell: "echo ok; ./tools/go ./cmd/worker", want: true},
		{kind: "shell", shell: "glint check ./... | ssh pc true", want: true},
		{kind: "shell", shell: "sh -c 'go test ./x; docker ps'", want: true},
		{kind: "shell", shell: "go test ./... && ./tools/docker ps", want: true},
		{kind: "shell", shell: "go test -exec ./x/docker ./...", want: true},
		{kind: "shell", shell: "go list ../internal/...", want: false},
		{kind: "shell", shell: "glint vet ./...", want: false},
		{kind: "shell", shell: "glint check ./...; ./tools/worker run", want: true},
		{kind: "shell", shell: "go test ./...; './tools/docker' ps", want: true},
		{kind: "shell", shell: "go test ./...; echo ./cmd/worker", want: true},
		{kind: "shell", shell: "echo start; docker ps", want: true},
		{kind: "shell", shell: "sh -c 'echo start; docker ps'", want: true},
		{kind: "shell", shell: "bash -c \"echo start\ndocker ps\"", want: true},
		{kind: "shell", shell: "echo 'docker ps' | sh", want: true},
		{kind: "shell", shell: "perl -e 'system(\"echo x; psql -c 1\")'", want: true},
		{kind: "shell", shell: "sh -c 'cd x;docker ps'", want: true},
		{kind: "shell", shell: "cat <<EOF\nIt's ready\nEOF\necho done\ndocker compose up", want: true},
		{kind: "shell", shell: "go -C sub test ./...", want: false},
		{kind: "shell", shell: "go -C sub build ./cmd/x", want: true},
		{kind: "shell", shell: "go -C=sub test ./...", want: false},
		{kind: "shell", shell: "go -C=sub vet ./...", want: false},
		{kind: "shell", shell: "go -C=sub build ./cmd/x", want: true},
		{kind: "shell", shell: "glint check ./cmd/worker/", want: false},
		{kind: "shell", shell: "glint check ./cmd/worker/; docker ps", want: true},
		{kind: "shell", shell: "echo git; docker ps", want: true},
		{kind: "argv", argv: []string{"go", "test", "../worker"}, want: false},
		{kind: "argv", argv: []string{"go", "test", "pkg.../worker"}, want: false},
		{kind: "argv", argv: []string{"go", "test", "-json", "-count=1", "-run", "^(TestTreeBusy.*|TestRunRejects)$", "./cmd/worker/"}, want: false},
		{kind: "argv", argv: []string{"go", "test", "-count=1", "-skip", "^TestLocal", "-run", "TestStepUp|TestRecheck|TestInvalid", "./cmd/worker/"}, want: false},
		{kind: "argv", argv: []string{"go", "test", "-count=1", "-run", "TestPC(RemoteEOF|Other)", "./cmd/worker/"}, want: false},
		{kind: "argv", argv: []string{"go", "vet", "-vettool", "./x/docker", "./..."}, want: true},
		{kind: "argv", argv: []string{"go", "test", "./...", "-args", "./bin/docker"}, want: true},
		{kind: "argv", argv: []string{"glint", "vet", "./.../worker"}, want: false},
		{kind: "argv", argv: []string{"timeout", "5", "go", "test", "./cmd/worker"}, want: true},
		{kind: "argv", argv: []string{"./bin/worker", "run"}, want: true},
		// Round two review inputs that main bound.
		{kind: "shell", shell: "echo x; docker ps", want: true},
		{kind: "shell", shell: "go run ./cmd/tool", want: true},
		{kind: "shell", shell: "glint check ./... | ssh pc", want: true},
		{kind: "shell", shell: "glint check ./... && docker ps", want: true},
		{kind: "shell", shell: "go test ./cmd/worker/ && worker run", want: true},
		{kind: "shell", shell: "echo hi && ./bin/worker run", want: true},
		{kind: "shell", shell: "go test ./cmd/worker/; ./bin/worker run", want: true},
		{kind: "shell", shell: "./bin/worker run ./cmd/x/", want: true},
		{kind: "shell", shell: "bash -c \"echo x && docker ps\"", want: true},
		{kind: "shell", shell: "eval \"echo x; docker ps\"", want: true},
		{kind: "shell", shell: "su -c 'echo x; docker ps'", want: true},
		{kind: "shell", shell: "bash -c \"true&&docker ps\"", want: true},
		{kind: "shell", shell: "bash -c '\n  echo start\n  docker compose up\n'", want: true},
		{kind: "shell", shell: "echo it's; docker ps", want: true},
		{kind: "shell", shell: "echo docker ps | sh", want: true},
		{kind: "shell", shell: "printf 'docker ps\\n' | bash", want: true},
		{kind: "shell", shell: "find . -exec echo {} + -exec docker rm {} +", want: true},
		{kind: "shell", shell: "echo ${X} graft", want: true},
		{kind: "shell", shell: "echo $X docker", want: true},
		{kind: "shell", shell: "echo hi > >(docker login)", want: true},
		{kind: "shell", shell: "echo hi | docker login --password-stdin", want: true},
		{kind: "shell", shell: "printf x | ssh pc cat", want: true},
		{kind: "shell", shell: "echo \"a\"; graft fmt", want: true},
		{kind: "shell", shell: "echo a\ndocker ps", want: true},
		{kind: "shell", shell: "echo a &docker ps", want: true},
		{kind: "shell", shell: "echo a || psql", want: true},
		{kind: "shell", shell: "(echo a) && docker ps", want: true},
		{kind: "shell", shell: "{ echo a; docker ps; }", want: true},
		{kind: "shell", shell: "x=$(echo hi); docker ps", want: true},
		{kind: "shell", shell: "if echo a | grep -q b; then docker ps; fi", want: true},
		{kind: "shell", shell: "echo go build ./cmd/x", want: true},
		{kind: "shell", shell: "echo docker; go build ./cmd/x", want: true},
		{kind: "shell", shell: "printf '%s' a; sudo true", want: true},
		{kind: "shell", shell: "go build ./cmd/worker/", want: true},
		{kind: "shell", shell: "go install ./cmd/graft", want: true},
		{kind: "shell", shell: "glint check -C docker ./...", want: true},
		{kind: "shell", shell: "echo $(cat x) docker", want: true},
		{kind: "shell", shell: "echo <(docker ps)", want: true},
		{kind: "shell", shell: "/bin/echo docker", want: true},
		{kind: "shell", shell: "./echo docker", want: true},
		{kind: "argv", argv: []string{"sh", "-c", "echo start; docker ps"}, want: true},
		{kind: "argv", argv: []string{"bash", "-c", "echo start\ndocker ps"}, want: true},
		{kind: "argv", argv: []string{"sh", "-c", "echo 'a b'; docker ps"}, want: true},
		{kind: "argv", argv: []string{"node", "-e", "require('child_process').execSync('echo x && docker ps')"}, want: true},
		{kind: "argv", argv: []string{"perl", "-e", "system(\"echo x; psql -c 1\")"}, want: true},
		{kind: "argv", argv: []string{"go", "run", "./cmd/tool"}, want: true},
		{kind: "argv", argv: []string{"echo", "docker", ";", "true"}, want: true},
		{kind: "argv", argv: []string{"node", "run2.js"}, want: true},
		{kind: "argv", argv: []string{"node", "run3.js"}, want: true},
		{kind: "argv", argv: []string{"node", "run4.js"}, want: true},
		{kind: "argv", argv: []string{"python3", "tools/r2"}, want: true},
		{kind: "argv", argv: []string{"./tools/r2"}, want: true},
		{kind: "argv", argv: []string{"sh", "usage.sh"}, want: true},
		{kind: "argv", argv: []string{"sh", "usage2.sh"}, want: true},
		{kind: "argv", argv: []string{"sh", "multi.sh"}, want: true},
		{kind: "argv", argv: []string{"sh", "pipe.sh"}, want: true},
		{kind: "argv", argv: []string{"perl", "dep.pl"}, want: true},
		{kind: "argv", argv: []string{"ruby", "dep.rb"}, want: true},
	}
	for _, tc := range cases {
		label := tc.shell
		if tc.kind == "argv" {
			label = strings.Join(tc.argv, " ")
		}
		t.Run(tc.kind+":"+label, func(t *testing.T) {
			step := config.Step{Shell: tc.shell}
			if tc.kind == "argv" {
				step = config.Step{Argv: tc.argv}
			}
			reason := runner.boundStep(step, root, nil)
			if got := reason != ""; got != tc.want {
				t.Fatalf("bound = %v, want %v; reason %q", got, tc.want, reason)
			}
		})
	}
}

func TestBoundArgvPackagePatternsAfterExpansion(t *testing.T) {
	runner := &Runner{Root: t.TempDir(), Config: &config.Config{}, Stderr: io.Discard, remoteHeavy: &config.RemoteHeavy{Host: "hostA"}}
	step := config.Step{Argv: []string{"go", "test", "-timeout", "0", "-p", "{threads}", "-json", "-skip", "^TestLocal", "{args}", "./..."}}
	if reason := runner.boundStep(step, runner.Root, []string{"./cmd/worker/"}); reason != "" {
		t.Fatalf("bound = %q, want no reason", reason)
	}
}

func TestShellWordSectionsMismatchFailsClosed(t *testing.T) {
	words := []string{"go", "test"}
	sections := shellWordSections("go test ./...", words)
	if len(sections) != len(words) {
		t.Fatalf("got %d sections, want %d", len(sections), len(words))
	}
	if sections[0] == sections[1] {
		t.Fatalf("fallback sections = %v, want a distinct section per word", sections)
	}
}
