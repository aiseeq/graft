package config

import (
	"encoding/json"
	"strings"
	"testing"
)

func awaitsConfig(task string) (*Config, error) {
	return Parse([]byte("schema: 1\nversion: {mode: none}\n" +
		"test_db: {image: 'postgres:17', dsn_var: TEST_DSN, port: 55432, database: test_a, user: test, " + "pass" + "word: any, container: projecta-test-pg}\n" +
		"tasks:\n  suite:\n    awaits: big machine\n" + task))
}

func TestTaskAwaitsRejectsWorkOfThisMachine(t *testing.T) {
	for field, refused := range map[string]bool{"": false, "    heavy: true\n": true, "    test_db: true\n": true} {
		cfg, err := awaitsConfig(field + "    run: ['ssh host-b make suite']\n")
		if refused {
			if err == nil || !strings.Contains(err.Error(), "tasks.suite: awaits cannot be combined with heavy: true or test_db: true") {
				t.Errorf("%q: error = %v", field, err)
			}
		} else if err != nil || cfg.Tasks["suite"].Awaits != "big machine" {
			t.Errorf("awaits alone: %+v, %v", cfg, err)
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
