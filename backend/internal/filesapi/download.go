package filesapi

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"filestore/internal/apierr"
	"filestore/internal/files"
)

// RetryAfterSeconds is the polling hint sent while a file is being prepared.
const RetryAfterSeconds = 3

// DownloadResponse is the body of GET /files/{fileId}/download. With a URL the
// HTTP status is 200; without one the file is being prepared and it is 202.
type DownloadResponse struct {
	FileID            string       `json:"fileId"`
	Status            files.Status `json:"status"`
	URL               string       `json:"url,omitempty"`
	URLExpiresAt      string       `json:"urlExpiresAt,omitempty"`
	RetryAfterSeconds int          `json:"retryAfterSeconds,omitempty"`
}

// Ready reports whether the response carries a download URL.
func (r *DownloadResponse) Ready() bool { return r.URL != "" }

// Download behaves by status:
//
//	UPLOADED, STORED_RAW, FAILED  URL for the original
//	COMPRESSED                    start a restore (once), report RESTORING
//	COMPRESSING, RESTORING        report the status, the client polls
//	RESTORED                      URL for the restored copy
//	UPLOADING, DELETING           409
//
// An expired or missing restored copy counts as COMPRESSED (decision D1).
func (s *Service) Download(ctx context.Context, fileID string) (*DownloadResponse, error) {
	rec, err := s.load(ctx, fileID)
	if err != nil {
		return nil, err
	}
	return s.download(ctx, rec, true)
}

func (s *Service) download(ctx context.Context, rec files.Record, retry bool) (*DownloadResponse, error) {
	if rec.Status == files.Restored {
		gone := s.expired(rec)
		if !gone {
			ok, err := s.exists(ctx, s.Buckets.Restored, restoredKey(rec))
			if err != nil {
				return nil, err
			}
			gone = !ok
		}
		if gone {
			rec = s.expire(ctx, rec)
		}
	}

	switch rec.Status {
	case files.Uploaded, files.StoredRaw, files.Failed:
		return s.link(ctx, rec, s.Buckets.Originals, rec.FileID, s.urlTTL())
	case files.Restored:
		ttl := s.urlTTL()
		if t, err := time.Parse(time.RFC3339, rec.RestoreExpiresAt); err == nil && t.Sub(s.now()) < ttl {
			ttl = t.Sub(s.now())
		}
		return s.link(ctx, rec, s.Buckets.Restored, restoredKey(rec), ttl)
	case files.Compressed:
		return s.startRestore(ctx, rec, retry)
	case files.Compressing, files.Restoring:
		return pending(rec), nil
	default: // UPLOADING, DELETING
		return nil, apierr.Conflict("file is %s and cannot be downloaded", rec.Status)
	}
}

func (s *Service) startRestore(ctx context.Context, rec files.Record, retry bool) (*DownloadResponse, error) {
	if s.Workflows == nil || !s.Workflows.RestoreAvailable() {
		return nil, apierr.Unavailable("the restore workflow is not deployed yet")
	}

	// The conditional update is what makes concurrent requests start only one restore.
	if _, err := s.Records.Transition(ctx, rec.FileID, files.Restoring); err != nil {
		var te *files.TransitionError
		switch {
		case errors.As(err, &te):
			if !retry {
				return nil, apierr.Conflict("file is %s, please try again", te.Current)
			}
			cur, lerr := s.load(ctx, rec.FileID)
			if lerr != nil {
				return nil, lerr
			}
			return s.download(ctx, cur, false)
		case errors.Is(err, files.ErrNotFound):
			return nil, apierr.NotFound()
		default:
			return nil, fmt.Errorf("mark restoring: %w", err)
		}
	}

	arn, err := s.Workflows.StartRestore(ctx, rec.FileID)
	if err != nil {
		// Give the file back, so the client can simply try again.
		_, _ = s.Records.Transition(context.WithoutCancel(ctx), rec.FileID, files.Compressed)
		return nil, fmt.Errorf("start restore workflow: %w", err)
	}

	// Remember the execution so DELETE can stop it. If the restore already
	// finished (status moved on), there is nothing left to remember.
	if _, err := s.Records.SetWhile(ctx, rec.FileID, files.Restoring, files.Set("executionArn", arn)); err != nil {
		var te *files.TransitionError
		if !errors.As(err, &te) {
			return nil, fmt.Errorf("store execution arn: %w", err)
		}
	}
	return &DownloadResponse{FileID: rec.FileID, Status: files.Restoring, RetryAfterSeconds: RetryAfterSeconds}, nil
}

func pending(rec files.Record) *DownloadResponse {
	return &DownloadResponse{FileID: rec.FileID, Status: rec.Status, RetryAfterSeconds: RetryAfterSeconds}
}

// link signs a GET URL that makes the browser save the file under its real name.
func (s *Service) link(ctx context.Context, rec files.Record, bucket, key string, ttl time.Duration) (*DownloadResponse, error) {
	p, err := s.Presign.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket:                     &bucket,
		Key:                        &key,
		ResponseContentDisposition: aws.String(contentDisposition(rec.FileName)),
	}, s3.WithPresignExpires(ttl))
	if err != nil {
		return nil, fmt.Errorf("presign download: %w", err)
	}
	return &DownloadResponse{
		FileID:       rec.FileID,
		Status:       rec.Status,
		URL:          p.URL,
		URLExpiresAt: s.now().Add(ttl).UTC().Format(time.RFC3339),
	}, nil
}

// exists reports whether an object exists. Only "not found" counts as absent.
func (s *Service) exists(ctx context.Context, bucket, key string) (bool, error) {
	_, err := s.S3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &bucket, Key: &key})
	if err == nil {
		return true, nil
	}
	if apierr.HasCode(err, "NotFound", "NoSuchKey") {
		return false, nil
	}
	return false, fmt.Errorf("head %s/%s: %w", bucket, key, err)
}

func restoredKey(rec files.Record) string { return rec.FileID + "/" + rec.FileName }

// contentDisposition builds an attachment header that survives quotes and
// non-ASCII names: a plain ASCII fallback plus the RFC 5987 form.
func contentDisposition(name string) string {
	var ascii strings.Builder
	for _, r := range name {
		if r < 0x20 || r > 0x7e || r == '"' || r == '\\' || r == '%' {
			ascii.WriteByte('_')
		} else {
			ascii.WriteRune(r)
		}
	}
	var enc strings.Builder
	for _, b := range []byte(name) {
		if isAttrChar(b) {
			enc.WriteByte(b)
		} else {
			fmt.Fprintf(&enc, "%%%02X", b)
		}
	}
	return fmt.Sprintf(`attachment; filename="%s"; filename*=UTF-8''%s`, ascii.String(), enc.String())
}

func isAttrChar(b byte) bool {
	switch {
	case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		return true
	}
	return strings.IndexByte("!#$&+-.^_`|~", b) >= 0
}
