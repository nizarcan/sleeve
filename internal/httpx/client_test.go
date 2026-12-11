package httpx

import (
	"context"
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
