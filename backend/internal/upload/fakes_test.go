package upload

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"filestore/internal/files"
)

const MiB = int64(1 << 20)

// ---- fake S3 ---------------------------------------------------------------

type fakeS3 struct {
	created   []*s3.CreateMultipartUploadInput
	aborted   []*s3.AbortMultipartUploadInput
	createErr error

	pages     [][]types.Part // ListParts answers, one page per call
	listCalls int
	listErr   error

	completed   []*s3.CompleteMultipartUploadInput
	completeErr error

	headSize int64
	headErr  error
	deleted  []*s3.DeleteObjectInput
}

func (f *fakeS3) CreateMultipartUpload(_ context.Context, in *s3.CreateMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error) {
	if f.createErr != nil {
		return nil, f.createErr
	}
	f.created = append(f.created, in)
	id := "upload-1"
	return &s3.CreateMultipartUploadOutput{UploadId: &id}, nil
}

func (f *fakeS3) AbortMultipartUpload(_ context.Context, in *s3.AbortMultipartUploadInput, _ ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	f.aborted = append(f.aborted, in)
	return &s3.AbortMultipartUploadOutput{}, nil
}

func (f *fakeS3) ListParts(_ context.Context, _ *s3.ListPartsInput, _ ...func(*s3.Options)) (*s3.ListPartsOutput, error) {
	if f.listErr != nil {
		return nil, f.listErr
	}
	if len(f.pages) == 0 {
		return &s3.ListPartsOutput{}, nil
	}
	i := f.listCalls
	f.listCalls++
	out := &s3.ListPartsOutput{Parts: f.pages[i]}
	if i < len(f.pages)-1 {
		out.IsTruncated = aws.Bool(true)
		out.NextPartNumberMarker = aws.String(fmt.Sprint(i + 1))
	}
	return out, nil
}

func (f *fakeS3) CompleteMultipartUpload(_ context.Context, in *s3.CompleteMultipartUploadInput, _ ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error) {
	f.completed = append(f.completed, in)
	if f.completeErr != nil {
		return nil, f.completeErr
	}
	return &s3.CompleteMultipartUploadOutput{}, nil
}

func (f *fakeS3) HeadObject(_ context.Context, _ *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	if f.headErr != nil {
		return nil, f.headErr
	}
	return &s3.HeadObjectOutput{ContentLength: aws.Int64(f.headSize)}, nil
}

func (f *fakeS3) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	f.deleted = append(f.deleted, in)
	return &s3.DeleteObjectOutput{}, nil
}

func apiErr(code string) error { return &smithy.GenericAPIError{Code: code, Message: code} }

func part(n int32, etag string, size int64) types.Part {
	return types.Part{PartNumber: aws.Int32(n), ETag: aws.String(etag), Size: aws.Int64(size)}
}

// ---- fake presigner --------------------------------------------------------

type fakePresigner struct{ calls int }

func (f *fakePresigner) PresignUploadPart(_ context.Context, in *s3.UploadPartInput, _ ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error) {
	f.calls++
	return &v4.PresignedHTTPRequest{URL: fmt.Sprintf("http://localhost:4566/%s/%s?partNumber=%d", *in.Bucket, *in.Key, *in.PartNumber)}, nil
}

// ---- fake records ----------------------------------------------------------

type fakeRecords struct {
	items       map[string]files.Record
	created     []files.Record
	err         error // returned by Create
	transitions []files.Status

	// beforeTransition lets a test change the stored state right before a
	// Transition, to simulate a concurrent request.
	beforeTransition func(items map[string]files.Record)
}

func newFakeRecords() *fakeRecords { return &fakeRecords{items: map[string]files.Record{}} }

func (f *fakeRecords) put(r files.Record) { f.items[r.FileID] = r }

func (f *fakeRecords) Create(_ context.Context, r files.Record) error {
	if f.err != nil {
		return f.err
	}
	r.Status = files.Uploading
	f.items[r.FileID] = r
	f.created = append(f.created, r)
	return nil
}

func (f *fakeRecords) Get(_ context.Context, id string) (files.Record, error) {
	r, ok := f.items[id]
	if !ok {
		return files.Record{}, files.ErrNotFound
	}
	return r, nil
}

// Transition follows the real state machine. When moving to UPLOADED it also
// clears uploadId, which is what the real call does through files.Remove.
func (f *fakeRecords) Transition(_ context.Context, id string, to files.Status, _ ...files.UpdateOption) (files.Record, error) {
	if f.beforeTransition != nil {
		f.beforeTransition(f.items)
	}
	r, ok := f.items[id]
	if !ok {
		return files.Record{}, files.ErrNotFound
	}
	if !files.CanTransition(r.Status, to) {
		return files.Record{}, &files.TransitionError{FileID: id, Current: r.Status, To: to}
	}
	r.Status = to
	if to == files.Uploaded {
		r.UploadID = ""
	}
	f.items[id] = r
	f.transitions = append(f.transitions, to)
	return r, nil
}

// ---- helpers ---------------------------------------------------------------

func newService() (*Service, *fakeS3, *fakePresigner, *fakeRecords) {
	s3f, pf, rf := &fakeS3{}, &fakePresigner{}, newFakeRecords()
	return &Service{
		Records: rf, S3: s3f, Presign: pf, Bucket: "originals",
		NewID: func() string { return "file-1" },
		Now:   func() time.Time { return time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC) },
	}, s3f, pf, rf
}

// seed stores an UPLOADING record as Create would have written it.
func seed(rf *fakeRecords, size int64, partCount int) files.Record {
	r := files.Record{
		FileID: "file-1", FileName: "a.bin", Size: size, MimeType: "application/octet-stream",
		Status: files.Uploading, UploadID: "upload-1", PartSize: DefaultPartSize, PartCount: partCount,
		CreatedAt: "c", UpdatedAt: "u",
	}
	rf.put(r)
	return r
}

func wantAPIError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var ae *Error
	if !errors.As(err, &ae) {
		t.Fatalf("got %v, want an API error %d %s", err, status, code)
	}
	if ae.Status != status || ae.Code != code {
		t.Fatalf("got %d %s (%s), want %d %s", ae.Status, ae.Code, ae.Message, status, code)
	}
}
