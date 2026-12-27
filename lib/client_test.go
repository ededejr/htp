package lib

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func testClient(t *testing.T, target string, opts RequestOptions) *Client {
	t.Helper()
	c, err := NewClient(target, opts, 4)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)
	return c
}

func TestClientMeasuresFinalResponse(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "/body?key=keep", http.StatusFound)
			return
		}
		w.Header().Set("CF-Ray", "abc-LHR")
		w.Header().Set("CF-Cache-Status", "HIT")
		w.Header().Set("Set-Cookie", "test=private")
		w.WriteHeader(http.StatusCreated)
		io.WriteString(w, "hello")
	}))
	defer server.Close()

	var out bytes.Buffer
	c := testClient(t, server.URL, RequestOptions{
		OnResponse: func(resp *http.Response) error {
			_, err := fmt.Fprintln(&out, resp.Status)
			return err
		},
	})
	s := c.Do(context.Background(), 3, &out)
	if !s.OK() || s.Status != 201 || s.StatusText != "201 Created" || s.URL != server.URL+"/body?key=keep" {
		t.Fatalf("unexpected final response: %+v", s)
	}
	if s.Bytes != 5 || out.String() != "201 Created\nhello" || s.CFRay != "abc-LHR" || s.CacheStatus != "HIT" {
		t.Fatalf("unexpected body or headers: %+v, output %q", s, out.String())
	}
	if s.StartedAt.IsZero() || s.FirstByte <= 0 || s.FirstByte > s.Total || !s.Reused || s.Connect != 0 || s.ViaProxy {
		t.Fatalf("incorrect redirect timing: %+v", s)
	}
	raw, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("private")) || bytes.Contains(raw, []byte("connectNs")) || !bytes.Contains(raw, []byte("firstByteNs")) {
		t.Fatalf("unexpected sample JSON: %s", raw)
	}
}

func TestValidateTargetAndHeaders(t *testing.T) {
	for _, target := range []string{"http://example.invalid:0000080", "https://[::1]:65535/a b?q=a%20b+c"} {
		opts := RequestOptions{Method: "POST", Headers: http.Header{"Content-Length": {"0"}}}
		if err := opts.ValidateTarget(target); err != nil {
			t.Errorf("%s: %v", target, err)
		}
	}
	for _, headers := range []http.Header{
		{"Host": {"[::1]:65536"}},
		{"Host": {"private:password@example.invalid"}},
		{"Host": {"example.invalid"}, "HOST": {"second.invalid"}},
		{"Host": {"bad<host>"}},
		{"Bad Header": {"value"}},
		{"X-Test": {"ok", "private\x01"}},
		{"Proxy-Authorization": {"private\x7f"}},
		{"Content-Length": {"0", "0"}},
		{"Content-Length": {"1"}},
		{"Transfer-Encoding": {""}},
	} {
		opts := RequestOptions{Headers: headers}
		if err := opts.ValidateTarget("https://example.invalid"); err == nil || strings.Contains(err.Error(), "private") {
			t.Errorf("expected a safe validation error for %q, got %v", headers, err)
		}
	}
}

func TestClientSendsRequestedHostAndLength(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "é" || r.ContentLength != 2 || r.Host != "[::1]:443" || r.Header.Get("X-Test") != "a\tb" {
			t.Errorf("unexpected request: host=%s length=%d headers=%v body=%q error=%v", r.Host, r.ContentLength, r.Header, body, err)
		}
	}))
	defer server.Close()
	headers := http.Header{"host": {"[::1]:443"}, "Content-Length": {"2"}, "X-Test": {"a\tb"}}
	c := testClient(t, server.URL, RequestOptions{Body: "é", Headers: headers})
	if s := c.Do(t.Context(), 1, nil); !s.OK() {
		t.Errorf("request failed: %+v", s)
	}
}

func TestClientConcurrentTaggedRequests(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Error(err)
		}
		if r.Method != "POST" || r.Header.Get("Content-Type") != "application/json" || string(body) != "{}" ||
			r.Header.Get("X-Label") != "original" || r.URL.Query().Get("key") != "keep" {
			t.Errorf("unexpected request: %s %s %v %q", r.Method, r.URL, r.Header, body)
		}
		io.WriteString(w, r.URL.Query().Get("run"))
	}))
	defer server.Close()
	headers := http.Header{"X-Label": {"original"}}
	c := testClient(t, server.URL+"?run=old&key=keep", RequestOptions{
		Body: "{}", Headers: headers, TagParam: "run",
	})
	if headers.Get("Content-Type") != "" {
		t.Fatal("NewClient mutated caller headers")
	}
	headers.Set("X-Label", "changed")

	var wg sync.WaitGroup
	for i := 1; i <= 16; i++ {
		wg.Add(1)
		go func(sequence int) {
			defer wg.Done()
			var out bytes.Buffer
			s := c.Do(context.Background(), sequence, &out)
			if !s.OK() || out.String() != strconv.Itoa(sequence) {
				t.Errorf("request %d got %q, sample %+v", sequence, out.String(), s)
			}
		}(i)
	}
	wg.Wait()
}

func TestClientReportsProxyForFinalHopOnly(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !r.URL.IsAbs() {
			t.Error("expected a proxy request")
		}
		w.WriteHeader(http.StatusNoContent)
	}))
	defer proxy.Close()
	proxyURL, err := url.Parse(proxy.URL)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://127.0.0.1:1/final", http.StatusFound)
	}))
	defer server.Close()
	c := testClient(t, server.URL, RequestOptions{})
	c.transport.Proxy = func(req *http.Request) (*url.URL, error) {
		if req.URL.Path == "/final" {
			return proxyURL, nil
		}
		return nil, nil
	}
	for i := 1; i <= 2; i++ {
		s := c.Do(context.Background(), i, nil)
		if !s.OK() || !s.ViaProxy || s.RemoteAddr != proxy.Listener.Addr().String() {
			t.Fatalf("expected final proxy peer: %+v", s)
		}
	}
}

func TestClientProtocolsAndReuse(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()

	for _, tc := range []struct {
		protocol string
		fresh    bool
		want     string
	}{
		{"auto", false, "HTTP/2.0"},
		{"h2", true, "HTTP/2.0"},
		{"http/1.1", false, "HTTP/1.1"},
		{"http/1.1", true, "HTTP/1.1"},
	} {
		t.Run(fmt.Sprintf("%s/fresh=%t", tc.protocol, tc.fresh), func(t *testing.T) {
			c := testClient(t, server.URL, RequestOptions{Fresh: tc.fresh, Protocol: tc.protocol})
			c.transport.TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
			for i := 1; i <= 2; i++ {
				s := c.Do(context.Background(), i, nil)
				if !s.OK() || s.Protocol != tc.want || s.RemoteAddr != server.Listener.Addr().String() || s.IPFamily == "" || s.FirstByte <= 0 {
					t.Fatalf("wrong protocol or peer: %+v", s)
				}
				reused := i == 2 && !tc.fresh
				if s.Reused != reused || (s.TLS > 0) == reused || (s.Connect > 0) == reused || s.DNS != 0 {
					t.Fatalf("wrong connection timings: %+v", s)
				}
			}
		})
	}
}

func TestClientRejectsHTTP2FallbackBeforeSendingBody(t *testing.T) {
	server := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("request reached HTTP/1.1 server")
	}))
	defer server.Close()
	c := testClient(t, server.URL, RequestOptions{Protocol: "h2", Body: "{}"})
	c.transport.TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	s := c.Do(context.Background(), 1, nil)
	if s.Error != "protocol" || s.Status != 0 || s.FirstByte != 0 || s.OK() {
		t.Fatalf("expected a protocol failure: %+v", s)
	}
}

func TestClientStrictHTTP2ThroughHTTPSProxy(t *testing.T) {
	for _, h2 := range []bool{true, false} {
		t.Run(fmt.Sprintf("origin-h2=%t", h2), func(t *testing.T) {
			origin := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Proxy-Authorization") != "" {
					t.Error("proxy credentials reached the tunneled origin")
				}
				if !h2 || r.ProtoMajor != 2 || r.Method != "POST" {
					t.Errorf("unexpected origin request: %s %s", r.Method, r.Proto)
				}
				w.WriteHeader(http.StatusNoContent)
			}))
			origin.EnableHTTP2 = h2
			origin.StartTLS()
			defer origin.Close()

			proxy := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Header.Get("Proxy-Authorization") != "Bearer proxy" {
					t.Error("missing proxy credentials on CONNECT")
				}
				if r.Method != "CONNECT" || r.Host != origin.Listener.Addr().String() {
					t.Errorf("unexpected proxy request: %s %s", r.Method, r.Host)
					w.WriteHeader(http.StatusBadRequest)
					return
				}
				upstream, err := net.DialTimeout("tcp", r.Host, time.Second)
				if err != nil {
					t.Error(err)
					return
				}
				defer upstream.Close()
				conn, rw, err := w.(http.Hijacker).Hijack()
				if err != nil {
					t.Error(err)
					return
				}
				defer conn.Close()
				io.WriteString(conn, "HTTP/1.1 200 Connection Established\r\n\r\n")
				go func() {
					io.Copy(upstream, rw)
					upstream.Close()
				}()
				io.Copy(conn, upstream)
			}))
			defer proxy.Close()

			u, _ := url.Parse(proxy.URL)
			c, err := newClient(origin.URL, RequestOptions{
				Protocol: "h2", Body: "test", Timeout: 2 * time.Second,
				Headers: http.Header{"Proxy-Authorization": {"Bearer proxy"}},
			}, 1, http.ProxyURL(u))
			if err != nil {
				t.Fatal(err)
			}
			defer c.Close()
			c.transport.TLSClientConfig.RootCAs = proxy.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
			s := c.Do(context.Background(), 1, nil)
			if !s.ViaProxy || s.DNS != 0 || s.Connect != 0 || s.TLS != 0 {
				t.Fatalf("ambiguous tunnel setup timings: %+v", s)
			}
			if h2 && (!s.OK() || s.Protocol != "HTTP/2.0") {
				t.Fatalf("expected HTTP/2 inside an HTTPS tunnel: %+v", s)
			}
			if !h2 && (s.Error != "protocol" || s.Status != 0) {
				t.Fatalf("expected rejection before sending the POST: %+v", s)
			}
		})
	}
}

func TestClientConcurrentFreshHTTP2(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	c := testClient(t, server.URL, RequestOptions{Protocol: "h2", Fresh: true, Timeout: 2 * time.Second})
	c.transport.TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	var wg sync.WaitGroup
	for i := 1; i <= 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			s := c.Do(context.Background(), 1, nil)
			if !s.OK() || s.Reused || s.TLS <= 0 || s.Connect <= 0 {
				t.Errorf("bad fresh HTTP/2 sample: %+v", s)
			}
		}()
	}
	wg.Wait()
}

func TestClientBodyTimeoutPreservesPartialResult(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "partial")
		w.(http.Flusher).Flush()
		<-r.Context().Done()
	}))
	defer server.Close()
	c := testClient(t, server.URL, RequestOptions{Timeout: 250 * time.Millisecond})
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	s := c.Do(ctx, 1, nil)
	if ctx.Err() != nil || s.OK() || s.Status != 200 || s.Bytes != 7 || s.FirstByte <= 0 || s.Total <= s.FirstByte || s.Error != "timeout" {
		t.Fatalf("expected failed partial response: %+v", s)
	}
}

func TestClientCancellationAndSanitization(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	c := testClient(t, "http://user:private@127.0.0.1/?token=secret", RequestOptions{})
	s := c.Do(ctx, 1, nil)
	if s.Error != "canceled" || s.FirstByte != 0 || s.URL != "http://127.0.0.1/" || strings.Contains(s.ErrorDetail, "secret") {
		t.Fatalf("expected a sanitized cancellation: %+v", s)
	}
}

func TestClientHidesMalformedRedirectCredentials(t *testing.T) {
	for _, location := range []string{
		"https://user:secret@invalid/%zz?token=secret",
		"//user:secret@invalid/%zz",
		"/secret/%zz",
		"https:user:secret@example.invalid",
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Location", location)
			w.WriteHeader(http.StatusTemporaryRedirect)
		}))
		s := testClient(t, server.URL, RequestOptions{}).Do(context.Background(), 1, nil)
		server.Close()
		if s.Error != "redirect" || s.URL != server.URL || strings.Contains(s.ErrorDetail, "secret") {
			t.Errorf("expected a sanitized redirect error: %+v", s)
		}
	}
}

func TestClientClosesUpgradedConnection(t *testing.T) {
	closed := make(chan error, 1)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			closed <- err
			return
		}
		defer conn.Close()
		conn.SetDeadline(time.Now().Add(time.Second))
		fmt.Fprint(conn, "HTTP/1.1 101 Switching Protocols\r\nConnection: Upgrade\r\nUpgrade: websocket\r\n\r\n")
		_, err = rw.ReadByte()
		closed <- err
	}))
	defer server.Close()
	client := testClient(t, server.URL, RequestOptions{Timeout: 250 * time.Millisecond})
	s := client.Do(context.Background(), 1, nil)
	if s.Status != 101 || s.Error != "" || s.Bytes != 0 || s.OK() {
		t.Fatalf("expected a completed HTTP 101, got %+v", s)
	}
	if err := <-closed; err != io.EOF {
		t.Fatalf("expected immediate close after HTTP 101, got %v", err)
	}
}

func TestClientCompressionAndNonSuccessStatus(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Accept-Encoding") == "gzip" {
			w.Header().Set("Content-Encoding", "gzip")
			w.WriteHeader(http.StatusNotFound)
			z := gzip.NewWriter(w)
			io.WriteString(z, "compressed")
			z.Close()
			return
		}
		w.WriteHeader(http.StatusNotFound)
		io.WriteString(w, "plain")
	}))
	defer server.Close()
	for _, tc := range []struct {
		compression bool
		want        int64
	}{{false, 5}, {true, 10}} {
		c := testClient(t, server.URL, RequestOptions{Compression: tc.compression})
		s := c.Do(context.Background(), 1, nil)
		if s.OK() || s.Status != 404 || s.Error != "" || s.Bytes != tc.want {
			t.Fatalf("compression %t returned %+v", tc.compression, s)
		}
	}
}

func TestClientPropagatesOutputFailure(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, "data")
	}))
	defer server.Close()
	for _, opts := range []RequestOptions{
		{OnResponse: func(*http.Response) error { return io.ErrClosedPipe }},
		{},
	} {
		c := testClient(t, server.URL, opts)
		r, w := io.Pipe()
		r.Close()
		s := c.Do(context.Background(), 1, w)
		w.Close()
		if s.OK() || s.Error != "output" || s.ErrorDetail != io.ErrClosedPipe.Error() || s.Status != 200 {
			t.Fatalf("expected output failure: %+v", s)
		}
	}
}

func TestClientRedirectAcrossOrigins(t *testing.T) {
	destination := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil || len(body) != 0 || r.Method != "GET" || r.URL.Path == "/blocked" {
			t.Errorf("unexpected cross-origin request: %s %s, %d bytes", r.Method, r.URL.Path, len(body))
		}
		if r.Host == "override.test" || r.UserAgent() == "custom" || r.Referer() != "" ||
			r.Header.Get("X-Key") != "" || r.Header.Get("Authorization") != "" || r.Header.Get("Cookie") != "" {
			t.Error("forwarded private request headers")
		}
		if r.URL.Path == "/first" {
			http.Redirect(w, r, "/last", http.StatusTemporaryRedirect)
		}
	}))
	defer destination.Close()
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Key") == "" || r.Host != "override.test" {
			t.Error("lost initial headers")
		}
		if r.URL.Path == "/read" {
			// A scheme-relative Location can carry the original Host override.
			http.Redirect(w, r, strings.TrimPrefix(destination.URL, "http:")+"/first", http.StatusSeeOther)
			return
		}
		http.Redirect(w, r, destination.URL+"/blocked", http.StatusPermanentRedirect)
	}))
	defer source.Close()
	headers := http.Header{
		"Authorization": {"Bearer token"}, "Cookie": {"id=1"}, "X-Key": {"private"},
		"Host": {"override.test"}, "User-Agent": {"custom"},
	}
	for _, opts := range []RequestOptions{{Body: "payload"}, {Method: "GET", Body: "payload"}, {Method: "DELETE"}} {
		opts.Headers = headers
		s := testClient(t, source.URL, opts).Do(t.Context(), 1, nil)
		if s.Error != "redirect" || s.Status != 308 || s.URL != source.URL {
			t.Errorf("expected a blocked redirect: %+v", s)
		}
	}
	opts := RequestOptions{Body: "payload", Headers: headers}
	s := testClient(t, source.URL+"/read?private", opts).Do(t.Context(), 1, nil)
	if !s.OK() || s.URL != destination.URL+"/last" {
		t.Errorf("expected a clean GET after the 303: %+v", s)
	}
}

func TestClientSameIPv6Origin(t *testing.T) {
	// Use a local forward proxy so the fixture also works on IPv4-only hosts.
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, "http://[::1]/next", http.StatusTemporaryRedirect)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "payload" || r.Header.Get("Authorization") != "Bearer token" || r.Header.Get("Cookie") != "id=1" {
			t.Error("lost the body or credentials across equivalent IPv6 addresses")
		}
	}))
	defer proxy.Close()
	u, _ := url.Parse(proxy.URL)
	c, err := newClient("http://[0:0:0:0:0:0:0:1]/", RequestOptions{
		Body: "payload", Headers: http.Header{"Authorization": {"Bearer token"}, "Cookie": {"id=1"}},
	}, 1, http.ProxyURL(u))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if s := c.Do(t.Context(), 1, nil); !s.OK() || s.URL != "http://[::1]/next" {
		t.Fatalf("expected same-origin replay: %+v", s)
	}
}

func TestClientRejectsDowngradeAtEveryHop(t *testing.T) {
	plain := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("redirect sent an additional request over cleartext")
	}))
	defer plain.Close()
	var secure *httptest.Server
	secure = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/" {
			http.Redirect(w, r, secure.URL+"/second", http.StatusTemporaryRedirect)
			return
		}
		body, err := io.ReadAll(r.Body)
		if err != nil || string(body) != "payload" || r.Header.Get("Authorization") != "Bearer token" || r.Method != "POST" || r.Host != "override.test" {
			t.Error("same-origin redirect lost credentials, body, method or Host")
		}
		http.Redirect(w, r, plain.URL+"?secret", http.StatusTemporaryRedirect)
	}))
	defer secure.Close()
	// A different spelling of the same effective port keeps the origin.
	target := strings.Replace(secure.URL, "127.0.0.1:", "127.0.0.1:0", 1)
	c := testClient(t, target, RequestOptions{
		Body: "payload", Headers: http.Header{"Authorization": {"Bearer token"}, "Host": {"override.test"}},
	})
	c.transport.TLSClientConfig.RootCAs = secure.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	s := c.Do(t.Context(), 1, nil)
	if s.Error != "redirect" || s.Status != 307 || s.URL != secure.URL+"/second" || strings.Contains(s.ErrorDetail, "secret") {
		t.Fatalf("unexpected downgrade sample: %+v", s)
	}
}

func TestClientRejectsInvalidProxyBeforeSending(t *testing.T) {
	for _, address := range []string{"http://127.0.0.1:65536", "socks4://127.0.0.1:8080"} {
		proxy, _ := url.Parse(address)
		if _, err := newClient("http://example.test", RequestOptions{Body: "payload"}, 1, http.ProxyURL(proxy)); err == nil {
			t.Errorf("accepted invalid proxy %s", address)
		}
	}
	listener := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		t.Error("unsupported proxy received a plaintext request")
	}))
	defer listener.Close()
	proxy, _ := url.Parse("socks4://user:pass@" + listener.Listener.Addr().String())
	source := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, "http://example.test/", http.StatusFound)
	}))
	defer source.Close()
	c, err := newClient(source.URL, RequestOptions{}, 1, func(r *http.Request) (*url.URL, error) {
		if r.URL.Host == "example.test" || strings.HasPrefix(r.URL.Port(), "0") {
			return proxy, nil
		}
		return nil, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	// Equivalent port spellings can select different proxy routes.
	port := strings.LastIndexByte(source.URL, ':') + 1
	alternate := source.URL[:port] + "0" + source.URL[port:]
	if _, err := c.GetRoute(t.Context(), alternate+"/private"); err == nil || strings.Contains(err.Error(), "pass") {
		t.Errorf("expected a private route proxy error, got %v", err)
	}
	if s := c.Do(t.Context(), 1, nil); s.OK() || strings.Contains(s.ErrorDetail, "pass") {
		t.Errorf("expected a private proxy selection error: %+v", s)
	}
}

func TestClientDirectBypassDoesNotSendProxyHeaders(t *testing.T) {
	origin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" || r.Header.Get("Authorization") != "Bearer origin" {
			t.Errorf("wrong credentials at origin: %v", r.Header)
		}
	}))
	defer origin.Close()
	c := testClient(t, origin.URL, RequestOptions{Headers: http.Header{
		"proxy-authorization": {"Bearer proxy"}, "Authorization": {"Bearer origin"},
	}})
	if s := c.Do(t.Context(), 1, nil); !s.OK() {
		t.Fatal(s)
	}
}

func TestClientProxyIdentity(t *testing.T) {
	for _, tc := range []struct {
		first, next string
		match       bool
	}{
		{"http://PROXY.test", "http://proxy.test:080", true},
		{"http://[0:0:0:0:0:0:0:1]", "http://[::1]", true},
		{"http://σ.test", "http://ς.test", false}, // Distinct DNS names despite Unicode case folding.
		{"http://[fe80::1%25en0]", "http://[fe80::1%25EN0]", false},
	} {
		first, _ := url.Parse(tc.first)
		next, _ := url.Parse(tc.next)
		auth := proxyAuth{proxy: first, header: http.Header{"Proxy-Authorization": {"private"}}}
		h, err := auth.connectHeader(t.Context(), next, "example.test:443")
		if err != nil || (h.Get("Proxy-Authorization") != "") != tc.match {
			t.Errorf("unexpected credentials for %s to %s", tc.first, tc.next)
		}
	}
}

func TestClientBindsCredentialsToFirstProxy(t *testing.T) {
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Authorization") != "" {
			t.Error("credentials sent to another proxy")
		}
	}))
	defer other.Close()
	second, _ := url.Parse(other.URL)
	for _, basic := range []bool{false, true} {
		want := "Bearer proxy"
		if basic {
			want = "Basic dTpw"
		}
		proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Values("Proxy-Authorization"); len(got) != 1 || got[0] != want {
				t.Errorf("forward proxy received %q, want only %q", got, want)
			}
			http.Redirect(w, r, "http://second.test/", http.StatusFound)
		}))
		first, _ := url.Parse(proxy.URL)
		if basic {
			first.User = url.UserPassword("u", "p")
		}
		c, err := newClient("http://first.test/", RequestOptions{
			Fresh: true, Headers: http.Header{"Proxy-Authorization": {"Bearer proxy"}},
		}, 1, func(req *http.Request) (*url.URL, error) {
			if req.URL.Host == "first.test" {
				return first, nil
			}
			return second, nil
		})
		if err != nil {
			t.Fatal(err)
		}
		s := c.Do(t.Context(), 1, nil)
		c.Close()
		proxy.Close()
		if !s.OK() || s.URL != "http://second.test/" || s.RemoteAddr != second.Host {
			t.Fatalf("proxy redirect failed: %+v", s)
		}
	}
}

func TestClientOmitsProxyFailureText(t *testing.T) {
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "CONNECT" || r.Header.Get("Proxy-Authorization") != "Bearer private" {
			t.Error("missing credentials on CONNECT")
		}
		conn, rw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Error(err)
			return
		}
		defer conn.Close()
		rw.WriteString("HTTP/1.1 407 private\r\nContent-Length: 0\r\n\r\n")
		rw.Flush()
	}))
	defer proxy.Close()
	u, _ := url.Parse(proxy.URL)
	c, err := newClient("https://example.test/", RequestOptions{
		Headers: http.Header{"Proxy-Authorization": {"Bearer private"}},
	}, 1, http.ProxyURL(u))
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if s := c.Do(t.Context(), 1, nil); s.Error == "" || strings.Contains(s.ErrorDetail, "private") {
		t.Fatalf("unexpected proxy failure: %+v", s)
	}
}

// The transport can finish a speculative dial for request 2 after request 2
// has acquired the first socket. Request 3 gets the unused socket from the pool.
func TestClientLateDialFirstUse(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	first, second := make(chan struct{}), make(chan struct{})
	releaseFirst, releaseSecond := make(chan struct{}), make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Query().Get("n") {
		case "1":
			close(first)
			select {
			case <-releaseFirst:
			case <-ctx.Done():
			}
		case "2":
			close(second)
			select {
			case <-releaseSecond:
			case <-ctx.Done():
			}
		}
		io.WriteString(w, r.RemoteAddr)
	}))
	defer server.Close()
	c, err := NewClient(server.URL, RequestOptions{TagParam: "n"}, 2)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	dial := c.transport.DialContext
	var calls atomic.Int32
	c.transport.DialContext = func(dialCtx context.Context, network, address string) (net.Conn, error) {
		if calls.Add(1) == 2 {
			close(releaseFirst)
			select {
			case <-second:
			case <-ctx.Done():
				return nil, ctx.Err()
			}
		}
		return dial(dialCtx, network, address)
	}
	var peers [3]bytes.Buffer
	samples := make(chan Sample, 2)
	go func() { samples <- c.Do(ctx, 1, &peers[0]) }()
	select {
	case <-first:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	go func() { samples <- c.Do(ctx, 2, &peers[1]) }()
	select {
	case <-second:
	case <-ctx.Done():
		t.Fatal(ctx.Err())
	}
	third := c.Do(ctx, 3, &peers[2])
	close(releaseSecond)
	one, two := <-samples, <-samples
	if !one.OK() || !two.OK() || !third.OK() || one.Reused == two.Reused || peers[0].String() != peers[1].String() || peers[1].String() == peers[2].String() {
		t.Fatalf("expected two uses of one socket and one of another: %+v %+v %+v", one, two, third)
	}
	if third.Reused || third.Connect != 0 {
		t.Fatalf("first use of a pooled socket has no setup time: %+v", third)
	}
}

func TestClientBorrowedHTTP2Dial(t *testing.T) {
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	server.EnableHTTP2 = true
	server.StartTLS()
	defer server.Close()
	c := testClient(t, server.URL, RequestOptions{Protocol: "h2"})
	c.transport.TLSClientConfig.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	dial := c.transport.DialContext
	c.transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
		// Force the trace to see a speculative connect, but give the
		// serving socket a different owner as in a multiplexed race.
		trace := httptrace.ContextClientTrace(ctx)
		trace.ConnectStart(network, address)
		trace.ConnectDone(network, address, nil)
		return dial(httptrace.WithClientTrace(ctx, &httptrace.ClientTrace{}), network, address)
	}
	s := c.Do(t.Context(), 1, nil)
	if !s.OK() || s.Reused || s.Connect != 0 || s.TLS != 0 {
		t.Fatalf("expected first acquisition without borrowed setup timings: %+v", s)
	}
}

type waitingWriter <-chan struct{}

func (w waitingWriter) Write(p []byte) (int, error) {
	<-w
	return len(p), nil
}

func TestClientDeadlineAfterBufferedRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Encoding", "gzip")
		z := gzip.NewWriter(w)
		io.WriteString(z, "body")
		z.Close()
	}))
	defer server.Close()
	c := testClient(t, server.URL+"?private=1", RequestOptions{Compression: true})
	ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
	defer cancel()
	s := c.Do(ctx, 1, waitingWriter(ctx.Done()))
	if s.OK() || s.Error != "timeout" || s.Status != 200 || s.Bytes != 4 || s.URL != server.URL {
		t.Fatalf("expected a timed out write with status and byte count: %+v", s)
	}
}

func TestGetRouteUsesPreparedHeadersAndOriginalPool(t *testing.T) {
	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := hits.Add(1)
		if r.Header.Get("X-Test") != "initial" || r.Header.Get("Proxy-Authorization") != "" {
			t.Error("route did not use prepared headers")
		}
		if n == 1 {
			w.Header().Set("Location", "/bad%zz")
			w.WriteHeader(http.StatusFound)
			io.WriteString(w, "abc")
		} else if r.URL.Path != "/original" {
			t.Error("default target changed")
		}
	}))
	defer server.Close()
	headers := http.Header{"X-Test": {"initial"}, "Proxy-Authorization": {"proxy-only"}}
	client, err := NewClient(server.URL+"/original", RequestOptions{Headers: headers}, 1)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	headers.Set("X-Test", "later")
	for _, u := range []string{"https://example.invalid/", "http://user@" + strings.TrimPrefix(server.URL, "http://") + "/"} {
		if _, err := client.GetRoute(t.Context(), u); err == nil {
			t.Fatalf("accepted %s", u)
		}
	}
	first, err := client.GetRoute(t.Context(), server.URL+"/first")
	if err != nil || first.Status != http.StatusFound || first.Error != "" || first.Bytes != 3 || hits.Load() != 1 {
		t.Fatalf("unexpected redirect result %+v %v", first, err)
	}
	second := client.Do(t.Context(), 1, nil)
	if !second.OK() || !second.Reused || hits.Load() != 2 {
		t.Fatalf("did not reuse client %+v", second)
	}
}
