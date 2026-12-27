// Package fly runs probes on disposable Fly Machines.
package fly

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"time"

	"github.com/ededejr/htp/examples/fly/internal/probe"
)

// Client runs independent probes concurrently against one Fly app.
type Client struct {
	machinesURL string
	app         string
	image       string
	token       string
	http        *http.Client
}

var (
	validName   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	validRegion = regexp.MustCompile(`^[a-z]{3}$`)
)

// encoding/json normally accepts the last value for a repeated key. Treat a
// repeated or mistyped field as missing, so an ambiguous ID cannot authorize a
// deletion and a unique ID still permits cleanup after a placement failure.
type machineField[T string | bool] struct {
	value T
	seen  bool
}

func (f *machineField[T]) UnmarshalJSON(data []byte) error {
	if f.seen {
		var zero T
		f.value = zero
		return nil
	}
	f.seen = true
	// The enclosing object is valid JSON. A wrong field type must not
	// prevent decoding another field needed for cleanup.
	if err := json.Unmarshal(data, &f.value); err != nil {
		var zero T
		f.value = zero
	}
	return nil
}

// New targets an existing app. Its Machines inherit the app's secrets, so use
// a dedicated app and a trusted image containing /htp-worker.
func New(app, image, token string) (*Client, error) {
	if !validName.MatchString(app) {
		return nil, errors.New("invalid Fly app name")
	}
	if strings.TrimSpace(image) == "" {
		return nil, errors.New("Fly image is required")
	}
	if strings.TrimSpace(token) == "" || strings.ContainsAny(token, "\r\n") {
		return nil, errors.New("a valid Fly API token is required")
	}
	return &Client{
		machinesURL: "https://api.machines.dev/v1/apps/" + app + "/machines",
		app:         app,
		image:       image,
		token:       token,
		http: &http.Client{
			// Never redirect a credential or replay a launch.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Run starts the probe itself as the main process. Check placement before
// sending requests and let Fly destroy the Machine even if we disconnect.
func (c *Client) Run(ctx context.Context, region string, p probe.Plan) (batch probe.Batch, err error) {
	if !validRegion.MatchString(region) || region == "any" || region == "all" {
		return batch, errors.New("a specific three-letter Fly region is required")
	}
	if err := p.Validate(); err != nil {
		return batch, err
	}
	flyPath, err := exec.LookPath("fly")
	if err != nil {
		return batch, errors.New("install flyctl (fly) for private result collection")
	}
	ctx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()

	// Only the verifier is visible in the Machine configuration. The
	// controller's Fly credential never goes to the worker.
	key := rand.Text()
	plan, err := json.Marshal(p)
	if err != nil {
		return batch, err
	}
	create := map[string]any{
		"region":      region,
		"skip_launch": true,
		"config": map[string]any{
			"image": c.image,
			"init":  map[string][]string{"exec": {"/htp-worker"}},
			"env": map[string]string{
				"HTP_PLAN": string(plan), "HTP_REGION": region,
				"HTP_TOKEN_SHA256": fmt.Sprintf("%x", sha256.Sum256([]byte(key))),
			},
			"auto_destroy": true,
			"restart":      map[string]string{"policy": "no"},
		},
	}
	var machine struct {
		ID, Region machineField[string]
		PrivateIP  machineField[string] `json:"private_ip"`
	}
	if err := c.request(ctx, http.MethodPost, "", create, &machine); err != nil {
		return batch, fmt.Errorf("create Fly Machine (check the app for leftover Machines): %w", err)
	}
	id := machine.ID.value
	if !validName.MatchString(id) {
		return batch, errors.New("create Fly Machine returned no unique valid ID, check the app for remaining Machines")
	}
	path := "/" + id
	destroyed := false
	defer func() {
		if destroyed {
			return
		}
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if e := c.request(cleanup, http.MethodDelete, path+"?force=true", nil, nil); e != nil && !errors.Is(e, statusError(404)) {
			err = errors.Join(err, fmt.Errorf("destroy Fly Machine %s: %w", id, e))
		}
	}()
	if !validRegion.MatchString(machine.Region.value) {
		return batch, errors.New("Fly Machine returned an invalid region")
	}
	if machine.Region.value != region {
		return batch, fmt.Errorf("Fly placed Machine in %q, requested %q", machine.Region.value, region)
	}
	ip, err := probe.PrivateIP(machine.PrivateIP.value)
	if err != nil {
		return batch, err
	}
	// A newly created Machine cannot start until provisioning completes.
	if err := c.wait(ctx, path, "stopped"); err != nil {
		return batch, err
	}
	// Establish the private route before allowing any target requests.
	tunnel, err := c.proxy(ctx, flyPath, ip)
	if err != nil {
		return batch, err
	}
	defer tunnel.close()
	if err := c.request(ctx, http.MethodPost, path+"/start", nil, nil); err != nil {
		return batch, fmt.Errorf("start probe: %w", err)
	}
	batch, err = tunnel.collect(ctx, key, region, p)
	if err != nil {
		return batch, err
	}
	cleanup, stop := context.WithTimeout(ctx, 15*time.Second)
	defer stop()
	if err := c.wait(cleanup, path, "destroyed"); err != nil {
		return batch, err
	}
	destroyed = true
	return batch, nil
}

func (c *Client) wait(ctx context.Context, path, state string) error {
	for {
		var reply struct {
			OK    machineField[bool]
			State machineField[string]
		}
		err := c.request(ctx, http.MethodGet, path+"/wait?state="+state+"&timeout=60", nil, &reply)
		// A canceled long poll can also return an empty or partial reply.
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		if errors.Is(err, statusError(http.StatusRequestTimeout)) {
			continue // A single long poll may be shorter than the plan.
		}
		if err != nil {
			return fmt.Errorf("wait for Fly Machine %s to reach %s: %w", path[1:], state, err)
		}
		if !reply.OK.value || reply.State.value != state {
			return fmt.Errorf("Fly Machine did not reach %s state", state)
		}
		return nil
	}
}

type statusError int

func (s statusError) Error() string { return fmt.Sprintf("Fly API returned HTTP %d", s) }

// net/http can quote untrusted redirect headers and trailers in errors,
// even with redirects disabled. Only expose known cancellation causes.
func privateHTTPError(ctx context.Context, action string, err error) error {
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	for _, cause := range []error{context.Canceled, context.DeadlineExceeded} {
		if errors.Is(err, cause) {
			return fmt.Errorf("%s: %w", action, cause)
		}
	}
	return fmt.Errorf("%s failed", action)
}

func (c *Client) request(ctx context.Context, method, path string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.machinesURL+path, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return privateHTTPError(ctx, "Fly API request", err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		// Provider errors can echo command arguments or credentials.
		return statusError(res.StatusCode)
	}
	if output == nil {
		return nil
	}
	const maxResponseBytes = 2 << 20
	data, err := io.ReadAll(io.LimitReader(res.Body, maxResponseBytes+1))
	if err != nil {
		return privateHTTPError(ctx, "Fly API response read", err)
	}
	if len(data) > maxResponseBytes {
		return errors.New("Fly API response exceeds 2 MiB")
	}
	if json.Unmarshal(data, output) != nil {
		return errors.New("invalid Fly API response")
	}
	return nil
}
