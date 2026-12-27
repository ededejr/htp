package cmd

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/textproto"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/ededejr/htp/lib"
	"github.com/spf13/cobra"
)

type requestOptions struct {
	Count                            int
	MaxIdleConns                     int
	Duration, Interval, Timeout      time.Duration
	Method, Data, Protocol, TagParam string
	Headers                          []string
	Trace, JSON, Fresh, Compression  bool
}

type requestConfig struct {
	lib.RequestOptions
	Target             string
	Count              int
	Duration, Interval time.Duration
	Trace, JSON        bool
}

func addRequestFlags(cmd *cobra.Command, opts *requestOptions, direct bool) {
	f := cmd.Flags()
	f.StringVarP(&opts.Method, "method", "X", "", "HTTP method (GET, or POST with data)")
	shorthand := ""
	if direct {
		shorthand = "d"
	}
	f.StringVarP(&opts.Data, "data", shorthand, "", "Request body (default content type application/json)")
	f.StringArrayVarP(&opts.Headers, "header", "H", nil, "Request header 'Name: value' (repeatable except Host, User-Agent and Content-Length). htp controls body framing")
	f.DurationVar(&opts.Timeout, "timeout", 10*time.Second, "Per-request deadline including redirects, download and body output")
	f.StringVar(&opts.Protocol, "protocol", "auto", "HTTP protocol: auto, http/1.1 or h2")
	f.BoolVar(&opts.Fresh, "fresh", false, "Open a new connection per request")
	f.IntVar(&opts.MaxIdleConns, "max-idle-conns", 0, "HTTP/1.1 idle connection limit across hosts per transport (0 uses concurrency)")
	f.BoolVar(&opts.Compression, "compression", false, "Enable transparent gzip compression")
	f.StringVar(&opts.TagParam, "tag-param", "", "Append a sequence number under this query key (changes cache keys)")
	f.BoolVar(&opts.JSON, "json", false, "Emit JSON (one object per request for direct requests)")
}

// Zero means "unspecified" internally. Never turn an explicit zero into
// a default workload, particularly when it would issue writes.
func validateLimits(cmd *cobra.Command, countFlag string, count int, duration time.Duration) error {
	if cmd.Flags().Changed(countFlag) && count <= 0 {
		return fmt.Errorf("--%s must be positive", countFlag)
	}
	if cmd.Flags().Changed("duration") && duration <= 0 {
		return fmt.Errorf("--duration must be positive")
	}
	return nil
}

func buildRequestConfig(target string, opts requestOptions) (requestConfig, error) {
	if opts.Count < 0 || opts.Duration < 0 || opts.Interval < 0 {
		return requestConfig{}, fmt.Errorf("count, duration and interval must be nonnegative")
	}
	if opts.Count > 0 && opts.Duration > 0 {
		return requestConfig{}, fmt.Errorf("count and duration are mutually exclusive")
	}
	if opts.Interval > 0 && opts.Count == 0 && opts.Duration == 0 {
		return requestConfig{}, fmt.Errorf("interval requires count or duration")
	}
	if err := validateRequestTarget(target); err != nil {
		return requestConfig{}, err
	}
	headers := http.Header{}
	for _, v := range opts.Headers {
		key, value, ok := strings.Cut(v, ":")
		key = textproto.CanonicalMIMEHeaderKey(strings.Trim(key, " \t"))
		if !ok || key == "" {
			return requestConfig{}, fmt.Errorf("expected a header of the form 'Name: value'")
		}
		headers.Add(key, strings.Trim(value, " \t"))
	}
	method := strings.ToUpper(strings.TrimSpace(opts.Method))
	if method == "" {
		method = http.MethodGet
		if opts.Data != "" {
			method = http.MethodPost
		}
	}
	if opts.Data != "" && len(headers.Values("Content-Type")) == 0 {
		headers.Set("Content-Type", "application/json")
	}
	return requestConfig{
		RequestOptions: lib.RequestOptions{
			Method: method, Headers: headers, Body: opts.Data, Timeout: opts.Timeout,
			Fresh: opts.Fresh, Protocol: opts.Protocol, Compression: opts.Compression,
			MaxIdleConns: opts.MaxIdleConns,
			TagParam:     opts.TagParam,
		},
		Target: target, Count: opts.Count, Duration: opts.Duration,
		Interval: opts.Interval, Trace: opts.Trace, JSON: opts.JSON,
	}, nil
}

func validateRequestTarget(target string) error {
	u, err := url.Parse(target)
	if err != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return fmt.Errorf("expected an HTTP or HTTPS URL with a host")
	}
	return nil
}

func runRequestConfig(ctx context.Context, out io.Writer, cfg requestConfig) error {
	repeat := cfg.Count > 0 || cfg.Duration > 0
	var body io.Writer
	if !repeat && !cfg.JSON && !cfg.Trace {
		body = out
		cfg.OnResponse = func(resp *http.Response) error {
			if _, err := fmt.Fprintln(out, "Response status:", resp.Status); err != nil {
				return err
			}
			if cfg.Method == http.MethodHead {
				return printHeaders(out, resp.Header)
			}
			return nil
		}
	}
	client, err := lib.NewClient(cfg.Target, cfg.RequestOptions, 1)
	if err != nil {
		return err
	}
	defer client.Close()
	enc := json.NewEncoder(out)
	deadline := time.Now().Add(cfg.Duration)
	failed := false
	for n := 1; ; n++ {
		if n > 1 {
			if !repeat || cfg.Count > 0 && n > cfg.Count {
				break
			}
			wait := cfg.Interval
			if cfg.Duration > 0 && time.Until(deadline) <= wait {
				break
			}
			if wait > 0 {
				select {
				case <-ctx.Done():
					return ctx.Err()
				case <-time.After(wait):
				}
			}
			if cfg.Duration > 0 && !time.Now().Before(deadline) {
				break
			}
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		sample := client.Do(ctx, n, body)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if sample.Error == "output" {
			return fmt.Errorf("write response: %s", sample.ErrorDetail)
		}
		failed = failed || !sample.OK()
		switch {
		case cfg.JSON:
			// A bounded output may know that an unescaped record is already too
			// large. Let it reject the sample before encoding a full copy.
			if bounded, ok := out.(interface{ CheckSample(lib.Sample) error }); ok {
				if err := bounded.CheckSample(sample); err != nil {
					return err
				}
			}
			err = enc.Encode(sample)
		case cfg.Trace || repeat || sample.Error != "":
			_, err = fmt.Fprintln(out, formatSample(n, sample, cfg.Trace))
		}
		if err != nil {
			return err
		}
	}
	if failed {
		return errMeasurements
	}
	return nil
}

func formatSample(n int, s lib.Sample, trace bool) string {
	// The peer can put arbitrary text in the HTTP reason phrase.
	var status string
	if s.Status != 0 {
		status = strings.TrimSpace(fmt.Sprintf("%d %s", s.Status, http.StatusText(s.Status)))
	}
	if s.Error != "" {
		status = fmt.Sprintf("%s %s %s", status, s.Error, s.ErrorDetail)
	}
	line := fmt.Sprintf("[%d] %s %s total=%s", n, strings.TrimSpace(status), s.Protocol, s.Total.Round(time.Microsecond))
	if !trace {
		return line
	}
	conn := "new"
	if s.Reused {
		conn = "reused"
	}
	line += "\n    " + s.URL
	if s.RemoteAddr != "" {
		if s.ViaProxy {
			conn += " via proxy"
		}
		line += fmt.Sprintf(" %s %s (%s)", conn, s.RemoteAddr, s.IPFamily)
	}
	for _, phase := range []struct {
		name string
		d    time.Duration
	}{
		{"DNS", s.DNS}, {"TCP", s.Connect}, {"TLS", s.TLS}, {"first-byte", s.FirstByte},
	} {
		if phase.d > 0 {
			line += fmt.Sprintf(" %s=%s", phase.name, phase.d.Round(time.Microsecond))
		}
	}
	if s.CFRay != "" {
		line += " cf-ray=" + s.CFRay
	}
	if s.CacheStatus != "" {
		line += " cache=" + s.CacheStatus
	}
	return line
}

func printHeaders(out io.Writer, h http.Header) error {
	keys := make([]string, 0, len(h))
	for key := range h {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		if _, err := fmt.Fprintf(out, "%s: %s\n", key, strings.Join(h.Values(key), ", ")); err != nil {
			return err
		}
	}
	return nil
}
