package cmd

import (
	"github.com/ededejr/htp/lib"
	"github.com/spf13/cobra"
)

var benchFlags loadCmdFlags

func init() {
	addLoadFlags(benchCmd, &benchFlags, loadCmdDefaults{
		DefaultDuration: benchmarkDefaultDuration,
		DefaultMeasure:  lib.MeasureHeaders,
	})
	rootCmd.AddCommand(benchCmd)
}

var benchCmd = &cobra.Command{
	Use:   "bench [url]",
	Short: "Run an opinionated HTTP benchmark against an endpoint",
	Long:  "Run an opinionated HTTP benchmark against an endpoint.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		plan, err := buildLoadPlan(args[0], benchFlags, loadCmdDefaults{
			DefaultDuration: benchmarkDefaultDuration,
			DefaultMeasure:  lib.MeasureHeaders,
		})
		if err != nil {
			return err
		}

		_, summary, err := runAndSummarize(plan)
		if err != nil {
			return err
		}

		return printSummary(summary, benchFlags.JSON)
	},
}
