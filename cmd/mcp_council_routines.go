package cmd

// council_routines: the one read-only routine tool of tnctl mcp --council. A routine is a question a
// bot's council answers on a schedule; the tool lists them with their last runs and changes nothing.
// A person creates, changes and runs routines with tnctl routine.

import (
	"context"
	"fmt"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/teknoir/cli/pkg/api"
)

// councilRoutineRuns is how many of a routine's runs council_routines carries: enough to see how its
// last few slots went, without the runs of a busy routine pushing the other routines out of the cut.
const councilRoutineRuns = 5

// mcpCouncilRoutinesInput is council_routines' input.
type mcpCouncilRoutinesInput struct {
	Namespace string `json:"namespace,omitempty" jsonschema:"the teamspace; empty means the configured one"`
	Bot       string `json:"bot" jsonschema:"the TeknoirBot whose routines to list, by name"`
}

// mcpCouncilRoutine is one routine of council_routines: the list's view with its last runs. The view
// never carries the routine's prompt.
type mcpCouncilRoutine struct {
	api.RoutineView
	Runs []api.RunView `json:"runs"`
}

// mcpCouncilRoutinesResult is what council_routines answers.
type mcpCouncilRoutinesResult struct {
	Routines []mcpCouncilRoutine `json:"routines"`
	Summary  api.RoutinesSummary `json:"summary"`
}

// councilRoutinesDescription is council_routines' description: what it returns, that it changes
// nothing, and who makes or runs a routine. The number is councilRoutineRuns.
const councilRoutinesDescription = "The routines of a TeknoirBot: the questions its councils answer on a schedule or when a problem opens (a problem routine's schedule.text says which), each with its state, schedule, next and last run, owner, token use, whether it may make changes (mayChange, and mayChangeActive with the reason when it cannot act now) and what needs attention, and its last %d runs (a problem run's problems are the ones that started it); with a summary of the bot's routines (how many are active, the next run, today's routine tokens and the runs of the last hour). It changes nothing and sets nothing: it carries no prompt, mayChange can only be set by a person, and there is no tool that creates, changes or runs a routine. A person makes, changes or runs a routine with tnctl routine. " + mcpCouncilPeopleNote

// addCouncilRoutinesTool adds council_routines to s. It only reads: the list, and the last runs of
// each routine.
func addCouncilRoutinesTool(s *mcp.Server, e *cliEnv) {
	addTool(s, "council_routines", fmt.Sprintf(councilRoutinesDescription, councilRoutineRuns),
		func(ctx context.Context, _ *mcp.CallToolRequest, in mcpCouncilRoutinesInput) (*mcp.CallToolResult, any, error) {
			if err := mcpName(in.Bot, "bot"); err != nil {
				return nil, nil, err
			}
			fl, ns, err := mcpFleetIn(e, in.Namespace)
			if err != nil {
				return nil, nil, err
			}
			raw, err := councilRoutinesJSON(ctx, fl, in.Bot)
			if err != nil {
				return nil, nil, err
			}
			hint := fmt.Sprintf("The result was cut at whole items to fit %d KiB: tnctl routine list --bot %s -n %s lists every routine, and tnctl routine runs <name> --bot %s its runs.",
				mcpMaxResult>>10, in.Bot, ns, in.Bot)
			return mcpResultHint(raw, hint), nil, nil
		})
}

// councilRoutinesJSON is council_routines' answer: the bot's routines, each with its last runs, and
// the list's summary. It reads the list and then each routine's runs; it never reads a routine's
// detail, which would carry the prompt.
func councilRoutinesJSON(ctx context.Context, fl *api.Fleet, bot string) ([]byte, error) {
	list, _, err := fl.Routines(ctx, bot)
	if err != nil {
		return nil, councilRoutinesError(err)
	}
	out := mcpCouncilRoutinesResult{
		Routines: make([]mcpCouncilRoutine, 0, len(list.Routines)),
		Summary:  list.Summary,
	}
	for _, v := range list.Routines {
		page, _, err := fl.RoutineRuns(ctx, bot, v.Name, councilRoutineRuns, "")
		if err != nil {
			return nil, councilRoutinesError(err)
		}
		r := mcpCouncilRoutine{RoutineView: v, Runs: []api.RunView{}}
		if page != nil && page.Runs != nil {
			r.Runs = page.Runs
		}
		out.Routines = append(out.Routines, r)
	}
	return mcpMarshal(out)
}

// councilRoutinesError maps an error of a routine route to the tool's error. routines_off is the
// hub's closed switch, said plainly; the rest are the routine commands' own mappings.
func councilRoutinesError(err error) error {
	if ce, ok := api.CouncilErrorOf(err); ok && ce.Code == "routines_off" {
		return newErr(codeNotFound, "Routines are off on this hub.")
	}
	return routineError(err)
}
