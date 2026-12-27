package fly

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Fly's log buffer is eventually consistent. Read a fresh snapshot on each
// retry so a delayed record with an older timestamp cannot fall behind a cursor.
// Only repeat reads, never the probe itself.
func (c *Client) logs(ctx context.Context, id, region string, created time.Time, count int) ([]byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Second)
	defer cancel()
	for delay := 250 * time.Millisecond; ; delay = min(delay*2, 2*time.Second) {
		records, err := c.snapshot(ctx, id, region, created)
		if err != nil && !retryLogRead(err) {
			return nil, fmt.Errorf("read Fly logs for %s: %w", id, err)
		}
		if len(records) > count {
			return nil, fmt.Errorf("too many probe samples for %s", id)
		}
		if len(records) == count {
			// Log timestamps describe ingestion. Restore the order on the probe.
			slices.SortFunc(records, func(a, b logRecord) int { return a.start.Compare(b.start) })
			var lines strings.Builder
			for _, r := range records {
				lines.WriteString(r.line)
				lines.WriteByte('\n')
			}
			return []byte(lines.String()), nil
		}
		select {
		case <-ctx.Done():
			if err != nil {
				return nil, fmt.Errorf("read Fly logs for %s: %w", id, errors.Join(err, ctx.Err()))
			}
			return nil, fmt.Errorf("Fly logs for %s contained %d of %d probe samples: %w", id, len(records), count, ctx.Err())
		case <-time.After(delay):
		}
	}
}

func retryLogRead(err error) bool {
	var code statusError
	var transport *url.Error
	if errors.As(err, &code) {
		return code == http.StatusTooManyRequests || code == http.StatusRequestTimeout || code >= 500
	}
	return errors.As(err, &transport) && !errors.Is(err, context.Canceled)
}

type logRecord struct {
	start time.Time
	line  string
}

type logPage struct {
	Data []struct {
		ID         string
		Attributes struct {
			Instance, Region, Message string
			Meta                      struct {
				Event struct{ Provider string }
			}
		}
	}
	Meta struct {
		Next string `json:"next_token"`
	}
}

// The default tail includes startup messages in its 100-entry limit. Page
// forward from creation instead, using Fly's clock for the initial cursor.
func (c *Client) snapshot(ctx context.Context, id, region string, created time.Time) ([]logRecord, error) {
	cursor := strconv.FormatInt(created.Add(-time.Second).UnixNano(), 10)
	var records []logRecord
	seen := make(map[string]string)
	for page := 0; page < 8; page++ {
		var result logPage
		q := url.Values{"instance": {id}, "next_token": {cursor}}
		// The logs endpoint expects the FlyV1 token without a Bearer prefix.
		if err := c.do(ctx, http.MethodGet, c.logsURL+"?"+q.Encode(), c.token, nil, &result); err != nil {
			return nil, err
		}
		for _, entry := range result.Data {
			a := entry.Attributes
			if a.Instance != id || a.Region != region || a.Meta.Event.Provider != "app" {
				continue
			}
			line := strings.TrimSpace(a.Message)
			if !strings.HasPrefix(line, "{") {
				continue // Fly init also writes text to the app stream.
			}
			if prev, ok := seen[entry.ID]; ok {
				if prev != line {
					return nil, errors.New("conflicting Fly log records")
				}
				continue
			}
			var sample struct{ StartedAt time.Time }
			if entry.ID == "" || json.Unmarshal([]byte(line), &sample) != nil || sample.StartedAt.IsZero() {
				return nil, errors.New("invalid probe log record")
			}
			seen[entry.ID] = line
			records = append(records, logRecord{sample.StartedAt, line})
		}
		if result.Meta.Next == "" || result.Meta.Next == cursor || len(result.Data) == 0 {
			return records, nil
		}
		cursor = result.Meta.Next
	}
	return nil, errors.New("too many Fly log pages")
}
