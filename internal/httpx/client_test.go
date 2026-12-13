package httpx

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"

	"github.com/nizarcan/sleeve/internal/config"
)

func TestRetryAndLimits(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("User-Agent") != "sleeve/test" {
			t.Errorf("user agent %q", r.Header.Get("User-Agent"))
		}
		if hits.Add(1) == 1 {
			w.Header().Set("Retry-After", "0")
			w.WriteHeader(http.StatusTooManyRequests)
			return
		}
		w.Write([]byte(`{"ok":true}`))
	}))
	defer srv.Close()

	c := New(config.HTTP{UserAgent: "sleeve/{version}", Timeout: 5 * time.Second, Retries: 2,
		Providers: map[string]config.Limit{"slow": {Rate: 5, Burst: 1}}}, "test")
	var v struct{ OK bool }
	if err := c.JSON(context.Background(), "x", srv.URL, &v); err != nil || !v.OK {
		t.Fatalf("JSON: %v %+v", err, v)
	}
	if hits.Load() != 2 {
		t.Fatalf("hits = %d, want 2", hits.Load())
	}

	start := time.Now()
	for range 4 {
		if _, err := c.Get(context.Background(), "slow", srv.URL); err != nil {
			t.Fatal(err)
		}
	}
	if el := time.Since(start); el < 550*time.Millisecond {
		t.Errorf("4 requests at 5/s took %s", el)
	}
	if got := c.Counts(); got != "slow=4 x=2" {
		t.Errorf("Counts = %q", got)
	}
}

func TestNotFoundIsStatus(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	defer srv.Close()
	c := New(config.HTTP{Timeout: time.Second}, "test")
	var v any
	if err := c.JSON(context.Background(), "x", srv.URL, &v); !IsStatus(err, 404) {
		t.Fatalf("err = %v", err)
	}
}

func TestBackoffSafety(t *testing.T) {
	// High attempt count must not overflow or panic.
	for _, attempt := range []int{0, 1, 10, 64, 100} {
		d := backoff(attempt, nil)
		if d < 0 || d > maxBackoff+maxBackoff*3/10+time.Nanosecond {
			t.Errorf("attempt %d: backoff = %v out of bounds", attempt, d)
		}
	}
	// Negative Retry-After must not panic.
	d := backoff(1, &retryAfter{StatusError: StatusError{Status: 429}, after: "-10"})
	if d != 0 {
		t.Errorf("negative Retry-After: got %v, want 0", d)
	}
}

func TestBodyTooLarge(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Write([]byte("0123456789ABCDEF"))
	}))
	defer srv.Close()
	c := New(config.HTTP{Timeout: time.Second, Retries: 2}, "test")
	c.maxBody = 8
	_, err := c.Get(context.Background(), "x", srv.URL)
	if !errors.Is(err, ErrBodyTooLarge) {
		t.Fatalf("err = %v, want ErrBodyTooLarge", err)
	}
	if got := c.Counts(); got != "x=1" {
		t.Errorf("oversized body was retried: %s", got)
	}
}

func TestCircuitBreaker(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	c := New(config.HTTP{Timeout: time.Second, Retries: 0}, "test")
	c.circuitThreshold = 3
	c.circuitCooldown = 50 * time.Millisecond

	for range 3 {
		if _, err := c.Get(context.Background(), "down", srv.URL); err == nil {
			t.Fatal("expected 503 error")
		}
	}
	// 4th request should fail fast without hitting the server.
	_, err := c.Get(context.Background(), "down", srv.URL)
	if !errors.Is(err, ErrCircuitOpen) {
		t.Fatalf("4th err = %v, want ErrCircuitOpen", err)
	}
	if hits.Load() != 3 {
		t.Fatalf("hits = %d, want 3", hits.Load())
	}
	// After cooldown, requests pass through again.
	time.Sleep(60 * time.Millisecond)
	_, _ = c.Get(context.Background(), "down", srv.URL)
	if hits.Load() != 4 {
		t.Fatalf("after cooldown hits = %d, want 4", hits.Load())
	}
}
