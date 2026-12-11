package httpx

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math/rand/v2"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/time/rate"

	"github.com/nizarcan/sleeve/internal/config"
)

const maxBody = 32 << 20

// Client funnels every outbound request through one global limiter and a
// per-provider limiter, and retries throttled or failed requests.
type Client struct {
	hc        *http.Client
	ua        string
	retries   int
	global    *gate
	limits    map[string]config.Limit
	mu        sync.Mutex
	providers map[string]*gate
	counts    sync.Map // provider -> *atomic.Int64
}

type gate struct {
	lim   *rate.Limiter
	sem   chan struct{}
	mu    sync.Mutex
	until time.Time // provider-wide pause after a 429/503
}

func (g *gate) pause(d time.Duration) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if t := time.Now().Add(d); t.After(g.until) {
		g.until = t
	}
}

func (g *gate) wait(ctx context.Context) error {
	for {
		g.mu.Lock()
		d := time.Until(g.until)
		g.mu.Unlock()
		if d <= 0 {
			return nil
		}
		if err := sleep(ctx, d); err != nil {
			return err
		}
	}
}

func newGate(l config.Limit) *gate {
	g := &gate{lim: rate.NewLimiter(rate.Inf, 0)}
	if l.Rate > 0 {
		g.lim = rate.NewLimiter(rate.Limit(l.Rate), max(l.Burst, 1))
	}
	if l.Concurrency > 0 {
		g.sem = make(chan struct{}, l.Concurrency)
	}
	return g
}

func (g *gate) enter(ctx context.Context) error {
	if err := g.wait(ctx); err != nil {
		return err
	}
	if g.sem != nil {
		select {
		case g.sem <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	if err := g.lim.Wait(ctx); err != nil {
		g.leave()
		return err
	}
	return nil
}

func (g *gate) leave() {
	if g.sem != nil {
		<-g.sem
	}
}

func New(cfg config.HTTP, version string) *Client {
	return &Client{
		hc:        &http.Client{Timeout: cfg.Timeout},
		ua:        strings.ReplaceAll(cfg.UserAgent, "{version}", version),
		retries:   max(cfg.Retries, 0),
		global:    newGate(cfg.Global),
		limits:    cfg.Providers,
		providers: map[string]*gate{},
	}
}

func (c *Client) provider(name string) *gate {
	c.mu.Lock()
	defer c.mu.Unlock()
	g := c.providers[name]
	if g == nil {
		g = newGate(c.limits[name])
		c.providers[name] = g
	}
	return g
}

type Response struct {
	Status int
	Header http.Header
	Body   []byte
}

type StatusError struct {
	URL    string
	Status int
}

func (e *StatusError) Error() string { return fmt.Sprintf("%s: HTTP %d", e.URL, e.Status) }

// IsRejected reports a definitive 4xx answer: the request will never succeed
// as sent. 429 is excluded; it is retried.
func IsRejected(err error) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status >= 400 && se.Status < 500 && se.Status != http.StatusTooManyRequests
}

func IsStatus(err error, code int) bool {
	var se *StatusError
	return errors.As(err, &se) && se.Status == code
}

// Get returns the response for any final status; err is set only when the
// request could not complete (network, context, or exhausted retries).
func (c *Client) Get(ctx context.Context, provider, url string, header ...string) (*Response, error) {
	p := c.provider(provider)
	var last error
	for attempt := 0; attempt <= c.retries; attempt++ {
		if attempt > 0 {
			d := backoff(attempt, last)
			if isThrottle(last) {
				p.pause(d)
			}
			if err := sleep(ctx, d); err != nil {
				return nil, err
			}
		}
		resp, err := c.once(ctx, p, provider, url, header)
		if err != nil {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			last = err
			slog.Debug("http retry", "provider", provider, "url", url, "err", err)
			continue
		}
		if resp.Status == http.StatusTooManyRequests || resp.Status >= 500 {
			last = &retryAfter{StatusError{url, resp.Status}, resp.Header.Get("Retry-After")}
			slog.Debug("http retry", "provider", provider, "url", url, "status", resp.Status)
			continue
		}
		return resp, nil
	}
	return nil, last
}

func (c *Client) once(ctx context.Context, p *gate, provider, url string, header []string) (*Response, error) {
	// Provider first, so a slow provider never holds a global slot while waiting.
	if err := p.enter(ctx); err != nil {
		return nil, err
	}
	defer p.leave()
	if err := c.global.enter(ctx); err != nil {
		return nil, err
	}
	defer c.global.leave()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("User-Agent", c.ua)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
	}
	n, _ := c.counts.LoadOrStore(provider, new(atomic.Int64))
	n.(*atomic.Int64).Add(1)
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, err
	}
	return &Response{Status: resp.StatusCode, Header: resp.Header, Body: body}, nil
}

// JSON decodes a 200 response into v. Other statuses become *StatusError.
func (c *Client) JSON(ctx context.Context, provider, url string, v any, header ...string) error {
	resp, err := c.Get(ctx, provider, url, append([]string{"Accept", "application/json"}, header...)...)
	if err != nil {
		return err
	}
	if resp.Status != http.StatusOK {
		return &StatusError{url, resp.Status}
	}
	if err := json.Unmarshal(resp.Body, v); err != nil {
		return fmt.Errorf("%s: %w", url, err)
	}
	return nil
}

// Counts reports requests sent per provider, e.g. "deezer=3 lrclib=120".
func (c *Client) Counts() string {
	var parts []string
	c.counts.Range(func(k, v any) bool {
		parts = append(parts, fmt.Sprintf("%s=%d", k, v.(*atomic.Int64).Load()))
		return true
	})
	sort.Strings(parts)
	return strings.Join(parts, " ")
}

type retryAfter struct {
	StatusError
	after string
}

func (r *retryAfter) Unwrap() error { return &r.StatusError }

func isThrottle(err error) bool {
	var ra *retryAfter
	return errors.As(err, &ra) && (ra.Status == http.StatusTooManyRequests || ra.Status == http.StatusServiceUnavailable)
}

// backoff honors Retry-After (capped at a minute) or doubles from 1s, plus up
// to 30% jitter so throttled workers do not retry in lockstep.
func backoff(attempt int, last error) time.Duration {
	d := time.Second << (attempt - 1)
	var ra *retryAfter
	if errors.As(last, &ra) && ra.after != "" {
		if s, err := strconv.Atoi(ra.after); err == nil {
			d = min(time.Duration(s)*time.Second, time.Minute)
		} else if t, err := http.ParseTime(ra.after); err == nil {
			d = min(max(time.Until(t), 0), time.Minute)
		}
	}
	return d + time.Duration(rand.Int64N(int64(d*3/10)+1))
}

func sleep(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
