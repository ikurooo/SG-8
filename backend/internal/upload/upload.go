// Package upload implements the upload endpoints of the API (see openapi.yaml).
// It contains the logic only; cmd/upload wires it to API Gateway.
package upload

import (
	"context"
	"crypto/rand"
	"fmt"
	"net/http"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"filestore/internal/files"
)

const (
	// MaxFileSize is the largest accepted file: 50 GiB.
	MaxFileSize int64 = 50 << 30
	// DefaultPartSize is the fixed multipart part size: 64 MiB (decision D6).
	DefaultPartSize int64 = 64 << 20
	// DefaultURLTTL is how long pre-signed part URLs stay valid.
	DefaultURLTTL = time.Hour

	maxNameLen       = 255
	defaultMimeType  = "application/octet-stream"
	maxMimeTypeBytes = 255
)

// Error codes, as listed in openapi.yaml.
const (
	CodeInvalidRequest = "INVALID_REQUEST"
	CodeFileTooLarge   = "FILE_TOO_LARGE"
)

// Error is a problem caused by the client. Any other error means a server fault.
type Error struct {
	Status  int
	Code    string
	Message string
}

func (e *Error) Error() string { return e.Code + ": " + e.Message }

func badRequest(code, format string, args ...any) *Error {
	return &Error{Status: http.StatusBadRequest, Code: code, Message: fmt.Sprintf(format, args...)}
}

// S3API is the part of *s3.Client that the service uses.
type S3API interface {
	CreateMultipartUpload(ctx context.Context, in *s3.CreateMultipartUploadInput, opts ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error)
	AbortMultipartUpload(ctx context.Context, in *s3.AbortMultipartUploadInput, opts ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
}

// Presigner is the part of *s3.PresignClient that the service uses.
type Presigner interface {
	PresignUploadPart(ctx context.Context, in *s3.UploadPartInput, opts ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error)
}

// Records is the part of *files.Store that the service uses.
type Records interface {
	Create(ctx context.Context, r files.Record) error
}

// Service implements the upload operations.
type Service struct {
	Records  Records
	S3       S3API
	Presign  Presigner
	Bucket   string        // originals bucket
	PartSize int64         // defaults to DefaultPartSize
	URLTTL   time.Duration // defaults to DefaultURLTTL
	NewID    func() string // defaults to a random UUID v4
	Now      func() time.Time
}

// CreateRequest is the body of POST /uploads.
type CreateRequest struct {
	FileName string `json:"fileName"`
	FileSize int64  `json:"fileSize"`
	MimeType string `json:"mimeType"`
}

// PartURL is a pre-signed URL for one part.
type PartURL struct {
	PartNumber int    `json:"partNumber"`
	URL        string `json:"url"`
}

// CreateResponse is the body of the 201 response of POST /uploads.
type CreateResponse struct {
	FileID       string    `json:"fileId"`
	UploadID     string    `json:"uploadId"`
	PartSize     int64     `json:"partSize"`
	PartCount    int       `json:"partCount"`
	URLExpiresAt string    `json:"urlExpiresAt"`
	Parts        []PartURL `json:"parts"`
}

// Create validates the request, starts an S3 multipart upload, signs all part
// URLs and stores the record in status UPLOADING.
//
// Order matters: the only step that needs cleanup is the record write, so it
// comes last. If it fails, the multipart upload is aborted again.
func (s *Service) Create(ctx context.Context, req CreateRequest) (*CreateResponse, error) {
	req, err := validate(req)
	if err != nil {
		return nil, err
	}

	partSize := s.partSize()
	partCount := int((req.FileSize + partSize - 1) / partSize)
	id := s.newID()
	key := id // object key inside the originals bucket

	mp, err := s.S3.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{
		Bucket:      &s.Bucket,
		Key:         &key,
		ContentType: &req.MimeType,
	})
	if err != nil {
		return nil, fmt.Errorf("create multipart upload: %w", err)
	}
	uploadID := aws.ToString(mp.UploadId)

	ttl := s.urlTTL()
	parts := make([]PartURL, 0, partCount)
	for n := 1; n <= partCount; n++ {
		p, err := s.Presign.PresignUploadPart(ctx, &s3.UploadPartInput{
			Bucket:     &s.Bucket,
			Key:        &key,
			UploadId:   &uploadID,
			PartNumber: aws.Int32(int32(n)),
		}, s3.WithPresignExpires(ttl))
		if err != nil {
			s.abort(ctx, key, uploadID)
			return nil, fmt.Errorf("presign part %d: %w", n, err)
		}
		parts = append(parts, PartURL{PartNumber: n, URL: p.URL})
	}

	err = s.Records.Create(ctx, files.Record{
		FileID:    id,
		FileName:  req.FileName,
		Size:      req.FileSize,
		MimeType:  req.MimeType,
		UploadID:  uploadID,
		PartSize:  partSize,
		PartCount: partCount,
	})
	if err != nil {
		s.abort(ctx, key, uploadID)
		return nil, fmt.Errorf("create record: %w", err)
	}

	return &CreateResponse{
		FileID:       id,
		UploadID:     uploadID,
		PartSize:     partSize,
		PartCount:    partCount,
		URLExpiresAt: s.now().Add(ttl).UTC().Format(time.RFC3339),
		Parts:        parts,
	}, nil
}

// abort cancels a multipart upload on a best-effort basis. It ignores the
// caller's cancellation, so cleanup still runs when the request timed out.
func (s *Service) abort(ctx context.Context, key, uploadID string) {
	_, _ = s.S3.AbortMultipartUpload(context.WithoutCancel(ctx), &s3.AbortMultipartUploadInput{
		Bucket: &s.Bucket, Key: &key, UploadId: &uploadID,
	})
}

func validate(req CreateRequest) (CreateRequest, error) {
	name := req.FileName
	if name == "" || len(trimSpaces(name)) == 0 {
		return req, badRequest(CodeInvalidRequest, "fileName is required")
	}
	if utf8.RuneCountInString(name) > maxNameLen {
		return req, badRequest(CodeInvalidRequest, "fileName is longer than %d characters", maxNameLen)
	}
	for _, r := range name {
		if r == '/' || r == '\\' || unicode.IsControl(r) {
			return req, badRequest(CodeInvalidRequest, "fileName must not contain path separators or control characters")
		}
	}
	if req.FileSize < 1 {
		return req, badRequest(CodeInvalidRequest, "fileSize must be at least 1 byte")
	}
	if req.FileSize > MaxFileSize {
		return req, badRequest(CodeFileTooLarge, "fileSize exceeds the maximum of %d bytes (50 GiB)", MaxFileSize)
	}
	if req.MimeType == "" {
		req.MimeType = defaultMimeType
	}
	if len(req.MimeType) > maxMimeTypeBytes {
		return req, badRequest(CodeInvalidRequest, "mimeType is too long")
	}
	return req, nil
}

func trimSpaces(s string) string {
	start, end := 0, len(s)
	for start < end && (s[start] == ' ' || s[start] == '\t') {
		start++
	}
	for end > start && (s[end-1] == ' ' || s[end-1] == '\t') {
		end--
	}
	return s[start:end]
}

func (s *Service) partSize() int64 {
	if s.PartSize > 0 {
		return s.PartSize
	}
	return DefaultPartSize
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

func (s *Service) newID() string {
	if s.NewID != nil {
		return s.NewID()
	}
	return newUUID()
}

// newUUID returns a random UUID v4.
func newUUID() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(err) // the system random source is broken; nothing sensible to do
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
