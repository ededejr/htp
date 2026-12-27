package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/ededejr/htp/cmd"
	"github.com/ededejr/htp/lib"
)

const (
	MaxPlanBytes     = 256 << 10
	MaxRouteRequests = 3000
	jobLimit         = 15 * time.Minute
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
		if p.Count != 0 || p.Fresh || p.Compression || p.Protocol != "" || p.Timeout != 0 || p.Interval != 0 || p.Seed != 0 {
			return errors.New("place htp flags after --")
		}
		for _, arg := range p.Args {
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
	if len(p.Routes) == 0 || p.Count < 1 || p.Count > MaxRouteRequests || p.Count%len(p.Routes) != 0 {
		return fmt.Errorf("provide whole passes totaling 1 to %d requests per region", MaxRouteRequests)
	}
	if p.Timeout <= 0 || p.Timeout > jobLimit || p.Interval <= 0 || p.Interval > jobLimit ||
		time.Duration(p.Count-1)*p.Interval >= jobLimit {
		return errors.New("route starts and timeout must fit within 15 minutes per region")
	}
	var origin *url.URL
	for i, target := range p.Routes {
		u, err := url.Parse(target)
		if err != nil || !utf8.ValidString(target) || u.User != nil || strings.Contains(target, "#") ||
			(lib.RequestOptions{Protocol: p.Protocol}).ValidateTarget(target) != nil {
			return fmt.Errorf("invalid HTTP(S) URL or protocol for route %d", i+1)
		}
		if i == 0 {
			origin = u
		}
		if !lib.SameOrigin(origin, u) {
			return errors.New("all routes must use the same scheme and host")
		}
	}
	return nil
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

// Shuffle each pass independently. The controller can reproduce the exact
// order to verify each URL, even when a failed request has lost its query.
func (p Plan) orderedRoutes() []string {
	if len(p.Routes) == 0 {
		return nil
	}
	routes := slices.Repeat(p.Routes, p.Count/len(p.Routes))
	if p.Seed != 0 {
		rng := rand.New(rand.NewPCG(p.Seed, 0))
		for pass := range slices.Chunk(routes, len(p.Routes)) {
			rng.Shuffle(len(pass), func(i, j int) { pass[i], pass[j] = pass[j], pass[i] })
		}
	}
	return routes
}

// A partial route list is valid only at the same stop condition on both ends.
type routeGuard struct{ consecutive int }

func (g *routeGuard) stop(s lib.Sample) bool {
	if s.Status == 429 || s.Status == 403 {
		return true
	}
	if s.Error != "" || s.Status >= 500 {
		g.consecutive++
	} else {
		g.consecutive = 0
	}
	return g.consecutive >= 4
}

// CommandResult preserves binary output, diagnostics and the CLI failure code.
type CommandResult struct {
	ExitCode int    `json:"exitCode"`
	Stdout   []byte `json:"stdout"`
	Stderr   []byte `json:"stderr"`
}

type commandWriter struct {
	buf       *bytes.Buffer
	remaining *int
	cancel    context.CancelFunc
}

func (w commandWriter) CheckSample(s lib.Sample) error {
	return checkSampleSize(s, *w.remaining)
}

func (w commandWriter) Write(data []byte) (int, error) {
	if len(data) > *w.remaining {
		*w.remaining = -1
		w.cancel()
		return 0, ErrResultsTooLarge
	}
	*w.remaining -= len(data)
	return w.buf.Write(data)
}

func (p Plan) runCommand(ctx context.Context) ([]byte, error) {
	// []byte uses base64 on the wire. Reserve space for padding and the envelope.
	remaining := (MaxResultBytes - 64) / 4 * 3
	out, diag := bytes.NewBuffer([]byte{}), bytes.NewBuffer([]byte{})
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	failed, err := cmd.RunMeasurement(ctx, p.Args, commandWriter{out, &remaining, cancel}, commandWriter{diag, &remaining, cancel})
	if remaining < 0 || errors.Is(err, ErrResultsTooLarge) {
		return nil, ErrResultsTooLarge
	}
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, errors.New("htp command failed")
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
