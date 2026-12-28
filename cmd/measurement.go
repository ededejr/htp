package cmd

import (
	"cmp"
	"context"
	"errors"
	"io"
	"strings"
	"time"

	"github.com/ededejr/htp/lib"
	"github.com/spf13/cobra"
)

// Measurement describes the selected workload without targets, headers or
// payloads. Limits apply per side per round. A duration-only run has Count 0.
type Measurement struct {
	Operation   string        `json:"operation"`
	Method      string        `json:"method"`
	Count       int           `json:"count,omitempty"`
	Duration    time.Duration `json:"durationNs,omitempty"`
	Interval    time.Duration `json:"intervalNs,omitempty"`
	Timeout     time.Duration `json:"timeoutNs"`
	Rate        float64       `json:"rate,omitempty"`
	Connections int           `json:"connections,omitempty"`
	Warmup      int           `json:"warmup,omitempty"`
	Rounds      int           `json:"rounds,omitempty"`
	JSON        bool          `json:"json,omitempty"`
}

// PreviewMeasurement checks the arguments after htp and resolves defaults
// without selecting local proxies or sending requests.
func PreviewMeasurement(args []string) (Measurement, error) {
	var preview Measurement
	err := executeMeasurement(context.Background(), args, nil, nil, nil, &preview)
	return preview, err
}

// RunMeasurement accepts the arguments after htp. It reports failed=true
// for CLI exit 2, leaving the report on stdout. Setup, execution and
// cancellation errors return failed=false. Nil input is empty and nil writers discard output.
func RunMeasurement(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer) (failed bool, err error) {
	err = executeMeasurement(ctx, args, stdin, stdout, stderr, nil)
	if errors.Is(err, errMeasurements) {
		return true, nil
	}
	return false, err
}

func executeMeasurement(ctx context.Context, args []string, stdin io.Reader, stdout, stderr io.Writer, preview *Measurement) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	root := newRootCommand(preview)
	// A nil argument slice tells Cobra to read os.Args.
	root.SetArgs(append([]string{}, args...))
	root.SetIn(cmp.Or(stdin, io.Reader(strings.NewReader(""))))
	root.SetOut(cmp.Or(stdout, io.Discard))
	root.SetErr(cmp.Or(stderr, io.Discard))

	// Cobra treats help and its hidden completion commands as successful runs.
	invalid := errors.New("expected an htp measurement with a target")
	var help bool
	root.SetHelpFunc(func(*cobra.Command, []string) { help = true })
	root.PersistentPreRunE = func(cmd *cobra.Command, _ []string) error {
		if cmd.Hidden {
			return invalid
		}
		return nil
	}
	err := root.ExecuteContext(ctx)
	if help {
		return invalid
	}
	return err
}

func loadMeasurement(operation string, plan lib.LoadPlan, asJSON bool) Measurement {
	return Measurement{
		Operation: operation, Method: plan.Options.Method, Count: plan.Requests,
		Duration: plan.Duration, Timeout: plan.Options.Timeout, Rate: plan.Rate,
		Connections: plan.Connections, Warmup: plan.Warmup, JSON: asJSON,
	}
}
