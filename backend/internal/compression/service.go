package compression

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"log/slog"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"

	"filestore/internal/files"
)

const SampleSize = 1 << 20
const minSaving = 0.05

type S3API interface {
	GetObject(ctx context.Context, in *s3.GetObjectInput, opts ...func(*s3.Options)) (*s3.GetObjectOutput, error)
	PutObject(ctx context.Context, in *s3.PutObjectInput, opts ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	UploadPart(ctx context.Context, in *s3.UploadPartInput, opts ...func(*s3.Options)) (*s3.UploadPartOutput, error)
}

type Records interface {
	Get(ctx context.Context, fileID string) (files.Record, error)
}

type Service struct {
	S3         S3API
	Records    Records
	Originals  string
	Compressed string
	Restored   string
	Engine     string
	Level      int
	MemoryMB   int
	Log        *slog.Logger
}

type HashMismatchError struct{ Message string }

func (e *HashMismatchError) Error() string { return e.Message }

type InvalidInputError struct{ Message string }

func (e *InvalidInputError) Error() string { return e.Message }

func invalid(format string, args ...any) error {
	return &InvalidInputError{Message: fmt.Sprintf(format, args...)}
}

func (s *Service) read(ctx context.Context, bucket, key string, start, length int64) ([]byte, error) {
	in := &s3.GetObjectInput{Bucket: &bucket, Key: &key}
	if length >= 0 {
		r := fmt.Sprintf("bytes=%d-%d", start, start+length-1)
		in.Range = &r
	}
	out, err := s.S3.GetObject(ctx, in)
	if err != nil {
		return nil, fmt.Errorf("get %s/%s: %w", bucket, key, err)
	}
	defer out.Body.Close()
	data, err := io.ReadAll(out.Body)
	if err != nil {
		return nil, fmt.Errorf("read %s/%s: %w", bucket, key, err)
	}
	if length >= 0 && int64(len(data)) != length {
		return nil, fmt.Errorf("%s/%s: got %d bytes at offset %d, want %d", bucket, key, len(data), start, length)
	}
	return data, nil
}

type telemetry struct {
	fileID, operation, engine string
	chunkIndex, level         int
	bytesIn, bytesOut         int
	read, process, verify     time.Duration
}

func (s *Service) record(t telemetry) {
	s.Log.Info("chunk",
		"fileId", t.fileID, "chunkIndex", t.chunkIndex, "operation", t.operation,
		"engine", t.engine, "level", t.level, "memoryMb", s.MemoryMB,
		"bytesIn", t.bytesIn, "bytesOut", t.bytesOut,
		"readMs", t.read.Milliseconds(), "processMs", t.process.Milliseconds(), "verifyMs", t.verify.Milliseconds())
}

func hexHash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
