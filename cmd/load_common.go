package cmd

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/ededejr/htp/lib"
	"github.com/spf13/cobra"
)

type loadCmdFlags struct {
	request                       requestOptions
	connections, requests, warmup int
	duration                      time.Duration
	rate                          float64
	measure                       string
	verbose                       bool
}

func addLoadFlags(cmd *cobra.Command, opts *loadCmdFlags, mode lib.MeasureMode) {
	addRequestFlags(cmd, &opts.request, false)
	f := cmd.Flags()
	f.IntVarP(&opts.requests, "requests", "n", 0, "Maximum measured requests (must be positive)")
	f.DurationVarP(&opts.duration, "duration", "d", 0, "Stop issuing measured requests after this positive duration")
	f.IntVarP(&opts.connections, "connections", "c", 0, "Concurrent in-flight requests (0 selects automatically)")
	f.StringVar(&opts.measure, "measure", string(mode), "Latency reported: headers (first byte) or body (complete)")
	f.IntVar(&opts.warmup, "warmup", 0, "Extra requests before measurement, excluded from results")
	f.Float64Var(&opts.rate, "rate", 0, "Maximum request starts per second across workers (0 disables pacing)")
	f.BoolVarP(&opts.verbose, "verbose", "v", false, "Print measured requests to stderr")
}

func (opts loadCmdFlags) plan(cmd *cobra.Command, target string) (lib.LoadPlan, error) {
	if err := validateLimits(cmd, "requests", opts.requests, opts.duration); err != nil {
		return lib.LoadPlan{}, err
	}
	cfg, err := buildRequestConfig(target, opts.request)
	if err != nil {
		return lib.LoadPlan{}, err
	}
	if cfg.Timeout <= 0 {
		return lib.LoadPlan{}, fmt.Errorf("timeout must be positive")
	}
	measure, err := lib.ParseMeasureMode(opts.measure)
	if err != nil {
		return lib.LoadPlan{}, err
	}
	plan := lib.LoadPlan{Target: target, Options: cfg.RequestOptions, Connections: opts.connections, Requests: opts.requests,
		Duration: opts.duration, Warmup: opts.warmup, Rate: opts.rate, Measure: measure}
	if plan.Duration == 0 && plan.Requests == 0 {
		if cmd.Name() == "loadtest" {
			plan.Requests = 1000
		} else {
			plan.Duration = 10 * time.Second
		}
	}
	if opts.verbose {
		count := 0
		plan.OnSample = func(s lib.Sample) {
			count++
			fmt.Fprintln(cmd.ErrOrStderr(), formatSample(count, s, false))
		}
	}
	return plan, nil
}

// Run settings exclude user-supplied headers, payloads and URLs.
type runSettings struct {
	Method       string          `json:"method"`
	Measure      lib.MeasureMode `json:"measure"`
	Protocol     string          `json:"protocol"`
	Compression  bool            `json:"compression"`
	Fresh        bool            `json:"fresh"`
	MaxIdleConns int             `json:"maxIdleConns,omitempty"`
	Tagged       bool            `json:"tagged"`
	Timeout      time.Duration   `json:"timeoutNs"`
	Requests     int             `json:"requestLimit"`
	Duration     time.Duration   `json:"durationLimitNs"`
	Warmup       int             `json:"warmup"`
	Rate         float64         `json:"rate"`
}

func settings(plan lib.LoadPlan) runSettings {
	return runSettings{
		Method: plan.Options.Method, Measure: plan.Measure, Protocol: plan.Options.Protocol,
		Compression: plan.Options.Compression, Fresh: plan.Options.Fresh, Tagged: plan.Options.TagParam != "",
		MaxIdleConns: plan.Options.MaxIdleConns,
		Timeout:      plan.Options.Timeout, Requests: plan.Requests, Duration: plan.Duration, Warmup: plan.Warmup, Rate: plan.Rate,
	}
}

func runLoad(cmd *cobra.Command, plan lib.LoadPlan, asJSON bool) error {
	snapshot, elapsed, err := lib.RunLoadTestContext(cmd.Context(), plan)
	if err != nil {
		return err
	}
	summary := lib.SummarizeSnapshot(snapshot, elapsed)
	out := cmd.OutOrStdout()
	if asJSON {
		err = json.NewEncoder(out).Encode(struct {
			lib.LoadSummary
			Settings runSettings `json:"settings"`
		}{summary, settings(plan)})
	} else {
		_, err = fmt.Fprintf(out, "%s · %s · %d warm-up requests\n%s\n", plan.Options.Method, plan.Measure, plan.Warmup, lib.FormatSummary(summary))
	}
	if err != nil {
		return err
	}
	if summary.Failures > 0 || summary.Successes == 0 {
		return errMeasurements
	}
	return nil
}
