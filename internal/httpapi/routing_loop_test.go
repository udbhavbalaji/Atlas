package httpapi

import (
	"atlas/internal/routing"
	"atlas/internal/store"
	"context"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type scriptedLoopJev struct {
	choices []string
	states  []routing.State
	options [][]string
}

func (e *scriptedLoopJev) Evaluate(ctx context.Context, state routing.State, actions []routing.Action, _ string) (routing.Evaluation, error) {
	if len(e.choices) == 0 {
		return routing.Evaluation{}, routing.ErrContract
	}
	choice := e.choices[0]
	e.choices = e.choices[1:]
	e.states = append(e.states, state)
	ids := make([]string, 0, len(actions))
	for _, action := range actions {
		ids = append(ids, action.ID)
	}
	e.options = append(e.options, ids)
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
	if len(jev.states[2].PendingActions) != 0 || len(jev.states[2].Context) != 0 || jev.states[2].Text != "All planned actions have verified outcomes. No actions remain." {
		t.Fatal("final decision state should contain a completed ledger without a new action", jev.states[2])
	}
	if len(jev.options[2]) != 2 || jev.options[2][0] != "finish" || jev.options[2][1] != "clarify" {
		t.Fatal("final decision should only offer finish or missing-work clarification", jev.options[2])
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

// This bounded probe exercises the real Decisions API with the exact choice
// set and state shape used by the action loop. It makes three Jev requests and
// never writes records or calls an extraction model.
func TestLiveJevActionLoopChoices(t *testing.T) {
	if os.Getenv("ATLAS_LIVE_ORCHESTRATION") != "1" {
		t.Skip("set ATLAS_LIVE_ORCHESTRATION=1 for three live Jev decisions")
	}
	key := os.Getenv("OPENROUTER_API_KEY")
	if key == "" {
		t.Fatal("OPENROUTER_API_KEY is required")
	}
	request := "Create a task to buy milk; create a note about the recipe"
	steps := []struct {
		text    string
		pending []string
		ledger  []string
		want    string
	}{
		{"Create a task to buy milk", []string{"Create a task to buy milk", "create a note about the recipe"}, nil, "task"},
		{"create a note about the recipe", []string{"create a note about the recipe"}, []string{"Create a task to buy milk => Saved task: Buy milk"}, "note"},
		{request, nil, []string{"Create a task to buy milk => Saved task: Buy milk", "create a note about the recipe => Saved note: Use the family recipe"}, "finish"},
	}
	jev := routing.Jev{APIKey: key}
	for _, step := range steps {
		ctx, cancel := context.WithTimeout(t.Context(), 25*time.Second)
		state := routing.State{Text: step.text, OriginalRequest: request, Timezone: "UTC", ReferenceAt: "2026-10-16T12:00:00Z", PendingActions: step.pending, ActionLedger: step.ledger}
		result, err := jev.Evaluate(ctx, state, loopChoices(), "")
		cancel()
		if err != nil {
			t.Fatal(err)
		}
		t.Logf("choice=%s want=%s confidence=%.3f input_tokens=%d output_tokens=%d", result.Decision.Choice, step.want, result.Decision.Confidence, result.Usage.InputTokens, result.Usage.OutputTokens)
		if result.Decision.Choice != step.want {
			t.Errorf("step %q: want %s, got %s", step.text, step.want, result.Decision.Choice)
		}
	}
}

// This exercises the HTTP conversation and reviewed writes while Jev makes
// the three real action choices. Argument extraction stays fixture driven.
func TestLiveJevActionLoopConversation(t *testing.T) {
	if os.Getenv("ATLAS_LIVE_ORCHESTRATION") != "1" {
		t.Skip("set ATLAS_LIVE_ORCHESTRATION=1 for three live Jev decisions")
	}
	key := os.Getenv("OPENROUTER_API_KEY")
	if key == "" {
		t.Fatal("OPENROUTER_API_KEY is required")
	}
	s, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	mux := http.NewServeMux()
	routingRoutesWithService(mux, s, routingService{jev: routing.Jev{APIKey: key}, free: &scriptedLoopPlanner{}, configured: true, secret: "live-loop"})
	send := batchTestSend(t, mux)
	code, c := send("/api/v1/conversations/routing", map[string]any{"provider": "jev", "version": "1", "request_id": "live-loop", "text": "Create a task to buy milk; create a note about the recipe", "timezone": "UTC"})
	if code != 201 || c["state"] != "awaiting_workflow_start" {
		t.Fatal(code, c)
	}
	path := "/api/v1/conversations/routing/" + c["id"].(string) + "/reply"
	for _, step := range []struct{ reply, state, tool string }{
		{"start", "awaiting_confirmation", "task"},
		{"yes", "saved", "task"},
		{"continue", "awaiting_confirmation", "note"},
		{"yes", "saved", "note"},
		{"continue", "loop_complete", ""},
	} {
		code, c = send(path, map[string]any{"version": c["version"], "text": step.reply})
		if code != 200 || c["state"] != step.state {
			workflow, _ := c["workflow"].(map[string]any)
			t.Fatalf("%s: HTTP %d state=%v want=%s finish_choice=%v", step.reply, code, c["state"], step.state, workflow["finish_choice"])
		}
		if step.tool != "" && c["route"].(map[string]any)["selected_tool"] != step.tool {
			t.Fatalf("%s: selected %v, want %s", step.reply, c["route"].(map[string]any)["selected_tool"], step.tool)
		}
	}
	workflow := c["workflow"].(map[string]any)
	if workflow["finish_choice"] != "finish" || len(workflow["completed"].([]any)) != 2 {
		t.Fatal(workflow)
	}
	tasks, _ := s.Tasks(t.Context())
	notes, _ := s.Notes(t.Context())
	if len(tasks) != 1 || len(notes) != 1 || tasks[0].Title != "Buy milk" || notes[0].Body != "Use the family recipe" {
		t.Fatal(tasks, notes)
	}
}

// Eight actions make nine bounded Jev requests: one choice per action and a
// final finish choice. The extractor remains scripted so this isolates Jev's
// long-chain behavior and the conversation's reviewed state transitions.
func TestLiveJevLongActionChainConversation(t *testing.T) {
	if os.Getenv("ATLAS_LIVE_ORCHESTRATION") != "1" {
		t.Skip("set ATLAS_LIVE_ORCHESTRATION=1 for nine live Jev decisions")
	}
	key := os.Getenv("OPENROUTER_API_KEY")
	if key == "" {
		t.Fatal("OPENROUTER_API_KEY is required")
	}
	s, err := store.Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	planner := &evalPlannerScript{plans: []routing.ActionPlan{
		{Action: "task", Kind: "task", Title: "Buy milk"},
		{Action: "note", Kind: "note", NoteBody: "Use the family recipe"},
		{Action: "task", Kind: "task", Title: "Bake bread"},
		{Action: "note", Kind: "note", NoteBody: "Bake at 220C"},
		{Action: "task", Kind: "task", Title: "Call Rahul"},
		{Action: "note", Kind: "note", NoteBody: "Discuss the project plan"},
		{},
		{},
		{},
	}}
	mux := http.NewServeMux()
	routingRoutesWithService(mux, s, routingService{jev: routing.Jev{APIKey: key}, free: planner, configured: true, secret: "live-long-loop"})
	send := batchTestSend(t, mux)
	request := "Create a task to buy milk; create a note about the recipe; create a task to bake bread; create a note about oven temperature; create a task to call Rahul; create a note about the project plan; find my buy milk task; show that buy milk task again"
	code, c := send("/api/v1/conversations/routing", map[string]any{"provider": "jev", "version": "1", "request_id": "live-long-loop", "text": request, "timezone": "UTC"})
	if code != 201 || c["state"] != "awaiting_workflow_start" {
		t.Fatal(code, c)
	}
	path := "/api/v1/conversations/routing/" + c["id"].(string) + "/reply"
	var lookupURLs []string
	for _, step := range []struct{ reply, state, tool string }{
		{"start", "awaiting_confirmation", "task"},
		{"yes", "saved", "task"},
		{"continue", "awaiting_confirmation", "note"},
		{"yes", "saved", "note"},
		{"continue", "awaiting_confirmation", "task"},
		{"yes", "saved", "task"},
		{"continue", "awaiting_confirmation", "note"},
		{"yes", "saved", "note"},
		{"continue", "awaiting_confirmation", "task"},
		{"yes", "saved", "task"},
		{"continue", "awaiting_confirmation", "note"},
		{"yes", "saved", "note"},
		{"continue", "answered", "lookup_task"},
		{"continue", "answered", "lookup_task"},
		{"continue", "loop_complete", ""},
	} {
		code, c = send(path, map[string]any{"version": c["version"], "text": step.reply})
		if code != 200 || c["state"] != step.state {
			workflow, _ := c["workflow"].(map[string]any)
			t.Fatalf("%s: HTTP %d state=%v want=%s finish_choice=%v", step.reply, code, c["state"], step.state, workflow["finish_choice"])
		}
		if step.tool != "" && c["route"].(map[string]any)["selected_tool"] != step.tool {
			t.Fatalf("%s: selected %v, want %s", step.reply, c["route"].(map[string]any)["selected_tool"], step.tool)
		}
		if step.state == "answered" {
			answer := c["answer"].(map[string]any)
			sources := answer["sources"].([]any)
			if len(sources) != 1 {
				t.Fatalf("%s: expected one lookup source, got %d", step.reply, len(sources))
			}
			lookupURLs = append(lookupURLs, sources[0].(map[string]any)["url"].(string))
		}
		t.Logf("%s: state=%s tool=%s", step.reply, step.state, step.tool)
	}
	workflow := c["workflow"].(map[string]any)
	if workflow["finish_choice"] != "finish" || len(workflow["completed"].([]any)) != 8 || planner.calls != 8 {
		t.Fatal(workflow, planner.calls)
	}
	tasks, _ := s.Tasks(t.Context())
	notes, _ := s.Notes(t.Context())
	if len(tasks) != 3 || len(notes) != 3 {
		t.Fatal(tasks, notes)
	}
	var buyMilkID string
	for _, task := range tasks {
		if task.Title == "Buy milk" {
			buyMilkID = task.ID
		}
	}
	if buyMilkID == "" || len(lookupURLs) != 2 || lookupURLs[0] != "/#tasks/"+buyMilkID || lookupURLs[1] != lookupURLs[0] {
		t.Fatalf("repeated lookup URLs %v did not identify Buy milk task %s", lookupURLs, buyMilkID)
	}
}
