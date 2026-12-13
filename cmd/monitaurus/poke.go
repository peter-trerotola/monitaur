package main

import (
	"encoding/json"
	"fmt"

	"github.com/spf13/cobra"

	"github.com/peter-trerotola/monitaurus/internal/control"
	"github.com/peter-trerotola/monitaurus/internal/event/state"
)

// pokeFlags is the flag surface of `monitaurus poke`.
type pokeFlags struct {
	check     bool
	stop      bool
	reset     bool
	yes       bool
	inject    string
	condition string
}

func newPokeCmd() *cobra.Command {
	pf := &pokeFlags{}
	cmd := &cobra.Command{
		Use:   "poke <run-id> [flags]",
		Short: "Control a running wait from another terminal",
		Long: "poke speaks to a live wait over its local control socket: trigger a poll now\n" +
			"(--check), stop it gracefully with state kept (--stop, the run exits 75),\n" +
			"reset its delivery cursor (--reset, which demands --yes because it is\n" +
			"destructive), or inject a synthetic payload to test the downstream filter\n" +
			"(--inject). Exactly one action per invocation.\n\n" +
			"Only a run started with --run-id or --resumable listens; the socket lives in\n" +
			"the state directory, private to your user. The socket is the only control\n" +
			"path: nothing a payload says can ever poke a run.",
		Args:          cobra.ExactArgs(1),
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, args []string) error {
			return runPoke(cmd, pf, args[0])
		},
	}
	cmd.Flags().BoolVar(&pf.check, "check", false, "trigger an immediate poll, skipping the rest of the interval")
	cmd.Flags().BoolVar(&pf.stop, "stop", false, "stop the run gracefully; state is kept and the run exits 75 (resumable)")
	cmd.Flags().BoolVar(&pf.reset, "reset", false, "reset the run's delivery cursor so the next poll re-baselines (requires --yes)")
	cmd.Flags().BoolVar(&pf.yes, "yes", false, "confirm a destructive action such as --reset")
	cmd.Flags().StringVar(&pf.inject, "inject", "", "inject this JSON as a synthetic event, marked synthetic:true on the wire")
	cmd.Flags().StringVar(&pf.condition, "condition", "", "the condition an --inject targets (default: the run's first)")
	return cmd
}

func runPoke(cmd *cobra.Command, pf *pokeFlags, runID string) error {
	req := control.Request{Condition: pf.condition}
	actions := 0
	if pf.check {
		req.Op, actions = control.OpCheck, actions+1
	}
	if pf.stop {
		req.Op, actions = control.OpStop, actions+1
	}
	if pf.reset {
		req.Op, actions = control.OpReset, actions+1
	}
	if pf.inject != "" {
		req.Op, actions = control.OpInject, actions+1
		if !json.Valid([]byte(pf.inject)) {
			return usagef("--inject wants a JSON document, and %q is not one", pf.inject)
		}
		req.Payload = json.RawMessage(pf.inject)
	}
	if actions != 1 {
		return usagef("poke takes exactly one of --check, --stop, --reset or --inject")
	}
	if pf.reset && !pf.yes {
		return usagef("--reset discards the run's delivery cursor and cannot be undone; add --yes to confirm")
	}
	if pf.condition != "" && req.Op != control.OpInject {
		return usagef("--condition only directs an --inject")
	}

	dir, err := state.DefaultDir()
	if err != nil {
		return err
	}
	resp, err := control.Poke(dir, runID, req)
	if err != nil {
		return &exitError{code: exitRuntime, err: err}
	}
	fields := map[string]any{
		"run_id":  runID,
		"op":      string(req.Op),
		"ok":      resp.OK,
		"message": resp.Message,
	}
	if len(resp.Data) > 0 {
		fields["data"] = resp.Data
	}
	perr := printResult(func(line string) { cmd.Println(line) }, "poke", fields)
	if perr != nil {
		return perr
	}
	if !resp.OK {
		return &exitError{code: exitRuntime, err: fmt.Errorf("poke %s: %s", req.Op, resp.Message)}
	}
	return nil
}
