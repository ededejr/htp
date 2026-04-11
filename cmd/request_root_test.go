package cmd

import (
	"net/http"
	"testing"
	"time"
)

func TestBuildRequestConfigDefaultsToGet(t *testing.T) {
	config, err := buildRequestConfig("https://example.com", requestOptions{})
	if err != nil {
		t.Fatalf("buildRequestConfig returned error: %v", err)
	}

	if config.Method != http.MethodGet {
		t.Fatalf("expected GET, got %q", config.Method)
	}
}

func TestBuildRequestConfigDefaultsToPostWhenBodyPresent(t *testing.T) {
	config, err := buildRequestConfig("https://example.com", requestOptions{
		Data: `{"hello":"world"}`,
	})
	if err != nil {
		t.Fatalf("buildRequestConfig returned error: %v", err)
	}

	if config.Method != http.MethodPost {
		t.Fatalf("expected POST, got %q", config.Method)
	}
	if got := config.Headers.Get("Content-Type"); got != "application/json" {
		t.Fatalf("expected default content type, got %q", got)
	}
}

func TestBuildRequestConfigParsesHeaders(t *testing.T) {
	config, err := buildRequestConfig("https://example.com", requestOptions{
		Headers: []string{
			"Authorization: Bearer token",
			"X-Test: one",
			"X-Test: two",
		},
	})
	if err != nil {
		t.Fatalf("buildRequestConfig returned error: %v", err)
	}

	if got := config.Headers.Get("Authorization"); got != "Bearer token" {
		t.Fatalf("expected Authorization header, got %q", got)
	}
	values := config.Headers.Values("X-Test")
	if len(values) != 2 || values[0] != "one" || values[1] != "two" {
		t.Fatalf("expected repeated header values, got %#v", values)
	}
}

func TestBuildRequestConfigRejectsUnboundedInterval(t *testing.T) {
	_, err := buildRequestConfig("https://example.com", requestOptions{
		Interval: 200 * time.Millisecond,
	})
	if err == nil {
		t.Fatalf("expected interval validation error")
	}
}

func TestBuildRequestConfigRejectsCountAndDuration(t *testing.T) {
	_, err := buildRequestConfig("https://example.com", requestOptions{
		Count:    5,
		Duration: time.Second,
	})
	if err == nil {
		t.Fatalf("expected count/duration validation error")
	}
}

func TestBuildRequestConfigRejectsInvalidURL(t *testing.T) {
	_, err := buildRequestConfig("help", requestOptions{})
	if err == nil {
		t.Fatalf("expected invalid URL error")
	}
}
