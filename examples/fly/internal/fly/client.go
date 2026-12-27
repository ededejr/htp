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
)

// Client runs independent probes concurrently against one Fly app.
type Client struct {
	machinesURL string
	image       string
	token       string
	http        *http.Client
}

var (
	validName   = regexp.MustCompile(`^[a-z0-9][a-z0-9-]*$`)
	validRegion = regexp.MustCompile(`^[a-z]{3}$`)
)

// New targets an existing app. Its Machines inherit the app's secrets, so use
// a dedicated app and a trusted image containing /htp and /bin/sleep.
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
		image:       image,
		token:       token,
		http: &http.Client{
			// A redirect could replay machine creation or command execution.
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		},
	}, nil
}

// Run executes htp once in the requested region and returns its JSON lines,
// including failed measurements. Cleanup errors are reported alongside any output.
func (c *Client) Run(ctx context.Context, region string, command []string) (stdout []byte, err error) {
	if !validRegion.MatchString(region) || region == "any" {
		return nil, errors.New("a specific three-letter Fly region is required")
	}
	if len(command) == 0 || command[0] == "" {
		return nil, errors.New("missing probe command")
	}
	ctx, cancel := context.WithTimeout(ctx, 4*time.Minute)
	defer cancel()

	// A short-lived main process bounds the Machine lifetime even if the
	// coordinator loses the create response or exits before cleanup.
	create := map[string]any{
		"region": region,
		"config": map[string]any{
			"image":        c.image,
			"init":         map[string][]string{"exec": {"/bin/sleep", "240"}},
			"auto_destroy": true,
			"restart":      map[string]string{"policy": "no"},
		},
	}
	var machine struct{ ID, Region string }
	if err := c.request(ctx, http.MethodPost, "", create, &machine); err != nil {
		return nil, fmt.Errorf("create Fly Machine: %w", err)
	}
	if !validName.MatchString(machine.ID) {
		return nil, errors.New("create Fly Machine returned no valid ID, check the app for remaining Machines")
	}
	path := "/" + machine.ID
	defer func() {
		cleanup, stop := context.WithTimeout(context.Background(), 10*time.Second)
		defer stop()
		if e := c.request(cleanup, http.MethodDelete, path+"?force=true", nil, nil); e != nil {
			err = errors.Join(err, fmt.Errorf("destroy Fly Machine %s: %w", machine.ID, e))
		}
	}()

	if machine.Region != region {
		return nil, fmt.Errorf("Fly placed Machine in %q, requested %q", machine.Region, region)
	}
	var ready struct {
		OK    bool
		State string
	}
	if err := c.request(ctx, http.MethodGet, path+"/wait?state=started&timeout=60", nil, &ready); err != nil {
		return nil, fmt.Errorf("wait for Fly Machine: %w", err)
	}
	if !ready.OK || ready.State != "started" {
		return nil, errors.New("Fly Machine did not reach started state")
	}

	exec := map[string]any{"command": command, "timeout": 180}
	var result struct {
		ExitCode   *int `json:"exit_code"`
		ExitSignal int  `json:"exit_signal"`
		Stdout     string
	}
	if err := c.request(ctx, http.MethodPost, path+"/exec", exec, &result); err != nil {
		return nil, fmt.Errorf("execute probe: %w", err)
	}
	if result.ExitSignal != 0 {
		return nil, fmt.Errorf("probe terminated by signal %d", result.ExitSignal)
	}
	if result.ExitCode == nil {
		return nil, errors.New("missing probe exit code")
	}
	// htp exits 2 when a request failed. The coordinator validates the records.
	code := *result.ExitCode
	if code == 0 || (code == 2 && strings.TrimSpace(result.Stdout) != "") {
		return []byte(result.Stdout), nil
	}
	return nil, fmt.Errorf("probe exited with code %d", code)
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
		return err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		// Provider errors can echo command arguments or credentials.
		return fmt.Errorf("Fly API returned HTTP %d", res.StatusCode)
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
	return json.Unmarshal(data, output)
}
