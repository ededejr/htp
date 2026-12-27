package cmd

import (
	"github.com/ededejr/htp/lib"
	"github.com/spf13/cobra"
)

func newBenchCommand() *cobra.Command {
	return newBenchmark("bench", "Measure first-byte latency for 10s by default", lib.MeasureHeaders)
}

func newBenchmark(name, description string, mode lib.MeasureMode) *cobra.Command {
	var opts loadCmdFlags
	cmd := &cobra.Command{
		Use: name + " [url]", Short: description, Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			plan, err := opts.plan(cmd, args[0])
			if err != nil {
				return err
			}
			return runLoad(cmd, plan, opts.request.JSON)
		},
	}
	addLoadFlags(cmd, &opts, mode)
	return cmd
}
