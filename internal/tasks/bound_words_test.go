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
		"tools/run":      "#!/usr/bin/env python3\nimport subprocess\nsubprocess.run([\"docker\", \"ps\"])\n",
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
		{kind: "shell", shell: "echo \"not formatted, run graft fmt\"", want: false},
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
		{kind: "shell", shell: "go build ./...", want: true},
		{kind: "shell", shell: "go generate ./...", want: true},
		{kind: "shell", shell: "go run ./cmd/x", want: true},
		{kind: "shell", shell: "cd sub && go build ./cmd/x", want: true},
		{kind: "shell", shell: "GOFLAGS=-mod=mod go build ./...", want: true},
		{kind: "shell", shell: "env GOOS=linux go build ./...", want: true},
		{kind: "shell", shell: "time go build ./...", want: true},
		{kind: "shell", shell: "timeout 60 go build ./...", want: true},
		{kind: "shell", shell: "nohup go build ./...", want: true},
		{kind: "shell", shell: "echo git", want: false},
		{kind: "shell", shell: "printf docker", want: false},
		{kind: "shell", shell: "echo \"not formatted, run graft fmt\"", want: false},
		{kind: "shell", shell: "echo run graft fmt", want: false},
		{kind: "shell", shell: "go test -count=1 ./cmd/worker/", want: false},
		{kind: "shell", shell: "glint check ./cmd/worker/", want: false},
		{kind: "shell", shell: "go test ./... && docker ps", want: true},
		{kind: "shell", shell: "ls ./cmd/docker/", want: true},
		{kind: "shell", shell: "grep -r docker .", want: true},
		{kind: "shell", shell: "echo done; echo docker", want: false},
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
		{kind: "argv", argv: []string{"timeout", "60", "go", "build", "./..."}, want: true},
		{kind: "argv", argv: []string{"nohup", "go", "build", "./..."}, want: true},
		{kind: "argv", argv: []string{"python3", "-c", "import subprocess; subprocess.run(['docker','ps'])"}, want: true},
		{kind: "argv", argv: []string{"node", "-e", "require('child_process').execSync('docker ps')"}, want: true},
		{kind: "argv", argv: []string{"perl", "-e", "system('docker ps')"}, want: true},
		{kind: "argv", argv: []string{"bash", "-c", "if docker ps; then :; fi"}, want: true},
		{kind: "argv", argv: []string{"sh", "-c", "nohup docker ps"}, want: true},
		{kind: "argv", argv: []string{"sh", "-c", "x=\"$(git describe)\""}, want: true},
		{kind: "argv", argv: []string{"go", "-C", "sub", "test", "./..."}, want: false},
		{kind: "argv", argv: []string{"go", "-C=sub", "build", "./..."}, want: true},
		{kind: "argv", argv: []string{"go", "-C", "sub", "build", "./..."}, want: true},
		{kind: "argv", argv: []string{"go", "-modfile=x", "test", "./..."}, want: true},
		{kind: "argv", argv: []string{"go", "-C", "../other", "test", "./..."}, want: false},
		{kind: "argv", argv: []string{"go", "-C", "sub", "test", "-coverprofile=c.out", "./..."}, want: true},
		{kind: "argv", argv: []string{"go", "-C", "sub", "fix", "-diff", "./..."}, want: false},
		{kind: "argv", argv: []string{"go", "-C", "sub"}, want: false},
		{kind: "argv", argv: []string{"find", ".", "-exec", "docker", "rm", "{}", ";"}, want: true},
		{kind: "argv", argv: []string{"echo", "git"}, want: false},
		{kind: "argv", argv: []string{"printf", "docker"}, want: false},
		{kind: "argv", argv: []string{"glint", "check", "./cmd/worker/"}, want: false},
		{kind: "argv", argv: []string{"go", "test", "./cmd/worker/"}, want: false},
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
		{kind: "argv", argv: []string{"sh", "tools/check.sh"}, want: false},
		{kind: "argv", argv: []string{"./tools/run"}, want: true},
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
