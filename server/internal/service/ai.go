package service

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"

	"github.com/remus-craciun/index/server/internal/ai"
	"github.com/remus-craciun/index/server/internal/db"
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
	if err := s.planner.DecomposePlan(ctx, ai.DecomposeRequest{
		PlanID: planID, UserID: userID, Now: s.nowString(),
		Prompt: prompt, StartDate: startStr, TargetDate: target, MinutesPerDay: perDay, Weekdays: weekdays,
	}); err != nil {
		return PlanDetail{}, err
	}
	// The generator wrote the plan; read it back.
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

type BreakdownInput struct {
	TaskID string `json:"task_id"`
}

// BreakdownTask has the generator replace a task with subtasks that inherit
// its milestone and scheduled date. The original task is soft-deleted.
func (s *Service) BreakdownTask(ctx context.Context, userID string, in BreakdownInput) ([]Task, error) {
	if s.planner == nil {
		return nil, ErrAIDisabled
	}
	task, err := s.store.GetTask(ctx, sqlcgen.GetTaskParams{ID: in.TaskID, UserID: userID})
	if err != nil {
		return nil, wrapNotFound(err)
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

	ids, err := s.planner.BreakdownTask(ctx, req)
	if errors.Is(err, ai.ErrTaskGone) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}

	// The generator replaced the task; read the subtasks back.
	out := make([]Task, 0, len(ids))
	for _, id := range ids {
		t, err := s.store.GetTask(ctx, sqlcgen.GetTaskParams{ID: id, UserID: userID})
		if db.IsNotFound(err) {
			return nil, fmt.Errorf("%w: the generator did not store subtask %s", ai.ErrBadOutput, id)
		}
		if err != nil {
			return nil, err
		}
		out = append(out, taskFromRow(t))
	}
	return out, nil
}
