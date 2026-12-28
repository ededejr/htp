package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ededejr/htp/cmd"
	"github.com/ededejr/htp/lib"
)

const (
	MaxPlanBytes = 256 << 10
	jobLimit     = 15 * time.Minute
)

// Private plans travel over the authenticated tunnel instead of Machine metadata.
func (p Plan) Private() bool { return p.Args != nil || p.Routes != nil }

// Budget bounds execution separately from placement and result delivery.
func (p Plan) Budget() time.Duration {
	if p.Private() {
		return jobLimit
	}
	return time.Duration(p.Count)*p.Timeout + time.Duration(p.Count-1)*p.Interval
}

func (p Plan) validatePrivate() error {
	data, err := json.Marshal(p)
	if err != nil || len(data) > MaxPlanBytes {
		return errors.New("regional plan exceeds 256 KiB")
	}
	if p.Target != "" || (p.Args != nil && p.Routes != nil) {
		return errors.New("choose one regional operation")
	}
	if p.Args != nil {
		if p.Count != 0 || p.Fresh || p.Compression || p.Protocol != "" || p.Timeout != 0 || p.Interval != 0 || p.Seed != 0 || p.Rate != 0 {
			return errors.New("place htp flags after --")
		}
		for _, arg := range p.Args {
			// Linux limits a single argument to 32 pages, including the NUL.
			if len(arg) >= 128<<10 || strings.IndexByte(arg, 0) >= 0 {
				return errors.New("htp arguments must be shorter than 128 KiB and contain no NUL bytes")
			}
			if !utf8.ValidString(arg) {
				return errors.New("htp arguments must be valid UTF-8")
			}
		}
		m, err := cmd.PreviewMeasurement(p.Args)
		if err != nil {
			// Cobra errors can include complete argument values, including secrets.
			return errors.New("invalid htp command or options after --")
		}
		return checkSchedule(m)
	}
	if len(p.Routes) == 0 || p.Count < 1 || p.Count > lib.MaxRouteRequests || p.Count%len(p.Routes) != 0 {
		return fmt.Errorf("provide whole passes totaling 1 to %d requests per region", lib.MaxRouteRequests)
	}
	interval, err := lib.RouteInterval(p.Rate)
	if err != nil {
		return err
	}
	if p.Interval != 0 || p.Timeout <= 0 || p.Timeout > jobLimit || time.Duration(p.Count-1)*interval >= jobLimit {
		return errors.New("route starts and timeout must fit within 15 minutes per region")
	}
	return lib.ValidateRoutes(p.Routes, p.Protocol)
}

// Reject schedules that cannot fit even with instantaneous replies. Compare
// runs both sides sequentially. A load phase ends on its first limit.
func checkSchedule(m cmd.Measurement) error {
	budget := float64(jobLimit)
	if m.Rounds > 0 {
		budget /= 2 * float64(m.Rounds)
	}
	interval := float64(m.Interval)
	if m.Rate > 0 {
		interval = math.Ceil(float64(time.Second) / m.Rate)
	}
	required := float64(m.Duration)
	if m.Count > 0 {
		byCount := float64(m.Count-1) * interval
		if m.Duration == 0 || byCount < required {
			required = byCount
		}
	}
	if required+float64(m.Warmup)*interval >= budget {
		return errors.New("htp schedule must fit within 15 minutes per region, including warmup and comparison rounds")
	}
	return nil
}

func (p Plan) orderedRoutes() []string {
	return lib.OrderedRoutes(p.Routes, p.Count/len(p.Routes), p.Seed)
}

// CommandResult preserves binary output, diagnostics and the CLI failure code.
type CommandResult struct {
	ExitCode int    `json:"exitCode"`
	Stdout   []byte `json:"stdout"`
	Stderr   []byte `json:"stderr"`
}

// MeasureJSON uses the local CLI implementation so --local needs no installation.
func (p Plan) MeasureJSON(ctx context.Context) ([]byte, error) {
	return p.run(ctx, cmd.RunMeasurement)
}

// Exec runs the installed CLI once. The plan can supply arguments, never
// an executable, shell fragment or environment.
func (p Plan) Exec(ctx context.Context) ([]byte, error) {
	return p.run(ctx, func(ctx context.Context, args []string, in io.Reader, out, diag io.Writer) (bool, error) {
		child := exec.CommandContext(ctx, "htp", args...)
		child.Stdin = in
		child.Stdout = out
		child.Stderr = diag
		child.Env = []string{"HTP_MAX_OUTPUT_BYTES=" + strconv.Itoa(p.outputLimit())}
		err := child.Run()
		var exit *exec.ExitError
		if errors.As(err, &exit) {
			switch exit.ExitCode() {
			case 2:
				return true, nil
			case cmd.ExitOutputLimit:
				return false, ErrResultsTooLarge
			}
		}
		return false, err
	})
}

func (p Plan) outputLimit() int {
	if len(p.Args) > 0 {
		// Reserve room for the envelope, base64 padding and expansion.
		return (MaxResultBytes - 64) / 4 * 3
	}
	return MaxResultBytes
}

func (p Plan) arguments() ([]string, io.Reader) {
	if len(p.Args) > 0 {
		return p.Args, nil
	}
	flags := []string{"--timeout", p.Timeout.String(), "--protocol", p.Protocol,
		"--fresh=" + strconv.FormatBool(p.Fresh), "--compression=" + strconv.FormatBool(p.Compression), "--json"}
	if len(p.Routes) > 0 {
		args := []string{"routes", "-", "--passes", strconv.Itoa(p.Count / len(p.Routes)),
			"--rate", strconv.FormatFloat(p.Rate, 'g', -1, 64), "--seed", strconv.FormatUint(p.Seed, 10)}
		return append(args, flags...), strings.NewReader(strings.Join(p.Routes, "\n"))
	}
	args := []string{p.Target, "--count", strconv.Itoa(p.Count), "--interval", p.Interval.String()}
	return append(args, flags...), nil
}

func (p Plan) run(ctx context.Context, run func(context.Context, []string, io.Reader, io.Writer, io.Writer) (bool, error)) ([]byte, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if p.Private() {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, p.Budget())
		defer cancel()
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	limit := cmd.LimitOutput(p.outputLimit(), cancel)
	out, diag := bytes.NewBuffer([]byte{}), bytes.NewBuffer([]byte{})
	args, in := p.arguments()
	failed, err := run(ctx, args, in, limit.Writer(out), limit.Writer(diag))
	if limit.Exceeded() || errors.Is(err, ErrResultsTooLarge) {
		return nil, ErrResultsTooLarge
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if errors.Is(err, exec.ErrNotFound) {
		return nil, errors.New("htp is missing from PATH")
	}
	if err != nil {
		return nil, errors.New("htp command failed")
	}
	if len(p.Args) == 0 {
		return out.Bytes(), nil
	}
	result := CommandResult{Stdout: out.Bytes(), Stderr: diag.Bytes()}
	if failed {
		result.ExitCode = 2
	}
	return json.Marshal(result)
}

// Decode validates a complete result before the controller acknowledges it.
func (p Plan) Decode(data []byte, region string) (Batch, error) {
	if len(data) > MaxResultBytes {
		return Batch{}, ErrResultsTooLarge
	}
	if len(p.Args) > 0 {
		var result struct {
			ExitCode *int   `json:"exitCode"`
			Stdout   []byte `json:"stdout"`
			Stderr   []byte `json:"stderr"`
		}
		if json.Unmarshal(data, &result) != nil || result.ExitCode == nil || (*result.ExitCode != 0 && *result.ExitCode != 2) || len(result.Stdout) == 0 || result.Stderr == nil {
			return Batch{}, errors.New("invalid htp command result")
		}
		return Batch{Region: region, Command: &CommandResult{*result.ExitCode, result.Stdout, result.Stderr}}, nil
	}
	if len(p.Routes) == 0 {
		return DecodeBatch(data, region, p.Count)
	}
	b, err := decodeBatch(data, region, p.Count, jobLimit+30*time.Second, true)
	if err != nil {
		return Batch{}, err
	}
	for i, raw := range p.orderedRoutes()[:len(b.Samples)] {
		u, _ := url.Parse(raw)
		if b.Samples[i].Error != "" {
			u.RawQuery, u.ForceQuery = "", false
		}
		if b.Samples[i].URL != u.String() {
			return Batch{}, fmt.Errorf("unexpected URL for route sample %d", i+1)
		}
	}
	return b, nil
}
