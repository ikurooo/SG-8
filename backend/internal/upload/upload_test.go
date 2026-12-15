package upload

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"filestore/internal/files"
)

type fakeS3 struct {
	created   []*s3.CreateMultipartUploadInput
	aborted   []*s3.AbortMultipartUploadInput
	createErr error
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

type fakePresigner struct{ calls int }

func (f *fakePresigner) PresignUploadPart(_ context.Context, in *s3.UploadPartInput, _ ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error) {
	f.calls++
	return &v4.PresignedHTTPRequest{URL: fmt.Sprintf("http://localhost:4566/%s/%s?partNumber=%d", *in.Bucket, *in.Key, *in.PartNumber)}, nil
}

type fakeRecords struct {
	created []files.Record
	err     error
}

func (f *fakeRecords) Create(_ context.Context, r files.Record) error {
	if f.err != nil {
		return f.err
	}
	f.created = append(f.created, r)
	return nil
}

func newService() (*Service, *fakeS3, *fakePresigner, *fakeRecords) {
	s3f, pf, rf := &fakeS3{}, &fakePresigner{}, &fakeRecords{}
	return &Service{
		Records: rf, S3: s3f, Presign: pf, Bucket: "originals",
		NewID: func() string { return "file-1" },
		Now:   func() time.Time { return time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC) },
	}, s3f, pf, rf
}

const MiB = int64(1 << 20)

func TestCreatePartMath(t *testing.T) {
	tests := []struct {
		name  string
		size  int64
		parts int
	}{
		{"1 byte", 1, 1},
		{"exactly one part", 64 * MiB, 1},
		{"one byte over", 64*MiB + 1, 2},
		{"150 MiB", 150 * MiB, 3},
		{"50 GiB", MaxFileSize, 800},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc, _, pf, _ := newService()
			resp, err := svc.Create(context.Background(), CreateRequest{FileName: "a.bin", FileSize: tc.size})
			if err != nil {
				t.Fatal(err)
			}
			if resp.PartCount != tc.parts || len(resp.Parts) != tc.parts || pf.calls != tc.parts {
				t.Errorf("partCount=%d urls=%d presigns=%d, want %d", resp.PartCount, len(resp.Parts), pf.calls, tc.parts)
			}
			for i, p := range resp.Parts {
				if p.PartNumber != i+1 {
					t.Fatalf("part %d has number %d", i, p.PartNumber)
				}
			}
		})
	}
}

func TestCreateHappyPath(t *testing.T) {
	svc, s3f, _, rf := newService()
	resp, err := svc.Create(context.Background(), CreateRequest{FileName: "report.csv", FileSize: 10 * MiB, MimeType: "text/csv"})
	if err != nil {
		t.Fatal(err)
	}
	if resp.FileID != "file-1" || resp.UploadID != "upload-1" || resp.PartSize != 64*MiB {
		t.Errorf("unexpected response: %+v", resp)
	}
	if resp.URLExpiresAt != "2026-12-12T11:00:00Z" {
		t.Errorf("urlExpiresAt = %s", resp.URLExpiresAt)
	}
	if len(s3f.created) != 1 || *s3f.created[0].Bucket != "originals" || *s3f.created[0].Key != "file-1" || *s3f.created[0].ContentType != "text/csv" {
		t.Errorf("unexpected multipart request: %+v", s3f.created)
	}
	if len(rf.created) != 1 {
		t.Fatalf("records created: %d", len(rf.created))
	}
	r := rf.created[0]
	if r.FileID != "file-1" || r.FileName != "report.csv" || r.Size != 10*MiB || r.UploadID != "upload-1" || r.PartCount != 1 || r.PartSize != 64*MiB {
		t.Errorf("unexpected record: %+v", r)
	}
	if len(s3f.aborted) != 0 {
		t.Error("nothing should be aborted on success")
	}
}

func TestCreateDefaultsMimeType(t *testing.T) {
	svc, _, _, rf := newService()
	if _, err := svc.Create(context.Background(), CreateRequest{FileName: "x", FileSize: 1}); err != nil {
		t.Fatal(err)
	}
	if rf.created[0].MimeType != "application/octet-stream" {
		t.Errorf("mimeType = %q", rf.created[0].MimeType)
	}
}

func TestCreateValidation(t *testing.T) {
	tests := []struct {
		name string
		req  CreateRequest
		code string
	}{
		{"empty name", CreateRequest{FileName: "", FileSize: 1}, CodeInvalidRequest},
		{"blank name", CreateRequest{FileName: "   ", FileSize: 1}, CodeInvalidRequest},
		{"slash in name", CreateRequest{FileName: "a/b", FileSize: 1}, CodeInvalidRequest},
		{"backslash in name", CreateRequest{FileName: `a\b`, FileSize: 1}, CodeInvalidRequest},
		{"control char in name", CreateRequest{FileName: "a\x00b", FileSize: 1}, CodeInvalidRequest},
		{"name too long", CreateRequest{FileName: strings.Repeat("a", 256), FileSize: 1}, CodeInvalidRequest},
		{"zero size", CreateRequest{FileName: "a", FileSize: 0}, CodeInvalidRequest},
		{"negative size", CreateRequest{FileName: "a", FileSize: -5}, CodeInvalidRequest},
		{"too large", CreateRequest{FileName: "a", FileSize: MaxFileSize + 1}, CodeFileTooLarge},
		{"mime too long", CreateRequest{FileName: "a", FileSize: 1, MimeType: strings.Repeat("x", 256)}, CodeInvalidRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc, s3f, _, rf := newService()
			_, err := svc.Create(context.Background(), tc.req)
			var apiErr *Error
			if !errors.As(err, &apiErr) || apiErr.Code != tc.code || apiErr.Status != http.StatusBadRequest {
				t.Fatalf("got %v, want %s", err, tc.code)
			}
			if len(s3f.created) != 0 || len(rf.created) != 0 {
				t.Error("invalid input must not touch S3 or DynamoDB")
			}
		})
	}
}

func TestCreateAcceptsUnicodeName(t *testing.T) {
	svc, _, _, _ := newService()
	if _, err := svc.Create(context.Background(), CreateRequest{FileName: "Übersicht – Q4 日本語.txt", FileSize: 1}); err != nil {
		t.Errorf("unicode names must be accepted: %v", err)
	}
}

func TestCreateS3FailureWritesNoRecord(t *testing.T) {
	svc, s3f, _, rf := newService()
	s3f.createErr = errors.New("s3 down")
	_, err := svc.Create(context.Background(), CreateRequest{FileName: "a", FileSize: 1})
	var apiErr *Error
	if err == nil || errors.As(err, &apiErr) {
		t.Fatalf("want a server error, got %v", err)
	}
	if len(rf.created) != 0 {
		t.Error("no record may exist when the multipart upload could not be started")
	}
}

func TestCreateRecordFailureAbortsUpload(t *testing.T) {
	svc, s3f, _, rf := newService()
	rf.err = errors.New("dynamodb down")
	if _, err := svc.Create(context.Background(), CreateRequest{FileName: "a", FileSize: 1}); err == nil {
		t.Fatal("want error")
	}
	if len(s3f.aborted) != 1 || *s3f.aborted[0].UploadId != "upload-1" || *s3f.aborted[0].Key != "file-1" {
		t.Errorf("multipart upload must be aborted, got %+v", s3f.aborted)
	}
}

func TestNewUUIDFormat(t *testing.T) {
	id := newUUID()
	if len(id) != 36 || id[14] != '4' || strings.Count(id, "-") != 4 {
		t.Errorf("not a UUID v4: %s", id)
	}
	if id == newUUID() {
		t.Error("ids must be unique")
	}
}
