package cmd

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/ededejr/htp/lib"
	"github.com/spf13/cobra"
)

const benchmarkDefaultDuration = 10 * time.Second

type loadCmdFlags struct {
	Connections int
	Duration    time.Duration
	JSON        bool
	Measure     string
	Requests    int
	Verbose     bool
}

type loadCmdDefaults struct {
	DefaultDuration time.Duration
	DefaultMeasure  lib.MeasureMode
	DefaultRequests int
}

func addLoadFlags(cmd *cobra.Command, flags *loadCmdFlags, defaults loadCmdDefaults) {
	cmd.Flags().IntVarP(&flags.Requests, "requests", "n", 0, "Request limit")
	cmd.Flags().DurationVarP(&flags.Duration, "duration", "d", 0, "Test duration, for example 500ms, 10s, or 1m")
	cmd.Flags().IntVarP(&flags.Connections, "connections", "c", lib.DefaultConnections(), "Concurrent in-flight requests")
	cmd.Flags().StringVar(&flags.Measure, "measure", string(defaults.DefaultMeasure), "Measure header latency or full body latency")
	cmd.Flags().BoolVar(&flags.JSON, "json", false, "Print machine-readable JSON")
	cmd.Flags().BoolVarP(&flags.Verbose, "verbose", "v", false, "Print each request result")
}

func buildLoadPlan(target string, flags loadCmdFlags, defaults loadCmdDefaults) (lib.LoadPlan, error) {
	requests := flags.Requests
	duration := flags.Duration

	if requests == 0 && duration == 0 {
		if defaults.DefaultDuration > 0 {
			duration = defaults.DefaultDuration
		} else {
			requests = defaults.DefaultRequests
		}
	}

	measure, err := lib.ParseMeasureMode(flags.Measure)
	if err != nil {
		return lib.LoadPlan{}, err
	}

	return lib.LoadPlan{
		Connections: flags.Connections,
		Duration:    duration,
		Measure:     measure,
		Requests:    requests,
		Target:      target,
		Verbose:     flags.Verbose,
	}, nil
}

func printJSON(value any) error {
	encoded, err := json.MarshalIndent(value, "", "  ")
	if err != nil {
		return err
	}

	fmt.Println(string(encoded))
	return nil
}

func runAndSummarize(plan lib.LoadPlan) (lib.LoadSnapshot, lib.LoadSummary, error) {
	snapshot, elapsed, err := lib.RunLoadTest(plan)
	if err != nil {
		return lib.LoadSnapshot{}, lib.LoadSummary{}, err
	}

	return snapshot, lib.SummarizeSnapshot(snapshot, elapsed), nil
}

func printSummary(summary lib.LoadSummary, asJSON bool) error {
	if asJSON {
		return printJSON(summary)
	}

	fmt.Println(lib.FormatSummary(summary))
	return nil
}
