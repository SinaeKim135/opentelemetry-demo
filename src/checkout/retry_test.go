// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0
package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func init() {
	logger = slog.New(slog.NewTextHandler(io.Discard, nil))
}

func newTestCheckout(cfg retryConfig) *checkout {
	return &checkout{httpClient: http.DefaultClient, retry: cfg}
}

func postTo(ctx context.Context, url string) func() (*http.Request, error) {
	return func() (*http.Request, error) {
		return http.NewRequestWithContext(ctx, http.MethodPost, url, strings.NewReader("{}"))
	}
}

func TestDoWithRetrySucceedsOnFirstAttempt(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cs := newTestCheckout(retryConfig{maxAttempts: 3, baseDelay: time.Millisecond})
	resp, err := cs.doWithRetry(t.Context(), "test", postTo(t.Context(), srv.URL))
	if err != nil {
		t.Fatalf("expected success, got error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("expected 1 request, got %d", got)
	}
}

func TestDoWithRetryRecoversFromTransientFailure(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if calls.Add(1) == 1 {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	cs := newTestCheckout(retryConfig{maxAttempts: 3, baseDelay: time.Millisecond})
	resp, err := cs.doWithRetry(t.Context(), "test", postTo(t.Context(), srv.URL))
	if err != nil {
		t.Fatalf("expected recovery, got error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Errorf("expected status 200, got %d", resp.StatusCode)
	}
	if got := calls.Load(); got != 2 {
		t.Errorf("expected 2 requests, got %d", got)
	}
}

func TestDoWithRetryExhaustsAttempts(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	cs := newTestCheckout(retryConfig{maxAttempts: 3, baseDelay: time.Millisecond})
	if _, err := cs.doWithRetry(t.Context(), "test", postTo(t.Context(), srv.URL)); err == nil {
		t.Fatal("expected an error once attempts were exhausted")
	}

	if got := calls.Load(); got != 3 {
		t.Errorf("expected 3 requests, got %d", got)
	}
}

func TestDoWithRetryDoesNotRetryClientError(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
	}))
	defer srv.Close()

	cs := newTestCheckout(retryConfig{maxAttempts: 3, baseDelay: time.Millisecond})
	resp, err := cs.doWithRetry(t.Context(), "test", postTo(t.Context(), srv.URL))
	if err != nil {
		t.Fatalf("expected the 4xx response to be returned, got error: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("expected status 400, got %d", resp.StatusCode)
	}
	if got := calls.Load(); got != 1 {
		t.Errorf("expected 1 request, got %d", got)
	}
}

func TestDoWithRetryStopsWhenContextIsCanceled(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()

	cs := newTestCheckout(retryConfig{maxAttempts: 5, baseDelay: time.Second})
	start := time.Now()
	_, err := cs.doWithRetry(ctx, "test", postTo(ctx, srv.URL))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected a context.Canceled error, got: %v", err)
	}

	if elapsed := time.Since(start); elapsed > time.Second {
		t.Errorf("expected to stop as soon as the context was canceled, waited %s", elapsed)
	}
}

func TestNextDelayStaysWithinBounds(t *testing.T) {
	cfg := retryConfig{maxAttempts: 5, baseDelay: 100 * time.Millisecond}

	for _, tc := range []struct {
		attempt  int
		min, max time.Duration
	}{
		{attempt: 1, min: 50 * time.Millisecond, max: 100 * time.Millisecond},
		{attempt: 2, min: 100 * time.Millisecond, max: 200 * time.Millisecond},
		{attempt: 3, min: 200 * time.Millisecond, max: 400 * time.Millisecond},
		{attempt: 64, min: maxRetryDelay / 2, max: maxRetryDelay},
	} {
		for range 50 {
			got := cfg.nextDelay(tc.attempt)
			if got < tc.min || got > tc.max {
				t.Fatalf("attempt %d: delay %s outside [%s, %s]", tc.attempt, got, tc.min, tc.max)
			}
		}
	}
}

func TestRetryConfigFromEnv(t *testing.T) {
	t.Run("defaults when unset", func(t *testing.T) {
		t.Setenv("CHECKOUT_RETRY_MAX_ATTEMPTS", "")
		t.Setenv("CHECKOUT_RETRY_BASE_DELAY_MS", "")

		cfg := retryConfigFromEnv()
		if cfg.maxAttempts != defaultRetryMaxAttempts {
			t.Errorf("expected %d attempts, got %d", defaultRetryMaxAttempts, cfg.maxAttempts)
		}
		if cfg.baseDelay != defaultRetryBaseDelay {
			t.Errorf("expected a base delay of %s, got %s", defaultRetryBaseDelay, cfg.baseDelay)
		}
	})

	t.Run("honors valid overrides", func(t *testing.T) {
		t.Setenv("CHECKOUT_RETRY_MAX_ATTEMPTS", "5")
		t.Setenv("CHECKOUT_RETRY_BASE_DELAY_MS", "250")

		cfg := retryConfigFromEnv()
		if cfg.maxAttempts != 5 {
			t.Errorf("expected 5 attempts, got %d", cfg.maxAttempts)
		}
		if cfg.baseDelay != 250*time.Millisecond {
			t.Errorf("expected a base delay of 250ms, got %s", cfg.baseDelay)
		}
	})

	t.Run("falls back on invalid overrides", func(t *testing.T) {
		t.Setenv("CHECKOUT_RETRY_MAX_ATTEMPTS", "not-a-number")
		t.Setenv("CHECKOUT_RETRY_BASE_DELAY_MS", "-1")

		cfg := retryConfigFromEnv()
		if cfg.maxAttempts != defaultRetryMaxAttempts {
			t.Errorf("expected %d attempts, got %d", defaultRetryMaxAttempts, cfg.maxAttempts)
		}
		if cfg.baseDelay != defaultRetryBaseDelay {
			t.Errorf("expected a base delay of %s, got %s", defaultRetryBaseDelay, cfg.baseDelay)
		}
	})
}
