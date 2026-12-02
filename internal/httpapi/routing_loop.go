package httpapi

import (
	"atlas/internal/routing"
	"atlas/internal/store"
	"context"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"time"
)

// selectedToolEvaluator reuses the existing argument extraction and channel
// validation after Jev has selected a tool. Its decisions never call a model.
type selectedToolEvaluator struct {
	category string
	tool     string
}

func (e selectedToolEvaluator) Evaluate(ctx context.Context, state routing.State, actions []routing.Action, _ string) (routing.Evaluation, error) {
	choice := e.tool
	if len(actions) > 0 && actions[0].ID == "create" {
		choice = e.category
	}
	result, err := (routing.Mock{}).Evaluate(ctx, state, actions, choice)
	result.Model = "local_selected_tool"
	return result, err
}

func loopChoices() []routing.Action {
	tools := routing.Tools()
	choices := make([]routing.Action, 0, len(tools)+2)
	for _, tool := range tools {
		choices = append(choices, routing.Action{ID: tool.ID, Description: tool.Description})
	}
	return append(choices,
		routing.Action{ID: "finish", Description: "All actions in the original request have verified outcomes and there is no pending action. End this orchestration turn."},
		routing.Action{ID: "clarify", Description: "The next action or its record type is genuinely unclear. Ask the user before taking it."})
}

func finishLoopChoices() []routing.Action {
	return []routing.Action{
		{ID: "finish", Description: "The completed action ledger accounts for every action in the original request. End this orchestration turn."},
		{ID: "clarify", Description: "The original request still contains an action missing from the completed ledger. Stop and ask the user to clarify the missing work."},
	}
}

func (c *routingConversation) loopState(ctx context.Context, s *store.Store) (routing.State, error) {
	plan := c.Workflow
	if plan == nil || plan.Mode != "jev_loop" {
		return routing.State{}, routing.ErrContract
	}
	state := routing.State{Text: plan.OriginalRequest, OriginalRequest: plan.OriginalRequest,
		Timezone: c.Route.Input.Timezone, ReferenceAt: time.Now().UTC().Format(time.RFC3339Nano),
		ActionLedger: []string{}, PendingActions: []string{}, Context: nil}
	for _, done := range plan.Completed {
		state.ActionLedger = append(state.ActionLedger, done.Step+" => "+done.Summary)
	}
	if len(plan.Completed) < len(plan.Steps) && plan.Index < len(plan.Steps) {
		state.PendingActions = append(state.PendingActions, plan.Steps[plan.Index:]...)
	}
	if len(state.PendingActions) == 0 {
		// The original request still belongs in the state as the audit trail, but
		// repeating it as the current text can make a final decision look like a
		// new request. There is no next action that needs record retrieval.
		state.Text = "All planned actions have verified outcomes. No actions remain."
		return state, nil
	}
	query := state.PendingActions[0]
	var err error
	state.Context, state.ContextTruncated, err = pipelineContext(ctx, s, query, "", "", 8)
	return state, err
}

func loopRecent(plan *workflowPlan) string {
	parts := []string{"Original request: " + plan.OriginalRequest}
	for _, done := range plan.Completed {
		parts = append(parts, "Completed: "+done.Step+" => "+done.Summary)
	}
	text := strings.Join(parts, "\n")
	runes := []rune(text)
	if len(runes) > 1800 {
		text = string(runes[:900]) + "\n…\n" + string(runes[len(runes)-800:])
	}
	return text
}

func (c *routingConversation) recordWorkflowOutcome() {
	plan := c.Workflow
	if plan == nil || plan.Mode != "jev_loop" || plan.Index >= len(plan.Steps) || len(plan.Completed) != plan.Index {
		return
	}
	if c.State != "saved" && c.State != "answered" {
		return
	}
	summary := "Completed"
	if c.Answer != nil && c.Answer.Text != "" {
		summary = c.Answer.Text
	} else if c.Proposal != nil {
		summary = "Saved " + c.Proposal.Input.Kind
		if c.Proposal.Input.Kind == "note" {
			summary += ": " + c.Proposal.Input.NoteBody
		} else {
			summary += ": " + c.Proposal.Input.Title
		}
	} else if c.Mutation != nil {
		summary = c.Mutation.Action + " " + c.Mutation.Kind + ": " + c.Mutation.Title
	}
	if len([]rune(summary)) > 300 {
		summary = string([]rune(summary)[:300])
	}
	id, _ := conversationFocusRecord(*c)
	plan.Completed = append(plan.Completed, workflowOutcome{Step: plan.Steps[plan.Index], Tool: c.Route.SelectedTool, Status: "completed", Summary: summary, RecordID: id})
}

func (c *routingConversation) skipWorkflowOutcome() {
	plan := c.Workflow
	if plan == nil || plan.Mode != "jev_loop" || plan.Index >= len(plan.Steps) || len(plan.Completed) != plan.Index {
		return
	}
	plan.Completed = append(plan.Completed, workflowOutcome{Step: plan.Steps[plan.Index], Status: "skipped", Summary: "Skipped after Atlas could not perform this action"})
}

func (c *routingConversation) startJevLoopStep(r *http.Request, s *store.Store, service routingService, sessionID string, version int) error {
	plan := c.Workflow
	if plan == nil || plan.Index >= len(plan.Steps) || len(plan.Completed) != plan.Index || plan.Index >= 12 {
		return routing.ErrContract
	}
	step := plan.Steps[plan.Index]
	// Specialized bulk and relationship operations retain their dedicated local
	// review paths until they have entries in the shared tool registry.
	if reason := unsupportedWorkflowReason(step); reason != "" || relationListIntent(step) || occurrenceIntent(step) != "" || associationIntent(step) != nil || batchEditIntent(step) != nil {
		result, err := evaluateRouting(r.Context(), s, service, "jev", routing.Request{Version: routing.Version, RequestID: sessionID + ".step." + strconv.Itoa(plan.Index) + "." + strconv.Itoa(version), Text: step, Timezone: c.Route.Input.Timezone})
		if err != nil {
			return err
		}
		result.Category = ""
		result.RoutingToken = service.sign(result)
		return c.beginRoute(r, s, result)
	}
	if batch, err := batchDeleteIntent(r.Context(), s, step); err != nil {
		return err
	} else if batch {
		result, err := evaluateRouting(r.Context(), s, service, "jev", routing.Request{Version: routing.Version, RequestID: sessionID + ".step." + strconv.Itoa(plan.Index) + "." + strconv.Itoa(version), Text: step, Timezone: c.Route.Input.Timezone})
		if err != nil {
			return err
		}
		result.Category = ""
		result.RoutingToken = service.sign(result)
		return c.beginRoute(r, s, result)
	}
	state, err := c.loopState(r.Context(), s)
	if err != nil {
		return err
	}
	state.Text = step
	decision, err := service.jev.Evaluate(r.Context(), state, loopChoices(), "")
	if err != nil {
		return fmt.Errorf("next loop action: %w", err)
	}
	tool := pipelineChoice(decision.Decision)
	if tool == "finish" || tool == "clarify" {
		result := routing.Result{Version: routing.Version, RegistryVersion: routing.RegistryVersion, RequestID: sessionID + ".step." + strconv.Itoa(plan.Index) + "." + strconv.Itoa(version), Provider: "jev", State: "needs_clarification", Category: "loop", Input: state, Evaluation: decision, Policy: routing.DefaultPolicy,
			Plan: &routing.ActionPlan{Action: "clarify", Clarification: "This action is still pending: " + step + ". Choose its record action or cancel the remaining workflow."}}
		result.RoutingToken = service.sign(result)
		return c.beginRoute(r, s, result)
	}
	definition, ok := routing.Tool(tool)
	if !ok {
		return routing.ErrContract
	}
	input := routing.Request{Version: routing.Version, RequestID: sessionID + ".step." + strconv.Itoa(plan.Index) + "." + strconv.Itoa(version), Text: step, Timezone: c.Route.Input.Timezone, RecentConversation: loopRecent(plan)}
	fixed := service
	fixed.jev = selectedToolEvaluator{category: definition.Category, tool: tool}
	if service.loopFree != nil {
		fixed.free = service.loopFree
	}
	result, err := evaluateJevPipeline(r.Context(), s, fixed, input)
	if err != nil {
		return err
	}
	// The synthetic category/tool choices are free; the only decision call is
	// the one made above. Keep the extractor usage from the shared pipeline.
	result.Evaluation.ModelCalls += decision.ModelCalls
	result.Evaluation.Usage.InputTokens += decision.Usage.InputTokens
	result.Evaluation.Usage.OutputTokens += decision.Usage.OutputTokens
	result.Evaluation.Model = decision.Model
	result.Evaluation.Decision = decision.Decision
	result.Category = "" // A reviewed workflow never auto-commits captures.
	result.RoutingToken = service.sign(result)
	return c.beginRoute(r, s, result)
}

func (c *routingConversation) finishWorkflowLoop(r *http.Request, s *store.Store, service routingService) error {
	if c.Workflow == nil || len(c.Workflow.Completed) != len(c.Workflow.Steps) {
		return routing.ErrContract
	}
	for _, outcome := range c.Workflow.Completed {
		if outcome.Status != "completed" {
			c.State = "loop_incomplete"
			c.Warnings = []string{"One or more planned actions were skipped. Atlas stopped without claiming the request is complete."}
			return nil
		}
	}
	state, err := c.loopState(r.Context(), s)
	if err != nil {
		return err
	}
	decision, err := service.jev.Evaluate(r.Context(), state, finishLoopChoices(), "")
	if err != nil {
		return fmt.Errorf("finish loop choice: %w", err)
	}
	c.Workflow.FinishChoice = pipelineChoice(decision.Decision)
	if c.Workflow.FinishChoice != "finish" {
		c.State = "loop_incomplete"
		c.Warnings = []string{"Every reviewed step is complete, but Jev requested more work. Atlas stopped without taking an unreviewed action."}
		return nil
	}
	c.State = "loop_complete"
	c.Warnings = nil
	return nil
}
