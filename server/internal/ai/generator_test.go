package ai

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// generatorStub answers every prompt with reply and records the last prompt.
func generatorStub(t *testing.T, reply string) (*Generator, *string) {
	t.Helper()
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		got = string(b)
		w.Header().Set("Content-Type", "application/json")
		io.WriteString(w, reply)
	}))
	t.Cleanup(srv.Close)
	return NewGenerator(srv.URL+"/index", "app.db", 5*time.Second), &got
}

func TestGeneratorBreakdownReadsIDsFromFencedResult(t *testing.T) {
	g, prompt := generatorStub(t, `{"target":"index","ok":true,"exit_code":0,
		"result":"Done.\n`+"```json"+`\n{\"task_ids\": [\"a\", \"b\"]}\n`+"```"+`","stderr":null}`)
	ids, err := g.BreakdownTask(context.Background(), BreakdownRequest{
		TaskID: "t1", UserID: "u1", Now: "2026-03-02T10:00:00.000Z", TaskTitle: "Raft", ScheduledDate: "2026-03-03",
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 || ids[0] != "a" || ids[1] != "b" {
		t.Fatalf("ids = %v", ids)
	}
	for _, want := range []string{`WHERE id = "t1"`, `user_id = "u1"`, "milestone_id = NULL", "scheduled_date = '2026-03-03'", "app.db"} {
		if !strings.Contains(*prompt, want) {
			t.Errorf("prompt missing %q", want)
		}
	}
}

func TestGeneratorBreakdownNotFound(t *testing.T) {
	g, _ := generatorStub(t, `{"ok":true,"exit_code":0,"result":"{\"error\": \"not_found\"}"}`)
	if _, err := g.BreakdownTask(context.Background(), BreakdownRequest{TaskID: "t1"}); !errors.Is(err, ErrTaskGone) {
		t.Fatalf("want ErrTaskGone, got %v", err)
	}
}

func TestGeneratorFailureIsUnavailable(t *testing.T) {
	g, _ := generatorStub(t, `{"ok":false,"exit_code":1,"result":"","stderr":"boom"}`)
	err := g.DecomposePlan(context.Background(), DecomposeRequest{PlanID: "p1", StartDate: "2026-03-02", MinutesPerDay: 60})
	if !errors.Is(err, ErrUnavailable) || !strings.Contains(err.Error(), "boom") {
		t.Fatalf("want ErrUnavailable with stderr, got %v", err)
	}
}

func TestGeneratorProseResultIsBadOutput(t *testing.T) {
	g, _ := generatorStub(t, `{"ok":true,"exit_code":0,"result":"I could not do that."}`)
	_, err := g.RevisePlan(context.Background(), ReviseRequest{Instruction: "x"})
	if !errors.Is(err, ErrBadOutput) {
		t.Fatalf("want ErrBadOutput, got %v", err)
	}
}

func TestDecomposeListsOnlyWorkingDates(t *testing.T) {
	g, prompt := generatorStub(t, `{"ok":true,"exit_code":0,"result":"{\"plan_id\": \"p1\"}"}`)
	err := g.DecomposePlan(context.Background(), DecomposeRequest{
		PlanID: "p1", UserID: "u1", Prompt: "Learn Go", StartDate: "2026-03-02", MinutesPerDay: 60, Weekdays: 4,
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(*prompt, "2026-03-04, 2026-03-11, 2026-03-18") || strings.Contains(*prompt, "2026-03-02,") {
		t.Fatalf("dates should be Wednesdays only:\n%s", *prompt)
	}
}
