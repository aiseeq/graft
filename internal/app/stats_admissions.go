package app

import (
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

func (a *App) statsAdmissions(path string, since, until time.Time) error {
	r, err := stats.LoadAdmissions(path, since, until)
	if err != nil {
		return err
	}
	a.printf("heavy admissions across all projects since %s%s", since.Local().Format(time.RFC3339), untilText(until))
	tw := tabwriter.NewWriter(a.Stdout, 0, 0, 2, ' ', 0)
	fmt.Fprintln(tw, "GROUP\tTICKETS\tQUEUE h\tWAIT h\tQUIET h\tBEHIND h")
	row := func(name string, t stats.AdmissionTotals) {
		fmt.Fprintf(tw, "%s\t%d\t%.6f\t%.6f\t%.6f\t%.6f\n", name, t.Tickets, t.Queue.Hours(), t.Wait.Hours(), t.Quiet.Hours(), t.Behind.Hours())
	}
	for _, group := range []string{"A", "B", "C", "U"} {
		row(group, r.Subtotal(group))
		for _, leaf := range stats.AdmissionGroups {
			if len(leaf) > 1 && leaf[0] == group[0] && r.Groups[leaf].Tickets > 0 {
				row("  "+leaf, r.Groups[leaf])
			}
		}
	}
	total := r.Admitted
	total.Behind = r.Subtotal("").Behind
	row("admitted", total)
	row("withdrawn", r.Withdrawn)
	row("refused", r.Refused)
	if err := tw.Flush(); err != nil {
		return fmt.Errorf("formatting admissions: %w", err)
	}
	if err := r.Check(); err != nil {
		return err
	}
	a.printf("balanced, unassigned behind %.6f h, replay displacement %s", (total.Queue - total.Behind).Hours(), r.Displacement)
	a.printf("caller union %.6f h over %d linked steps, %d unlinked local tickets, %d malformed lines", r.CallerWait.Hours(), r.CallerSteps, r.Unlinked, r.Malformed)
	return nil
}
