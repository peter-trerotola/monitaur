package main

import (
	"fmt"
	"strings"
	"text/tabwriter"
	"time"

	"github.com/spf13/cobra"

	"github.com/peter-trerotola/monitaurus/internal/control"
	"github.com/peter-trerotola/monitaurus/internal/event/state"
)

// psRow is everything `ps` knows about one supervised run.
type psRow struct {
	runID   string
	source  string
	target  string
	live    bool
	state   string
	started time.Time
	last    string // last event timestamp, RFC3339Nano, "" when none
	matches any
}

func newPSCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "ps",
		Short: "List supervised waits: live ones and resumable ones",
		Long: "ps reads the state directory and asks each recorded run over its control\n" +
			"socket whether it is alive. A run that answers is live; one that does not but\n" +
			"left state behind is resumable with `monitaurus resume <run-id>`.\n\n" +
			"Only runs started with --run-id or --resumable are supervised; an anonymous\n" +
			"wait keeps nothing and is not listed.",
		Args:          cobra.NoArgs,
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return runPS(cmd, asJSON)
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "emit one NDJSON object per run instead of the table")
	return cmd
}

func runPS(cmd *cobra.Command, asJSON bool) error {
	dir, err := state.DefaultDir()
	if err != nil {
		return err
	}
	ids, err := control.List(dir)
	if err != nil {
		return err
	}

	var rows []psRow
	for _, id := range ids {
		rf, err := control.ReadRunFile(dir, id)
		if err != nil {
			// A record that fails the ownership or schema checks is
			// reported, not acted on: listing must not hide it, and
			// must not trust it either.
			_, _ = fmt.Fprintf(cmd.ErrOrStderr(), "monitaurus: skipping %s: %v\n", id, err)
			continue
		}
		row := psRow{runID: id, source: rf.Source, target: rf.Target, started: rf.StartedAt}
		if resp, ok := control.Alive(dir, id); ok {
			row.live = true
			row.state = str(resp.Data["state"], "waiting")
			row.last = str(resp.Data["last_event"], "")
			row.matches = resp.Data["matches"]
		} else {
			// Not answering, but its invocation is on record: it can
			// be re-armed with `monitaurus resume`.
			row.state = "resumable"
		}
		rows = append(rows, row)
	}

	if asJSON {
		for _, r := range rows {
			fields := map[string]any{
				"run_id": r.runID,
				"live":   r.live,
				"state":  r.state,
			}
			if r.source != "" {
				fields["source"] = r.source
			}
			if r.target != "" {
				fields["target"] = r.target
			}
			if !r.started.IsZero() {
				fields["started_at"] = r.started.UTC().Format(time.RFC3339Nano)
			}
			if r.last != "" {
				fields["last_event"] = r.last
			}
			if r.matches != nil {
				fields["matches"] = r.matches
			}
			if err := printResult(func(line string) { cmd.Println(line) }, "run", fields); err != nil {
				return err
			}
		}
		return nil
	}

	w := tabwriter.NewWriter(cmd.OutOrStdout(), 2, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "RUN ID\tSOURCE\tSTATE\tUPTIME\tLAST EVENT\tTARGET")
	for _, r := range rows {
		uptime := "-"
		if r.live && !r.started.IsZero() {
			uptime = time.Since(r.started).Truncate(time.Second).String()
		}
		last := "-"
		if r.last != "" {
			if ts, err := time.Parse(time.RFC3339Nano, r.last); err == nil {
				last = time.Since(ts).Truncate(time.Second).String() + " ago"
			} else {
				last = r.last
			}
		}
		_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\n",
			r.runID, orDash(r.source), r.state, uptime, last, orDash(r.target))
	}
	return w.Flush()
}

func orDash(s string) string {
	if strings.TrimSpace(s) == "" {
		return "-"
	}
	return s
}

func str(v any, fallback string) string {
	if s, ok := v.(string); ok && s != "" {
		return s
	}
	return fallback
}
