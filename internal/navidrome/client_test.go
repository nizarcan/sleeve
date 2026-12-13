package navidrome

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func TestScanSameSecondDoesNotHang(t *testing.T) {
	t.Parallel()
	var started atomic.Bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/rest/startScan" {
			started.Store(true)
		}
		// Always return identical lastScan and scanning=false (simulates <1s scan).
		json.NewEncoder(w).Encode(map[string]any{
			"subsonic-response": map[string]any{
				"status":     "ok",
				"scanStatus": map[string]any{"scanning": false, "count": 42, "lastScan": "2026-01-01T00:00:00Z"},
			},
		})
	}))
	defer srv.Close()

	c := New(srv.URL, "admin", "secret")
	c.Poll = 5 * time.Millisecond
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()

	st, err := c.Scan(ctx)
	if err != nil {
		t.Fatalf("Scan: %v", err)
	}
	if !started.Load() || st.Count != 42 {
		t.Fatalf("started=%v status=%+v", started.Load(), st)
	}
}

func TestSanitizesCredentialsInErrors(t *testing.T) {
	t.Parallel()
	// Closed server produces a *url.Error whose URL originally holds u/t/s query params.
	srv := httptest.NewServer(http.NotFoundHandler())
	addr := srv.URL
	srv.Close()

	c := New(addr, "mysecretuser", "mysecretpass")
	_, err := c.Status(context.Background())
	if err == nil {
		t.Fatal("expected error")
	}
	msg := err.Error()
	if strings.Contains(msg, "mysecretuser") || strings.Contains(msg, "t=") || strings.Contains(msg, "s=") {
		t.Errorf("error leaked credentials/query string: %s", msg)
	}
}

func TestAuthFailure(t *testing.T) {
	t.Parallel()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		json.NewEncoder(w).Encode(map[string]any{
			"subsonic-response": map[string]any{
				"status": "failed",
				"error":  map[string]any{"message": "Wrong username or password"},
			},
		})
	}))
	defer srv.Close()

	_, err := New(srv.URL, "bad", "pw").Status(context.Background())
	if err == nil || !strings.Contains(err.Error(), "Wrong username or password") {
		t.Fatalf("got %v", err)
	}
}
