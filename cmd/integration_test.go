package cmd

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/ededejr/htp/lib"
)

func invoke(args ...string) (string, string, error) {
	root := newRootCommand(nil)
	var out, stderr bytes.Buffer
	root.SetArgs(args)
	root.SetOut(&out)
	root.SetErr(&stderr)
	err := root.Execute()
	return out.String(), stderr.String(), err
}

func TestRequestAndRepeatedTrace(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("CF-Ray", "test-FRA")
		if requests.Add(1) == 2 {
			w.Header().Set("Content-Length", "50")
			io.WriteString(w, "short")
			return
		}
		io.WriteString(w, "body")
	}))
	defer server.Close()
	plain, _, err := invoke(server.URL)
	if err != nil || !strings.HasPrefix(plain, "Response status: 200 OK\nbody") {
		t.Fatalf("%q %v", plain, err)
	}
	out, stderr, err := invoke(server.URL, "-n", "3", "--json", "--trace")
	if !errors.Is(err, errMeasurements) || stderr != "" {
		t.Fatalf("%s %s %v", out, stderr, err)
	}
	lines := strings.Split(strings.TrimSpace(out), "\n")
	if len(lines) != 3 {
		t.Fatalf("expected three samples, got %q", out)
	}
	for i, line := range lines {
		var s lib.Sample
		if err := json.Unmarshal([]byte(line), &s); err != nil {
			t.Fatal(err)
		}
		wantRay := "test-FRA"
		if i == 0 {
			wantRay = ""
		}
		if (s.Error != "") != (i == 0) || s.Reused != (i == 2) || s.CFRay != wantRay || s.FirstByte == 0 || s.Total < s.FirstByte {
			t.Errorf("unexpected sample %d: %s", i, line)
		}
	}
}

func TestCommandsApplyLoadOptionsAndReportHTTPFailures(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		if string(body) != "{}" || r.Method != "PUT" || r.Header.Get("X-ID") != "secret" || r.URL.Query().Get("seq") == "" {
			t.Errorf("wrong request: %v %s", r, string(body))
		}
		http.Error(w, "unavailable", 503)
	}))
	defer server.Close()
	for _, name := range []string{"loadtest", "bench"} {
		out, stderr, err := invoke(name, server.URL, "--warmup", "1", "-n", "2", "-c", "1", "--rate", "50", "--data", "{}", "-X", "PUT", "-H", "X-ID: secret", "--tag-param", "seq", "--json", "-v")
		if !errors.Is(err, errMeasurements) || strings.Count(stderr, "503") != 2 || strings.Contains(out, "secret") {
			t.Fatalf("%s %s %v", out, stderr, err)
		}
		var report struct {
			lib.LoadSummary
			Settings runSettings `json:"settings"`
		}
		if err := json.Unmarshal([]byte(out), &report); err != nil {
			t.Fatal(err)
		}
		if report.Successes != 0 || report.HTTPErrors != 2 || report.Bytes != 0 || report.Failures != 2 || report.Settings.Warmup != 1 || !report.Settings.Tagged {
			t.Fatalf("bad summary: %s", out)
		}
	}
}

func TestCompareAlternatesAndMergesRounds(t *testing.T) {
	var mu sync.Mutex
	var sequence string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		sequence += r.URL.Path
		mu.Unlock()
		if r.URL.Path == "/bad" {
			w.WriteHeader(500)
		}
	}))
	defer server.Close()
	out, _, err := invoke("compare", server.URL+"/a", server.URL+"/b", "--rounds", "2", "-n", "1", "--rate", "20", "--json")
	if err != nil {
		t.Fatal(err)
	}
	var result comparison
	if err := json.Unmarshal([]byte(out), &result); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	order := sequence
	mu.Unlock()
	if order != "/a/b/b/a" || result.Left.Summary.Connections != 1 || result.Left.Summary.Successes != 2 || result.Right.Summary.Successes != 2 || result.Delta == nil {
		t.Fatalf("order %s, report %s", order, out)
	}
	for _, side := range []labeledResult{result.Left, result.Right} {
		if p := side.Summary.Pacing; p == nil || p.IdealStarts != 2 || p.MaxGapMs != 0 {
			t.Fatalf("expected two independent single-start schedules: %s", out)
		}
	}
	out, _, err = invoke("compare", server.URL+"/a", server.URL+"/bad", "-n", "1", "--json")
	if !errors.Is(err, errMeasurements) || !strings.Contains(out, `"delta":null`) {
		t.Fatalf("invalid delta: %s %v", out, err)
	}
}

func TestRejectInvalidLoadOptions(t *testing.T) {
	target := "https://example.invalid"
	for _, args := range [][]string{
		{"loadtest", target, "-n", "0"},
		{"bench", target, "--timeout", "0"},
	} {
		if out, _, err := invoke(args...); err == nil || out != "" {
			t.Fatalf("accepted bad flags: %v", args)
		}
	}
}

func TestCompareKeepsPrivateInputOutOfLabels(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.RawQuery != "key=private%20value" || r.URL.EscapedPath() != "/a%2Fb" {
			t.Errorf("request changed: %s", r.RequestURI)
		}
		if _, _, ok := r.BasicAuth(); ok {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
	}))
	defer server.Close()
	label := server.URL + "/a%2Fb"
	left := label + "?key=private%20value#private"
	right := strings.Replace(left, "://", "://private:private@", 1)
	for _, jsonFlag := range []string{"--json", "--json=false"} {
		out, stderr, err := invoke("compare", left, right, "-n", "1", jsonFlag, "-v")
		if !errors.Is(err, errMeasurements) || strings.Count(out, label) != 2 || strings.Contains(out+stderr, "private") {
			t.Errorf("stdout %q, stderr %q, error %v", out, stderr, err)
		}
	}
}

func TestRejectInvalidPlansBeforeSendingWrites(t *testing.T) {
	var requests atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer server.Close()
	for _, args := range [][]string{
		{server.URL, "--count", "0"},
		{server.URL, "--duration", "0s"},
		{server.URL, "--timeout", "0"},
		{server.URL, "--protocol", "h2"},
		{"bench", server.URL, "-n", "0", "-d", "10ms", "-c", "1", "--rate", "1"},
		{server.URL, "--max-idle-conns", "-1"},
		{"bench", server.URL, "-n", "1", "--fresh", "--max-idle-conns", "2"},
		{"loadtest", server.URL, "-n", "1", "--duration", "0s"},
		{"bench", server.URL, "-n", "1", "-c", "4097"},
		{"bench", server.URL, "--count", "1"},
		{"loadtest", server.URL, "-n", "1", "--rate", "NaN"},
		{"compare", server.URL, server.URL, "-n", "1", "--warmup", "-1"},
		{"compare", server.URL, server.URL, "-n", "1", "--rounds", "0"},
		{"compare", server.URL, server.URL + "?bad=%zz", "--tag-param", "seq", "--warmup", "1", "-n", "2"},
		{"compare", server.URL, "http://127.0.0.1:65536", "--rounds", "2", "--warmup", "1", "-n", "2"},
		{"compare", server.URL, "http://127.0.0.1:/", "--warmup", "1", "-n", "1"},
		{"compare", server.URL, server.URL + "?q=two words", "--warmup", "1", "-n", "1"},
		{"compare", server.URL, server.URL + "?q=two words", "--tag-param", "q", "-n", "1"},
		{server.URL, "-H", "Host: https://example.invalid"},
		{server.URL, "-H", "Host:"},
		{server.URL, "-H", "Host: example.invalid", "-H", "host: example.invalid"},
		{server.URL, "-H", "X-Test: value\r"},
		{server.URL, "-H", "Content-Length: 3"},
		{server.URL, "-H", "Transfer-Encoding: chunked"},
		{server.URL, "-H", "Trailer: X-Test"},
		{server.URL, "-H", "User-Agent: first", "-H", "user-agent: second"},
	} {
		args = append(args, "--data", "{}", "--json")
		if _, err := PreviewMeasurement(args); err == nil || requests.Load() != 0 {
			t.Errorf("preflight %v: error %v, requests %d", args, err, requests.Load())
		}
		out, _, err := invoke(args...)
		if got := requests.Swap(0); err == nil || errors.Is(err, errMeasurements) || got != 0 || out != "" {
			t.Errorf("%v: got %d requests, stdout %q, error %v", args, got, out, err)
		}
	}
}

func TestRunMeasurementRejectsNonMeasurements(t *testing.T) {
	for _, args := range [][]string{
		nil, {"--json"}, {"--help"}, {"bench", "-h"}, {"__help"},
		{"__complete", "bench"}, {"unknown"}, {"compare", "http://localhost"},
	} {
		if _, err := PreviewMeasurement(args); err == nil {
			t.Errorf("preview accepted %v", args)
		}
		var out bytes.Buffer
		failed, err := RunMeasurement(t.Context(), args, nil, &out, &out)
		if failed || err == nil || out.Len() != 0 {
			t.Errorf("%v: failed %v, error %v, output %q", args, failed, err, &out)
		}
	}
}

func TestPreviewMeasurement(t *testing.T) {
	const target = "http://127.0.0.1/private?key=private"
	const timeout = 10 * time.Second
	for _, tc := range []struct {
		args []string
		want Measurement
	}{
		{[]string{target}, Measurement{Operation: "request", Method: "GET", Count: 1, Timeout: timeout}},
		{[]string{"-d", "bench", target, "--duration", "3s", "--interval", "500ms"},
			Measurement{Operation: "request", Method: "POST", Duration: 3 * time.Second, Interval: 500 * time.Millisecond, Timeout: timeout}},
		{[]string{"--json", "bench", target}, Measurement{Operation: "bench", Method: "GET", Duration: 10 * time.Second, Timeout: timeout, JSON: true}},
		{[]string{"loadtest", target}, Measurement{Operation: "loadtest", Method: "GET", Count: 1000, Timeout: timeout}},
		{[]string{"compare", target, target}, Measurement{Operation: "compare", Method: "GET", Duration: 10 * time.Second, Timeout: timeout, Rounds: 1}},
		{[]string{"--json", "compare", target, target, "-X", "put", "--data", "private", "-H", "X-Test: private",
			"-n", "7", "-d", "4s", "--timeout", "2s", "-c", "3", "--rate", "1.5", "--warmup", "2", "--rounds", "5"},
			Measurement{Operation: "compare", Method: "PUT", Count: 7, Duration: 4 * time.Second, Timeout: 2 * time.Second,
				Connections: 3, Rate: 1.5, Warmup: 2, Rounds: 5, JSON: true}},
	} {
		got, err := PreviewMeasurement(tc.args)
		if err != nil || got != tc.want {
			t.Errorf("%v: got %+v, error %v, want %+v", tc.args, got, err, tc.want)
		}
		data, err := json.Marshal(got)
		if err != nil || bytes.Contains(data, []byte("private")) {
			t.Errorf("preview contains private input or cannot be encoded: %s, %v", data, err)
		}
	}
}

func TestRunMeasurement(t *testing.T) {
	var writes atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writes.Add(1)
		body, _ := io.ReadAll(r.Body)
		if r.Method != http.MethodPost || string(body) != "{}" {
			t.Errorf("unexpected request %s %q", r.Method, body)
		}
		if r.URL.Path == "/fail" {
			w.WriteHeader(http.StatusServiceUnavailable)
		}
		io.WriteString(w, "body")
	}))
	defer server.Close()
	url := server.URL
	for _, tc := range []struct {
		args    []string
		writes  int32
		failed  bool
		stdout  string
		verbose int
	}{
		{[]string{url, "-d", "{}"}, 1, false, "Response status: 200 OK\nbody", 0},
		{[]string{url, "-d", "{}", "--trace"}, 1, false, "first-byte=", 0},
		{[]string{url + "/fail", "-d", "{}", "--json"}, 1, true, `"status":503`, 0},
		{[]string{"bench", url, "--data", "{}", "-n", "1", "-d", "10s", "--warmup", "1", "-v", "--json"}, 2, false, `"measure":"headers"`, 1},
		{[]string{"loadtest", url, "--data", "{}", "-n", "1", "--json"}, 1, false, `"measure":"body"`, 0},
		{[]string{"compare", url, url + "/fail", "--data", "{}", "-n", "1", "--rounds", "2", "-v", "--json"}, 4, true, `"delta":null`, 4},
	} {
		var out, stderr bytes.Buffer
		original := slices.Clone(tc.args)
		if _, err := PreviewMeasurement(tc.args); err != nil || writes.Load() != 0 {
			t.Fatalf("preflight %v: error %v, writes %d", original, err, writes.Load())
		}
		failed, err := RunMeasurement(t.Context(), tc.args, nil, &out, &stderr)
		if got := writes.Swap(0); got != tc.writes || failed != tc.failed || err != nil {
			t.Errorf("%v: failed %v, error %v, writes %d", original, failed, err, got)
		}
		if !strings.Contains(out.String(), tc.stdout) || strings.Count(stderr.String(), "\n") != tc.verbose {
			t.Errorf("%v: stdout %q, stderr %q", original, &out, &stderr)
		}
		if !slices.Equal(original, tc.args) {
			t.Errorf("arguments changed from %v to %v", original, tc.args)
		}
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if failed, err := RunMeasurement(ctx, []string{url}, nil, nil, nil); failed || !errors.Is(err, context.Canceled) || writes.Load() != 0 {
		t.Errorf("canceled: failed %v, error %v, writes %d", failed, err, writes.Load())
	}
	reader, writer := io.Pipe()
	reader.Close()
	defer writer.Close()
	if failed, err := RunMeasurement(t.Context(), []string{url, "-d", "{}", "--json"}, nil, writer, nil); failed || !errors.Is(err, io.ErrClosedPipe) {
		t.Errorf("output: failed %v, error %v", failed, err)
	}
}

func TestTraceDoesNotEchoPrivateResponseText(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 200 private\r\nCF-Ray: /?private\r\nCF-Cache-Status: /?private\r\nTransfer-Encoding: chunked\r\n\r\n1\r\nx\r\n0\r\nprivate\r\n\r\n")
		rw.Flush()
	}))
	defer server.Close()
	for _, flag := range []string{"--trace", "--json"} {
		out, stderr, err := invoke(server.URL+"?private", flag)
		if !errors.Is(err, errMeasurements) || !strings.Contains(out, "200") || !strings.Contains(out, "body") || strings.Contains(out+stderr, "private") {
			t.Errorf("%s: %q %q %v", flag, out, stderr, err)
		}
	}
}

func TestRedirectIdlePool(t *testing.T) {
	var mu sync.Mutex
	var peers map[string]bool
	record := func(r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		peers[r.Host+" "+r.RemoteAddr] = true
	}
	last := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer last.Close()
	first := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		record(r)
		http.Redirect(w, r, last.URL, http.StatusFound)
	}))
	defer first.Close()

	for _, tc := range []struct {
		flags                  []string
		sockets, reused, limit int
	}{
		{nil, 6, 0, 0},
		{[]string{"--max-idle-conns", "2"}, 2, 2, 2},
		{[]string{"--fresh"}, 6, 0, 0},
	} {
		mu.Lock()
		peers = make(map[string]bool)
		mu.Unlock()
		args := []string{"bench", first.URL, "-c", "1", "--warmup", "1", "-n", "2", "--json"}
		out, _, err := invoke(append(args, tc.flags...)...)
		var result struct {
			lib.LoadSummary
			Settings struct {
				Limit int `json:"maxIdleConns"`
			}
		}
		if err != nil || json.Unmarshal([]byte(out), &result) != nil {
			t.Fatalf("%v: %s, %v", tc.flags, out, err)
		}
		mu.Lock()
		sockets := len(peers)
		mu.Unlock()
		if sockets != tc.sockets || result.Successes != 2 || result.Reused != tc.reused || result.Settings.Limit != tc.limit {
			t.Errorf("%v: got %d sockets and %s", tc.flags, sockets, out)
		}
	}
}
