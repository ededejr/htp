package cmd

import (
	"fmt"

	"github.com/ededejr/htp/lib"
	"github.com/spf13/cobra"
)

type compareJSONOutput struct {
	Delta compareResult `json:"delta"`
	Left  labeledResult `json:"left"`
	Right labeledResult `json:"right"`
}

type compareResult = lib.CompareSummary

type labeledResult struct {
	Label   string          `json:"label"`
	Summary lib.LoadSummary `json:"summary"`
}

var compareFlags loadCmdFlags

func init() {
	addLoadFlags(compareCmd, &compareFlags, loadCmdDefaults{
		DefaultDuration: benchmarkDefaultDuration,
		DefaultMeasure:  lib.MeasureHeaders,
	})
	rootCmd.AddCommand(compareCmd)
}

var compareCmd = &cobra.Command{
	Use:   "compare [left-url] [right-url]",
	Short: "Benchmark two endpoints with the same settings and show the delta",
	Long:  "Benchmark two endpoints with the same settings and show the delta.",
	Args:  cobra.ExactArgs(2),
	RunE: func(cmd *cobra.Command, args []string) error {
		leftPlan, err := buildLoadPlan(args[0], compareFlags, loadCmdDefaults{
			DefaultDuration: benchmarkDefaultDuration,
			DefaultMeasure:  lib.MeasureHeaders,
		})
		if err != nil {
			return err
		}

		rightPlan, err := buildLoadPlan(args[1], compareFlags, loadCmdDefaults{
			DefaultDuration: benchmarkDefaultDuration,
			DefaultMeasure:  lib.MeasureHeaders,
		})
		if err != nil {
			return err
		}

		_, leftSummary, err := runAndSummarize(leftPlan)
		if err != nil {
			return err
		}

		_, rightSummary, err := runAndSummarize(rightPlan)
		if err != nil {
			return err
		}

		delta := lib.CompareSummaries(leftSummary, rightSummary)
		if compareFlags.JSON {
			return printJSON(compareJSONOutput{
				Delta: delta,
				Left: labeledResult{
					Label:   args[0],
					Summary: leftSummary,
				},
				Right: labeledResult{
					Label:   args[1],
					Summary: rightSummary,
				},
			})
		}

		fmt.Println(lib.FormatCompare(args[0], leftSummary, args[1], rightSummary, delta))
		return nil
	},
}
