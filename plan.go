package main

// Plan mode: the model looks and plans, and changes nothing. omega enforces it
// by refusing every tool that does not only read, whatever the model says. The
// model asks to leave it with exit_plan_mode, which you approve or not.

import (
	"context"
	"encoding/json"
)

const exitPlan = "exit_plan_mode"

// note starts text that omega adds to your prompt; it is not shown as yours.
const note = "[omega] "

const planOn = note + "Plan mode is on. Investigate with the tools that only read; the others are refused, " +
	"so change nothing. When your plan is ready, call " + exitPlan + " with it."
const planOff = note + "Plan mode is off."

var exitPlanTool = Tool{Name: exitPlan,
	Description: "In plan mode, show the user your finished plan and ask to start the work.",
	InputSchema: json.RawMessage(`{"type":"object","properties":{"plan":{"type":"string","description":"The plan, in markdown."}},"required":["plan"]}`)}

// SetPlan turns plan mode on or off.
func (a *Agent) SetPlan(on bool) { a.plan.Store(on) }

// Planning says whether plan mode is on, for an agent or its subagents.
func (a *Agent) Planning() bool { return a.root().plan.Load() }

// leavePlan answers a call to exit_plan_mode.
func (a *Agent) leavePlan(ctx context.Context, input json.RawMessage) ToolResult {
	switch {
	case !a.Planning():
		return ToolResult{Content: "plan mode is already off"}
	case !a.approve(ctx, exitPlan, "approve the plan and start work", input):
		return ToolResult{Content: "the user did not approve the plan; plan mode stays on. Ask what to change.", IsError: true}
	}
	a.SetPlan(false)
	a.wasPlanning = false
	return ToolResult{Content: "the user approved the plan. Plan mode is off: carry it out."}
}

// planText is the plan in an exit_plan_mode call, "" if there is none.
func planText(tool string, input json.RawMessage) string {
	var in struct{ Plan string }
	if tool != exitPlan || json.Unmarshal(input, &in) != nil {
		return ""
	}
	return in.Plan
}
