// Package ai talks to the db-generator service, an agent that turns
// free-form goals into learning plans stored in the app's database.
package ai

import (
	"context"
	"errors"
)

// ErrUnavailable wraps failures talking to the generator service.
var ErrUnavailable = errors.New("ai provider unavailable")

// ErrBadOutput means the generator returned or stored something unusable.
var ErrBadOutput = errors.New("ai returned an unusable plan")

// ErrTaskGone means the task to break down no longer exists.
var ErrTaskGone = errors.New("task no longer exists")

type DecomposeRequest struct {
	PlanID        string // id the generator must give the new plan
	UserID        string
	Now           string // canonical timestamp for created_at / updated_at
	Prompt        string
	StartDate     string // YYYY-MM-DD
	TargetDate    string // YYYY-MM-DD, optional
	MinutesPerDay int
	Weekdays      int // bitmask, Monday = 1 … Sunday = 64; 0 means every day
}

type BreakdownRequest struct {
	TaskID           string
	UserID           string
	Now              string
	TaskTitle        string
	TaskNotes        string
	EstimatedMinutes int
	MilestoneID      string // inherited by the subtasks; may be empty
	ScheduledDate    string // inherited by the subtasks; may be empty
	PlanTitle        string // optional context
	MilestoneTitle   string // optional context
}

// Planner generates plans. DecomposePlan and BreakdownTask write their rows
// to the database themselves; RevisePlan only proposes a revision.
type Planner interface {
	// DecomposePlan stores a new plan with id req.PlanID, its milestones
	// and its scheduled tasks.
	DecomposePlan(ctx context.Context, req DecomposeRequest) error
	// BreakdownTask soft-deletes the task and stores its subtasks,
	// returning their ids in order.
	BreakdownTask(ctx context.Context, req BreakdownRequest) ([]string, error)
	// RevisePlan applies a follow-up request to an existing plan without
	// storing anything. The result is reconciled by the caller.
	RevisePlan(ctx context.Context, req ReviseRequest) (PlanRevision, error)
}
