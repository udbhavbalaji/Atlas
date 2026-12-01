package httpapi

import (
	"atlas/internal/routing"
	"atlas/internal/store"
	"context"
	"net/http"
	"path/filepath"
	"strings"
	"testing"
)

type scriptedLoopJev struct {
	choices []string
	states  []routing.State
}

func (e *scriptedLoopJev) Evaluate(ctx context.Context, state routing.State, actions []routing.Action, _ string) (routing.Evaluation, error) {
	if len(e.choices) == 0 {
		return routing.Evaluation{}, routing.ErrContract
	}
	choice := e.choices[0]
	e.choices = e.choices[1:]
	e.states = append(e.states, state)
	result, err := (routing.Mock{}).Evaluate(ctx, state, actions, choice)
	result.Model = "scripted_jev"
	result.ModelCalls = 1
	return result, err
}

type scriptedLoopPlanner struct{ calls []string }

func (p *scriptedLoopPlanner) Plan(_ context.Context, state routing.State) (routing.PlanResult, error) {
	p.calls = append(p.calls, state.SelectedTool)
	switch state.SelectedTool {
	case "task":
		return routing.PlanResult{Plan: routing.ActionPlan{Action: "task", Kind: "task", Title: "Buy milk"}, Model: "fixture"}, nil
	case "note":
		return routing.PlanResult{Plan: routing.ActionPlan{Action: "note", Kind: "note", NoteBody: "Use the family recipe"}, Model: "fixture"}, nil
	}
	return routing.PlanResult{}, routing.ErrContract
}

func TestJevLoopReviewsActionsAndEndsAfterVerifiedLedger(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	jev := &scriptedLoopJev{choices: []string{"task", "note", "finish"}}
	planner := &scriptedLoopPlanner{}
	mux := http.NewServeMux()
	routingRoutesWithService(mux, s, routingService{jev: jev, free: planner, configured: true, secret: "loop-test"})
	send := batchTestSend(t, mux)
	request := "Create a task to buy milk; create a note about the recipe"
	code, c := send("/api/v1/conversations/routing", map[string]any{"provider": "jev", "version": "1", "request_id": "loop-two-actions", "text": request, "timezone": "UTC"})
	if code != 201 || c["state"] != "awaiting_workflow_start" || c["workflow"].(map[string]any)["mode"] != "jev_loop" {
		t.Fatal(code, c)
	}
	path := "/api/v1/conversations/routing/" + c["id"].(string) + "/reply"
	code, c = send(path, map[string]any{"version": c["version"], "text": "start"})
	if code != 200 || c["state"] != "awaiting_confirmation" || c["route"].(map[string]any)["selected_tool"] != "task" {
		t.Fatal(code, c)
	}
	tasks, _ := s.Tasks(t.Context())
	if len(tasks) != 0 {
		t.Fatal("first write ran before review")
	}
	code, c = send(path, map[string]any{"version": c["version"], "text": "yes"})
	if code != 200 || c["state"] != "saved" {
		t.Fatal(code, c)
	}
	code, c = send(path, map[string]any{"version": c["version"], "text": "continue"})
	if code != 200 || c["state"] != "awaiting_confirmation" || c["route"].(map[string]any)["selected_tool"] != "note" {
		t.Fatal(code, c)
	}
	completed := c["workflow"].(map[string]any)["completed"].([]any)
	if len(completed) != 1 || !strings.Contains(completed[0].(map[string]any)["summary"].(string), "Buy milk") {
		t.Fatal(completed)
	}
	code, c = send(path, map[string]any{"version": c["version"], "text": "yes"})
	if code != 200 || c["state"] != "saved" {
		t.Fatal(code, c)
	}
	code, c = send(path, map[string]any{"version": c["version"], "text": "continue"})
	if code != 200 || c["state"] != "loop_complete" || !c["next_request"].(map[string]any)["terminal"].(bool) || c["workflow"].(map[string]any)["finish_choice"] != "finish" {
		t.Fatal(code, c)
	}
	completed = c["workflow"].(map[string]any)["completed"].([]any)
	if len(completed) != 2 || len(jev.states) != 3 || len(planner.calls) != 2 || jev.states[0].OriginalRequest != request || len(jev.states[1].ActionLedger) != 1 || len(jev.states[2].ActionLedger) != 2 {
		t.Fatal("wrong loop ledger or call count", completed, jev.states, planner.calls)
	}
	tasks, _ = s.Tasks(t.Context())
	notes, _ := s.Notes(t.Context())
	if len(tasks) != 1 || len(notes) != 1 || tasks[0].Title != "Buy milk" || notes[0].Body != "Use the family recipe" {
		t.Fatal(tasks, notes)
	}
	code, _ = send(path, map[string]any{"version": c["version"], "text": "continue"})
	if code != 409 {
		t.Fatal("completed loop accepted another step", code)
	}
}

func TestJevLoopCannotFinishWithPendingAction(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	jev := &scriptedLoopJev{choices: []string{"finish"}}
	mux := http.NewServeMux()
	routingRoutesWithService(mux, s, routingService{jev: jev, free: &scriptedLoopPlanner{}, configured: true, secret: "loop-test"})
	send := batchTestSend(t, mux)
	code, c := send("/api/v1/conversations/routing", map[string]any{"provider": "jev", "version": "1", "request_id": "early-finish", "text": "Create a task to buy milk; create a note about the recipe", "timezone": "UTC"})
	if code != 201 {
		t.Fatal(code, c)
	}
	path := "/api/v1/conversations/routing/" + c["id"].(string) + "/reply"
	code, c = send(path, map[string]any{"version": c["version"], "text": "start"})
	if code != 200 || c["state"] != "awaiting_route" || c["workflow"].(map[string]any)["index"] != float64(0) {
		t.Fatal(code, c)
	}
	tasks, _ := s.Tasks(t.Context())
	notes, _ := s.Notes(t.Context())
	if len(tasks) != 0 || len(notes) != 0 {
		t.Fatal("premature finish wrote records")
	}
}

func TestJevLoopReportsSkippedActionAndPriorWrite(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	jev := &scriptedLoopJev{choices: []string{"task"}}
	mux := http.NewServeMux()
	routingRoutesWithService(mux, s, routingService{jev: jev, free: &scriptedLoopPlanner{}, configured: true, secret: "loop-test"})
	send := batchTestSend(t, mux)
	code, c := send("/api/v1/conversations/routing", map[string]any{"provider": "jev", "version": "1", "request_id": "loop-skip", "text": "Create a task to buy milk; send an email to Rahul", "timezone": "UTC"})
	if code != 201 {
		t.Fatal(code, c)
	}
	path := "/api/v1/conversations/routing/" + c["id"].(string) + "/reply"
	for _, reply := range []string{"start", "yes", "continue"} {
		code, c = send(path, map[string]any{"version": c["version"], "text": reply})
		if code != 200 {
			t.Fatal(reply, code, c)
		}
	}
	if c["state"] != "unsupported" {
		t.Fatal(c)
	}
	code, c = send(path, map[string]any{"version": c["version"], "text": "skip"})
	if code != 200 || c["state"] != "loop_incomplete" || !strings.Contains(c["prompt"].(string), "skipped") {
		t.Fatal(code, c)
	}
	tasks, _ := s.Tasks(t.Context())
	if len(tasks) != 1 || len(c["workflow"].(map[string]any)["completed"].([]any)) != 2 {
		t.Fatal(tasks, c)
	}
}

func TestWorkflowKeepsReminderNoteBeforeSeparateDeletion(t *testing.T) {
	parts := workflowClauses("Remind me to call Rahul tomorrow and make a note that we need to discuss the battery; delete the old reminder")
	if len(parts) != 2 || !strings.Contains(parts[0], "make a note") || !strings.HasPrefix(parts[1], "delete") {
		t.Fatal(parts)
	}
}

func TestWorkflowKeepsTaskAttachmentBeforeSeparateDeletion(t *testing.T) {
	parts := workflowClauses("Create a task to buy milk and remind me tomorrow; delete the old reminder")
	if len(parts) != 2 || !strings.Contains(parts[0], "remind me") || !strings.HasPrefix(parts[1], "delete") {
		t.Fatal(parts)
	}
}
