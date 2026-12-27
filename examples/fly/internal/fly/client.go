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
type machineField[T any] struct {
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

// Fly allows a destroyed Machine's name to be reused. Give each creation
// a separate random metadata marker for recovery, independent of worker auth.
type probeIdentity struct {
	name, marker string
}

type machineMetadata struct {
	Probe machineField[string] `json:"htp_probe"`
}

type machineConfig struct{ Metadata machineField[machineMetadata] }

type machineReply struct {
	ID, Name, Region machineField[string]
	PrivateIP        machineField[string] `json:"private_ip"`
	Config           machineField[machineConfig]
}

func (identity probeIdentity) matches(m machineReply) bool {
	return validName.MatchString(m.ID.value) && m.Name.value == identity.name &&
		m.Config.value.Metadata.value.Probe.value == identity.marker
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
	limit := 5 * time.Minute
	if p.Private() {
		limit += p.Budget()
	}
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()

	// Only the verifier is visible in the Machine configuration. The
	// controller's Fly credential never goes to the worker.
	key := rand.Text()
	env := map[string]string{
		"HTP_REGION":       region,
		"HTP_TOKEN_SHA256": fmt.Sprintf("%x", sha256.Sum256([]byte(key))),
	}
	if p.Private() {
		// Arguments and routes can contain credentials. Send them only
		// through the private tunnel after checking placement.
		env["HTP_PRIVATE_PLAN"] = "1"
	} else {
		plan, err := json.Marshal(p)
		if err != nil {
			return batch, err
		}
		env["HTP_PLAN"] = string(plan)
	}
	// A lost create reply must not force us to guess an ID or repeat the POST.
	identity := probeIdentity{name: "htp-" + strings.ToLower(rand.Text()), marker: rand.Text()}
	create := map[string]any{
		"name":        identity.name,
		"region":      region,
		"skip_launch": true,
		"config": map[string]any{
			"image":        c.image,
			"metadata":     map[string]string{"htp_probe": identity.marker},
			"init":         map[string][]string{"exec": {"/htp-worker"}},
			"env":          env,
			"auto_destroy": true,
			"restart":      map[string]string{"policy": "no"},
		},
	}
	var machine machineReply
	if err := ctx.Err(); err != nil {
		return batch, err
	}
	err = c.request(ctx, http.MethodPost, "", create, &machine)
	id := machine.ID.value
	if err == nil && !identity.matches(machine) {
		err = errors.New("missing or ambiguous Machine identity")
	}
	if err != nil {
		cause := fmt.Errorf("create Fly Machine: %w", err)
		if ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
			cause = errors.Join(cause, ctx.Err())
		}
		var status statusError
		if errors.As(err, &status) && status >= 400 && status < 500 && status != http.StatusRequestTimeout {
			return batch, cause
		}
		return batch, errors.Join(cause, c.destroy(identity, ""))
	}
	destroyed := false
	defer func() {
		if !destroyed {
			err = errors.Join(err, c.destroy(identity, id))
		}
	}()
	path := "/" + id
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

func (c *Client) destroy(identity probeIdentity, id string) error {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if id == "" {
		var err error
		id, err = c.findMachine(ctx, identity)
		if err != nil {
			return fmt.Errorf("check the app for %s: %w", identity.name, err)
		}
	}
	var reply struct{ OK machineField[bool] }
	err := c.request(ctx, http.MethodDelete, "/"+id+"?force=true", nil, &reply)
	if errors.Is(err, statusError(http.StatusNotFound)) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("destroy Fly Machine %s: %w", id, err)
	}
	if !reply.OK.value {
		return fmt.Errorf("Fly did not confirm destruction of Machine %s", id)
	}
	return nil
}

// Filter the unpaginated list and independently verify the returned marker.
// Retry only an absent record while creation becomes visible.
func (c *Client) findMachine(ctx context.Context, identity probeIdentity) (string, error) {
	path := "?metadata.htp_probe=" + identity.marker
	for attempt := 0; ; attempt++ {
		var machines []machineReply
		if err := c.request(ctx, http.MethodGet, path, nil, &machines); err != nil {
			return "", fmt.Errorf("list Fly Machines: %w", err)
		}
		if len(machines) > 0 {
			if len(machines) != 1 || !identity.matches(machines[0]) {
				return "", errors.New("cannot verify a unique Fly Machine for this probe")
			}
			return machines[0].ID.value, nil
		}
		if attempt == 4 {
			return "", errors.New("probe missing from Fly Machine list")
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(250 * time.Millisecond << attempt):
		}
	}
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
