package app

import (
	"bytes"
	"errors"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/jira"
)

func TestDescriptionReminderOncePerRun(t *testing.T) {
	var out bytes.Buffer
	a := &App{Stdout: &out}
	run := &deployRun{cfg: &config.Config{ReleaseNotes: &config.ReleaseNotes{
		Jira: &config.JiraNotes{DescriptionWords: []string{"gate"}},
	}}}
	issue := jira.Issue{Description: "gate details"}

	a.descriptionReminder(run, "PROJ-1", issue)
	a.descriptionReminder(run, "PROJ-1", issue)

	if got := strings.Count(out.String(), `found "gate"`); got != 1 {
		t.Fatalf("reminders for PROJ-1 = %d, want one:\n%s", got, out.String())
	}
}

func TestDescriptionReminderPassesSubtasks(t *testing.T) {
	var out bytes.Buffer
	a := &App{Stdout: &out}
	run := &deployRun{cfg: &config.Config{ReleaseNotes: &config.ReleaseNotes{
		Jira: &config.JiraNotes{DescriptionWords: []string{"gate"}},
	}}}
	a.descriptionReminder(run, "PROJ-1", jira.Issue{Subtask: true, DescriptionError: errors.New("malformed")})
	a.descriptionReminder(run, "PROJ-2", jira.Issue{Subtask: true})
	if out.Len() != 0 {
		t.Fatalf("a subtask is reminded of:\n%s", out.String())
	}
}
