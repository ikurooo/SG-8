package compression

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/service/s3"
)

// MaxChunkSize bounds the memory one invocation needs.
const MaxChunkSize = 128 << 20

type CompressInput struct {
	FileID     string `json:"fileId"`
	Bucket     string `json:"bucket"`
	Key        string `json:"key"`
	ChunkIndex int    `json:"chunkIndex"`
	Start      int64  `json:"start"`
	Length     int64  `json:"length"`
	Engine     string `json:"engine"`
	Level      int    `json:"level"`
}

type CompressOutput struct {
	ChunkIndex     int    `json:"chunkIndex"`
	CompressedSize int64  `json:"compressedSize"`
	SHA256         string `json:"sha256"`
}

func ChunkKey(fileID string, index int) string {
	return fmt.Sprintf("%s/chunks/%d", fileID, index)
}

func (s *Service) Compress(ctx context.Context, in CompressInput) (CompressOutput, error) {
	if in.FileID == "" || in.Key == "" || in.ChunkIndex < 0 || in.Start < 0 {
		return CompressOutput{}, invalid("fileId, key and non-negative chunkIndex and start are required")
	}
	if in.Length <= 0 || in.Length > MaxChunkSize {
		return CompressOutput{}, invalid("length %d is outside 1..%d", in.Length, MaxChunkSize)
	}
	if err := ValidateEngine(in.Engine, in.Level); err != nil {
		return CompressOutput{}, err
	}
	bucket := in.Bucket
	if bucket == "" {
		bucket = s.Originals
	}
	t := telemetry{fileID: in.FileID, chunkIndex: in.ChunkIndex, operation: "compress", engine: in.Engine, level: in.Level}

	began := time.Now()
	data, err := s.read(ctx, bucket, in.Key, in.Start, in.Length)
	if err != nil {
		return CompressOutput{}, err
	}
	t.read, t.bytesIn = time.Since(began), len(data)

	began = time.Now()
	packed, err := compress(data, in.Engine, in.Level)
	if err != nil {
		return CompressOutput{}, err
	}
	t.process, t.bytesOut = time.Since(began), len(packed)

	began = time.Now()
	sum := hexHash(data)
	got, err := hashDecompressed(packed)
	if err != nil {
		return CompressOutput{}, &HashMismatchError{fmt.Sprintf("chunk %d cannot be decompressed: %v", in.ChunkIndex, err)}
	}
	if got != sum {
		return CompressOutput{}, &HashMismatchError{fmt.Sprintf("chunk %d changed in the round trip", in.ChunkIndex)}
	}
	t.verify = time.Since(began)

	key := ChunkKey(in.FileID, in.ChunkIndex)
	if _, err := s.S3.PutObject(ctx, &s3.PutObjectInput{Bucket: &s.Compressed, Key: &key, Body: bytes.NewReader(packed)}); err != nil {
		return CompressOutput{}, fmt.Errorf("put %s/%s: %w", s.Compressed, key, err)
	}
	s.record(t)
	return CompressOutput{ChunkIndex: in.ChunkIndex, CompressedSize: int64(len(packed)), SHA256: sum}, nil
}

func hashDecompressed(packed []byte) (string, error) {
	r, _, err := decompressor(bytes.NewReader(packed))
	if err != nil {
		return "", err
	}
	defer r.Close()
	h := sha256.New()
	if _, err := io.Copy(h, r); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}
