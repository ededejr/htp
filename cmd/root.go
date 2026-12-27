package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/signal"
	"strconv"
	"syscall"

	"github.com/spf13/cobra"
)

var errMeasurements = errors.New("one or more measurements failed")

func newRootCommand(preview *Measurement) *cobra.Command {
	var opts requestOptions
	root := &cobra.Command{
		Use:           "htp [url]",
		Short:         "Inspect HTTP requests and measure web performance",
		Example:       "  htp https://edede.com --trace\n  htp https://edede.com --count 5 --interval 1s --json",
		Args:          cobra.MaximumNArgs(1),
		SilenceErrors: true,
		SilenceUsage:  true,
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 0 {
				return cmd.Help()
			}
			if err := validateLimits(cmd, "count", opts.Count, opts.Duration); err != nil {
				return err
			}
			cfg, err := buildRequestConfig(args[0], opts)
			if err != nil {
				return err
			}
			if cfg.Timeout <= 0 {
				return fmt.Errorf("timeout must be positive")
			}
			if preview != nil {
				if err := cfg.ValidateTarget(cfg.Target); err != nil {
					return err
				}
				*preview = Measurement{
					Operation: "request", Method: cfg.Method, Count: cfg.Count, Duration: cfg.Duration,
					Interval: cfg.Interval, Timeout: cfg.Timeout, JSON: cfg.JSON,
				}
				if cfg.Count == 0 && cfg.Duration == 0 {
					preview.Count = 1
				}
				return nil
			}
			return runRequestConfig(cmd.Context(), cmd.OutOrStdout(), cfg)
		},
	}
	root.CompletionOptions.DisableDefaultCmd = true
	root.SetHelpCommand(&cobra.Command{Use: "__help", Hidden: true})
	addRequestFlags(root, &opts, true)
	flags := root.Flags()
	flags.BoolVar(&opts.Trace, "trace", false, "Show connection, first-byte and total timings")
	flags.DurationVar(&opts.Interval, "interval", 0, "Pause between requests")
	flags.DurationVar(&opts.Duration, "duration", 0, "Issue sequential requests for a positive duration")
	flags.IntVarP(&opts.Count, "count", "n", 0, "Positive number of sequential requests")
	root.AddCommand(newBenchCommand(preview), newLoadCommand(preview), newCompareCommand(preview), newRoutesCommand(preview))
	return root
}

// Execute runs htp. Exit 2 preserves usable reports containing failed requests.
func Execute() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	root := newRootCommand(nil)
	var limit *OutputLimit
	if raw, ok := os.LookupEnv("HTP_MAX_OUTPUT_BYTES"); ok {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 {
			fmt.Fprintln(os.Stderr, "htp: HTP_MAX_OUTPUT_BYTES must be positive")
			stop()
			os.Exit(1)
		}
		limit = LimitOutput(n, stop)
		root.SetOut(limit.Writer(os.Stdout))
		root.SetErr(limit.Writer(os.Stderr))
	}
	// A pipe may never deliver EOF, even after its context is canceled.
	// Only the executable can terminate a blocked stdin read this way.
	done := make(chan error, 1)
	go func() { done <- root.ExecuteContext(ctx) }()
	var err error
	select {
	case err = <-done:
	case <-ctx.Done():
		err = ctx.Err()
	}
	stop()
	switch {
	case limit != nil && limit.Exceeded():
		os.Exit(ExitOutputLimit)
	case err == nil:
		return
	case errors.Is(err, errMeasurements):
		os.Exit(2)
	case errors.Is(err, context.Canceled):
		os.Exit(130)
	default:
		fmt.Fprintln(root.ErrOrStderr(), "htp:", err)
		if limit != nil && limit.Exceeded() {
			os.Exit(ExitOutputLimit)
		}
		os.Exit(1)
	}
}
