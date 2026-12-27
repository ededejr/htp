package cmd

import (
	"github.com/ededejr/htp/lib"
	"github.com/spf13/cobra"
)

func newBenchCommand(preview *Measurement) *cobra.Command {
	return newBenchmark("bench", "Measure first-byte latency for 10s by default", lib.MeasureHeaders, preview)
}

func newBenchmark(name, description string, mode lib.MeasureMode, preview *Measurement) *cobra.Command {
	var opts loadCmdFlags
	cmd := &cobra.Command{
		Use: name + " [url]", Short: description, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := opts.plan(cmd, args[0])
			if err != nil {
				return err
			}
			if preview != nil {
				if err := plan.Validate(); err != nil {
					return err
				}
				*preview = loadMeasurement(cmd.Name(), plan, opts.request.JSON)
				return nil
			}
			return runLoad(cmd, plan, opts.request.JSON)
		},
	}
	addLoadFlags(cmd, &opts, mode)
	return cmd
}
