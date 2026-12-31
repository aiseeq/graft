package app

import (
	"context"
	"encoding/json"
	"time"

	"github.com/aiseeq/graft/v2/internal/cpucount"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
	"github.com/aiseeq/graft/v2/internal/stats"
	"github.com/aiseeq/graft/v2/internal/tasks"
)

// Kinds of queueWait.
const (
	queueTicket = "ticket"
	queueRush   = "rush"
)

// queueWait is one process waiting for this machine: with a ticket in the
// queue of heavy work, or held by quiet mode during a rush.
type queueWait struct {
	Kind string `json:"kind"`
	// PID is of the process that waits, in its own PID namespace; 0 when its
	// ticket names none.
	PID int `json:"pid"`
	// Alive is false for what a dead process left and nobody has removed yet.
	Alive bool `json:"alive"`
	// Holder is the text of a ticket.
	Holder string `json:"holder,omitempty"`
	// Queued is since when a ticket waits, absent when its text does not say.
	Queued time.Time `json:"queued,omitzero"`
	// CoreS is what a ticket's task is expected to cost, in core seconds,
	// under load.order: cost.
	CoreS *float64 `json:"core_s,omitempty"`
	// Project and Ticket are of the rush.
	Project string `json:"project,omitempty"`
	Ticket  string `json:"ticket,omitempty"`
}

// QueueJSON prints who waits for this machine as one JSON object, the tickets
// first in the order of the queue, and what the commands of the keys are
// expected to cost on this machine as steps sent to it, an empty key unknown. It needs no project
// and removes nothing.
func (a *App) QueueJSON(ctx context.Context, keys []stats.CostKey) error {
	path, err := tasks.LoadLock()
	if err != nil {
		return err
	}
	tickets, err := lock.QueueTickets(ctx, path)
	if err != nil {
		return err
	}
	holds, err := loadgate.RushHolds()
	if err != nil {
		return err
	}
	waits := make([]queueWait, 0, len(tickets)+len(holds))
	for _, t := range tickets {
		waits = append(waits, queueWait{Kind: queueTicket, PID: t.PID, Alive: t.Alive, Holder: t.Holder, Queued: t.Queued, CoreS: t.CoreS})
	}
	for _, h := range holds {
		waits = append(waits, queueWait{Kind: queueRush, PID: h.PID, Alive: h.Alive, Project: h.Project, Ticket: h.Ticket})
	}
	costs, err := sentCosts(keys)
	if err != nil {
		return err
	}
	return json.NewEncoder(a.Stdout).Encode(struct {
		// Cores is how many physical cores work the queue off.
		Cores int         `json:"cores"`
		Waits []queueWait `json:"waits"`
		// Costs are those of the keys, in their order.
		Costs []stats.CostForecast `json:"costs,omitempty"`
	}{cpucount.Physical(), waits, costs})
}

func sentCosts(keys []stats.CostKey) ([]stats.CostForecast, error) {
	if len(keys) == 0 {
		return nil, nil
	}
	path, err := stats.Path()
	if err != nil {
		return nil, err
	}
	costs := make([]stats.CostForecast, 0, len(keys))
	for _, key := range keys {
		if key == (stats.CostKey{}) {
			costs = append(costs, stats.CostForecast{CoreS: stats.UnknownCoreS, By: stats.ForecastUnknown})
			continue
		}
		key.Sent = true
		cost, err := stats.ForecastCost(path, key)
		if err != nil {
			return nil, err
		}
		costs = append(costs, cost)
	}
	return costs, nil
}
