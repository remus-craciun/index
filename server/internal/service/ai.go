package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/remus-craciun/index/server/internal/ai"
	"github.com/remus-craciun/index/server/internal/db/sqlcgen"
	"github.com/remus-craciun/index/server/internal/timeutil"
)

const (
	maxPromptLen         = 2000
	defaultMinutesPerDay = 60
)

type DecomposeInput struct {
	Prompt        string  `json:"prompt"`
	StartDate     *string `json:"start_date"`
	TargetDate    *string `json:"target_date"`
	MinutesPerDay *int    `json:"minutes_per_day"`
	Weekdays      *int    `json:"weekdays"` // bitmask, Monday = 1 … Sunday = 64; omitted means every day
}

// DecomposePlan asks the generator to build and store a curriculum, with
// its tasks scheduled across days from the start date, and returns it.
func (s *Service) DecomposePlan(ctx context.Context, userID string, in DecomposeInput) (PlanDetail, error) {
	if s.planner == nil {
		return PlanDetail{}, ErrAIDisabled
	}
	prompt := strings.TrimSpace(in.Prompt)
	if prompt == "" {
		return PlanDetail{}, invalid("prompt is required")
	}
	if len(prompt) > maxPromptLen {
		return PlanDetail{}, invalid("prompt must be at most %d characters", maxPromptLen)
	}
	startStr := timeutil.FormatDate(s.now().UTC())
	if in.StartDate != nil {
		startStr = *in.StartDate
	}
	start, err := timeutil.ParseDate(startStr)
	if err != nil {
		return PlanDetail{}, invalid("start_date: %v", err)
	}
	var target string
	if in.TargetDate != nil {
		t, err := timeutil.ParseDate(*in.TargetDate)
		if err != nil {
			return PlanDetail{}, invalid("target_date: %v", err)
		}
		if t.Before(start) {
			return PlanDetail{}, invalid("target_date must not be before start_date")
		}
		target = *in.TargetDate
	}
	perDay := defaultMinutesPerDay
	if in.MinutesPerDay != nil {
		perDay = *in.MinutesPerDay
	}
	if perDay < 10 || perDay > 600 {
		return PlanDetail{}, invalid("minutes_per_day must be between 10 and 600")
	}
	weekdays := ai.AllWeekdays
	if in.Weekdays != nil {
		weekdays = *in.Weekdays
	}
	if weekdays < 1 || weekdays > ai.AllWeekdays {
		return PlanDetail{}, invalid("weekdays must be a bitmask between 1 and 127")
	}

	planID := uuid.Must(uuid.NewV7()).String()
	plan, err := s.decomposeAndRead(ctx, userID, planID, ai.DecomposeRequest{
		PlanID: planID, UserID: userID, Now: s.nowString(),
		Prompt: prompt, StartDate: startStr, TargetDate: target, MinutesPerDay: perDay, Weekdays: weekdays,
	})
	if err != nil {
		// The generator writes in its own transaction, so a failed or
		// unusable run can still have left rows behind. Remove them, or the
		// next sync pulls an orphan plan onto every device.
		if derr := s.discardPlan(context.WithoutCancel(ctx), userID, planID); derr != nil {
			return PlanDetail{}, errors.Join(err, fmt.Errorf("discard plan %s: %w", planID, derr))
		}
		return PlanDetail{}, err
	}
	return plan, nil
}

// decomposeAndRead runs the generator and reads back the plan it stored.
func (s *Service) decomposeAndRead(ctx context.Context, userID, planID string, req ai.DecomposeRequest) (PlanDetail, error) {
	if err := s.planner.DecomposePlan(ctx, req); err != nil {
		return PlanDetail{}, err
	}
	plan, err := s.GetPlan(ctx, userID, planID)
	if errors.Is(err, ErrNotFound) {
		return PlanDetail{}, fmt.Errorf("%w: the generator did not store plan %s", ai.ErrBadOutput, planID)
	}
	if err != nil {
		return PlanDetail{}, err
	}
	if len(plan.Milestones) == 0 {
		return PlanDetail{}, fmt.Errorf("%w: plan %s has no milestones", ai.ErrBadOutput, planID)
	}
	return plan, nil
}

// discardPlan soft-deletes a generated plan with its milestones and tasks.
// Rows that were never written are left alone.
func (s *Service) discardPlan(ctx context.Context, userID, planID string) error {
	now := s.nowString()
	return s.store.InWriteTx(ctx, func(q *sqlcgen.Queries, rev int64) error {
		if err := q.SoftDeleteTasksByPlan(ctx, sqlcgen.SoftDeleteTasksByPlanParams{
			Now: &now, ServerRev: rev, UserID: userID, PlanID: planID,
		}); err != nil {
			return err
		}
		if err := q.SoftDeleteMilestonesByPlan(ctx, sqlcgen.SoftDeleteMilestonesByPlanParams{
			Now: &now, ServerRev: rev, PlanID: planID, UserID: userID,
		}); err != nil {
			return err
		}
		_, err := q.SoftDeletePlan(ctx, sqlcgen.SoftDeletePlanParams{Now: &now, ServerRev: rev, ID: planID, UserID: userID})
		return err
	})
}

type BreakdownInput struct {
	TaskID string `json:"task_id"`
}

// BreakdownTask has the generator replace a task with subtasks that inherit
// its milestone and scheduled date. The original task is soft-deleted.
func (s *Service) BreakdownTask(ctx context.Context, userID string, in BreakdownInput) (BreakdownResult, error) {
	if s.planner == nil {
		return BreakdownResult{}, ErrAIDisabled
	}
	task, err := s.store.GetTask(ctx, sqlcgen.GetTaskParams{ID: in.TaskID, UserID: userID})
	if err != nil {
		return BreakdownResult{}, wrapNotFound(err)
	}
	req := ai.BreakdownRequest{TaskID: task.ID, UserID: userID, Now: s.nowString(), TaskTitle: task.Title, TaskNotes: task.Notes}
	if task.EstimatedMinutes != nil {
		req.EstimatedMinutes = int(*task.EstimatedMinutes)
	}
	if task.MilestoneID != nil {
		if m, err := s.store.GetMilestone(ctx, sqlcgen.GetMilestoneParams{ID: *task.MilestoneID, UserID: userID}); err == nil {
			req.MilestoneTitle = m.Title
			if p, err := s.store.GetPlan(ctx, sqlcgen.GetPlanParams{ID: m.PlanID, UserID: userID}); err == nil {
				req.PlanTitle = p.Title
			}
		}
	}

	if task.MilestoneID != nil {
		req.MilestoneID = *task.MilestoneID
	}
	if task.ScheduledDate != nil {
		req.ScheduledDate = *task.ScheduledDate
	}

	ids, genErr := s.planner.BreakdownTask(ctx, req)

	// The generator writes in its own transaction, so check what it actually
	// stored. Either the original is gone and exactly the reported subtasks
	// exist, or the call is undone: the original comes back and anything the
	// call inserted is removed.
	var (
		res     BreakdownResult
		failErr error
	)
	ctx = context.WithoutCancel(ctx) // clean up even if the client went away
	err = s.store.InWriteTx(ctx, func(q *sqlcgen.Queries, rev int64) error {
		orig, err := q.GetTaskIncludingDeleted(ctx, sqlcgen.GetTaskIncludingDeletedParams{ID: task.ID, UserID: userID})
		if err != nil {
			return err
		}
		created, err := q.ListTasksCreatedAt(ctx, sqlcgen.ListTasksCreatedAtParams{
			UserID: userID, CreatedAt: req.Now, ExcludeID: task.ID,
		})
		if err != nil {
			return err
		}

		failErr = genErr
		if failErr == nil {
			var subtasks []Task
			subtasks, failErr = checkBreakdown(orig, ids, created)
			if failErr == nil {
				res = BreakdownResult{Replaced: taskFromRow(orig), Tasks: subtasks}
				return nil
			}
		}

		now := s.nowString()
		for _, t := range created {
			if _, err := q.SoftDeleteTask(ctx, sqlcgen.SoftDeleteTaskParams{Now: &now, ServerRev: rev, ID: t.ID, UserID: userID}); err != nil {
				return err
			}
		}
		// The task was live when the call started, so if it is deleted now,
		// the generator deleted it. The exception is a "not found" answer:
		// then someone else deleted it first, unless it carries our stamp.
		gone := errors.Is(genErr, ai.ErrTaskGone)
		if orig.DeletedAt != nil && (!gone || *orig.DeletedAt == req.Now) {
			if _, err := q.RestoreTask(ctx, sqlcgen.RestoreTaskParams{Now: now, ServerRev: rev, ID: task.ID, UserID: userID}); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil {
		if genErr != nil {
			return BreakdownResult{}, errors.Join(genErr, err)
		}
		return BreakdownResult{}, err
	}
	if errors.Is(failErr, ai.ErrTaskGone) {
		return BreakdownResult{}, ErrNotFound
	}
	if failErr != nil {
		return BreakdownResult{}, failErr
	}
	return res, nil
}

// BreakdownResult is the replaced task, as stored after the breakdown (so
// with deleted_at set), and its subtasks in order.
type BreakdownResult struct {
	Replaced Task
	Tasks    []Task
}

// checkBreakdown verifies a breakdown the generator reported as done: the
// original is soft-deleted, and ids are distinct new tasks that match what
// the call inserted. It returns the subtasks in the reported order.
func checkBreakdown(orig sqlcgen.Task, ids []string, created []sqlcgen.Task) ([]Task, error) {
	if orig.DeletedAt == nil {
		return nil, fmt.Errorf("%w: the generator did not delete task %s", ai.ErrBadOutput, orig.ID)
	}
	byID := make(map[string]sqlcgen.Task, len(created))
	for _, t := range created {
		byID[t.ID] = t
	}
	out := make([]Task, 0, len(ids))
	seen := make(map[string]bool, len(ids))
	for _, id := range ids {
		t, ok := byID[id]
		if !ok {
			return nil, fmt.Errorf("%w: the generator did not store subtask %s", ai.ErrBadOutput, id)
		}
		if seen[id] {
			return nil, fmt.Errorf("%w: subtask %s listed twice", ai.ErrBadOutput, id)
		}
		seen[id] = true
		out = append(out, taskFromRow(t))
	}
	if len(out) != len(created) {
		return nil, fmt.Errorf("%w: the generator stored %d subtasks but reported %d", ai.ErrBadOutput, len(created), len(out))
	}
	return out, nil
}
