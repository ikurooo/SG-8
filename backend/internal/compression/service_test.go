package compression

import (
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"strings"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"filestore/internal/files"
)

type fakeS3 struct {
	objects map[string][]byte // "bucket/key"
	parts   map[string][]byte // "bucket/key#part"
}

func (f *fakeS3) GetObject(_ context.Context, in *s3.GetObjectInput, _ ...func(*s3.Options)) (*s3.GetObjectOutput, error) {
	data, ok := f.objects[*in.Bucket+"/"+*in.Key]
	if !ok {
		return nil, errors.New("NoSuchKey")
	}
	if in.Range != nil {
		var a, b int
		if _, err := fmt.Sscanf(*in.Range, "bytes=%d-%d", &a, &b); err != nil {
			return nil, err
		}
		data = data[a:min(b+1, len(data))]
	}
	return &s3.GetObjectOutput{Body: io.NopCloser(bytes.NewReader(data))}, nil
}

func (f *fakeS3) PutObject(_ context.Context, in *s3.PutObjectInput, _ ...func(*s3.Options)) (*s3.PutObjectOutput, error) {
	data, err := io.ReadAll(in.Body)
	f.objects[*in.Bucket+"/"+*in.Key] = data
	return &s3.PutObjectOutput{}, err
}

func (f *fakeS3) UploadPart(_ context.Context, in *s3.UploadPartInput, _ ...func(*s3.Options)) (*s3.UploadPartOutput, error) {
	data, err := io.ReadAll(in.Body)
	f.parts[fmt.Sprintf("%s/%s#%d", *in.Bucket, *in.Key, *in.PartNumber)] = data
	return &s3.UploadPartOutput{ETag: aws.String("tag")}, err
}

type fakeRecords struct{}

func (fakeRecords) Get(context.Context, string) (files.Record, error) {
	return files.Record{FileName: "a.txt", Level: 3}, nil
}

func newService() (*Service, *fakeS3) {
	f := &fakeS3{objects: map[string][]byte{}, parts: map[string][]byte{}}
	return &Service{
		S3: f, Records: fakeRecords{},
		Originals: "originals", Compressed: "compressed", Restored: "restored",
		Engine: Zstd, Level: 3,
		Log: slog.New(slog.NewJSONHandler(io.Discard, nil)),
	}, f
}

var text = []byte(strings.Repeat("2026-12-25 INFO request served in 12ms\n", 50_000))

func TestInspect(t *testing.T) {
	random := make([]byte, 100_000)
	rand.Read(random)
	jpeg := append([]byte{0xff, 0xd8, 0xff, 0xe0}, text...)

	for name, tc := range map[string]struct {
		data []byte
		want bool
	}{
		"text":   {text, true},
		"random": {random, false},
		"jpeg":   {jpeg, false}, // recognised by content, although it would shrink
		"empty":  {nil, false},
	} {
		s, f := newService()
		f.objects["originals/id"] = tc.data
		out, err := s.Inspect(context.Background(), InspectInput{FileID: "id", Key: "id", Size: int64(len(tc.data))})
		if err != nil || out.Compressible != tc.want {
			t.Errorf("%s: got %+v, %v; want compressible=%v", name, out, err, tc.want)
		}
	}
}

func TestChunkRoundTrip(t *testing.T) {
	ctx := context.Background()
	for engine, level := range map[string]int{Zstd: 3, Gzip: 6} {
		s, f := newService()
		f.objects["originals/id"] = text
		start, length := int64(1000), int64(500_000)

		c, err := s.Compress(ctx, CompressInput{FileID: "id", Key: "id", ChunkIndex: 2, Start: start, Length: length, Engine: engine, Level: level})
		if err != nil {
			t.Fatalf("%s: compress: %v", engine, err)
		}
		if c.CompressedSize >= length || int64(len(f.objects["compressed/id/chunks/2"])) != c.CompressedSize {
			t.Errorf("%s: wrong compressed size %d", engine, c.CompressedSize)
		}

		d, err := s.Decompress(ctx, DecompressInput{FileID: "id", UploadID: "u", ChunkIndex: 2, ChunkKey: "id/chunks/2", SHA256: c.SHA256})
		if err != nil || d.PartNumber != 3 || d.ETag != "tag" {
			t.Fatalf("%s: decompress: %+v, %v", engine, d, err)
		}
		if !bytes.Equal(f.parts["restored/id/a.txt#3"], text[start:start+length]) {
			t.Errorf("%s: restored part differs from the original range", engine)
		}
	}
}

func TestDecompressRejectsDamagedChunk(t *testing.T) {
	good, err := compress(text, Zstd, 3)
	if err != nil {
		t.Fatal(err)
	}
	for name, tc := range map[string]struct {
		chunk []byte
		sum   string
	}{
		"truncated":  {good[:len(good)/2], hexHash(text)},
		"not packed": {text, hexHash(text)},
		"wrong hash": {good, hexHash(nil)},
	} {
		s, f := newService()
		f.objects["compressed/k"] = tc.chunk
		_, err := s.Decompress(context.Background(), DecompressInput{FileID: "id", UploadID: "u", ChunkKey: "k", SHA256: tc.sum})
		var mismatch *HashMismatchError
		if !errors.As(err, &mismatch) || len(f.parts) != 0 {
			t.Errorf("%s: got %v with %d parts, want HashMismatchError and no upload", name, err, len(f.parts))
		}
	}
}
