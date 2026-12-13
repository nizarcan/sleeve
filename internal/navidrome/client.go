// Package navidrome triggers and watches library scans through the Subsonic API.
package navidrome

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

const maxResponseBytes = 4 << 20

type Client struct {
	base, user, password string
	hc                   *http.Client
	// Poll is the scan status polling interval.
	Poll time.Duration
}

func New(base, user, password string) *Client {
	return &Client{
		base:     strings.TrimRight(base, "/"),
		user:     user,
		password: password,
		hc:       &http.Client{Timeout: 30 * time.Second},
		Poll:     2 * time.Second,
	}
}

func (c *Client) pollInterval() time.Duration {
	if c.Poll <= 0 {
		return 2 * time.Second
	}
	return c.Poll
}

type Status struct {
	Scanning bool   `json:"scanning"`
	Count    int64  `json:"count"`
	LastScan string `json:"lastScan"`
}

func (c *Client) call(ctx context.Context, method string, extra url.Values) (*Status, error) {
	salt := make([]byte, 8)
	_, _ = rand.Read(salt)
	s := hex.EncodeToString(salt)
	sum := md5.Sum([]byte(c.password + s))
	q := url.Values{
		"u": {c.user},
		"t": {hex.EncodeToString(sum[:])},
		"s": {s},
		"v": {"1.16.1"},
		"c": {"sleeve"},
		"f": {"json"},
	}
	for k, v := range extra {
		q[k] = v
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/rest/"+method+"?"+q.Encode(), nil)
	if err != nil {
		return nil, sanitizeErr(err)
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, sanitizeErr(err)
	}
	defer resp.Body.Close()
	var body struct {
		R struct {
			Status string  `json:"status"`
			Scan   *Status `json:"scanStatus"`
			Error  *struct {
				Message string `json:"message"`
			} `json:"error"`
		} `json:"subsonic-response"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxResponseBytes)).Decode(&body); err != nil {
		return nil, fmt.Errorf("navidrome %s: HTTP %d: %w", method, resp.StatusCode, err)
	}
	if body.R.Status != "ok" {
		msg := "unknown error"
		if body.R.Error != nil {
			msg = body.R.Error.Message
		}
		return nil, fmt.Errorf("navidrome %s: %s", method, msg)
	}
	if body.R.Scan == nil {
		return &Status{}, nil
	}
	return body.R.Scan, nil
}

// sanitizeErr strips query parameters from url.Error so Subsonic auth tokens
// and salts never leak into log output.
func sanitizeErr(err error) error {
	var ue *url.Error
	if errors.As(err, &ue) {
		if u, perr := url.Parse(ue.URL); perr == nil {
			u.RawQuery = ""
			return &url.Error{Op: ue.Op, URL: u.String(), Err: ue.Err}
		}
	}
	return err
}

func (c *Client) Status(ctx context.Context) (*Status, error) {
	return c.call(ctx, "getScanStatus", nil)
}

func (c *Client) waitIdle(ctx context.Context) (*Status, error) {
	tick := time.NewTicker(c.pollInterval())
	defer tick.Stop()
	for {
		st, err := c.Status(ctx)
		if err != nil || !st.Scanning {
			return st, err
		}
		select {
		case <-tick.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Scan waits for any running scan, starts a quick scan and returns once it
// has finished.
func (c *Client) Scan(ctx context.Context) (*Status, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Minute)
	defer cancel()
	before, err := c.waitIdle(ctx)
	if err != nil {
		return nil, err
	}
	if _, err := c.call(ctx, "startScan", url.Values{"fullScan": {"false"}}); err != nil {
		return nil, err
	}
	tick := time.NewTicker(c.pollInterval())
	defer tick.Stop()
	sawScanning := false
	idlePolls := 0
	for {
		select {
		case <-tick.C:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		st, err := c.Status(ctx)
		if err != nil {
			return nil, err
		}
		if st.Scanning {
			sawScanning = true
			idlePolls = 0
			continue
		}
		if st.LastScan != before.LastScan || sawScanning {
			return st, nil
		}
		idlePolls++
		if idlePolls >= 2 {
			return st, nil
		}
	}
}
