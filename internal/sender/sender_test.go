package sender

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestSend_Success(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if got := r.Header.Get("Authorization"); got != "Bearer pgb_test" {
			t.Errorf("auth header = %q", got)
		}
		if r.URL.Path != "/v1/snapshots" {
			t.Errorf("path = %s", r.URL.Path)
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"accepted":1}`))
	}))
	defer srv.Close()

	s := New(srv.URL, "pgb_test", "0.0.0")
	res := s.Send(context.Background(), []byte(`{}`), 0)
	if res.Outcome != OutcomeAck {
		t.Fatalf("expected ack, got %+v", res)
	}
	if calls.Load() != 1 {
		t.Fatalf("expected 1 call, got %d", calls.Load())
	}
}

func TestSend_5xxRetries(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()
	s := New(srv.URL, "t", "0")
	res := s.Send(context.Background(), []byte(`{}`), 0)
	if res.Outcome != OutcomeRetry {
		t.Fatalf("expected retry, got %+v", res)
	}
	if !res.NextRetry.After(time.Now()) {
		t.Fatalf("NextRetry must be in the future, got %v", res.NextRetry)
	}
}

func TestSend_4xxDrops(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":"auth"}`))
	}))
	defer srv.Close()
	s := New(srv.URL, "bad", "0")
	res := s.Send(context.Background(), []byte(`{}`), 0)
	if res.Outcome != OutcomeDrop {
		t.Fatalf("expected drop on 4xx, got %+v", res)
	}
}

func TestSend_429RespectsRetryAfter(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Retry-After", "30")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()
	s := New(srv.URL, "t", "0")
	before := time.Now()
	res := s.Send(context.Background(), []byte(`{}`), 0)
	if res.Outcome != OutcomeRetry {
		t.Fatalf("expected retry, got %+v", res)
	}
	delta := res.NextRetry.Sub(before).Seconds()
	if delta < 25 || delta > 35 {
		t.Fatalf("expected NextRetry ~30s out, got %fs", delta)
	}
}

func TestBackoffSchedule(t *testing.T) {
	cases := []struct {
		attempts int
		want     int
	}{
		{0, 5},
		{1, 15},
		{2, 45},
		{3, 120},
		{4, 300},
		{99, 300},
	}
	for _, c := range cases {
		if got := backoffSeconds(c.attempts); got != c.want {
			t.Errorf("backoff(%d) = %d, want %d", c.attempts, got, c.want)
		}
	}
}
