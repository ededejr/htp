package lib

import (
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// MaxRouteRequests limits the total attempts across all passes of one list.
const MaxRouteRequests = 3000

// ReadRoutes reads up to 256 KiB, keeping one URL per nonblank line.
func ReadRoutes(r io.Reader) ([]string, error) {
	const limit = 256 << 10
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) > limit {
		return nil, errors.New("URL list exceeds 256 KiB")
	}
	var urls []string
	for line := range strings.Lines(string(data)) {
		if target := strings.TrimSpace(line); target != "" {
			urls = append(urls, target)
		}
	}
	return urls, nil
}

// ValidateRoutes checks the entire list before the first GET. Errors identify
// the route by position so a rejected URL cannot expose credentials.
func ValidateRoutes(urls []string, protocol string) error {
	if len(urls) == 0 {
		return errors.New("provide at least one URL")
	}
	var origin *url.URL
	opts := RequestOptions{Protocol: protocol}
	for i, target := range urls {
		req, err := opts.template(target)
		if err != nil || !utf8.ValidString(target) || target != strings.TrimSpace(target) ||
			req.URL.User != nil || strings.Contains(target, "#") {
			return fmt.Errorf("invalid HTTP(S) URL or protocol for route %d", i+1)
		}
		if i == 0 {
			origin = req.URL
		} else if !sameOrigin(origin, req.URL) {
			return errors.New("all routes must share a scheme, host and port")
		}
	}
	return nil
}

// RouteInterval rounds the minimum spacing between GET starts up to a nanosecond.
func RouteInterval(rate float64) (time.Duration, error) {
	if math.IsNaN(rate) || rate < 1.0/900 || rate > 1e9 {
		return 0, errors.New("invalid route rate")
	}
	return time.Duration(math.Ceil(float64(time.Second) / rate)), nil
}

// OrderedRoutes returns the requested passes or nil for an invalid total.
// A nonzero seed shuffles each pass independently and reproducibly.
func OrderedRoutes(urls []string, passes int, seed uint64) []string {
	if len(urls) == 0 || passes < 1 || passes > MaxRouteRequests/len(urls) {
		return nil
	}
	routes := slices.Repeat(urls, passes)
	if seed != 0 {
		rng := rand.New(rand.NewPCG(seed, 0))
		for pass := range slices.Chunk(routes, len(urls)) {
			rng.Shuffle(len(pass), func(i, j int) { pass[i], pass[j] = pass[j], pass[i] })
		}
	}
	return routes
}

// RouteGuard tracks consecutive failures across passes of one list.
type RouteGuard struct{ consecutive int }

// Stop reports whether a refusal, throttling or four consecutive server or
// transport failures should end the run after this sample.
func (g *RouteGuard) Stop(s Sample) bool {
	if s.Status == http.StatusTooManyRequests || s.Status == http.StatusForbidden {
		return true
	}
	if s.Error != "" || s.Status >= 500 {
		g.consecutive++
	} else {
		g.consecutive = 0
	}
	return g.consecutive >= 4
}
