package cmd

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"time"

	"github.com/ededejr/htp/lib"
	"github.com/spf13/cobra"
)

func newRoutesCommand(preview *Measurement) *cobra.Command {
	var opts lib.RequestOptions
	var passes int
	var rate float64
	var seed uint64
	var asJSON bool
	cmd := &cobra.Command{
		Use:     "routes <file|->",
		Short:   "Time sequential GETs for a list of same-origin URLs",
		Long:    "Read one absolute URL per line (- reads stdin). GET each URL without following redirects.\nStop on HTTP 403 or 429, or four consecutive server or transport failures.",
		Example: "  htp routes urls.txt --passes 3 --rate 5 --seed 42 --json",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if preview != nil {
				return errors.New("a route list cannot be previewed from arguments alone")
			}
			if passes < 1 || passes > lib.MaxRouteRequests {
				return fmt.Errorf("passes must be between 1 and %d", lib.MaxRouteRequests)
			}
			if opts.Timeout <= 0 {
				return errors.New("timeout must be positive")
			}
			interval, err := lib.RouteInterval(rate)
			if err != nil {
				return err
			}
			in := cmd.InOrStdin()
			if args[0] != "-" {
				file, err := os.Open(args[0])
				if err != nil {
					return err
				}
				defer file.Close()
				in = file
			}
			urls, err := lib.ReadRoutes(in)
			if err != nil {
				return err
			}
			routes := lib.OrderedRoutes(urls, passes, seed)
			if len(routes) == 0 {
				return fmt.Errorf("provide 1 to %d total route requests", lib.MaxRouteRequests)
			}
			if err := lib.ValidateRoutes(urls, opts.Protocol); err != nil {
				return err
			}
			return runRoutes(cmd.Context(), cmd.OutOrStdout(), opts, routes, interval, asJSON)
		},
	}
	f := cmd.Flags()
	f.IntVar(&passes, "passes", 1, "Complete passes over the list")
	f.Float64Var(&rate, "rate", 5, "Maximum GET starts per second")
	f.Uint64Var(&seed, "seed", 0, "Shuffle each pass using this seed (zero preserves file order)")
	f.DurationVar(&opts.Timeout, "timeout", 5*time.Second, "Per-request deadline including body")
	f.StringVar(&opts.Protocol, "protocol", "auto", "HTTP protocol: auto, http/1.1 or h2")
	f.BoolVar(&opts.Fresh, "fresh", false, "Open a new connection per request")
	f.BoolVar(&opts.Compression, "compression", false, "Enable transparent gzip compression")
	f.BoolVar(&asJSON, "json", false, "Emit one JSON object per request")
	return cmd
}

func runRoutes(ctx context.Context, out io.Writer, opts lib.RequestOptions, routes []string, interval time.Duration, asJSON bool) error {
	client, err := lib.NewClient(routes[0], opts, 1)
	if err != nil {
		return err
	}
	defer client.Close()
	enc := json.NewEncoder(out)
	var guard lib.RouteGuard
	var next time.Time
	var failed bool
	for i, target := range routes {
		if wait := time.Until(next); wait > 0 {
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(wait):
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		sample, err := client.GetRoute(ctx, target)
		if err != nil {
			return err
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// Space starts on the monotonic clock, including time spent on this GET.
		next = time.Now().Add(interval - sample.Total)
		if asJSON {
			err = encodeSample(out, enc, sample)
		} else {
			_, err = fmt.Fprintln(out, formatSample(i+1, sample, true))
		}
		if err != nil {
			return err
		}
		failed = failed || !sample.OK()
		if guard.Stop(sample) {
			break
		}
	}
	if failed {
		return errMeasurements
	}
	return nil
}
