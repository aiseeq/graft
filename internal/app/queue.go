package app

import (
	"context"
	"encoding/json"

	"github.com/aiseeq/graft/v2/internal/cpucount"
	"github.com/aiseeq/graft/v2/internal/loadgate"
	"github.com/aiseeq/graft/v2/internal/lock"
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
	// CostCoreS is what a ticket's task is expected to cost, in core seconds,
	// under load.order: cost.
	CostCoreS *float64 `json:"cost_core_s,omitempty"`
	// Project and Ticket are of the rush.
	Project string `json:"project,omitempty"`
	Ticket  string `json:"ticket,omitempty"`
}

// QueueJSON prints who waits for this machine as one JSON object, the tickets
// first in the order of the queue. It needs no project and removes nothing.
func (a *App) QueueJSON(ctx context.Context) error {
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
		waits = append(waits, queueWait{Kind: queueTicket, PID: t.PID, Alive: t.Alive, Holder: t.Holder, CostCoreS: t.CostCoreS})
	}
	for _, h := range holds {
		waits = append(waits, queueWait{Kind: queueRush, PID: h.PID, Alive: h.Alive, Project: h.Project, Ticket: h.Ticket})
	}
	return json.NewEncoder(a.Stdout).Encode(struct {
		// Cores is how many physical cores work the queue off.
		Cores int         `json:"cores"`
		Waits []queueWait `json:"waits"`
	}{cpucount.Physical(), waits})
}
