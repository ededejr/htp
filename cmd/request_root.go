package cmd

import (
	"crypto/tls"
	"fmt"
	"io"
	"net/http"
	"net/http/httptrace"
	"net/textproto"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"
)

type requestOptions struct {
	Count    int
	Data     string
	Duration time.Duration
	Headers  []string
	Interval time.Duration
	Method   string
	Trace    bool
}

type requestConfig struct {
	Count    int
	Data     string
	Duration time.Duration
	Headers  http.Header
	Interval time.Duration
	Method   string
	Target   string
	Trace    bool
}

type requestResult struct {
	Body      []byte
	Connect   time.Duration
	DNS       time.Duration
	FirstByte time.Duration
	Headers   http.Header
	Status    string
	TLS       time.Duration
	Total     time.Duration
	URL       string
}

var requestFlags requestOptions

func init() {
	rootCmd.Flags().StringVarP(&requestFlags.Method, "method", "X", "", "HTTP method to use")
	rootCmd.Flags().StringVarP(&requestFlags.Data, "data", "d", "", "Request body to send")
	rootCmd.Flags().StringArrayVarP(&requestFlags.Headers, "header", "H", nil, "Request header in 'Key: Value' format")
	rootCmd.Flags().BoolVar(&requestFlags.Trace, "trace", false, "Measure request timings")
	rootCmd.Flags().DurationVar(&requestFlags.Interval, "interval", 0, "Wait between repeated requests")
	rootCmd.Flags().DurationVar(&requestFlags.Duration, "duration", 0, "Repeat requests for this long")
	rootCmd.Flags().IntVarP(&requestFlags.Count, "count", "n", 0, "Repeat request this many times")
}

func buildRequestConfig(target string, options requestOptions) (requestConfig, error) {
	if options.Count < 0 {
		return requestConfig{}, fmt.Errorf("count must be zero or greater")
	}
	if options.Duration < 0 {
		return requestConfig{}, fmt.Errorf("duration must be zero or greater")
	}
	if options.Interval < 0 {
		return requestConfig{}, fmt.Errorf("interval must be zero or greater")
	}
	if options.Count > 0 && options.Duration > 0 {
		return requestConfig{}, fmt.Errorf("count and duration are mutually exclusive")
	}
	if options.Interval > 0 && options.Count == 0 && options.Duration == 0 {
		return requestConfig{}, fmt.Errorf("interval requires count or duration")
	}
	if err := validateRequestTarget(target); err != nil {
		return requestConfig{}, err
	}

	headers, err := parseRequestHeaders(options.Headers)
	if err != nil {
		return requestConfig{}, err
	}

	method := resolveRequestMethod(options.Method, options.Data)
	if options.Data != "" && headers.Get("Content-Type") == "" {
		headers.Set("Content-Type", "application/json")
	}

	return requestConfig{
		Count:    options.Count,
		Data:     options.Data,
		Duration: options.Duration,
		Headers:  headers,
		Interval: options.Interval,
		Method:   method,
		Target:   target,
		Trace:    options.Trace,
	}, nil
}

func validateRequestTarget(target string) error {
	parsed, err := url.Parse(target)
	if err != nil {
		return fmt.Errorf("invalid URL %q: %w", target, err)
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return fmt.Errorf("invalid URL %q; expected http:// or https:// URL", target)
	}
	if parsed.Host == "" {
		return fmt.Errorf("invalid URL %q; host is required", target)
	}

	return nil
}

func resolveRequestMethod(method string, data string) string {
	if strings.TrimSpace(method) != "" {
		return strings.ToUpper(strings.TrimSpace(method))
	}
	if data != "" {
		return http.MethodPost
	}
	return http.MethodGet
}

func parseRequestHeaders(values []string) (http.Header, error) {
	headers := http.Header{}
	for _, value := range values {
		key, rawValue, ok := strings.Cut(value, ":")
		if !ok {
			return nil, fmt.Errorf("invalid header %q; expected 'Key: Value'", value)
		}

		key = textproto.CanonicalMIMEHeaderKey(strings.TrimSpace(key))
		rawValue = strings.TrimSpace(rawValue)
		if key == "" {
			return nil, fmt.Errorf("invalid header %q; header name cannot be empty", value)
		}

		headers.Add(key, rawValue)
	}
	return headers, nil
}

func runRequestConfig(config requestConfig) error {
	if config.Count == 0 && config.Duration == 0 {
		result, err := performRequest(config)
		if err != nil {
			return err
		}
		return printSingleRequestResult(config, result)
	}

	startedAt := time.Now()
	deadline := startedAt.Add(config.Duration)
	for iteration := 1; ; iteration++ {
		if iteration > 1 {
			if config.Count > 0 && iteration > config.Count {
				return nil
			}
			if config.Duration > 0 && !time.Now().Before(deadline) {
				return nil
			}
			if config.Interval > 0 {
				wait := config.Interval
				if config.Duration > 0 {
					remaining := time.Until(deadline)
					if remaining <= 0 {
						return nil
					}
					if wait > remaining {
						wait = remaining
					}
				}
				time.Sleep(wait)
				if config.Duration > 0 && !time.Now().Before(deadline) {
					return nil
				}
			}
		}

		result, err := performRequest(config)
		if err != nil {
			return err
		}
		if err := printRepeatedRequestResult(iteration, config, result); err != nil {
			return err
		}
	}
}

func performRequest(config requestConfig) (requestResult, error) {
	bodyReader := io.Reader(nil)
	if config.Data != "" {
		bodyReader = strings.NewReader(config.Data)
	}

	request, err := http.NewRequest(config.Method, config.Target, bodyReader)
	if err != nil {
		return requestResult{}, err
	}
	for key, values := range config.Headers {
		for _, value := range values {
			request.Header.Add(key, value)
		}
	}

	result := requestResult{}
	var startedAt time.Time
	var dnsStartedAt time.Time
	var connectStartedAt time.Time
	var tlsStartedAt time.Time

	trace := &httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) {
			dnsStartedAt = time.Now()
		},
		DNSDone: func(httptrace.DNSDoneInfo) {
			if !dnsStartedAt.IsZero() {
				result.DNS = time.Since(dnsStartedAt)
			}
		},
		ConnectStart: func(string, string) {
			connectStartedAt = time.Now()
		},
		ConnectDone: func(string, string, error) {
			if !connectStartedAt.IsZero() {
				result.Connect = time.Since(connectStartedAt)
			}
		},
		TLSHandshakeStart: func() {
			tlsStartedAt = time.Now()
		},
		TLSHandshakeDone: func(tls.ConnectionState, error) {
			if !tlsStartedAt.IsZero() {
				result.TLS = time.Since(tlsStartedAt)
			}
		},
		GotFirstResponseByte: func() {
			if !startedAt.IsZero() {
				result.FirstByte = time.Since(startedAt)
			}
		},
	}

	request = request.WithContext(httptrace.WithClientTrace(request.Context(), trace))
	startedAt = time.Now()

	response, err := http.DefaultClient.Do(request)
	if err != nil {
		return requestResult{}, err
	}
	defer response.Body.Close()

	body, err := io.ReadAll(response.Body)
	result.Total = time.Since(startedAt)
	if err != nil {
		return requestResult{}, err
	}
	if result.FirstByte <= 0 {
		result.FirstByte = result.Total
	}

	result.Body = body
	result.Headers = response.Header.Clone()
	result.Status = response.Status
	result.URL = response.Request.URL.String()

	return result, nil
}

func printSingleRequestResult(config requestConfig, result requestResult) error {
	if config.Trace {
		fmt.Println(formatTrace(result))
		return nil
	}

	fmt.Println("Response status:", result.Status)
	if config.Method == http.MethodHead {
		printResponseHeaders(result.Headers)
		return nil
	}
	if len(result.Body) == 0 {
		return nil
	}

	if _, err := os.Stdout.Write(result.Body); err != nil {
		return err
	}
	if result.Body[len(result.Body)-1] != '\n' {
		fmt.Println()
	}
	return nil
}

func printRepeatedRequestResult(iteration int, config requestConfig, result requestResult) error {
	if config.Trace {
		fmt.Printf("[%d] %s first-byte=%s total=%s\n", iteration, result.Status, formatDuration(result.FirstByte), formatDuration(result.Total))
		return nil
	}

	fmt.Printf("[%d] %s %s\n", iteration, result.Status, formatDuration(result.Total))
	return nil
}

func formatTrace(result requestResult) string {
	return strings.Join([]string{
		"Trace:",
		fmt.Sprintf("  URL: %s", result.URL),
		fmt.Sprintf("  Response status: %s", result.Status),
		fmt.Sprintf("  DNS lookup: %s", formatDuration(result.DNS)),
		fmt.Sprintf("  TCP connection: %s", formatDuration(result.Connect)),
		fmt.Sprintf("  TLS handshake: %s", formatDuration(result.TLS)),
		fmt.Sprintf("  First byte: %s", formatDuration(result.FirstByte)),
		fmt.Sprintf("  Total: %s", formatDuration(result.Total)),
	}, "\n")
}

func printResponseHeaders(headers http.Header) {
	fmt.Println("Response headers:")
	keys := make([]string, 0, len(headers))
	for key := range headers {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	for _, key := range keys {
		fmt.Printf("%s: %s\n", key, strings.Join(headers.Values(key), ", "))
	}
}

func formatDuration(duration time.Duration) time.Duration {
	return duration.Round(time.Microsecond)
}
