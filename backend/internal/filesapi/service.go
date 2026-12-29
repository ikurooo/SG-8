// Package filesapi implements the file endpoints of the API (see openapi.yaml):
//
//	GET    /files                     List
//	GET    /files/{fileId}/download   Download (download.go)
//	DELETE /files/{fileId}            Delete   (delete.go)
//
// It contains the logic only; cmd/files and cmd/download wire it to API Gateway.
package filesapi

import (
	"context"
	"errors"
	"fmt"
	"time"

	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"filestore/internal/apierr"
	"filestore/internal/files"
)

// DefaultURLTTL is how long a pre-signed download URL stays valid.
const DefaultURLTTL = time.Hour

// Records is the part of *files.Store that the service uses.
type Records interface {
	Get(ctx context.Context, fileID string) (files.Record, error)
	List(ctx context.Context) ([]files.Record, error)
	Transition(ctx context.Context, fileID string, to files.Status, opts ...files.UpdateOption) (files.Record, error)
	SetWhile(ctx context.Context, fileID string, status files.Status, opts ...files.UpdateOption) (files.Record, error)
	Delete(ctx context.Context, fileID string) error
}

// S3API is the part of *s3.Client that the service uses.
type S3API interface {
	HeadObject(ctx context.Context, in *s3.HeadObjectInput, opts ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	DeleteObject(ctx context.Context, in *s3.DeleteObjectInput, opts ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
	DeleteObjects(ctx context.Context, in *s3.DeleteObjectsInput, opts ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error)
	ListObjectsV2(ctx context.Context, in *s3.ListObjectsV2Input, opts ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	AbortMultipartUpload(ctx context.Context, in *s3.AbortMultipartUploadInput, opts ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
	ListMultipartUploads(ctx context.Context, in *s3.ListMultipartUploadsInput, opts ...func(*s3.Options)) (*s3.ListMultipartUploadsOutput, error)
}

// Presigner is the part of *s3.PresignClient that the service uses.
type Presigner interface {
	PresignGetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error)
}

// Workflows starts and stops Step Functions executions.
type Workflows interface {
	// RestoreAvailable reports whether a restore workflow is deployed.
	RestoreAvailable() bool
	// StartRestore starts the restore workflow for a file and returns the execution ARN.
	StartRestore(ctx context.Context, fileID string) (executionArn string, err error)
	// Stop stops a running execution. Stopping one that is gone is not an error.
	Stop(ctx context.Context, executionArn string) error
}

// Buckets holds the names of the three buckets.
type Buckets struct {
	Originals  string
	Compressed string
	Restored   string
}

// Service implements the file operations.
type Service struct {
	Records   Records
	S3        S3API
	Presign   Presigner
	Workflows Workflows // may be nil
	Buckets   Buckets
	URLTTL    time.Duration // defaults to DefaultURLTTL
	Now       func() time.Time
}

// ListResponse is the body of GET /files.
type ListResponse struct {
	Files []files.FileInfo `json:"files"`
}

// List returns all files, newest first. Restored copies whose time is up are
// moved back to COMPRESSED first (decision D1).
func (s *Service) List(ctx context.Context) (*ListResponse, error) {
	recs, err := s.Records.List(ctx)
	if err != nil {
		return nil, fmt.Errorf("list records: %w", err)
	}
	out := make([]files.FileInfo, 0, len(recs))
	for _, r := range recs {
		if s.expired(r) {
			r = s.expire(ctx, r)
		}
		out = append(out, r.Info())
	}
	return &ListResponse{Files: out}, nil
}

// load returns the record, or a 404 error if it does not exist.
func (s *Service) load(ctx context.Context, fileID string) (files.Record, error) {
	rec, err := s.Records.Get(ctx, fileID)
	if errors.Is(err, files.ErrNotFound) {
		return files.Record{}, apierr.NotFound()
	}
	if err != nil {
		return files.Record{}, fmt.Errorf("get record: %w", err)
	}
	return rec, nil
}

// expired reports whether a RESTORED record has run out of time. A RESTORED
// record without a readable expiry time counts as expired, which is the safe side.
func (s *Service) expired(rec files.Record) bool {
	if rec.Status != files.Restored {
		return false
	}
	t, err := time.Parse(time.RFC3339, rec.RestoreExpiresAt)
	return err != nil || !s.now().Before(t)
}

// expire moves RESTORED -> COMPRESSED and returns the resulting record. If the
// update fails it still returns the record as COMPRESSED, so the answer to the
// client is right even when the database could not be updated this time.
func (s *Service) expire(ctx context.Context, rec files.Record) files.Record {
	updated, err := s.Records.Transition(ctx, rec.FileID, files.Compressed, files.Remove("restoreExpiresAt"))
	if err == nil {
		return updated
	}
	var te *files.TransitionError
	if errors.As(err, &te) { // someone else changed it meanwhile
		if cur, gerr := s.Records.Get(ctx, rec.FileID); gerr == nil {
			return cur
		}
	}
	rec.Status = files.Compressed
	rec.RestoreExpiresAt = ""
	return rec
}

func (s *Service) urlTTL() time.Duration {
	if s.URLTTL > 0 {
		return s.URLTTL
	}
	return DefaultURLTTL
}

func (s *Service) now() time.Time {
	if s.Now != nil {
		return s.Now()
	}
	return time.Now()
}
