package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestTaskAwaits(t *testing.T) {
	const name, heavy = "tasks.suite: awaits needs the name of the machine", "tasks.suite: awaits cannot be combined with heavy: true or test_db: true"
	for fields, want := range map[string]string{
		"awaits: big machine": "", "awaits: 'true'": "", "desc: none": "", "awaits: *host": "", "awaits: *blank": name,
		"awaits:": name, "awaits: ''": name, "awaits: '  '": name, "awaits: true": name, "awaits: [host-b]": name,
		"awaits: host-b\n    heavy: true": heavy, "awaits: host-b\n    test_db: true": heavy,
	} {
		cfg, err := Parse([]byte("schema: 1\nversion: {mode: none}\n" +
			"test_db: {image: 'postgres:17', dsn_var: TEST_DSN, port: 55432, database: test_a, user: test, " + "pass" + "word: any, container: projecta-test-pg}\n" +
			"tasks:\n  other:\n    desc: &host host-b\n    dir: &blank ''\n    run: [[true]]\n  suite:\n    " + fields + "\n    run: ['ssh host-b make suite']\n"))
		if want != "" {
			if err == nil || !strings.Contains(err.Error(), want) {
				t.Errorf("%q: error = %v, want %q", fields, err, want)
			}
		} else if err != nil || !strings.Contains(strings.ReplaceAll(fields, "*host", "host-b"), cfg.Tasks["suite"].Awaits) || (cfg.Tasks["suite"].Awaits == "") != (fields == "desc: none") {
			t.Errorf("%q: %+v, %v", fields, cfg, err)
		}
	}
}

// The JSON of a task keys its cache: a task without awaits keeps the key it
// had before the field, and a task with it has another.
func TestTaskAwaitsLeavesTheKeyOfOtherTasks(t *testing.T) {
	for awaits, want := range map[string]bool{"": false, "host-b": true} {
		data, err := json.Marshal(&Task{Awaits: awaits})
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Contains(string(data), "Awaits"); got != want {
			t.Errorf("awaits %q: JSON %s, names the field: %v, want %v", awaits, data, got, want)
		}
	}
}
