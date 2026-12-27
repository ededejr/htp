package cmd

import (
	"encoding/json"
	"fmt"
	"net/url"
	"time"

	"github.com/ededejr/htp/lib"
	"github.com/spf13/cobra"
)

type labeledResult struct {
	Label   string          `json:"label"`
	Summary lib.LoadSummary `json:"summary"`
}

type comparison struct {
	Settings runSettings         `json:"settings"`
	Left     labeledResult       `json:"left"`
	Right    labeledResult       `json:"right"`
	Delta    *lib.CompareSummary `json:"delta"`
	Rounds   int                 `json:"rounds"`
}

func newCompareCommand(preview *Measurement) *cobra.Command {
	var opts loadCmdFlags
	var rounds int
	cmd := &cobra.Command{
		Use: "compare [left-url] [right-url]", Short: "Compare targets under the same settings", Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if rounds < 1 {
				return fmt.Errorf("rounds must be positive")
			}
			var plans [2]lib.LoadPlan
			for i, target := range args {
				plan, err := opts.plan(cmd, target)
				if err != nil {
					return err
				}
				plans[i] = plan
			}
			if preview != nil {
				for _, plan := range plans {
					if err := plan.Validate(); err != nil {
						return err
					}
				}
				*preview = loadMeasurement(cmd.Name(), plans[0], opts.request.JSON)
				preview.Rounds = rounds
				return nil
			}
			// Check both templates and local proxy routes before either side
			// can send a write. Each actual run still owns its pool.
			for _, plan := range plans {
				client, err := lib.NewClient(plan.Target, plan.Options, 1)
				if err != nil {
					return err
				}
				client.Close()
			}
			// Alternate starting side and merge the distributions, never the percentiles.
			var snapshots [2]lib.LoadSnapshot
			var elapsed [2]time.Duration
			for r := 0; r < rounds; r++ {
				for _, i := range []int{r % 2, 1 - r%2} {
					snap, d, err := lib.RunLoadTestContext(cmd.Context(), plans[i])
					if err != nil {
						return err
					}
					if r == 0 {
						snapshots[i] = snap
					} else {
						snapshots[i] = lib.MergeSnapshots([]lib.LoadSnapshot{snapshots[i], snap})
						// These runs were sequential, so their concurrency does not add.
						snapshots[i].Connections = snap.Connections
					}
					elapsed[i] += d
				}
			}
			side := func(i int) labeledResult {
				u, _ := url.Parse(args[i]) // Both targets passed validation.
				u.User = nil
				u.RawQuery, u.ForceQuery = "", false
				u.Fragment, u.RawFragment = "", ""
				return labeledResult{Label: u.String(), Summary: lib.SummarizeSnapshot(snapshots[i], elapsed[i])}
			}
			result := comparison{Settings: settings(plans[0]), Left: side(0), Right: side(1), Rounds: rounds}
			l, r := result.Left.Summary, result.Right.Summary
			if l.Successes > 0 && r.Successes > 0 {
				delta := lib.CompareSummaries(l, r)
				result.Delta = &delta
			}
			out := cmd.OutOrStdout()
			var err error
			switch {
			case opts.request.JSON:
				err = json.NewEncoder(out).Encode(result)
			case result.Delta == nil:
				_, err = fmt.Fprintf(out, "%s\n%s\n%s\n%s\nNo comparison available. Both sides need successful requests.\n",
					result.Left.Label, lib.FormatSummary(l), result.Right.Label, lib.FormatSummary(r))
			default:
				_, err = fmt.Fprintln(out, lib.FormatCompare(result.Left.Label, l, result.Right.Label, r, *result.Delta))
			}
			if err != nil {
				return err
			}
			if result.Delta == nil || l.Failures > 0 || r.Failures > 0 {
				return errMeasurements
			}
			return nil
		},
	}
	addLoadFlags(cmd, &opts, lib.MeasureHeaders)
	cmd.Flags().IntVar(&rounds, "rounds", 1, "Pairs to run, alternating which target goes first")
	return cmd
}
