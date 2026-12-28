package cmd

import (
	"github.com/ededejr/htp/lib"
	"github.com/spf13/cobra"
)

func newLoadCommand(preview *Measurement) *cobra.Command {
	return newBenchmark("loadtest", "Measure full-body latency for 1,000 requests by default", lib.MeasureBody, preview)
}
