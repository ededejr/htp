package cmd

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/ededejr/htp/lib"
)

func invoke(args ...string) (string, string, error) {
	root := newRootCommand()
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
		{"bench", server.URL, "-n", "0", "-d", "10ms", "-c", "1", "--rate", "1"},
		{server.URL, "--max-idle-conns", "-1"},
		{"bench", server.URL, "-n", "1", "--fresh", "--max-idle-conns", "2"},
		{"loadtest", server.URL, "-n", "1", "--duration", "0s"},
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
		out, _, err := invoke(args...)
		if got := requests.Swap(0); err == nil || errors.Is(err, errMeasurements) || got != 0 || out != "" {
			t.Errorf("%v: got %d requests, stdout %q, error %v", args, got, out, err)
		}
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
