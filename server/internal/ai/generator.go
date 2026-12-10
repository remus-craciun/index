package ai

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Generator is a Planner backed by the db-generator service: a local agent
// that takes a plain-text prompt over HTTP and works on the app's SQLite
// database itself. Plan generation and task breakdown are written to the
// database by the service; revisions are only proposed, as JSON.
type Generator struct {
	url    string
	dbFile string
	http   *http.Client
}

// NewGenerator returns a planner that posts prompts to url (for example
// http://db-generator:8080/index). dbFile names the database the service
// should write to, as it sees it.
func NewGenerator(url, dbFile string, timeout time.Duration) *Generator {
	return &Generator{url: url, dbFile: dbFile, http: &http.Client{Timeout: timeout}}
}

// generatorResponse is the service's reply envelope.
type generatorResponse struct {
	OK       bool    `json:"ok"`
	ExitCode int     `json:"exit_code"`
	Result   string  `json:"result"`
	Stderr   *string `json:"stderr"`
}

// run sends prompt and returns the agent's result text.
func (g *Generator) run(ctx context.Context, prompt string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, g.url, strings.NewReader(prompt))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	req.Header.Set("Content-Type", "text/plain; charset=utf-8")
	resp, err := g.http.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrUnavailable, err)
	}
	if resp.StatusCode/100 != 2 {
		return "", fmt.Errorf("%w: status %d: %s", ErrUnavailable, resp.StatusCode, truncate(string(body), 500))
	}
	var out generatorResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return "", fmt.Errorf("%w: bad response envelope: %v", ErrUnavailable, err)
	}
	if !out.OK {
		msg := fmt.Sprintf("exit code %d", out.ExitCode)
		if out.Stderr != nil && *out.Stderr != "" {
			msg += ": " + truncate(*out.Stderr, 500)
		}
		return "", fmt.Errorf("%w: %s", ErrUnavailable, msg)
	}
	return out.Result, nil
}

// runJSON sends prompt and decodes the JSON object in the agent's result.
func (g *Generator) runJSON(ctx context.Context, prompt string, dst any) error {
	result, err := g.run(ctx, prompt)
	if err != nil {
		return err
	}
	raw, ok := extractJSON(result)
	if !ok {
		return fmt.Errorf("%w: no JSON object in result: %s", ErrBadOutput, truncate(result, 300))
	}
	if err := json.Unmarshal([]byte(raw), dst); err != nil {
		return fmt.Errorf("%w: %v", ErrBadOutput, err)
	}
	return nil
}

// extractJSON returns the outermost JSON object in s, which may be wrapped
// in prose or a Markdown code fence.
func extractJSON(s string) (string, bool) {
	start, end := strings.IndexByte(s, '{'), strings.LastIndexByte(s, '}')
	if start < 0 || end < start {
		return "", false
	}
	raw := s[start : end+1]
	if !json.Valid([]byte(raw)) {
		return "", false
	}
	return raw, true
}

func truncate(s string, n int) string {
	s = strings.TrimSpace(s)
	if len(s) <= n {
		return s
	}
	return s[:n] + "…"
}

// writeRules tells the agent how rows must look so the app and its sync
// clients accept them.
func (g *Generator) writeRules(userID, now string) string {
	var b bytes.Buffer
	fmt.Fprintf(&b, `Database: the Index app's SQLite database %s. Write to it directly.
- Make all of your writes in ONE transaction: BEGIN IMMEDIATE; then
  UPDATE sync_state SET rev = rev + 1 WHERE id = 1 RETURNING rev;
  and put that rev value in server_rev on every row you insert or update; then COMMIT.
  Sync clients only see rows stamped this way.
- Use exactly %q for created_at and updated_at (and deleted_at when deleting).
- New ids are fresh random UUIDs in lowercase (e.g. Python uuid.uuid4()).
- Set user_id = %q on every row. Never read or change other users' rows.
- Leave deleted_at NULL on new rows. Do not touch any other table or column.
- Text fields hold plain text; escape quotes properly (use parameterised statements).
`, g.dbFile, now, userID)
	return b.String()
}

const (
	minTaskMinutes = 5
	maxTaskMinutes = 240
)

const decomposeInstruction = `You are an expert curriculum designer. Turn the learner's goal into a
practical, progressive learning plan and store it in the database.

Plan rules:
- Split the plan into sequential milestones (phases).
- Each milestone contains small, concrete, bite-sized tasks a learner can finish in one sitting
  (typically 15-90 minutes, never under 5 or over 240). Prefer doing and building over passive
  reading. Tasks are in the order they should be done.
- Use task notes for key points, suggested resources or what "done" looks like.
- Respect the time budget: the sum of estimated_minutes should roughly fill, and not exceed,
  the available minutes. The learner can only work on the listed days, so count only those days.
- Keep titles short. Write in the same language as the goal.
`

func (g *Generator) DecomposePlan(ctx context.Context, req DecomposeRequest) error {
	var b strings.Builder
	b.WriteString(decomposeInstruction)
	b.WriteString("\n")
	b.WriteString(decomposePrompt(req))
	b.WriteString("\n")
	b.WriteString(g.writeRules(req.UserID, req.Now))
	fmt.Fprintf(&b, `
Rows to write:
- One learning_plans row: id = %q, title, description (short summary), status = 'active',
  weekdays = %d, target_date = %s.
- One milestones row per milestone: plan_id = %q, title, order_index = 1, 2, 3 … in order,
  status = 'active'.
- One tasks row per task: milestone_id = its milestone's id, title, notes, estimated_minutes,
  status = 'pending', scheduled_date as below. Leave recurrence_id, start_time, end_time,
  reminder_minutes and completed_at NULL.

Scheduling (scheduled_date, YYYY-MM-DD): walk through all tasks in plan order (milestone by
milestone) with a running total for the current day, starting on the first date listed below.
If the running total is above 0 and adding the task would exceed %d minutes, move to the next
listed date and reset the total to 0. Put the task on the current date and add its minutes.
Only ever use dates from this list, in order:
%s

When done, reply with only this JSON: {"plan_id": %q}
`, req.PlanID, req.Weekdays, targetDateRule(req.TargetDate), req.PlanID, req.MinutesPerDay,
		strings.Join(availableDates(req.StartDate, req.Weekdays, 120), ", "), req.PlanID)

	var out struct {
		PlanID string `json:"plan_id"`
		Error  string `json:"error"`
	}
	if err := g.runJSON(ctx, b.String(), &out); err != nil {
		return err
	}
	if out.Error != "" {
		return fmt.Errorf("%w: %s", ErrBadOutput, out.Error)
	}
	return nil
}

func targetDateRule(target string) string {
	if target != "" {
		return fmt.Sprintf("'%s'", target)
	}
	return "the last scheduled_date you give a task"
}

// availableDates lists the first n dates from start on the allowed weekdays.
func availableDates(start string, weekdays, n int) []string {
	day, err := time.Parse(time.DateOnly, start)
	if err != nil {
		return nil
	}
	weekdays = normalizeWeekdays(weekdays)
	out := make([]string, 0, n)
	for len(out) < n {
		if allows(weekdays, day) {
			out = append(out, day.Format(time.DateOnly))
		}
		day = day.AddDate(0, 0, 1)
	}
	return out
}

// decomposePrompt describes the learner's goal and budget. It names the
// weekdays the learner can work, and sizes the total budget to those days.
func decomposePrompt(req DecomposeRequest) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Goal: %s\n", req.Prompt)
	fmt.Fprintf(&b, "Start date: %s\n", req.StartDate)
	fmt.Fprintf(&b, "Daily time budget: %d minutes\n", req.MinutesPerDay)
	fmt.Fprintf(&b, "Days the learner can work: %s\n", DescribeWeekdays(req.Weekdays))
	if req.TargetDate != "" {
		fmt.Fprintf(&b, "Target completion date: %s\n", req.TargetDate)
		if start, err := time.Parse(time.DateOnly, req.StartDate); err == nil {
			if end, err := time.Parse(time.DateOnly, req.TargetDate); err == nil && !end.Before(start) {
				days := countAvailableDays(start, end, req.Weekdays)
				fmt.Fprintf(&b, "Available days: %d (about %d minutes in total)\n", days, days*req.MinutesPerDay)
			}
		}
	}
	return b.String()
}

const breakdownInstruction = `You are a productivity coach. Break the given task into 2-8 smaller,
sequential, concrete subtasks that together complete it, and store them in the database in
place of the original task. Each subtask should be doable in one sitting (5-240 minutes). Keep the
total time close to the original estimate when one is given. Write in the same language as the task.
`

func (g *Generator) BreakdownTask(ctx context.Context, req BreakdownRequest) ([]string, error) {
	var b strings.Builder
	b.WriteString(breakdownInstruction)
	b.WriteString("\n")
	fmt.Fprintf(&b, "Task: %s\n", req.TaskTitle)
	if req.TaskNotes != "" {
		fmt.Fprintf(&b, "Notes: %s\n", req.TaskNotes)
	}
	if req.EstimatedMinutes > 0 {
		fmt.Fprintf(&b, "Original estimate: %d minutes\n", req.EstimatedMinutes)
	}
	if req.PlanTitle != "" {
		fmt.Fprintf(&b, "Part of learning plan: %s\n", req.PlanTitle)
	}
	if req.MilestoneTitle != "" {
		fmt.Fprintf(&b, "Milestone: %s\n", req.MilestoneTitle)
	}
	b.WriteString("\n")
	b.WriteString(g.writeRules(req.UserID, req.Now))
	fmt.Fprintf(&b, `
Rows to write, in the same transaction:
- Soft-delete the original task: UPDATE tasks SET deleted_at = now, updated_at = now,
  server_rev = rev WHERE id = %q AND user_id = %q AND deleted_at IS NULL.
  If that changes no row, roll back, write nothing and reply with only {"error": "not_found"}.
- One tasks row per subtask: title, notes, estimated_minutes, status = 'pending',
  milestone_id = %s, scheduled_date = %s. Leave recurrence_id, start_time, end_time,
  reminder_minutes and completed_at NULL.

When done, reply with only this JSON, ids in subtask order: {"task_ids": ["…", "…"]}
`, req.TaskID, req.UserID, sqlValue(req.MilestoneID), sqlValue(req.ScheduledDate))

	var out struct {
		TaskIDs []string `json:"task_ids"`
		Error   string   `json:"error"`
	}
	if err := g.runJSON(ctx, b.String(), &out); err != nil {
		return nil, err
	}
	if out.Error == "not_found" {
		return nil, ErrTaskGone
	}
	if out.Error != "" {
		return nil, fmt.Errorf("%w: %s", ErrBadOutput, out.Error)
	}
	if len(out.TaskIDs) == 0 {
		return nil, fmt.Errorf("%w: no subtasks", ErrBadOutput)
	}
	return out.TaskIDs, nil
}

func sqlValue(s string) string {
	if s == "" {
		return "NULL"
	}
	return fmt.Sprintf("'%s'", strings.ReplaceAll(s, "'", "''"))
}
