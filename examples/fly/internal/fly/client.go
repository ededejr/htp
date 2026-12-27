// Package fly runs probes on disposable Fly Machines.
package fly

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"time"

	"github.com/ededejr/htp/examples/fly/internal/probe"
)

// Client runs independent probes concurrently against one Fly app.
type Client struct {
	machinesURL string
	logsURL     string
	image       string
	token       string
	http        *http.Client
}

var (
	validName   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	validRegion = regexp.MustCompile(`^[a-z]{3}$`)
)

// New targets an existing app. Its Machines inherit the app's secrets, so use
// a dedicated app and a trusted image containing /htp.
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
		logsURL:     "https://api.fly.io/api/v1/apps/" + app + "/logs",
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
func (c *Client) Run(ctx context.Context, region string, p probe.Plan) (stdout []byte, err error) {
	if !validRegion.MatchString(region) || region == "any" {
		return nil, errors.New("a specific three-letter Fly region is required")
	}
	if err := p.Validate(); err != nil {
		return nil, err
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()

	create := map[string]any{
		"region":      region,
		"skip_launch": true,
		"config": map[string]any{
			"image":        c.image,
			"init":         map[string][]string{"exec": p.Command()},
			"auto_destroy": true,
			"restart":      map[string]string{"policy": "no"},
		},
	}
	var machine struct {
		ID, Region string
		CreatedAt  string `json:"created_at"`
	}
	if err := c.request(ctx, http.MethodPost, "", create, &machine); err != nil {
		return nil, fmt.Errorf("create Fly Machine (check the app for leftover Machines): %w", err)
	}
	if !validName.MatchString(machine.ID) {
		return nil, errors.New("create Fly Machine returned no valid ID, check the app for remaining Machines")
	}
	path := "/" + machine.ID
	destroyed := false
	defer func() {
		if destroyed {
			return
		}
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if e := c.request(cleanup, http.MethodDelete, path+"?force=true", nil, nil); e != nil && !errors.Is(e, statusError(404)) {
			err = errors.Join(err, fmt.Errorf("destroy Fly Machine %s: %w", machine.ID, e))
		}
	}()
	if machine.Region != region {
		return nil, fmt.Errorf("Fly placed Machine in %q, requested %q", machine.Region, region)
	}
	created, parseErr := time.Parse(time.RFC3339Nano, machine.CreatedAt)
	if parseErr != nil || created.IsZero() {
		return nil, errors.New("invalid Fly Machine creation time")
	}
	// A newly created Machine cannot start until provisioning completes.
	if err := c.wait(ctx, path, "stopped"); err != nil {
		return nil, err
	}
	if err := c.request(ctx, http.MethodPost, path+"/start", nil, nil); err != nil {
		return nil, fmt.Errorf("start probe: %w", err)
	}
	// Short probes can finish before we ever observe the started state.
	if err := c.wait(ctx, path, "destroyed"); err != nil {
		return nil, err
	}
	destroyed = true
	if err := c.checkExit(ctx, path); err != nil {
		return nil, err
	}
	return c.logs(ctx, machine.ID, region, created, p.Count)
}

func (c *Client) wait(ctx context.Context, path, state string) error {
	for {
		var reply struct {
			OK    bool
			State string
		}
		err := c.request(ctx, http.MethodGet, path+"/wait?state="+state+"&timeout=60", nil, &reply)
		if errors.Is(err, statusError(http.StatusRequestTimeout)) {
			continue // A single long poll may be shorter than the plan.
		}
		if err != nil {
			return fmt.Errorf("wait for Fly Machine %s to reach %s: %w", path[1:], state, err)
		}
		if !reply.OK || reply.State != state {
			return fmt.Errorf("Fly Machine did not reach %s state", state)
		}
		return nil
	}
}

type exitEvent struct {
	Code        *int `json:"exit_code"`
	GuestCode   *int `json:"guest_exit_code"`
	Signal      int
	GuestSignal int  `json:"guest_signal"`
	OOM         bool `json:"oom_killed"`
	Stopped     bool `json:"requested_stop"`
	Restarting  bool
}

func (c *Client) checkExit(ctx context.Context, path string) error {
	var events []struct {
		Type    string
		Request struct {
			Exit         *exitEvent `json:"exit_event"`
			MonitorEvent struct {
				Exit *exitEvent `json:"exit_event"`
			}
		}
	}
	if err := c.request(ctx, http.MethodGet, path+"/events", nil, &events); err != nil {
		return fmt.Errorf("read probe exit: %w", err)
	}
	for _, event := range events {
		if event.Type != "exit" {
			continue
		}
		e := event.Request.MonitorEvent.Exit
		if e == nil {
			e = event.Request.Exit
		}
		if e == nil || e.Code == nil {
			break
		}
		// Fly uses -1 for an absent signal. htp exits 2 on failed attempts.
		if e.OOM || e.Stopped || e.Restarting || e.Signal > 0 || e.GuestSignal > 0 {
			return errors.New("probe terminated abnormally")
		}
		for _, code := range []*int{e.Code, e.GuestCode} {
			if code != nil && *code != 0 && *code != 2 {
				return fmt.Errorf("probe exited with code %d", *code)
			}
		}
		return nil
	}
	return errors.New("missing probe exit code")
}

type statusError int

func (s statusError) Error() string { return fmt.Sprintf("Fly API returned HTTP %d", s) }

func (c *Client) request(ctx context.Context, method, path string, input, output any) error {
	return c.do(ctx, method, c.machinesURL+path, "Bearer "+c.token, input, output)
}

func (c *Client) do(ctx context.Context, method, endpoint, auth string, input, output any) error {
	var body io.Reader
	if input != nil {
		data, err := json.Marshal(input)
		if err != nil {
			return err
		}
		body = bytes.NewReader(data)
	}
	req, err := http.NewRequestWithContext(ctx, method, endpoint, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", auth)
	req.Header.Set("Content-Type", "application/json")
	res, err := c.http.Do(req)
	if err != nil {
		return err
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
		return err
	}
	if len(data) > maxResponseBytes {
		return errors.New("Fly API response exceeds 2 MiB")
	}
	if json.Unmarshal(data, output) != nil {
		return errors.New("invalid Fly API response")
	}
	return nil
}
