package compression

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
)

type DecompressInput struct {
	FileID     string `json:"fileId"`
	UploadID   string `json:"uploadId"`
	ChunkIndex int    `json:"chunkIndex"`
	ChunkKey   string `json:"chunkKey"`
	SHA256     string `json:"sha256"`
}

type DecompressOutput struct {
	PartNumber int32  `json:"partNumber"`
	ETag       string `json:"eTag"`
}

func (s *Service) Decompress(ctx context.Context, in DecompressInput) (DecompressOutput, error) {
	if in.FileID == "" || in.UploadID == "" || in.ChunkKey == "" || in.SHA256 == "" {
		return DecompressOutput{}, invalid("fileId, uploadId, chunkKey and sha256 are required")
	}
	if in.ChunkIndex < 0 || in.ChunkIndex >= 10000 {
		return DecompressOutput{}, invalid("chunkIndex %d is outside 0..9999", in.ChunkIndex)
	}
	rec, err := s.Records.Get(ctx, in.FileID)
	if err != nil {
		return DecompressOutput{}, fmt.Errorf("get record %s: %w", in.FileID, err)
	}
	t := telemetry{fileID: in.FileID, chunkIndex: in.ChunkIndex, operation: "decompress", level: rec.Level}

	began := time.Now()
	packed, err := s.read(ctx, s.Compressed, in.ChunkKey, 0, -1)
	if err != nil {
		return DecompressOutput{}, err
	}
	t.read, t.bytesIn = time.Since(began), len(packed)

	began = time.Now()
	data, engine, err := decompress(packed)
	if err != nil {
		return DecompressOutput{}, &HashMismatchError{fmt.Sprintf("chunk %d is corrupt: %v", in.ChunkIndex, err)}
	}
	t.process, t.bytesOut, t.engine = time.Since(began), len(data), engine

	began = time.Now()
	if hexHash(data) != in.SHA256 {
		return DecompressOutput{}, &HashMismatchError{fmt.Sprintf("chunk %d does not match the manifest", in.ChunkIndex)}
	}
	t.verify = time.Since(began)

	key := in.FileID + "/" + rec.FileName
	part := int32(in.ChunkIndex + 1)
	out, err := s.S3.UploadPart(ctx, &s3.UploadPartInput{
		Bucket: &s.Restored, Key: &key, UploadId: &in.UploadID, PartNumber: &part, Body: bytes.NewReader(data),
	})
	if err != nil {
		return DecompressOutput{}, fmt.Errorf("upload part %d of %s: %w", part, key, err)
	}
	s.record(t)
	return DecompressOutput{PartNumber: part, ETag: aws.ToString(out.ETag)}, nil
}

func decompress(packed []byte) ([]byte, string, error) {
	r, engine, err := decompressor(bytes.NewReader(packed))
	if err != nil {
		return nil, "", err
	}
	defer r.Close()
	data, err := io.ReadAll(io.LimitReader(r, MaxChunkSize+1))
	if err != nil {
		return nil, "", err
	}
	if len(data) > MaxChunkSize {
		return nil, "", fmt.Errorf("larger than %d bytes", MaxChunkSize)
	}
	return data, engine, nil
}
