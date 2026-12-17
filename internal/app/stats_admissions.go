package app

import (
	"fmt"
	"text/tabwriter"
	"time"

	"github.com/aiseeq/graft/v2/internal/stats"
)

func (a *App) statsAdmissions(path, pcPath string, since, until time.Time) error {
	r, err := stats.LoadAdmissionsWithPC(path, pcPath, since, until)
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
	if sample := r.Latest; sample != nil && (sample.Runnable != nil || sample.LA1 != nil || sample.SinceLastS != nil) {
		a.printf("latest admission, runnable %s, LA1 %s, seconds since last admission %s, waited %.3fs", admissionValue(sample.Runnable), admissionValue(sample.LA1), admissionValue(sample.SinceLastS), sample.WaitedS)
	}
	a.printf("sums balanced, queue without an assigned head %.6f h", (total.Queue - total.Behind).Hours())
	a.printf("FIFO replay displacement %s over %d admissions, %d trace errors, %d missing entries", r.Replay.Displacement, r.Replay.Admitted, r.Replay.Errors, r.Replay.Missing)
	a.printf("PC intervals end at local READY or refusal receipt. Delivery delay shifts them later and is not subtracted.")
	a.printf("caller union %.6f h over %d linked steps, %d steps with unknown bounds, %d unlinked local tickets, %d malformed lines", r.CallerWait.Hours(), r.CallerSteps, r.UnknownBounds, r.Unlinked, r.Malformed)
	return nil
}

func admissionValue(value *float64) string {
	if value == nil {
		return "unknown"
	}
	return fmt.Sprintf("%.2f", *value)
}
