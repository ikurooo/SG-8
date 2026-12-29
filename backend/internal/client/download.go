package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"net/http"
	"os"
	"time"
)

// DownloadResponse is the answer of GET /files/{id}/download.
type DownloadResponse struct {
	FileID            string `json:"fileId"`
	Status            string `json:"status"`
	URL               string `json:"url,omitempty"`
	URLExpiresAt      string `json:"urlExpiresAt,omitempty"`
	RetryAfterSeconds int    `json:"retryAfterSeconds,omitempty"`
}

// DownloadOptions tunes Download.
type DownloadOptions struct {
	// WaitTimeout limits how long to wait while the server prepares the file
	// (restoring a compressed file). Default 10 minutes.
	WaitTimeout time.Duration
}

// DownloadResult describes a finished download.
type DownloadResult struct {
	Path         string
	Bytes        int64
	SHA256       string
	Status       string        // status of the file when the link was issued, e.g. RESTORED
	WaitDuration time.Duration // time until the link was ready (restore time for compressed files)
	Duration     time.Duration // total
}

// Download fetches a file into dest. For a compressed file the server restores
// it first; Download polls until the link is ready, then streams the bytes and
// computes their SHA-256 on the way. An interrupted transfer continues with a
// Range request instead of starting over. On failure, dest is removed.
func (c *Client) Download(ctx context.Context, fileID, dest string, opt DownloadOptions) (res *DownloadResult, err error) {
	start := time.Now()
	timeout := opt.WaitTimeout
	if timeout <= 0 {
		timeout = 10 * time.Minute
	}
	link, err := c.waitForLink(ctx, fileID, timeout)
	if err != nil {
		return nil, err
	}
	waited := time.Since(start)

	out, err := os.Create(dest)
	if err != nil {
		return nil, err
	}
	defer func() {
		out.Close()
		if err != nil {
			os.Remove(dest)
		}
	}()
	h := sha256.New()
	n, err := c.fetch(ctx, link.URL, out, h)
	if err != nil {
		return nil, fmt.Errorf("download %s: %w", fileID, err)
	}
	return &DownloadResult{
		Path: dest, Bytes: n, SHA256: hex.EncodeToString(h.Sum(nil)),
		Status: link.Status, WaitDuration: waited, Duration: time.Since(start),
	}, nil
}

// waitForLink asks for a download link until the server has one.
func (c *Client) waitForLink(ctx context.Context, fileID string, timeout time.Duration) (*DownloadResponse, error) {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	for {
		var out DownloadResponse
		status, err := c.call(ctx, http.MethodGet, "/files/"+fileID+"/download", nil, &out)
		if err != nil {
			var ae *APIError
			if errors.As(err, &ae) && ae.Code == "UNAVAILABLE" {
				return nil, fmt.Errorf("%w: %s", ErrRestoreUnavailable, ae.Message)
			}
			if ctx.Err() != nil {
				return nil, fmt.Errorf("file %s was not ready after %s: %w", fileID, timeout, ctx.Err())
			}
			return nil, err
		}
		if status == http.StatusOK && out.URL != "" {
			return &out, nil
		}
		wait := c.PollEvery
		if wait <= 0 {
			wait = time.Duration(out.RetryAfterSeconds) * time.Second
			if wait <= 0 {
				wait = 2 * time.Second
			}
		}
		c.logf("%s is %s, checking again in %s", fileID, out.Status, wait)
		if err := sleep(ctx, wait); err != nil {
			return nil, fmt.Errorf("file %s was not ready after %s: %w", fileID, timeout, err)
		}
	}
}

// fetch streams url into out and h. After an interrupted transfer it continues
// with a Range request; if the server ignores the Range header, it starts over.
func (c *Client) fetch(ctx context.Context, url string, out *os.File, h hash.Hash) (int64, error) {
	var written int64
	for attempt := 0; ; attempt++ {
		err := c.fetchOnce(ctx, url, out, h, &written)
		if err == nil {
			return written, nil
		}
		var fatal *fatalError
		if errors.As(err, &fatal) {
			return 0, fatal.err
		}
		if ctx.Err() != nil {
			return 0, ctx.Err()
		}
		if attempt >= c.Retries {
			return 0, err
		}
		c.logf("download interrupted after %s (%v), continuing", FormatSize(written), err)
		if err := sleep(ctx, c.Backoff<<attempt); err != nil {
			return 0, err
		}
	}
}

// fatalError marks an error that retrying cannot fix.
type fatalError struct{ err error }

func (e *fatalError) Error() string { return e.err.Error() }

func (c *Client) fetchOnce(ctx context.Context, url string, out *os.File, h hash.Hash, written *int64) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return &fatalError{err}
	}
	if *written > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", *written))
	}
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	switch {
	case resp.StatusCode == http.StatusPartialContent:
		// continuing where we stopped
	case resp.StatusCode == http.StatusOK:
		if *written > 0 { // the server ignored Range: start over
			if err := out.Truncate(0); err != nil {
				return &fatalError{err}
			}
			if _, err := out.Seek(0, io.SeekStart); err != nil {
				return &fatalError{err}
			}
			h.Reset()
			*written = 0
		}
	case resp.StatusCode >= 500:
		return fmt.Errorf("GET: HTTP %d", resp.StatusCode)
	default:
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return &fatalError{fmt.Errorf("GET: HTTP %d %s", resp.StatusCode, string(msg))}
	}

	n, err := io.Copy(io.MultiWriter(out, h), resp.Body)
	*written += n
	return err // io.ErrUnexpectedEOF when the connection broke mid-body
}

// WaitForStatus polls GET /files until the file has one of the wanted statuses.
// It fails when the file is FAILED or disappears, and when ctx ends.
func (c *Client) WaitForStatus(ctx context.Context, fileID string, want ...string) (FileInfo, error) {
	every := c.PollEvery
	if every <= 0 {
		every = 2 * time.Second
	}
	for {
		files, err := c.List(ctx)
		if err != nil {
			return FileInfo{}, err
		}
		found := false
		for _, f := range files {
			if f.FileID != fileID {
				continue
			}
			found = true
			for _, w := range want {
				if f.Status == w {
					return f, nil
				}
			}
			if f.Status == "FAILED" {
				return f, fmt.Errorf("%w: %s", ErrCompressionFailed, f.FailureReason)
			}
		}
		if !found {
			return FileInfo{}, fmt.Errorf("file %s is not in the list (deleted?)", fileID)
		}
		if err := sleep(ctx, every); err != nil {
			return FileInfo{}, err
		}
	}
}
