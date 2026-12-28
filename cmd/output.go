package cmd

import (
	"context"
	"errors"
	"io"
	"sync"

	"github.com/ededejr/htp/lib"
)

// ExitOutputLimit means that an explicit output budget was exceeded.
// Discard both streams, even if they contain some complete records.
const ExitOutputLimit = 3

var errOutputLimit = errors.New("output exceeds byte limit")

// OutputLimit shares one byte budget across stdout and stderr. The two
// pipes of a subprocess can be drained concurrently.
type OutputLimit struct {
	mu        sync.Mutex
	remaining int
	cancel    context.CancelFunc
}

// LimitOutput cancels the producer on overflow. Check Exceeded after it exits,
// since the producer may report a broken pipe or ignore a diagnostic failure.
func LimitOutput(maxBytes int, cancel context.CancelFunc) *OutputLimit {
	return &OutputLimit{remaining: maxBytes, cancel: cancel}
}

// Exceeded reports whether a write would have exceeded the limit.
func (l *OutputLimit) Exceeded() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.remaining < 0
}

// Writer charges writes to this limit before forwarding to dst.
func (l *OutputLimit) Writer(dst io.Writer) io.Writer {
	return limitedWriter{dst, l}
}

type limitedWriter struct {
	dst   io.Writer
	limit *OutputLimit
}

func (w limitedWriter) Write(data []byte) (int, error) {
	if err := w.limit.reserve(len(data), true); err != nil {
		return 0, err
	}
	return w.dst.Write(data)
}

// JSON escaping can expand a header several times over. Check a lower bound
// before the encoder allocates, then charge the actual encoded bytes in Write.
func (w limitedWriter) checkSample(s lib.Sample) error {
	return w.limit.reserve(len(s.URL)+len(s.CFRay)+len(s.CacheStatus)+len(s.ErrorDetail), false)
}

func (l *OutputLimit) reserve(n int, charge bool) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	if n > l.remaining {
		l.remaining = -1
		l.cancel()
		return errOutputLimit
	}
	if charge {
		l.remaining -= n
	}
	return nil
}
