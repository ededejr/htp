// Command fly runs single-use measurement workers in selected Fly regions.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"math"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/ededejr/htp/cmd"
	"github.com/ededejr/htp/examples/fly/internal/fly"
	"github.com/ededejr/htp/examples/fly/internal/probe"
	"github.com/spf13/cobra"
)

var errMeasurements = errors.New("one or more measurements failed")

func main() {
	// net/http can log unsolicited response bytes, including reflected
	// credentials, independently of the errors we return to the caller.
	log.SetOutput(io.Discard)
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	err := newCommand().ExecuteContext(ctx)
	stop()
	switch {
	case err == nil:
		return
	case errors.Is(err, context.Canceled):
		os.Exit(130)
	case errors.Is(err, errMeasurements):
		os.Exit(2)
	default:
		fmt.Fprintln(os.Stderr, "fly:", err)
		os.Exit(1)
	}
}

type globalReport struct {
	Operation  string         `json:"operation,omitempty"`
	RouteCount int            `json:"routeCount,omitempty"`
	Plan       probe.Plan     `json:"plan"`
	Regions    []string       `json:"regions"`
	Parallel   int            `json:"parallel"`
	DryRun     bool           `json:"dryRun"`
	Results    []probe.Result `json:"results,omitempty"`
}

func newCommand() *cobra.Command {
	var report globalReport
	var locations, app, image, urls string
	var passes int
	var rate float64
	var local, asJSON bool
	p := &report.Plan
	cmd := &cobra.Command{
		Use:           "fly [url | --urls file | -- htp-arguments...]",
		SilenceUsage:  true,
		SilenceErrors: true,
		Short:         "Run htp measurements from disposable Fly Machines or this computer",
		Example:       "  go run ./examples/fly https://edede.com --regions all --dry-run\n  go run ./examples/fly https://edede.com --local --json\n  go run ./examples/fly https://edede.com --regions iad,fra,nrt --app my-probes --image registry.fly.io/my-probes:worker-v1\n  go run ./examples/fly --dry-run -- bench https://example.org -n 10\n  go run ./examples/fly --local --urls urls.txt --passes 3 --rate 5",

		RunE: func(cmd *cobra.Command, args []string) error {
			f := cmd.Flags()
			changed := func(flags ...string) bool {
				for _, name := range flags {
					if f.Changed(name) {
						return true
					}
				}
				return false
			}
			switch dash := cmd.ArgsLenAtDash(); {
			case dash >= 0:
				if dash != 0 || len(args) == 0 || changed("count", "timeout", "interval", "protocol", "fresh", "compression", "urls", "passes", "rate", "seed") {
					return errors.New("use only controller flags before -- and an htp command after it")
				}
				*p = probe.Plan{Args: args}
			case f.Changed("urls"):
				if len(args) > 0 || changed("count", "interval") {
					return errors.New("use --urls with --passes and --rate instead of a target, --count or --interval")
				}
				if err := readRoutes(p, urls, passes, rate); err != nil {
					return err
				}
				report.RouteCount = len(p.Routes)
				report.Operation = "routes"
			default:
				if len(args) != 1 || changed("passes", "rate", "seed") {
					return errors.New("provide a URL, --urls file or -- followed by htp arguments")
				}
				p.Target = args[0]
			}
			if err := p.Validate(); err != nil {
				return err
			}
			if local {
				if cmd.Flags().Changed("regions") {
					return errors.New("use either --local or --regions")
				}
				report.Regions = []string{"local"}
				report.Parallel = 1
			} else {
				regions, err := probe.Regions(locations)
				if err != nil {
					return err
				}
				report.Regions = regions
				if report.Parallel < 1 || report.Parallel > 32 {
					return errors.New("parallel must be between 1 and 32")
				}
				if report.Parallel > len(regions) {
					report.Parallel = len(regions)
				}
			}
			out := cmd.OutOrStdout()
			if report.DryRun {
				return report.write(out, cmd.ErrOrStderr(), asJSON)
			}
			ctx := cmd.Context()
			if local {
				b, err := p.Measure(ctx, "local")
				if err != nil {
					return err
				}
				report.Results = []probe.Result{b.Result("local")}
			} else {
				if app == "" || image == "" {
					return errors.New("specify --app and --image for a dedicated Fly probe app, or use --dry-run or --local")
				}
				token := os.Getenv("FLY_API_TOKEN")
				if token == "" {
					token = os.Getenv("FLY_ACCESS_TOKEN")
				}
				if token == "" {
					return errors.New("set FLY_API_TOKEN to a deploy token scoped to the probe app")
				}
				client, err := fly.New(app, image, token)
				if err != nil {
					return err
				}
				report.Results, err = p.Run(ctx, client, report.Regions, report.Parallel)
				if err != nil && len(report.Results) == 0 {
					return err
				}
			}
			if err := report.write(out, cmd.ErrOrStderr(), asJSON); err != nil {
				return err
			}
			if ctx.Err() != nil {
				return ctx.Err()
			}
			for _, r := range report.Results {
				if r.Error != "" || r.Successful != p.Count || len(p.Args) > 0 && (r.Command == nil || r.Command.ExitCode != 0) {
					return errMeasurements
				}
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&urls, "urls", "", "File of same-origin GET URLs, one per line")
	f.IntVar(&passes, "passes", 1, "Complete passes over --urls per region")
	f.Float64Var(&rate, "rate", 5, "Maximum GET starts per second per region for --urls")
	f.Uint64Var(&p.Seed, "seed", 0, "Shuffle each --urls pass per region (zero preserves file order)")
	f.StringVar(&locations, "regions", "all", "Comma-separated Fly codes or all (sjc,iad,lhr,fra,sin,nrt)")
	f.StringVar(&app, "app", os.Getenv("HTP_FLY_APP"), "Dedicated probe app (HTP_FLY_APP)")
	f.StringVar(&image, "image", os.Getenv("HTP_FLY_IMAGE"), "Trusted /htp-worker image (HTP_FLY_IMAGE)")
	f.IntVar(&report.Parallel, "parallel", 3, "Maximum concurrent Machines")
	f.BoolVar(&local, "local", false, "Run one local probe without Fly")
	f.BoolVar(&report.DryRun, "dry-run", false, "Show the plan without network access")
	f.IntVarP(&p.Count, "count", "n", 5, "Sequential GETs per region")
	f.DurationVar(&p.Timeout, "timeout", 5*time.Second, "Per-request deadline including body")
	f.DurationVar(&p.Interval, "interval", 250*time.Millisecond, "Pause between GETs")
	f.StringVar(&p.Protocol, "protocol", "auto", "HTTP protocol: auto, http/1.1 or h2")
	f.BoolVar(&p.Fresh, "fresh", false, "Open a new connection per request")
	f.BoolVar(&p.Compression, "compression", false, "Enable transparent gzip compression")
	f.BoolVar(&asJSON, "json", false, "Include all individual timings as JSON")
	return cmd
}

func readRoutes(p *probe.Plan, path string, passes int, rate float64) error {
	if rate <= 0 || math.IsNaN(rate) || rate > 1e9 || rate < 1.0/900 {
		return errors.New("invalid route rate")
	}
	file, err := os.Open(path)
	if err != nil {
		return err
	}
	defer file.Close()
	data, err := io.ReadAll(io.LimitReader(file, probe.MaxPlanBytes+1))
	if err != nil {
		return err
	}
	if len(data) > probe.MaxPlanBytes {
		return errors.New("URL list exceeds 256 KiB")
	}
	for line := range strings.Lines(string(data)) {
		if target := strings.TrimSpace(line); target != "" {
			p.Routes = append(p.Routes, target)
		}
	}
	if len(p.Routes) == 0 || passes < 1 || passes > probe.MaxRouteRequests/len(p.Routes) {
		return fmt.Errorf("provide 1 to %d total route requests per region", probe.MaxRouteRequests)
	}
	p.Count = len(p.Routes) * passes
	p.Interval = time.Duration(math.Ceil(float64(time.Second) / rate))
	return nil
}

func (report globalReport) write(out, diag io.Writer, asJSON bool) error {
	p := report.Plan
	report.Plan.Args = nil
	report.Plan.Routes = nil
	if len(p.Args) > 0 {
		m, err := cmd.PreviewMeasurement(p.Args)
		if err != nil {
			return errors.New("invalid htp command")
		}
		if asJSON {
			return report.writeCommandJSON(out, m)
		}
		if report.DryRun {
			_, err := fmt.Fprintf(out, "Dry run · htp %s · %s per location · 15m limit\n%s\nLocations: %s (up to %d at once)\n", m.Operation, m.Method, commandLimits(m), strings.Join(report.Regions, ", "), report.Parallel)
			return err
		}
		for _, r := range report.Results {
			if r.Error != "" {
				if _, err := fmt.Fprintf(diag, "%s: %s\n", r.Requested, r.Error); err != nil {
					return err
				}
			}
			if r.Command == nil {
				continue
			}
			if len(report.Results) > 1 {
				if _, err := fmt.Fprintf(diag, "[%s] exit %d\n", r.Region, r.Command.ExitCode); err != nil {
					return err
				}
			}
			if _, err := diag.Write(r.Command.Stderr); err != nil {
				return err
			}
			if _, err := out.Write(r.Command.Stdout); err != nil {
				return err
			}
		}
		return nil
	}
	if asJSON {
		return json.NewEncoder(out).Encode(report)
	}
	if report.RouteCount > 0 {
		p.Target = fmt.Sprintf("%d routes × %d passes", report.RouteCount, p.Count/report.RouteCount)
		if report.DryRun {
			_, err := fmt.Fprintf(out, "Dry run · GET %s · %d requests each · %d total · starts at least %s apart\nLocations: %s (up to %d at once)\n", p.Target, p.Count, p.Count*len(report.Regions), p.Interval, strings.Join(report.Regions, ", "), report.Parallel)
			return err
		}
	}
	if report.DryRun {
		_, err := fmt.Fprintf(out, "Dry run · GET %s\nLocations: %s (up to %d at once)\n%d requests each · %d total · timeout %s · pause %s\nProtocol %s · fresh %t · compression %t\n",
			p.Target, strings.Join(report.Regions, ", "), report.Parallel, p.Count, p.Count*len(report.Regions), p.Timeout, p.Interval, p.Protocol, p.Fresh, p.Compression)
		return err
	}
	w := tabwriter.NewWriter(out, 0, 4, 3, ' ', 0)
	fmt.Fprintf(w, "GET %s · p50 for completed 2xx responses\n", p.Target)
	fmt.Fprintln(w, "REGION\tCONNECTION\tOK\tFIRST BYTE\tTOTAL\tERRORS")
	for _, r := range report.Results {
		failure := r.Error
		location := r.Requested
		for _, sample := range r.Samples {
			if sample.ViaProxy {
				location += " (via proxy)"
				break
			}
		}
		if r.HTTPErrors+r.TransportErrors > 0 {
			failure = strings.TrimSpace(fmt.Sprintf("%d HTTP, %d transport  %s", r.HTTPErrors, r.TransportErrors, failure))
		}
		if r.Successful == 0 {
			fmt.Fprintf(w, "%s\t-\t0\t-\t-\t%s\n", location, failure)
			continue
		}
		for _, group := range []struct {
			name  string
			stats *probe.Timings
		}{{"new", r.New}, {"reused", r.Reused}} {
			if s := group.stats; s != nil {
				fmt.Fprintf(w, "%s\t%s\t%d\t%.2f ms\t%.2f ms\t%s\n", location, group.name, s.Count, s.FirstByte.P50Ms, s.Total.P50Ms, failure)
				failure = ""
			}
		}
	}
	return w.Flush()
}

// A native htp command owns its own statistics. Emitting zero-valued GET
// counts beside its output would misrepresent errors and elapsed time.
func (report globalReport) writeCommandJSON(out io.Writer, m cmd.Measurement) error {
	type row struct {
		Requested string               `json:"requested"`
		Region    string               `json:"region"`
		Command   *probe.CommandResult `json:"command,omitempty"`
		Error     string               `json:"error,omitempty"`
	}
	results := make([]row, 0, len(report.Results))
	for _, r := range report.Results {
		results = append(results, row{r.Requested, r.Region, r.Command, r.Error})
	}
	return json.NewEncoder(out).Encode(struct {
		Operation string          `json:"operation"`
		Plan      cmd.Measurement `json:"plan"`
		Regions   []string        `json:"regions"`
		Parallel  int             `json:"parallel"`
		DryRun    bool            `json:"dryRun"`
		Results   []row           `json:"results,omitempty"`
	}{m.Operation, m, report.Regions, report.Parallel, report.DryRun, results})
}

func commandLimits(m cmd.Measurement) string {
	limits := []string{}
	if m.Rounds > 0 {
		limits = append(limits, fmt.Sprintf("2 sides × %d round(s), per side per round", m.Rounds))
	}
	if m.Count > 0 {
		limits = append(limits, fmt.Sprintf("count %d", m.Count))
	}
	if m.Duration > 0 {
		limits = append(limits, "duration "+m.Duration.String())
	}
	if m.Interval > 0 {
		limits = append(limits, "pause "+m.Interval.String())
	}
	if m.Warmup > 0 {
		limits = append(limits, fmt.Sprintf("warmup %d", m.Warmup))
	}
	if m.Operation != "request" {
		connections := "auto"
		if m.Connections > 0 {
			connections = fmt.Sprint(m.Connections)
		}
		rate := "unpaced"
		if m.Rate > 0 {
			rate = fmt.Sprintf("up to %g/s", m.Rate)
		}
		limits = append(limits, "connections "+connections, rate)
	}
	return strings.Join(append(limits, "timeout "+m.Timeout.String()), " · ")
}
