package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"math"
	"os/exec"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ededejr/htp/cmd"
)

const (
	MaxPlanBytes = 256 << 10
	jobLimit     = 15 * time.Minute
)

// Private plans travel over the authenticated tunnel instead of Machine metadata.
func (p Plan) Private() bool { return p.Args != nil }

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
	if p.Target != "" {
		return errors.New("choose one regional operation")
	}
	if p.Count != 0 || p.Fresh || p.Compression || p.Protocol != "" || p.Timeout != 0 || p.Interval != 0 {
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
	return p.run(ctx, func(ctx context.Context, args []string, out, diag io.Writer) (bool, error) {
		child := exec.CommandContext(ctx, "htp", args...)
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

func (p Plan) arguments() []string {
	if len(p.Args) > 0 {
		return p.Args
	}
	return []string{p.Target, "--count", strconv.Itoa(p.Count), "--interval", p.Interval.String(),
		"--timeout", p.Timeout.String(), "--protocol", p.Protocol, "--fresh=" + strconv.FormatBool(p.Fresh),
		"--compression=" + strconv.FormatBool(p.Compression), "--json"}
}

func (p Plan) run(ctx context.Context, run func(context.Context, []string, io.Writer, io.Writer) (bool, error)) ([]byte, error) {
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
	failed, err := run(ctx, p.arguments(), limit.Writer(out), limit.Writer(diag))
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
	return DecodeBatch(data, region, p.Count)
}
