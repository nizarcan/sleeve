// Package navidrome triggers and watches library scans through the Subsonic API.
package navidrome

import (
	"context"
	"crypto/md5"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

type Client struct {
	base, user, password string
	hc                   *http.Client
	// Poll is the scan status polling interval.
	Poll time.Duration
}

func New(base, user, password string) *Client {
	return &Client{base: strings.TrimRight(base, "/"), user: user, password: password,
		hc: &http.Client{Timeout: 30 * time.Second}, Poll: 2 * time.Second}
}

type Status struct {
	Scanning bool   `json:"scanning"`
	Count    int64  `json:"count"`
	LastScan string `json:"lastScan"`
}

func (c *Client) call(ctx context.Context, method string, extra url.Values) (*Status, error) {
	salt := make([]byte, 8)
	rand.Read(salt)
	s := hex.EncodeToString(salt)
	sum := md5.Sum([]byte(c.password + s))
	q := url.Values{"u": {c.user}, "t": {hex.EncodeToString(sum[:])}, "s": {s}, "v": {"1.16.1"}, "c": {"sleeve"}, "f": {"json"}}
	for k, v := range extra {
		q[k] = v
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.base+"/rest/"+method+"?"+q.Encode(), nil)
	if err != nil {
		return nil, err
	}
	resp, err := c.hc.Do(req)
	if err != nil {
		return nil, err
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
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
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

func (c *Client) Status(ctx context.Context) (*Status, error) {
	return c.call(ctx, "getScanStatus", nil)
}

func (c *Client) waitIdle(ctx context.Context) (*Status, error) {
	for {
		st, err := c.Status(ctx)
		if err != nil || !st.Scanning {
			return st, err
		}
		select {
		case <-time.After(c.Poll):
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
	for {
		select {
		case <-time.After(c.Poll):
		case <-ctx.Done():
			return nil, ctx.Err()
		}
		st, err := c.Status(ctx)
		if err != nil {
			return nil, err
		}
		if !st.Scanning && st.LastScan != before.LastScan {
			return st, nil
		}
	}
}
