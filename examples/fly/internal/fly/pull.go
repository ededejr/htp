package fly

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/ededejr/htp/examples/fly/internal/probe"
)

var errInterrupted = errors.New("interrupted worker result")

// collect retries delivery on the same Machine. After receiving confirmation
// of the upload, it retries only reads of the immutable result.
func (t *tunnel) collect(ctx context.Context, key, region string, p probe.Plan) (probe.Batch, error) {
	if p.Private() {
		if err := t.upload(ctx, key, p); err != nil {
			return probe.Batch{}, err
		}
	}
	ctx, cancel := context.WithTimeout(ctx, p.Budget()+40*time.Second)
	defer cancel()
	reason := "waiting for private results (check worker image and WireGuard)"
	var stopRetries context.CancelFunc
	for {
		data, retry, err := t.get(ctx, key, p.Private())
		if errors.Is(err, errInterrupted) && stopRetries == nil {
			// A partial result proves measurement has finished. Further
			// interruptions cannot extend the worker's 45-second lifetime.
			ctx, stopRetries = context.WithTimeout(ctx, 45*time.Second)
			defer stopRetries()
			reason = errInterrupted.Error()
		}
		if err != nil && ctx.Err() != nil {
			return probe.Batch{}, fmt.Errorf("%s: %w", reason, ctx.Err())
		}
		if !retry {
			if err != nil {
				return probe.Batch{}, err
			}
			batch, err := p.Decode(data, region)
			if err != nil {
				return probe.Batch{}, err
			}
			// Keep the verified measurements even if the ACK is lost.
			return batch, t.ack(ctx, key)
		}
		if err := t.retry(ctx, reason); err != nil {
			return probe.Batch{}, err
		}
	}
}

func (t *tunnel) retry(ctx context.Context, reason string) error {
	select {
	case <-time.After(500 * time.Millisecond):
		return nil
	case <-ctx.Done():
	case <-t.done:
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", reason, err)
	}
	return errors.New("fly proxy exited before delivery")
}

func (t *tunnel) upload(ctx context.Context, key string, p probe.Plan) error {
	body, err := json.Marshal(p)
	if err != nil || len(body) > probe.MaxPlanBytes {
		return errors.New("invalid private plan size or encoding")
	}
	ctx, cancel := context.WithTimeout(ctx, 45*time.Second)
	defer cancel()
	for {
		req, err := http.NewRequestWithContext(ctx, http.MethodPut, "http://worker/plan", bytes.NewReader(body))
		if err != nil {
			return err
		}
		req.Header.Set("Authorization", "Bearer "+key)
		req.Header.Set("Content-Type", "application/json")
		resp, err := t.client.Do(req)
		if err != nil {
			// The worker may still be starting or the reply may be lost.
			if err := t.retry(ctx, "sending private plan (check worker image and WireGuard)"); err != nil {
				return err
			}
			continue
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusNoContent {
			return fmt.Errorf("send private plan: HTTP %d", resp.StatusCode)
		}
		return nil
	}
}

func (t *tunnel) get(ctx context.Context, key string, privatePlan bool) ([]byte, bool, error) {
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
	if privatePlan && resp.StatusCode == http.StatusAccepted {
		return nil, true, nil
	}
	if resp.StatusCode == http.StatusRequestEntityTooLarge {
		return nil, false, probe.ErrResultsTooLarge
	}
	if resp.StatusCode != http.StatusOK {
		return nil, false, fmt.Errorf("read worker results: HTTP %d", resp.StatusCode)
	}
	if resp.ContentLength < 1 || resp.ContentLength > probe.MaxResultBytes {
		return nil, false, errors.New("invalid worker result size")
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, resp.ContentLength))
	if err != nil || int64(len(data)) != resp.ContentLength {
		return nil, true, errInterrupted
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
		return privateHTTPError(ctx, "acknowledge worker results", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("acknowledge worker results: HTTP %d", resp.StatusCode)
	}
	return nil
}
