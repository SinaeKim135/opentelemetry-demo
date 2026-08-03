// Copyright The OpenTelemetry Authors
// SPDX-License-Identifier: Apache-2.0
package main

import (
	"context"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"os"
	"strconv"
	"time"

	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
	"go.opentelemetry.io/otel/metric/noop"
	"go.opentelemetry.io/otel/trace"
)

const (
	defaultRetryMaxAttempts = 3
	defaultRetryBaseDelay   = 100 * time.Millisecond
	maxRetryDelay           = 2 * time.Second
	maxRetryAttemptsCap     = 10
)

var retryAttempts metric.Int64Counter

func initRetryMetrics() error {
	var err error
	retryAttempts, err = otel.Meter("checkout").Int64Counter(
		"demo.checkout.retry.attempts",
		metric.WithDescription("Outbound HTTP attempts beyond the first, by target and outcome"),
		metric.WithUnit("{attempt}"),
	)
	if err != nil {
		retryAttempts, _ = noop.NewMeterProvider().Meter("checkout").Int64Counter("demo.checkout.retry.attempts")
	}
	return err
}

func recordRetryAttempt(ctx context.Context, target, outcome string) {
	retryAttempts.Add(ctx, 1, metric.WithAttributes(
		attribute.String("demo.checkout.retry.target", target),
		attribute.String("demo.checkout.retry.outcome", outcome),
	))
}

// retryConfig controls how transient failures of outbound HTTP calls are retried.
type retryConfig struct {
	maxAttempts int
	baseDelay   time.Duration
}

func retryConfigFromEnv() retryConfig {
	cfg := retryConfig{
		maxAttempts: defaultRetryMaxAttempts,
		baseDelay:   defaultRetryBaseDelay,
	}

	if v := os.Getenv("CHECKOUT_RETRY_MAX_ATTEMPTS"); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 && n <= maxRetryAttemptsCap {
			cfg.maxAttempts = n
		} else {
			logger.Warn("ignoring invalid CHECKOUT_RETRY_MAX_ATTEMPTS",
				slog.String("value", v),
				slog.Int("default", cfg.maxAttempts),
				slog.Int("max", maxRetryAttemptsCap))
		}
	}

	if v := os.Getenv("CHECKOUT_RETRY_BASE_DELAY_MS"); v != "" {
		if ms, err := strconv.Atoi(v); err == nil && ms > 0 {
			cfg.baseDelay = time.Duration(ms) * time.Millisecond
		} else {
			logger.Warn("ignoring invalid CHECKOUT_RETRY_BASE_DELAY_MS",
				slog.String("value", v),
				slog.Duration("default", cfg.baseDelay))
		}
	}

	return cfg
}

// nextDelay returns how long to wait before the attempt following the given
// one, using exponential backoff with equal jitter and a fixed upper bound.
func (c retryConfig) nextDelay(attempt int) time.Duration {
	delay := c.baseDelay << (attempt - 1)
	if delay <= 0 || delay > maxRetryDelay {
		delay = maxRetryDelay
	}
	half := delay / 2
	return half + time.Duration(rand.Int64N(int64(half)+1))
}

// doWithRetry sends the request built by newRequest and retries transient
// failures. newRequest is invoked once per attempt so that every attempt gets a
// fresh body. Only network errors and 5xx responses are retried; any other
// response is handed back to the caller untouched.
func (cs *checkout) doWithRetry(ctx context.Context, target string, newRequest func() (*http.Request, error)) (*http.Response, error) {
	maxAttempts := max(cs.retry.maxAttempts, 1)

	var lastErr error

	for attempt := 1; attempt <= maxAttempts; attempt++ {
		if attempt > 1 {
			delay := cs.retry.nextDelay(attempt - 1)
			recordRetryAttempt(ctx, target, "retried")
			trace.SpanFromContext(ctx).AddEvent("retrying outbound request",
				trace.WithAttributes(
					attribute.String("demo.checkout.retry.target", target),
					attribute.Int("demo.checkout.retry.attempt", attempt),
					attribute.Int64("demo.checkout.retry.delay_ms", delay.Milliseconds()),
				))

			select {
			case <-ctx.Done():
				return nil, fmt.Errorf("%s canceled after %d attempts: %w", target, attempt-1, ctx.Err())
			case <-time.After(delay):
			}
		}

		req, err := newRequest()
		if err != nil {
			return nil, fmt.Errorf("failed to create request: %w", err)
		}

		resp, err := cs.httpClient.Do(req)
		switch {
		case err != nil:
			lastErr = err
		case resp.StatusCode >= http.StatusInternalServerError:
			lastErr = fmt.Errorf("unexpected status %d", resp.StatusCode)
			// Drain before closing so the connection can be reused by the next attempt.
			_, _ = io.Copy(io.Discard, resp.Body)
			_ = resp.Body.Close()
		default:
			return resp, nil
		}
	}

	recordRetryAttempt(ctx, target, "exhausted")
	return nil, fmt.Errorf("%s failed after %d attempts: %w", target, maxAttempts, lastErr)
}
