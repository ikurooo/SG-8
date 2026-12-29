package client

import (
	"context"
	"crypto/md5"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
)

// Wire types of the upload endpoints (see openapi.yaml).
type createRequest struct {
	FileName string `json:"fileName"`
	FileSize int64  `json:"fileSize"`
	MimeType string `json:"mimeType,omitempty"`
}

type partURL struct {
	PartNumber int    `json:"partNumber"`
	URL        string `json:"url"`
}

type createResponse struct {
	FileID    string    `json:"fileId"`
	UploadID  string    `json:"uploadId"`
	PartSize  int64     `json:"partSize"`
	PartCount int       `json:"partCount"`
	Parts     []partURL `json:"parts"`
}

type urlsRequest struct {
	PartNumbers []int `json:"partNumbers,omitempty"`
}

type completedPart struct {
	PartNumber int    `json:"partNumber"`
	ETag       string `json:"etag"`
	Size       int64  `json:"size"`
}

type urlsResponse struct {
	FileID         string          `json:"fileId"`
	UploadID       string          `json:"uploadId"`
	PartSize       int64           `json:"partSize"`
	PartCount      int             `json:"partCount"`
	CompletedParts []completedPart `json:"completedParts"`
	Parts          []partURL       `json:"parts"`
}

type completePart struct {
	PartNumber int    `json:"partNumber"`
	ETag       string `json:"etag"`
}

type completeRequest struct {
	UploadID string         `json:"uploadId"`
	Parts    []completePart `json:"parts"`
}

// UploadOptions tunes Upload.
type UploadOptions struct {
	// ResumeFileID continues an interrupted upload instead of starting a new one.
	ResumeFileID string
	// Progress is called after every finished part.
	Progress func(donePartsTotal, partCount int)
}

// UploadResult describes a finished (or interrupted) upload.
type UploadResult struct {
	FileID   string
	Info     FileInfo // the record after completing; empty if the upload did not finish
	Bytes    int64
	Parts    int
	Reused   int // parts that were already on the server (resume)
	Duration time.Duration
}

// plan is the state of one upload: where each part goes and which parts exist.
type plan struct {
	mu        sync.Mutex
	fileID    string
	uploadID  string
	partSize  int64
	partCount int
	urls      map[int]string
	etags     map[int]string // parts the server already has
}

func (p *plan) url(n int) string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.urls[n]
}

func (p *plan) setURLs(parts []partURL) {
	p.mu.Lock()
	defer p.mu.Unlock()
	for _, u := range parts {
		p.urls[u.PartNumber] = u.URL
	}
}

// partLen is the length of part n (1-based): all parts are partSize long except
// the last one.
func partLen(n int, partSize, fileSize int64) int64 {
	off := int64(n-1) * partSize
	if rest := fileSize - off; rest < partSize {
		return rest
	}
	return partSize
}

// Upload sends a file in parallel parts straight to S3 and completes the
// upload. Every request is retried; expired part URLs are refreshed. If it
// fails, the result still carries the FileID so the upload can be resumed.
func (c *Client) Upload(ctx context.Context, path string, opt UploadOptions) (*UploadResult, error) {
	start := time.Now()
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	size := st.Size()
	if st.IsDir() {
		return nil, fmt.Errorf("%s is a directory", path)
	}
	if size == 0 {
		return nil, errors.New("empty files cannot be uploaded")
	}

	var pl *plan
	if opt.ResumeFileID == "" {
		name := filepath.Base(path)
		req := createRequest{FileName: name, FileSize: size, MimeType: mime.TypeByExtension(filepath.Ext(name))}
		var out createResponse
		if _, err := c.call(ctx, http.MethodPost, "/uploads", req, &out); err != nil {
			return nil, fmt.Errorf("start upload: %w", err)
		}
		pl = &plan{fileID: out.FileID, uploadID: out.UploadID, partSize: out.PartSize, partCount: out.PartCount,
			urls: map[int]string{}, etags: map[int]string{}}
		pl.setURLs(out.Parts)
	} else {
		if pl, err = c.resumePlan(ctx, f, opt.ResumeFileID, size); err != nil {
			return &UploadResult{FileID: opt.ResumeFileID}, err
		}
	}
	res := &UploadResult{FileID: pl.fileID, Bytes: size, Parts: pl.partCount, Reused: len(pl.etags)}
	c.logf("upload %s: %d parts of up to %s, %d already there", pl.fileID, pl.partCount, FormatSize(pl.partSize), res.Reused)

	// Upload the missing parts with a bounded number of workers.
	var todo []int
	for n := 1; n <= pl.partCount; n++ {
		if _, ok := pl.etags[n]; !ok {
			todo = append(todo, n)
		}
	}
	wctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var (
		mu       sync.Mutex
		firstErr error
		done     = len(pl.etags)
		wg       sync.WaitGroup
		jobs     = make(chan int)
	)
	workers := c.parallel()
	if workers > len(todo) {
		workers = len(todo)
	}
	for w := 0; w < workers; w++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := range jobs {
				if wctx.Err() != nil {
					continue // drain the queue after a failure
				}
				etag, err := c.uploadPart(wctx, f, pl, n, size)
				mu.Lock()
				if err != nil {
					if firstErr == nil {
						firstErr = err
						cancel()
					}
				} else {
					pl.etags[n] = etag
					done++
					c.logf("part %d/%d uploaded", n, pl.partCount)
					if opt.Progress != nil {
						opt.Progress(done, pl.partCount)
					}
				}
				mu.Unlock()
			}
		}()
	}
	for _, n := range todo {
		jobs <- n
	}
	close(jobs)
	wg.Wait()

	res.Duration = time.Since(start)
	if firstErr != nil {
		if ctx.Err() != nil {
			firstErr = ctx.Err()
		}
		return res, fmt.Errorf("%w (resume with: upload -resume %s <file>)", firstErr, pl.fileID)
	}

	// Complete.
	parts := make([]completePart, 0, pl.partCount)
	for n := 1; n <= pl.partCount; n++ {
		parts = append(parts, completePart{PartNumber: n, ETag: pl.etags[n]})
	}
	var info FileInfo
	if _, err := c.call(ctx, http.MethodPost, "/uploads/"+pl.fileID+"/complete",
		completeRequest{UploadID: pl.uploadID, Parts: parts}, &info); err != nil {
		res.Duration = time.Since(start)
		return res, fmt.Errorf("complete upload: %w (resume with: upload -resume %s <file>)", err, pl.fileID)
	}
	res.Info = info
	res.Duration = time.Since(start)
	return res, nil
}

// resumePlan asks the server what it already has and checks that the local file
// really is the one that was being uploaded: part sizes and MD5 checksums of the
// finished parts must match; a part that does not match is uploaded again.
func (c *Client) resumePlan(ctx context.Context, f *os.File, fileID string, size int64) (*plan, error) {
	var r urlsResponse
	if _, err := c.call(ctx, http.MethodPost, "/uploads/"+fileID+"/urls", nil, &r); err != nil {
		return nil, fmt.Errorf("resume %s: %w", fileID, err)
	}
	if want := int((size + r.PartSize - 1) / r.PartSize); want != r.PartCount {
		return nil, fmt.Errorf("this file (%s) does not match the interrupted upload (%d parts of %s)",
			FormatSize(size), r.PartCount, FormatSize(r.PartSize))
	}
	pl := &plan{fileID: r.FileID, uploadID: r.UploadID, partSize: r.PartSize, partCount: r.PartCount,
		urls: map[int]string{}, etags: map[int]string{}}
	pl.setURLs(r.Parts)

	var redo []int
	for _, cp := range r.CompletedParts {
		n := cp.PartNumber
		if cp.Size != partLen(n, r.PartSize, size) {
			redo = append(redo, n)
			continue
		}
		sum, err := md5Hex(io.NewSectionReader(f, int64(n-1)*r.PartSize, cp.Size))
		if err != nil {
			return nil, err
		}
		if !strings.EqualFold(strings.Trim(cp.ETag, `"`), sum) {
			c.logf("part %d on the server differs from the local file, uploading it again", n)
			redo = append(redo, n)
			continue
		}
		pl.etags[n] = cp.ETag
	}
	if len(redo) > 0 {
		sort.Ints(redo)
		if err := c.refreshURLs(ctx, pl, redo); err != nil {
			return nil, err
		}
	}
	return pl, nil
}

func md5Hex(r io.Reader) (string, error) {
	h := md5.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// refreshURLs asks for fresh pre-signed URLs for the given parts.
func (c *Client) refreshURLs(ctx context.Context, pl *plan, parts []int) error {
	var r urlsResponse
	if _, err := c.call(ctx, http.MethodPost, "/uploads/"+pl.fileID+"/urls", urlsRequest{PartNumbers: parts}, &r); err != nil {
		return fmt.Errorf("refresh upload URLs: %w", err)
	}
	pl.setURLs(r.Parts)
	return nil
}

// uploadPart sends one part. A 403 means the URL has expired: ask for a new one, once.
func (c *Client) uploadPart(ctx context.Context, f *os.File, pl *plan, n int, size int64) (string, error) {
	off := int64(n-1) * pl.partSize
	length := partLen(n, pl.partSize, size)
	refreshed := false
	for {
		etag, status, err := c.putPart(ctx, pl.url(n), f, off, length)
		if err == nil {
			return etag, nil
		}
		if status == http.StatusForbidden && !refreshed {
			c.logf("part %d: URL rejected (expired?), asking for a new one", n)
			if rerr := c.refreshURLs(ctx, pl, []int{n}); rerr != nil {
				return "", fmt.Errorf("part %d: %w", n, rerr)
			}
			refreshed = true
			continue
		}
		return "", fmt.Errorf("part %d: %w", n, err)
	}
}

// putPart sends bytes [off, off+length) of r to a pre-signed URL and returns the
// ETag. Network errors and 5xx answers are retried; 4xx answers are returned
// with their status so the caller can react.
func (c *Client) putPart(ctx context.Context, url string, r io.ReaderAt, off, length int64) (string, int, error) {
	for attempt := 0; ; attempt++ {
		etag, status, err := c.putOnce(ctx, url, r, off, length)
		if err == nil {
			return etag, status, nil
		}
		if status >= 400 && status < 500 {
			return "", status, err
		}
		if ctx.Err() != nil {
			return "", 0, ctx.Err()
		}
		if attempt >= c.Retries {
			return "", status, err
		}
		c.logf("part upload failed (%v), retrying", err)
		if err := sleep(ctx, c.Backoff<<attempt); err != nil {
			return "", 0, err
		}
	}
}

func (c *Client) putOnce(ctx context.Context, url string, r io.ReaderAt, off, length int64) (string, int, error) {
	ctx, cancel := context.WithTimeout(ctx, 15*time.Minute)
	defer cancel()
	// The body is streamed from the file, so a 64 MiB part never sits in memory.
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, url, io.NewSectionReader(r, off, length))
	if err != nil {
		return "", 0, err
	}
	req.ContentLength = length // S3 needs a Content-Length, not chunked encoding
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		msg, _ := io.ReadAll(io.LimitReader(resp.Body, 300))
		return "", resp.StatusCode, fmt.Errorf("PUT part: HTTP %d %s", resp.StatusCode, strings.TrimSpace(string(msg)))
	}
	io.Copy(io.Discard, resp.Body)
	etag := resp.Header.Get("ETag")
	if etag == "" {
		return "", resp.StatusCode, errors.New("PUT part: S3 returned no ETag")
	}
	return etag, resp.StatusCode, nil
}
