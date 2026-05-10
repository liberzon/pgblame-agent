// Package sender uploads outbox payloads to the dashboard.
//
// Failure modes follow api/contract.md:
//   - 200       → ack the row, drop from outbox
//   - 4xx (not 429)  → permanent fail (auth/contract problem); ack-drop and log
//   - 429       → respect Retry-After header (or retry_after_seconds)
//   - 5xx / net → exp backoff retry
package sender

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"time"
)

const userAgentPrefix = "pgblame-agent"

// Outcome describes how the outbox row should be treated next.
type Outcome int

const (
	// OutcomeAck — POST succeeded; remove from outbox.
	OutcomeAck Outcome = iota
	// OutcomeRetry — transient failure; bump attempts and schedule next_retry_at.
	OutcomeRetry
	// OutcomeDrop — permanent failure (e.g. 400/401/413); remove from outbox.
	OutcomeDrop
)

type Result struct {
	Outcome    Outcome
	NextRetry  time.Time // valid when Outcome == OutcomeRetry
	StatusCode int
	Err        error
}

type Sender struct {
	client       *http.Client
	dashboardURL string
	token        string
	agentVersion string
}

func New(dashboardURL, token, agentVersion string) *Sender {
	return &Sender{
		client:       &http.Client{Timeout: 30 * time.Second},
		dashboardURL: dashboardURL,
		token:        token,
		agentVersion: agentVersion,
	}
}

// Health hits GET /v1/health and returns nil iff the token is valid and the
// dashboard is reachable.
func (s *Sender) Health(ctx context.Context) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, s.dashboardURL+"/v1/health", nil)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("User-Agent", fmt.Sprintf("%s/%s", userAgentPrefix, s.agentVersion))
	resp, err := s.client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return nil
	}
	body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
	return fmt.Errorf("health %d: %s", resp.StatusCode, string(body))
}

// Send POSTs payload to /v1/snapshots and reports the outcome.
//
// attempts is the previous attempt count; the function uses it to compute
// the backoff for OutcomeRetry. Pass 0 for the first try.
func (s *Sender) Send(ctx context.Context, payload []byte, attempts int) Result {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		s.dashboardURL+"/v1/snapshots", bytes.NewReader(payload))
	if err != nil {
		return Result{Outcome: OutcomeRetry, NextRetry: backoff(attempts), Err: err}
	}
	req.Header.Set("Authorization", "Bearer "+s.token)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", fmt.Sprintf("%s/%s", userAgentPrefix, s.agentVersion))

	resp, err := s.client.Do(req)
	if err != nil {
		return Result{Outcome: OutcomeRetry, NextRetry: backoff(attempts), Err: err}
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusOK:
		_, _ = io.Copy(io.Discard, resp.Body)
		return Result{Outcome: OutcomeAck, StatusCode: resp.StatusCode}

	case resp.StatusCode == http.StatusTooManyRequests:
		retry := parseRetryAfter(resp)
		if retry == 0 {
			retry = backoffSeconds(attempts)
		}
		return Result{
			Outcome:    OutcomeRetry,
			NextRetry:  time.Now().Add(time.Duration(retry) * time.Second),
			StatusCode: resp.StatusCode,
			Err:        errors.New("rate limited"),
		}

	case resp.StatusCode >= 500:
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return Result{
			Outcome:    OutcomeRetry,
			NextRetry:  backoff(attempts),
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("server %d: %s", resp.StatusCode, string(body)),
		}

	default: // 400, 401, 413, 4xx other
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 1024))
		return Result{
			Outcome:    OutcomeDrop,
			StatusCode: resp.StatusCode,
			Err:        fmt.Errorf("client %d: %s", resp.StatusCode, string(body)),
		}
	}
}

// parseRetryAfter honors the Retry-After header (seconds) or the body's
// retry_after_seconds field per the contract.
func parseRetryAfter(resp *http.Response) int {
	if h := resp.Header.Get("Retry-After"); h != "" {
		if n, err := strconv.Atoi(h); err == nil && n > 0 {
			return n
		}
	}
	var body struct {
		RetryAfterSeconds int `json:"retry_after_seconds"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 4096)).Decode(&body); err == nil {
		return body.RetryAfterSeconds
	}
	return 0
}

// backoff returns a wall-clock time at which the row should be retried.
// Schedule: 5s, 15s, 45s, 2m, 5m, then capped at 5m.
func backoff(attempts int) time.Time {
	return time.Now().Add(time.Duration(backoffSeconds(attempts)) * time.Second)
}

func backoffSeconds(attempts int) int {
	steps := []int{5, 15, 45, 120, 300}
	if attempts < 0 {
		attempts = 0
	}
	if attempts >= len(steps) {
		return steps[len(steps)-1]
	}
	return steps[attempts]
}
