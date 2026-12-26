// Package client is a black-box client of the file API (see openapi.yaml). It
// knows nothing about the server's code: it only speaks the documented HTTP
// contract. The command line tool in cmd/cli is built on it.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"
)

// Client talks to the API and to the pre-signed S3 URLs it hands out.
type Client struct {
	BaseURL   string
	HTTP      *http.Client
	Parallel  int           // parts uploaded at the same time (default 4)
	Retries   int           // extra attempts per request after a failure (default 3)
	Backoff   time.Duration // first wait between attempts, doubled each time (default 500ms)
	PollEvery time.Duration // polling interval; 0 means "use the server's hint"
	Logf      func(format string, args ...any)
}

// New returns a client with sensible defaults. baseURL is the API URL, for
// example the `api_url` output of Terraform.
func New(baseURL string) *Client {
	return &Client{
		BaseURL:  strings.TrimRight(baseURL, "/"),
		HTTP:     &http.Client{},
		Parallel: 4,
		Retries:  3,
		Backoff:  500 * time.Millisecond,
	}
}

func (c *Client) logf(format string, args ...any) {
	if c.Logf != nil {
		c.Logf(format, args...)
	}
}

func (c *Client) parallel() int {
	if c.Parallel < 1 {
		return 1
	}
	return c.Parallel
}

// APIError is an error answer of the API.
type APIError struct {
	Status  int
	Code    string
	Message string
}

func (e *APIError) Error() string {
	return fmt.Sprintf("%s (HTTP %d): %s", e.Code, e.Status, e.Message)
}

var (
	// ErrRestoreUnavailable means a compressed file cannot be restored because
	// the server has no restore workflow (yet).
	ErrRestoreUnavailable = errors.New("the server cannot restore compressed files yet (no restore workflow deployed)")
	// ErrCompressionFailed means the server gave up compressing the file.
	ErrCompressionFailed = errors.New("compression failed")
)

// FileInfo is the public view of a file, as listed by the API.
type FileInfo struct {
	FileID           string `json:"fileId"`
	FileName         string `json:"fileName"`
	Size             int64  `json:"size"`
	MimeType         string `json:"mimeType,omitempty"`
	Status           string `json:"status"`
	CompressedSize   int64  `json:"compressedSize,omitempty"`
	RestoreExpiresAt string `json:"restoreExpiresAt,omitempty"`
	FailureReason    string `json:"failureReason,omitempty"`
	CreatedAt        string `json:"createdAt"`
	UpdatedAt        string `json:"updatedAt"`
}

// List returns all files, newest first.
func (c *Client) List(ctx context.Context) ([]FileInfo, error) {
	var out struct {
		Files []FileInfo `json:"files"`
	}
	if _, err := c.call(ctx, http.MethodGet, "/files", nil, &out); err != nil {
		return nil, err
	}
	return out.Files, nil
}

// Delete removes a file and everything that belongs to it.
func (c *Client) Delete(ctx context.Context, fileID string) error {
	_, err := c.call(ctx, http.MethodDelete, "/files/"+fileID, nil, nil)
	return err
}

// call sends one API request as JSON. Network errors and 5xx answers are
// retried with exponential backoff; 4xx answers are final. It returns the HTTP
// status of the last answer.
func (c *Client) call(ctx context.Context, method, path string, in, out any) (int, error) {
	var payload []byte
	if in != nil {
		var err error
		if payload, err = json.Marshal(in); err != nil {
			return 0, err
		}
	}

	for attempt := 0; ; attempt++ {
		status, body, err := c.once(ctx, method, path, payload)
		var lastErr error
		switch {
		case err != nil:
			lastErr = err
		case status < 500:
			if status >= 400 {
				return status, parseAPIError(status, body)
			}
			if out != nil && len(body) > 0 {
				if err := json.Unmarshal(body, out); err != nil {
					return status, fmt.Errorf("%s %s: unreadable response: %w", method, path, err)
				}
			}
			return status, nil
		default:
			ae := parseAPIError(status, body)
			if ae.Code == "UNAVAILABLE" { // deliberate answer, retrying will not help
				return status, ae
			}
			lastErr = ae
		}

		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if attempt >= c.Retries {
			return status, fmt.Errorf("%s %s: %w", method, path, lastErr)
		}
		c.logf("%s %s failed (%v), retrying", method, path, lastErr)
		if err := sleep(ctx, c.Backoff<<attempt); err != nil {
			return 0, err
		}
	}
}

func (c *Client) once(ctx context.Context, method, path string, payload []byte) (int, []byte, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	var body io.Reader
	if payload != nil {
		body = bytes.NewReader(payload)
	}
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return 0, nil, err
	}
	if payload != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return 0, nil, err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if err != nil {
		return 0, nil, err
	}
	return resp.StatusCode, b, nil
}

func parseAPIError(status int, body []byte) *APIError {
	var e struct {
		Error struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &e) == nil && e.Error.Code != "" {
		return &APIError{Status: status, Code: e.Error.Code, Message: e.Error.Message}
	}
	msg := strings.TrimSpace(string(body))
	if len(msg) > 200 {
		msg = msg[:200] + "..."
	}
	return &APIError{Status: status, Code: fmt.Sprintf("HTTP_%d", status), Message: msg}
}

// sleep waits for d or until the context ends.
func sleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return ctx.Err()
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}
