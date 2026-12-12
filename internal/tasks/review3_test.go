package tasks

import (
	"context"
	"io"
	"strings"
	"testing"

	"github.com/aiseeq/graft/v2/internal/config"
	"github.com/aiseeq/graft/v2/internal/stats"
)

func TestReview3StatsRetryLocation(t *testing.T) {
	p := newPCFirst(t)
	seedGitHEAD(t, p.root)
	setPCFirstRunGit(t, p)
	r := p.runner(&config.Config{}, io.Discard, io.Discard)
	argv := []string{"sh", "-c", `a=gi; b=t; "$a$b" status --short`}
	if err := r.Exec(context.Background(), p.root, argv, true, false); err != nil {
		t.Fatal(err)
	}
	var records []stats.Record
	for _, rec := range stepRecords(t) {
		if rec.Step == strings.Join(argv, " ") {
			records = append(records, rec)
		}
	}
	if len(records) != 2 {
		t.Fatalf("got %d step records, want host attempt and retry", len(records))
	}
	if records[0].Host != "hostA" || records[0].Here != "" {
		t.Errorf("first attempt placement host=%q here=%q", records[0].Host, records[0].Here)
	}
	if records[1].Host != "hostA" || records[1].Here != "" || records[1].WallS <= 0 {
		t.Errorf("retry placement host=%q here=%q wall=%v, want host and recorded time", records[1].Host, records[1].Here, records[1].WallS)
	}
}
