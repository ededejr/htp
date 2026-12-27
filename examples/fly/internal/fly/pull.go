package fly

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/ededejr/htp/examples/fly/internal/probe"
)

// collect retries only reads of the immutable batch. The worker doesn't
// listen until measurement has finished, so early connections can fail.
func (t *tunnel) collect(ctx context.Context, key, region string, p probe.Plan) (probe.Batch, error) {
	budget := time.Duration(p.Count)*p.Timeout + time.Duration(p.Count-1)*p.Interval
	ctx, cancel := context.WithTimeout(ctx, budget+40*time.Second)
	defer cancel()
	for {
		data, retry, err := t.get(ctx, key)
		if !retry {
			if err != nil {
				return probe.Batch{}, err
			}
			batch, err := probe.DecodeBatch(data, region, p.Count)
			if err != nil {
				return probe.Batch{}, err
			}
			// Keep the verified measurements even if the ACK is lost.
			return batch, t.ack(ctx, key)
		}
		select {
		case <-ctx.Done():
			return probe.Batch{}, fmt.Errorf("waiting for private results (check worker image and WireGuard): %w", ctx.Err())
		case <-t.done:
			return probe.Batch{}, errors.New("fly proxy exited before delivery")
		case <-time.After(500 * time.Millisecond):
		}
	}
}

func (t *tunnel) get(ctx context.Context, key string) ([]byte, bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, "http://worker/results", nil)
	if err != nil {
		return nil, false, err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := t.client.Do(req)
	if err != nil {
		return nil, true, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("read worker results: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength < 1 || resp.ContentLength > probe.MaxResultBytes {
		return nil, false, errors.New("invalid worker result size")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, resp.ContentLength))
	if err != nil || int64(len(data)) != resp.ContentLength {
		return nil, true, errors.New("interrupted worker result")
	}
	return data, false, nil
}

func (t *tunnel) ack(ctx context.Context, key string) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://worker/ack", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+key)
	resp, err := t.client.Do(req)
	if err != nil {
		return fmt.Errorf("acknowledge worker results: %w", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("acknowledge worker results: HTTP %d", resp.StatusCode)
	}
	return nil
}
