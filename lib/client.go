package lib

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"weak"
)

// RequestOptions controls all requests sent by a Client. OnResponse runs once
// per final response, before copying its body. It must not read or close the
// body and must be safe for concurrent use if Do is called concurrently.
type RequestOptions struct {
	Method       string
	Headers      http.Header
	Body         string
	Timeout      time.Duration
	Fresh        bool
	MaxIdleConns int // HTTP/1.1 idle limit across hosts per transport. Zero uses concurrency.
	Protocol     string
	Compression  bool
	TagParam     string
	OnResponse   func(*http.Response) error `json:"-"`
}

// Sample records one request. FirstByte and Total include redirects. Connection
// details and phase timings refer to the final hop. Zero means a phase was not
// observed. Bytes counts body bytes delivered after any automatic decompression.
// With ViaProxy, RemoteAddr and IPFamily identify the proxy peer. URL omits
// credentials, fragments and, on transport or output failure, query parameters.
type Sample struct {
	StartedAt   time.Time     `json:"startedAt"`
	URL         string        `json:"url"`
	Status      int           `json:"status"`
	StatusText  string        `json:"-"`
	Headers     http.Header   `json:"-"`
	Protocol    string        `json:"protocol,omitempty"`
	Bytes       int64         `json:"bytes"`
	FirstByte   time.Duration `json:"firstByteNs,omitempty"`
	Total       time.Duration `json:"totalNs"`
	DNS         time.Duration `json:"dnsNs,omitempty"`
	Connect     time.Duration `json:"connectNs,omitempty"`
	TLS         time.Duration `json:"tlsNs,omitempty"`
	Reused      bool          `json:"reused"`
	RemoteAddr  string        `json:"remoteAddr,omitempty"`
	IPFamily    string        `json:"ipFamily,omitempty"`
	ViaProxy    bool          `json:"viaProxy,omitempty"`
	CFRay       string        `json:"cfRay,omitempty"`
	CacheStatus string        `json:"cacheStatus,omitempty"`
	Error       string        `json:"error,omitempty"`
	ErrorDetail string        `json:"errorDetail,omitempty"`
}

// OK reports whether a 2xx response was fully received and written.
func (s Sample) OK() bool {
	return s.Error == "" && s.Status >= 200 && s.Status < 300
}

// Client owns a connection pool and an immutable request template.
type Client struct {
	epoch       time.Time
	transport   *clientTransport
	template    *http.Request
	opts        RequestOptions
	summaryOnly bool
	routeGET    bool
}

// net/http can put a speculative dial into the idle pool before any request
// uses it. Track first acquisition on the socket itself. A weak owner keeps
// an idle socket from retaining the initiating trace and its callbacks.
type measuredConn struct {
	net.Conn
	used  atomic.Bool
	owner weak.Pointer[httptrace.ClientTrace]
}

// acquire distinguishes first use from dialing. In HTTP/2 another request
// can acquire the connection first, even while its own dial is in flight.
func acquire(info httptrace.GotConnInfo, trace *httptrace.ClientTrace) (reused, ownDial bool) {
	conn := info.Conn
	for {
		switch c := conn.(type) {
		case *tls.Conn:
			conn = c.NetConn()
		case *measuredConn:
			reused = c.used.Swap(true)
			return reused, !reused && !info.Reused && trace != nil && c.owner.Value() == trace
		default:
			// The strict HTTP/2 proxy dialer bypasses DialContext.
			return info.Reused, false
		}
	}
}

type clientTransport struct {
	*http.Transport
	strictH2   bool
	proxyAuth  *proxyAuth
	tunnelOnce sync.Once
	tunnel     *http.Transport
}

// Redirects can switch proxies or bypass them. Bind explicit credentials
// to the first HTTP proxy and let net/http handle proxy URL credentials.
type proxyAuth struct {
	proxy  *url.URL
	header http.Header
}

func (a *proxyAuth) matches(proxy *url.URL) bool {
	return proxy != nil && proxy.User == nil && SameOrigin(a.proxy, proxy)
}

func (a *proxyAuth) connectHeader(_ context.Context, proxy *url.URL, _ string) (http.Header, error) {
	if a.matches(proxy) {
		return a.header.Clone(), nil
	}
	return nil, nil
}

func (t *clientTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if t.proxyAuth != nil && req.URL.Scheme == "http" {
		// Only a forward proxy receives the header on the request itself.
		// Keep the original request clean for redirects.
		proxy, err := t.Proxy(req)
		if err == nil && t.proxyAuth.matches(proxy) {
			req = req.Clone(req.Context())
			req.Header["Proxy-Authorization"] = t.proxyAuth.header.Values("Proxy-Authorization")
		}
	}
	if t.strictH2 && t.Proxy != nil {
		proxy, err := t.Proxy(req)
		if err == nil && proxy != nil && proxy.Scheme == "https" {
			// net/http normally applies the same TLS config to the proxy and
			// the origin. CONNECT needs HTTP/1.1 on the outer TLS connection.
			// Only that first dial uses this separate, verified TLS config.
			// The inner handshake still runs the strict h2 check before sending.
			t.tunnelOnce.Do(func() {
				t.tunnel = t.Transport.Clone()
				// ProxyFromEnvironment uses a single HTTPS proxy. Pin this dialer
				// to that proxy so it can never be used for a direct connection.
				t.tunnel.Proxy = http.ProxyURL(proxy)
				t.tunnel.DialTLSContext = (&tls.Dialer{
					NetDialer: &net.Dialer{Timeout: t.TLSHandshakeTimeout},
					Config:    &tls.Config{RootCAs: t.TLSClientConfig.RootCAs},
				}).DialContext
			})
			return t.tunnel.RoundTrip(req)
		}
	}
	return t.Transport.RoundTrip(req)
}

func (t *clientTransport) CloseIdleConnections() {
	t.Transport.CloseIdleConnections()
	if t.tunnel != nil {
		t.tunnel.CloseIdleConnections()
	}
}

var errHTTP2 = errors.New("HTTP/2 over TLS required")

// ValidateTarget checks the request template independently of the machine
// that will send it. NewClient also checks the local proxy configuration.
func (opts RequestOptions) ValidateTarget(target string) error {
	_, err := opts.template(target)
	return err
}

// Resolve the initial route during preflight too. In particular, Go may
// reject HTTP_PROXY for one side of a comparison in a CGI environment.
func (opts RequestOptions) prepare(target string, proxy func(*http.Request) (*url.URL, error)) (*http.Request, *proxyAuth, error) {
	req, err := opts.template(target)
	if err != nil {
		return nil, nil, err
	}
	first, err := checkedProxy(proxy(req))
	if err != nil {
		return nil, nil, err
	}
	values := req.Header.Values("Proxy-Authorization")
	req.Header.Del("Proxy-Authorization")
	if len(values) == 0 || first == nil || first.User != nil || (first.Scheme != "http" && first.Scheme != "https") {
		return req, nil, nil
	}
	return req, &proxyAuth{proxy: first, header: http.Header{"Proxy-Authorization": values}}, nil
}

// Unknown proxy schemes can fall through to a plaintext HTTP forward.
func checkedProxy(proxy *url.URL, err error) (*url.URL, error) {
	if err != nil || proxy != nil && !validAuthority(proxy) {
		return nil, errors.New("cannot select proxy for target")
	}
	if proxy == nil {
		return nil, nil
	}
	switch proxy.Scheme {
	case "http", "https", "socks5", "socks5h":
		return proxy, nil
	}
	return nil, errors.New("unsupported proxy scheme")
}

// net/url accepts ports outside the TCP range and some bytes that net/http
// would silently replace with an empty Host on HTTP/1.1.
func validAuthority(u *url.URL) bool {
	host := u.Hostname()
	if host == "" || strings.ContainsAny(host, "<>\"[]") {
		return false
	}
	if strings.Contains(host, ":") != strings.HasPrefix(u.Host, "[") {
		return false
	}
	if port := u.Port(); port != "" {
		n, err := strconv.ParseUint(port, 10, 16)
		return err == nil && n > 0
	}
	return !strings.HasSuffix(u.Host, ":")
}

// RFC 9110 section 5.1 requires a token for each field name.
var headerName = regexp.MustCompile("^[!#$%&'*+.^_`|~0-9A-Za-z-]+$")

func setRequestHeaders(req *http.Request, headers http.Header) error {
	h := req.Header
	for name, values := range headers {
		if !headerName.MatchString(name) {
			return errors.New("invalid request header name")
		}
		for _, value := range values {
			if strings.ContainsFunc(value, func(r rune) bool { return r < ' ' && r != '\t' || r == 0x7f }) {
				return errors.New("invalid request header value")
			}
			h.Add(name, value)
		}
	}
	// Go derives framing from the body. Reject overrides it would ignore.
	if len(h.Values("Transfer-Encoding")) > 0 || len(h.Values("Trailer")) > 0 {
		return errors.New("htp does not support Transfer-Encoding or Trailer request headers")
	}
	if lengths := h.Values("Content-Length"); len(lengths) > 0 {
		if len(lengths) != 1 || lengths[0] != strconv.FormatInt(req.ContentLength, 10) {
			return errors.New("provide a single Content-Length matching the request body size in bytes")
		}
	}
	if len(h.Values("User-Agent")) > 1 {
		return errors.New("provide at most one User-Agent header")
	}
	if hosts := h.Values("Host"); len(hosts) > 0 {
		u, err := url.Parse("http://" + hosts[0])
		if len(hosts) != 1 || err != nil || u.Host != hosts[0] || !validAuthority(u) {
			return errors.New("expected a single Host header with a hostname and optional port")
		}
		req.Host = hosts[0]
		h.Del("Host")
	}
	return nil
}

func (opts RequestOptions) template(target string) (*http.Request, error) {
	if opts.Timeout < 0 {
		return nil, errors.New("timeout cannot be negative")
	}
	if opts.MaxIdleConns < 0 {
		return nil, errors.New("max idle connections must be nonnegative")
	}
	if opts.Fresh && opts.MaxIdleConns != 0 {
		return nil, errors.New("cannot combine fresh requests with a custom idle pool")
	}
	if opts.Method == "" && opts.Body != "" {
		opts.Method = http.MethodPost
	}
	// NewRequest strips an empty port. Validate the supplied authority
	// before it can silently switch to the scheme's default port.
	u, err := url.Parse(target)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || !validAuthority(u) {
		return nil, errors.New("expected an HTTP or HTTPS URL with a host and optional port from 1 to 65535")
	}
	req, err := http.NewRequest(opts.Method, target, strings.NewReader(opts.Body))
	if err != nil {
		return nil, err
	}
	if strings.Contains(req.URL.RawQuery, " ") {
		return nil, errors.New("escape spaces in the query string as %20 or +")
	}
	switch opts.Protocol {
	case "", "auto", "http/1.1":
	case "h2":
		if req.URL.Scheme != "https" {
			return nil, errHTTP2
		}
	default:
		return nil, fmt.Errorf("invalid protocol %q, expected auto, http/1.1 or h2", opts.Protocol)
	}
	if err := setRequestHeaders(req, opts.Headers); err != nil {
		return nil, err
	}
	if opts.Body != "" && req.Header.Get("Content-Type") == "" {
		req.Header.Set("Content-Type", "application/json")
	}
	if opts.TagParam != "" {
		query, err := url.ParseQuery(req.URL.RawQuery)
		if err != nil {
			return nil, errors.New("cannot tag a malformed query string")
		}
		if query.Has(opts.TagParam) {
			query.Del(opts.TagParam)
			req.URL.RawQuery = query.Encode()
		}
		if req.URL.RawQuery != "" {
			req.URL.RawQuery += "&"
		}
		req.URL.RawQuery += url.QueryEscape(opts.TagParam) + "="
	}
	return req, nil
}

// NewClient validates the target and sizes the connection pool. The default
// timeout is 10 seconds, including redirects and body reads.
func NewClient(target string, opts RequestOptions, concurrency int) (*Client, error) {
	return newClient(target, opts, concurrency, http.ProxyFromEnvironment)
}

func newClient(target string, opts RequestOptions, concurrency int, proxy func(*http.Request) (*url.URL, error)) (*Client, error) {
	if concurrency < 1 {
		return nil, errors.New("connections must be at least 1")
	}
	if opts.Timeout == 0 {
		opts.Timeout = 10 * time.Second
	}
	req, auth, err := opts.prepare(target, proxy)
	if err != nil {
		return nil, err
	}
	dialer := &net.Dialer{Timeout: opts.Timeout, KeepAlive: 30 * time.Second}
	idle := opts.MaxIdleConns
	if idle == 0 {
		idle = concurrency
	}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			conn, err := dialer.DialContext(ctx, network, addr)
			if err != nil {
				return nil, err
			}
			return &measuredConn{Conn: conn, owner: weak.Make(httptrace.ContextClientTrace(ctx))}, nil
		},
		Proxy:                 proxy,
		TLSClientConfig:       &tls.Config{},
		TLSHandshakeTimeout:   opts.Timeout,
		ExpectContinueTimeout: time.Second,
		MaxConnsPerHost:       concurrency,
		MaxIdleConns:          idle,
		MaxIdleConnsPerHost:   concurrency,
		IdleConnTimeout:       90 * time.Second,
		DisableCompression:    !opts.Compression,
		DisableKeepAlives:     opts.Fresh,
		ForceAttemptHTTP2:     opts.Protocol != "http/1.1",
	}
	if opts.Protocol == "h2" {
		// Reject fallback before sending a request, including non-idempotent bodies.
		transport.TLSClientConfig.VerifyConnection = func(cs tls.ConnectionState) error {
			if cs.NegotiatedProtocol != "h2" {
				return errHTTP2
			}
			return nil
		}
	}
	tr := &clientTransport{Transport: transport, strictH2: opts.Protocol == "h2", proxyAuth: auth}
	if auth != nil {
		tr.GetProxyConnectHeader = auth.connectHeader
	}
	return &Client{
		epoch:     time.Now(),
		transport: tr,
		template:  req,
		opts:      opts,
	}, nil
}

// Close releases idle connections. Call it after all requests have completed.
func (c *Client) Close() {
	c.transport.CloseIdleConnections()
}

// SameOrigin compares validated HTTP URLs by scheme, hostname and effective port.
func SameOrigin(a, b *url.URL) bool {
	port := func(u *url.URL) string {
		if p := u.Port(); p != "" {
			return strings.TrimLeft(p, "0")
		}
		if u.Scheme == "https" {
			return "443"
		}
		return "80"
	}
	host := func(u *url.URL) string {
		h := u.Hostname()
		if strings.Contains(h, ":") {
			if addr, err := netip.ParseAddr(h); err == nil {
				return addr.String()
			}
			return h
		}
		// Avoid folding distinct Unicode names or case-sensitive IPv6 zones.
		for _, r := range h {
			if r > 127 || r == '%' {
				return h
			}
		}
		return strings.ToLower(h)
	}
	return a.Scheme == b.Scheme && host(a) == host(b) && port(a) == port(b)
}

// GetRoute measures one GET on the same origin without following redirects.
// It shares the original connection pool, leaving the default target unchanged.
func (c *Client) GetRoute(ctx context.Context, target string) (Sample, error) {
	// Another spelling of the same origin can change NO_PROXY matching.
	req, _, err := (RequestOptions{Protocol: c.opts.Protocol}).prepare(target, c.transport.Proxy)
	if err != nil {
		return Sample{}, err
	}
	if c.template.Method != http.MethodGet || req.URL.User != nil || !SameOrigin(c.template.URL, req.URL) || c.opts.Body != "" || c.opts.TagParam != "" {
		return Sample{}, errors.New("expected an untagged, bodyless GET on the same origin")
	}
	req.Header = c.template.Header
	if c.template.Host != c.template.URL.Host {
		req.Host = c.template.Host
	}
	route := *c
	route.template, route.routeGET = req, true
	return route.Do(ctx, 0, nil), nil
}

// Do streams the response to body, or discards it when body is nil. Concurrent
// callers may share a Client. Only tagged requests use sequence.
// After a change of origin only bodyless GET and HEAD redirects are allowed,
// without the original headers, credentials or Referer.
func (c *Client) Do(ctx context.Context, sequence int, body io.Writer) Sample {
	ctx, cancel := context.WithTimeout(ctx, c.opts.Timeout)
	defer cancel()

	var req *http.Request
	if c.summaryOnly && c.opts.TagParam == "" {
		// Only unobserved, untagged attempts share the immutable URL and headers.
		req = c.template.WithContext(ctx)
	} else {
		req = c.template.Clone(ctx)
	}
	if c.opts.Body != "" {
		// NewRequest captures a strings.Reader, so replay cannot fail.
		req.Body, _ = req.GetBody()
	}
	if c.opts.TagParam != "" {
		req.URL.RawQuery += strconv.Itoa(sequence)
	}
	transport := c.transport
	if c.opts.Fresh {
		// DisableKeepAlives alone still allows concurrent HTTP/2 requests
		// to acquire the same connection before its first stream starts.
		transport = &clientTransport{Transport: transport.Clone(), strictH2: transport.strictH2, proxyAuth: transport.proxyAuth}
		defer transport.CloseIdleConnections()
	}
	start := time.Now()
	trace := &hopTrace{}
	*req = *req.WithContext(httptrace.WithClientTrace(ctx, trace.hooks(start, c.summaryOnly)))
	client := http.Client{Transport: transport}
	crossedOrigin := false
	client.CheckRedirect = func(next *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		if c.opts.Protocol == "h2" && next.URL.Scheme != "https" {
			return errHTTP2
		}
		if (next.URL.Scheme != "http" && next.URL.Scheme != "https") || !validAuthority(next.URL) || strings.Contains(next.URL.RawQuery, " ") {
			return errors.New("invalid redirect location")
		}
		if via[len(via)-1].URL.Scheme == "https" && next.URL.Scheme == "http" {
			return errors.New("refusing redirect from HTTPS to HTTP")
		}
		// net/http copies the original headers on every hop, including
		// redirects back to the first origin. Host and URL auth live separately.
		first := via[0]
		crossedOrigin = crossedOrigin || !SameOrigin(first.URL, next.URL)
		if crossedOrigin {
			if (next.Method != http.MethodGet && next.Method != http.MethodHead) || (next.Body != nil && next.Body != http.NoBody) {
				return errors.New("refusing cross-origin redirect with a body or method other than GET or HEAD")
			}
			clear(next.Header)
			next.Host = ""
			next.URL.User = nil
		} else {
			if first.Host != first.URL.Host {
				next.Host = first.Host
			}
			// Go can strip credentials on a different spelling of the same
			// IPv6 address. Restore explicit values only on a trusted chain.
			for _, key := range []string{"Authorization", "Cookie", "Cookie2"} {
				if values := first.Header[key]; len(values) > 0 {
					next.Header[key] = values
				}
			}
		}
		if transport.Proxy != nil {
			if _, err := checkedProxy(transport.Proxy(next)); err != nil {
				return err
			}
		}
		// Use a separate trace for each hop. Earlier dials may still be finishing.
		trace = &hopTrace{}
		*next = *next.WithContext(httptrace.WithClientTrace(ctx, trace.hooks(start, c.summaryOnly)))
		req = next
		return nil
	}

	var resp *http.Response
	var err error
	if c.routeGET {
		// Client.Do parses Location even with ErrUseLastResponse. A malformed
		// redirect is still a measurable response at the requested route.
		resp, err = transport.RoundTrip(req)
		if err != nil {
			err = &url.Error{Op: req.Method, Err: err}
		}
	} else {
		resp, err = client.Do(req)
	}
	s := trace.snapshot()
	s.StartedAt = start.UTC()
	if c.routeGET {
		// Durations use the monotonic clock. Anchor route starts to a single
		// UTC reading too, so wall-clock corrections cannot create overlaps.
		s.StartedAt = c.epoch.Add(start.Sub(c.epoch)).UTC()
	}
	if resp != nil {
		s.Status = resp.StatusCode
		if !c.summaryOnly {
			s.StatusText, s.Protocol, s.Headers = resp.Status, resp.Proto, resp.Header
			s.CFRay = resp.Header.Get("CF-Ray")
			s.CacheStatus = resp.Header.Get("CF-Cache-Status")
		}
	}
	if err == nil {
		if c.opts.OnResponse != nil {
			err = c.opts.OnResponse(resp)
			if err != nil {
				s.Error = "output"
			}
		}
		// After a 101 the body is a live upgraded socket. It has no HTTP
		// message boundary and is no longer covered by the request deadline.
		if err == nil && resp.StatusCode != http.StatusSwitchingProtocols {
			if body == nil {
				s.Bytes, err = io.Copy(io.Discard, resp.Body)
			} else {
				out := &responseOutput{Writer: body}
				s.Bytes, err = io.Copy(out, resp.Body)
				if out.failed {
					s.Error = "output"
				}
			}
		}
		if closeErr := resp.Body.Close(); err == nil {
			err = closeErr
		}
	}
	finished := time.Now()
	s.Total = finished.Sub(start)
	// Buffered decoding and writes may complete without another network read.
	// Check the completion instant even if the timer has not fired yet.
	if err == nil {
		if ctx.Err() == context.Canceled {
			err = context.Canceled
		} else if deadline, ok := ctx.Deadline(); ok && !finished.Before(deadline) {
			err = context.DeadlineExceeded
		}
	}
	if c.summaryOnly && err == nil {
		return s
	}
	target := *req.URL
	target.User, target.Fragment, target.RawFragment = nil, "", ""
	// ProxyFromEnvironment is stable for the process. Resolve the final hop
	// after redirects, including on pooled connections and NO_PROXY bypasses.
	if transport.Proxy != nil {
		proxy, proxyErr := transport.Proxy(req)
		s.ViaProxy = proxyErr == nil && proxy != nil
		// A failed tunnel handshake never reaches GotConn. Its outer and
		// inner setup phases cannot be attributed to the serving connection.
		if s.ViaProxy && transport.strictH2 && proxy.Scheme == "https" {
			s.DNS, s.Connect, s.TLS = 0, 0, 0
		}
	}
	if err != nil {
		target.RawQuery, target.ForceQuery = "", false
		// Response metadata and malformed trailers can echo request secrets.
		s.CFRay, s.CacheStatus = "", ""
		if s.Error == "" {
			s.Error = requestError(err, s.Status != 0)
		}
		// net/http wraps transport failures with the request URL, including
		// credentials and query parameters that do not belong in diagnostics.
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
			// net/http quotes the entire malformed Location in an untyped
			// parse error, including relative paths and scheme-relative URLs.
			if strings.HasPrefix(err.Error(), "failed to parse Location header") {
				s.Error = "redirect"
				err = errors.New("invalid redirect location")
			} else if s.Error == "request" {
				// Untyped protocol errors can quote a rejected header value
				// or a proxy's arbitrary CONNECT response.
				err = errors.New("HTTP request failed")
			} else if strings.Contains(err.Error(), "//") || strings.Contains(err.Error(), "?") {
				err = errors.New("request failed, URL omitted")
			}
		}
		if s.Error == "body" && err != io.ErrUnexpectedEOF {
			s.ErrorDetail = "failed to read response body"
		} else {
			s.ErrorDetail = err.Error()
		}
	}
	s.URL = target.String()
	return s
}

// Distinguish a broken output stream from an incomplete download.
type responseOutput struct {
	io.Writer
	failed bool
}

func (w *responseOutput) Write(p []byte) (int, error) {
	n, err := w.Writer.Write(p)
	w.failed = err != nil || n != len(p)
	return n, err
}

func requestError(err error, hasResponse bool) string {
	var netErr net.Error
	var dnsErr *net.DNSError
	var certErr *tls.CertificateVerificationError
	var tlsErr tls.RecordHeaderError
	var opErr *net.OpError
	var urlErr *url.Error
	switch {
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &netErr) && netErr.Timeout():
		return "timeout"
	case errors.Is(err, errHTTP2):
		return "protocol"
	case errors.As(err, &dnsErr):
		return "dns"
	case errors.As(err, &certErr), errors.As(err, &tlsErr), errors.Is(err, http.ErrSchemeMismatch):
		return "tls"
	case errors.As(err, &opErr), errors.Is(err, io.EOF):
		return "connection"
	case hasResponse && errors.As(err, &urlErr):
		return "redirect"
	case hasResponse:
		return "body"
	default:
		return "request"
	}
}

// Trace callbacks may overlap or arrive after RoundTrip returns. Only publish a
// snapshot, and match parallel TCP attempts by address (Happy Eyeballs).
type hopTrace struct {
	mu        sync.Mutex
	firstByte time.Duration
	reused    bool
	*hopDetails
}

type hopDetails struct {
	sample             Sample
	dnsStart, tlsStart time.Time
	dials              map[string]time.Time
	connected          string
	acquired           bool
	handshakes         int
}

func (t *hopTrace) snapshot() Sample {
	t.mu.Lock()
	defer t.mu.Unlock()
	s := Sample{FirstByte: t.firstByte, Reused: t.reused}
	if t.hopDetails != nil {
		s = t.sample
		s.FirstByte = t.firstByte
		s.Reused = t.reused
	}
	return s
}

func (t *hopTrace) hooks(start time.Time, summaryOnly bool) *httptrace.ClientTrace {
	firstByte := func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		if t.firstByte == 0 {
			t.firstByte = time.Since(start)
		}
	}
	if summaryOnly {
		return &httptrace.ClientTrace{
			GotConn: func(info httptrace.GotConnInfo) {
				t.mu.Lock()
				defer t.mu.Unlock()
				t.reused, _ = acquire(info, nil)
			},
			GotFirstResponseByte: firstByte,
		}
	}
	t.hopDetails = &hopDetails{}
	var hooks httptrace.ClientTrace
	hooks = httptrace.ClientTrace{
		DNSStart: func(httptrace.DNSStartInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.dnsStart = time.Now()
		},
		DNSDone: func(httptrace.DNSDoneInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if !t.acquired && !t.dnsStart.IsZero() {
				t.sample.DNS = time.Since(t.dnsStart)
			}
		},
		ConnectStart: func(_, addr string) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if t.dials == nil {
				t.dials = make(map[string]time.Time)
			}
			t.dials[addr] = time.Now()
		},
		ConnectDone: func(_, addr string, err error) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if at, ok := t.dials[addr]; !t.acquired && ok && err == nil && t.sample.Connect == 0 {
				t.sample.Connect = time.Since(at)
				t.connected = addr
			}
			delete(t.dials, addr)
		},
		TLSHandshakeStart: func() {
			t.mu.Lock()
			defer t.mu.Unlock()
			t.handshakes++
			t.tlsStart = time.Now()
		},
		TLSHandshakeDone: func(tls.ConnectionState, error) {
			t.mu.Lock()
			defer t.mu.Unlock()
			if !t.acquired && !t.tlsStart.IsZero() {
				t.sample.TLS = time.Since(t.tlsStart)
			}
		},
		GotConn: func(info httptrace.GotConnInfo) {
			t.mu.Lock()
			defer t.mu.Unlock()
			reused, ownDial := acquire(info, &hooks)
			t.reused = reused
			// Freeze setup timings at acquisition. Callbacks lack a
			// connection ID, so omit ambiguous phases on transport retry.
			if t.acquired || !ownDial {
				t.sample.DNS, t.sample.Connect, t.sample.TLS = 0, 0, 0
			} else if t.handshakes > 1 {
				t.sample.TLS = 0
			}
			t.acquired = true
			addr := info.Conn.RemoteAddr()
			t.sample.RemoteAddr = addr.String()
			if t.connected != t.sample.RemoteAddr {
				t.sample.Connect = 0
			}
			if tcp, ok := addr.(*net.TCPAddr); ok {
				t.sample.IPFamily = "ipv6"
				if tcp.IP.To4() != nil {
					t.sample.IPFamily = "ipv4"
				}
			}
		},
		GotFirstResponseByte: firstByte,
	}
	return &hooks
}
