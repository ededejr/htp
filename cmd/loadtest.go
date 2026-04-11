package cmd

import (
	"github.com/ededejr/htp/lib"
	"github.com/spf13/cobra"
)

var loadtestFlags loadCmdFlags

func init() {
	addLoadFlags(loadtestCmd, &loadtestFlags, loadCmdDefaults{
		DefaultMeasure:  lib.MeasureBody,
		DefaultRequests: 1000,
	})
	rootCmd.AddCommand(loadtestCmd)
}

var loadtestCmd = &cobra.Command{
	Use:   "loadtest [url]",
	Short: "Run an HTTP load test against an endpoint",
	Long:  "Run an HTTP load test against an endpoint.",
	Args:  cobra.ExactArgs(1),
	RunE: func(cmd *cobra.Command, args []string) error {
		plan, err := buildLoadPlan(args[0], loadtestFlags, loadCmdDefaults{
			DefaultMeasure:  lib.MeasureBody,
			DefaultRequests: 1000,
		})
		if err != nil {
			return err
		}

		_, summary, err := runAndSummarize(plan)
		if err != nil {
			return err
		}

		return printSummary(summary, loadtestFlags.JSON)
	},
}
