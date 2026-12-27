// Package probe runs bounded HTTP measurements at each requested location.
package probe

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/ededejr/htp/lib"
)

// Plan describes a single URL, a route list or an htp command for local and Fly runs.
type Plan struct {
	Args        []string      `json:"args,omitempty"`
	Routes      []string      `json:"routes,omitempty"`
	Seed        uint64        `json:"seed,omitempty"`
	Target      string        `json:"target"`
	Count       int           `json:"count"`
	Interval    time.Duration `json:"intervalNs"`
	Timeout     time.Duration `json:"timeoutNs"`
	Fresh       bool          `json:"fresh"`
	Protocol    string        `json:"protocol"`
	Compression bool          `json:"compression"`
}

// Batch is the response from one probe. Machine startup and teardown are excluded.
type Batch struct {
	Command *CommandResult `json:"command,omitempty"`
	Region  string         `json:"region"`
	Elapsed time.Duration  `json:"elapsedNs"`
	Samples []lib.Sample   `json:"samples"`
}

// DecodeBatch reads one htp --json record per request. The runner has
// already verified placement, so only it supplies the region.
func DecodeBatch(data []byte, region string, count int) (Batch, error) {
	return decodeBatch(data, region, count, 180*time.Second, false)
}

func decodeBatch(data []byte, region string, count int, limit time.Duration, routes bool) (Batch, error) {
	if count < 1 {
		return Batch{}, errors.New("expected at least one probe sample")
	}
	samples := make([]lib.Sample, 0, count)
	var guard routeGuard
	var stopped bool
	for line := range bytes.Lines(data) {
		if stopped || len(samples) == count {
			return Batch{}, errors.New("too many probe samples")
		}
		// These fields can legitimately be zero, but omitting one could
		// silently change the reported connection type or error counts.
		var record struct {
			lib.Sample
			Status *int   `json:"status"`
			Bytes  *int64 `json:"bytes"`
			Reused *bool  `json:"reused"`
		}
		if err := json.Unmarshal(line, &record); err != nil {
			return Batch{}, fmt.Errorf("invalid JSON on probe line %d", len(samples)+1)
		}
		if record.Status == nil || record.Bytes == nil || record.Reused == nil {
			return Batch{}, fmt.Errorf("incomplete probe sample %d", len(samples)+1)
		}
		s := record.Sample
		s.Status, s.Bytes, s.Reused = *record.Status, *record.Bytes, *record.Reused
		if s.StartedAt.IsZero() || s.URL == "" || s.Bytes < 0 || s.Total <= 0 ||
			(s.Status != 0 && (s.Status < 100 || s.Status > 999)) ||
			(s.Error == "" && (s.FirstByte == 0 || s.Status == 0 || s.Protocol == "")) {
			return Batch{}, fmt.Errorf("invalid probe sample %d", len(samples)+1)
		}
		for _, phase := range []time.Duration{s.FirstByte, s.DNS, s.Connect, s.TLS} {
			if phase < 0 || phase > s.Total {
				return Batch{}, fmt.Errorf("invalid timing for probe sample %d", len(samples)+1)
			}
		}
		samples = append(samples, s)
		stopped = routes && guard.stop(s)
	}
	if !stopped && len(samples) != count {
		return Batch{}, fmt.Errorf("received %d of %d probe samples", len(samples), count)
	}

	var end time.Time
	for _, s := range samples {
		if s.StartedAt.Before(end) {
			return Batch{}, errors.New("overlapping or out-of-order probe samples")
		}
		end = s.StartedAt.Add(s.Total)
	}
	elapsed := end.Sub(samples[0].StartedAt)
	if elapsed <= 0 || elapsed > limit {
		return Batch{}, errors.New("invalid probe elapsed time")
	}
	return Batch{Region: region, Samples: samples, Elapsed: elapsed}, nil
}

// Result preserves placement and provider failures separately from HTTP failures.
type Result struct {
	Requested string `json:"requested"`
	Batch
	Error           string   `json:"error,omitempty"`
	Successful      int      `json:"successful"`
	HTTPErrors      int      `json:"httpErrors"`
	TransportErrors int      `json:"transportErrors"`
	New             *Timings `json:"new"`
	Reused          *Timings `json:"reused"`
}

// Timings describes only completed 2xx responses for one connection type.
type Timings struct {
	Count     int                `json:"count"`
	FirstByte lib.LatencySummary `json:"firstByte"`
	Total     lib.LatencySummary `json:"total"`
}

var regionCode = regexp.MustCompile("^[a-z]{3}$")

// Regions expands the six regions listed for new Fly apps. Specific codes can
// be passed for other regions available to the caller.
func Regions(value string) ([]string, error) {
	if value == "all" {
		value = "sjc,iad,lhr,fra,sin,nrt"
	}
	locations := strings.Split(value, ",")
	if len(locations) > 32 {
		return nil, errors.New("at most 32 regions per run")
	}
	seen := map[string]bool{}
	for i, v := range locations {
		name := strings.TrimSpace(v)
		if !regionCode.MatchString(name) || name == "any" || name == "all" || seen[name] {
			return nil, fmt.Errorf("expected distinct three-letter region codes, got %q", name)
		}
		locations[i] = name
		seen[name] = true
	}
	return locations, nil
}

// Validate rejects malformed work before it can allocate a Machine.
func (p Plan) Validate() error {
	if p.Private() {
		return p.validatePrivate()
	}
	u, err := url.Parse(p.Target)
	if err != nil || u.User != nil || u.Fragment != "" {
		return errors.New("use an HTTP(S) URL without credentials or fragments")
	}
	if p.Protocol != "auto" && p.Protocol != "http/1.1" && !(p.Protocol == "h2" && u.Scheme == "https") {
		return errors.New("protocol must be auto, http/1.1, or h2 for HTTPS")
	}
	if p.Count < 1 || p.Count > 100 {
		return errors.New("count must be between 1 and 100")
	}
	const budget = 150 * time.Second
	if p.Interval < 0 || p.Interval > budget || p.Timeout <= 0 || p.Timeout > budget ||
		time.Duration(p.Count)*p.Timeout+time.Duration(p.Count-1)*p.Interval > budget {
		return errors.New("use a positive timeout and nonnegative interval fitting 150s per region including all timeouts and pauses")
	}
	return (lib.RequestOptions{}).ValidateTarget(p.Target)
}

// Measure applies the same validation locally as for a remote batch.
func (p Plan) Measure(ctx context.Context, region string) (Batch, error) {
	data, err := p.MeasureJSON(ctx)
	if err != nil {
		return Batch{}, err
	}
	return p.Decode(data, region)
}

// MeasureJSON runs one plan. Encode each sample immediately so a
// target cannot fill the worker's memory with large headers across attempts.
func (p Plan) MeasureJSON(ctx context.Context) ([]byte, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	if p.Private() {
		ctxWithLimit, cancel := context.WithTimeout(ctx, p.Budget())
		defer cancel()
		ctx = ctxWithLimit
		if len(p.Args) > 0 {
			return p.runCommand(ctx)
		}
	}
	routes := p.orderedRoutes()
	first := p.Target
	if len(routes) > 0 {
		first = routes[0]
	}
	client, err := lib.NewClient(first, lib.RequestOptions{
		Protocol: p.Protocol, Timeout: p.Timeout, Fresh: p.Fresh, Compression: p.Compression,
	}, 1)
	if err != nil {
		return nil, err
	}
	defer client.Close()
	var data bytes.Buffer
	enc := json.NewEncoder(&data)
	var guard routeGuard
	var next time.Time
	for i := 0; i < p.Count; i++ {
		pause := p.Interval
		if len(routes) > 0 {
			pause = time.Until(next)
		}
		if i > 0 && pause > 0 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-time.After(pause):
			}
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		var sample lib.Sample
		if len(routes) > 0 {
			sample, err = client.GetRoute(ctx, routes[i])
			next = time.Now().Add(p.Interval - sample.Total)
			if err != nil {
				return nil, err
			}
		} else {
			sample = client.Do(ctx, i+1, nil)
		}
		sample.Headers = nil
		if err := checkSampleSize(sample, MaxResultBytes-data.Len()); err != nil {
			return nil, err
		}
		if err := enc.Encode(sample); err != nil {
			return nil, err
		}
		if data.Len() > MaxResultBytes {
			return nil, ErrResultsTooLarge
		}
		if len(routes) > 0 && guard.stop(sample) {
			break
		}
	}
	return data.Bytes(), ctx.Err()
}

// Runner verifies placement and validates the batch before acknowledging it.
// A cleanup failure can return both a complete batch and an error.
type Runner interface {
	Run(ctx context.Context, region string, plan Plan) (Batch, error)
}

// Run executes a bounded number of Machines in parallel and reports results in input order.
func (p Plan) Run(ctx context.Context, runner Runner, regions []string, parallel int) ([]Result, error) {
	if err := p.Validate(); err != nil {
		return nil, err
	}
	codes, err := Regions(strings.Join(regions, ","))
	if err != nil {
		return nil, err
	}
	regions = codes
	if parallel < 1 || parallel > 32 {
		return nil, errors.New("parallel must be between 1 and 32")
	}
	results := make([]Result, len(regions))
	jobs := make(chan int, len(regions))
	for i := range regions {
		jobs <- i
	}
	close(jobs)
	var wg sync.WaitGroup
	for n := 0; n < parallel && n < len(regions); n++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := range jobs {
				region := regions[i]
				if ctx.Err() != nil {
					results[i] = Result{Requested: region, Error: ctx.Err().Error()}
					continue
				}
				job := p
				if job.Seed != 0 {
					job.Seed += uint64(i)
				}
				b, err := runner.Run(ctx, region, job)
				results[i] = b.Result(region)
				if err != nil {
					results[i].Error = err.Error()
				}
			}
		}()
	}
	wg.Wait()
	return results, ctx.Err()
}

// Result splits fresh and reused connections before computing either distribution.
func (b Batch) Result(requested string) Result {
	r := Result{Requested: requested, Batch: b}
	var fresh, reused []lib.Sample
	for _, s := range b.Samples {
		switch {
		case s.Error != "":
			r.TransportErrors++
		case !s.OK():
			r.HTTPErrors++
		case s.Reused:
			reused = append(reused, s)
		default:
			fresh = append(fresh, s)
		}
	}
	r.Successful = len(fresh) + len(reused)
	timings := func(samples []lib.Sample) *Timings {
		if len(samples) == 0 {
			return nil
		}
		return &Timings{Count: len(samples),
			FirstByte: lib.SummarizeSamples(samples, lib.MeasureHeaders, b.Elapsed).Latency,
			Total:     lib.SummarizeSamples(samples, lib.MeasureBody, b.Elapsed).Latency}
	}
	r.New = timings(fresh)
	r.Reused = timings(reused)
	return r
}

// JSON escaping can expand a single response header several times over.
// Reject records that cannot fit before the encoder allocates its buffer.
func checkSampleSize(s lib.Sample, remaining int) error {
	if len(s.URL)+len(s.CFRay)+len(s.CacheStatus)+len(s.ErrorDetail) > remaining {
		return ErrResultsTooLarge
	}
	return nil
}
