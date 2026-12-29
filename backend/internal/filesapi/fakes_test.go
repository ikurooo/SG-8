package filesapi

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"filestore/internal/apierr"
	"filestore/internal/files"
)

var testNow = time.Date(2026, 12, 12, 10, 0, 0, 0, time.UTC)

// ---- fake records: follows the real state machine ---------------------------

type fakeRecords struct {
	items        map[string]files.Record
	transitions  []files.Status
	setWhileOn   []files.Status
	deleted      []string
	failDelete   error
	transitionFn func(items map[string]files.Record) // simulates a concurrent change
}

func newRecords() *fakeRecords { return &fakeRecords{items: map[string]files.Record{}} }

func (f *fakeRecords) put(r files.Record) { f.items[r.FileID] = r }

func (f *fakeRecords) Get(_ context.Context, id string) (files.Record, error) {
	r, ok := f.items[id]
	if !ok {
		return files.Record{}, files.ErrNotFound
	}
	return r, nil
}

func (f *fakeRecords) List(context.Context) ([]files.Record, error) {
	out := []files.Record{}
	for _, r := range f.items {
		out = append(out, r)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAt > out[j].CreatedAt })
	return out, nil
}

func apply(r files.Record, opts []files.UpdateOption) files.Record {
	sets, removes := files.Changes(opts...)
	for k, v := range sets {
		switch k {
		case "executionArn":
			r.ExecutionArn = v.(string)
		}
	}
	for _, k := range removes {
		if k == "restoreExpiresAt" {
			r.RestoreExpiresAt = ""
		}
	}
	return r
}

func (f *fakeRecords) Transition(_ context.Context, id string, to files.Status, opts ...files.UpdateOption) (files.Record, error) {
	if f.transitionFn != nil {
		f.transitionFn(f.items)
	}
	r, ok := f.items[id]
	if !ok {
		return files.Record{}, files.ErrNotFound
	}
	if !files.CanTransition(r.Status, to) {
		return files.Record{}, &files.TransitionError{FileID: id, Current: r.Status, To: to}
	}
	r.Status = to
	r = apply(r, opts)
	f.items[id] = r
	f.transitions = append(f.transitions, to)
	return r, nil
}

func (f *fakeRecords) SetWhile(_ context.Context, id string, status files.Status, opts ...files.UpdateOption) (files.Record, error) {
	r, ok := f.items[id]
	if !ok {
		return files.Record{}, files.ErrNotFound
	}
	if r.Status != status {
		return files.Record{}, &files.TransitionError{FileID: id, Current: r.Status, To: status}
	}
	r = apply(r, opts)
	f.items[id] = r
	f.setWhileOn = append(f.setWhileOn, status)
	return r, nil
}

func (f *fakeRecords) Delete(_ context.Context, id string) error {
	if f.failDelete != nil {
		return f.failDelete
	}
	delete(f.items, id)
	f.deleted = append(f.deleted, id)
	return nil
}

// ---- fake S3 -----------------------------------------------------------------

type fakeUpload struct{ bucket, key, id string }

type fakeS3 struct {
	objects  map[string]bool // "bucket/key"
	uploads  []fakeUpload    // open multipart uploads
	aborted  []string        // "bucket/key/id"
	pageSize int             // objects per ListObjectsV2 page, default 1000
	headErr  error
	delErr   error
}

func newS3() *fakeS3 { return &fakeS3{objects: map[string]bool{}} }

func (f *fakeS3) add(bucket, key string) { f.objects[bucket+"/"+key] = true }
func (f *fakeS3) has(bucket, key string) bool {
	return f.objects[bucket+"/"+key]
}

func apiErr(code string) error { return &smithy.GenericAPIError{Code: code, Message: code} }

func (f *fakeS3) HeadObject(_ context.Context, in *s3.HeadObjectInput, _ ...func(*s3.Options)) (*s3.HeadObjectOutput, error) {
	if f.headErr != nil {
		return nil, f.headErr
	}
	if !f.has(*in.Bucket, *in.Key) {
		return nil, apiErr("NotFound")
	}
	return &s3.HeadObjectOutput{}, nil
}

func (f *fakeS3) DeleteObject(_ context.Context, in *s3.DeleteObjectInput, _ ...func(*s3.Options)) (*s3.DeleteObjectOutput, error) {
	if f.delErr != nil {
		return nil, f.delErr
	}
	delete(f.objects, *in.Bucket+"/"+*in.Key)
	return &s3.DeleteObjectOutput{}, nil
}

func (f *fakeS3) DeleteObjects(_ context.Context, in *s3.DeleteObjectsInput, _ ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error) {
	for _, o := range in.Delete.Objects {
		delete(f.objects, *in.Bucket+"/"+*o.Key)
	}
	return &s3.DeleteObjectsOutput{}, nil
}

func (f *fakeS3) ListObjectsV2(_ context.Context, in *s3.ListObjectsV2Input, _ ...func(*s3.Options)) (*s3.ListObjectsV2Output, error) {
	var keys []string
	for full := range f.objects {
		if strings.HasPrefix(full, *in.Bucket+"/"+*in.Prefix) {
			keys = append(keys, strings.TrimPrefix(full, *in.Bucket+"/"))
		}
	}
	sort.Strings(keys)
	size := f.pageSize
	if size == 0 {
		size = 1000
	}
	start := 0
	if in.ContinuationToken != nil {
		start, _ = strconv.Atoi(*in.ContinuationToken)
	}
	end := start + size
	out := &s3.ListObjectsV2Output{}
	if end < len(keys) {
		out.IsTruncated = aws.Bool(true)
		out.NextContinuationToken = aws.String(strconv.Itoa(end))
	} else {
		end = len(keys)
	}
	for _, k := range keys[start:end] {
		out.Contents = append(out.Contents, types.Object{Key: aws.String(k)})
	}
	return out, nil
}

func (f *fakeS3) AbortMultipartUpload(_ context.Context, in *s3.AbortMultipartUploadInput, _ ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error) {
	f.aborted = append(f.aborted, fmt.Sprintf("%s/%s/%s", *in.Bucket, *in.Key, *in.UploadId))
	return &s3.AbortMultipartUploadOutput{}, nil
}

func (f *fakeS3) ListMultipartUploads(_ context.Context, in *s3.ListMultipartUploadsInput, _ ...func(*s3.Options)) (*s3.ListMultipartUploadsOutput, error) {
	out := &s3.ListMultipartUploadsOutput{}
	for _, u := range f.uploads {
		if u.bucket == *in.Bucket && strings.HasPrefix(u.key, *in.Prefix) {
			out.Uploads = append(out.Uploads, types.MultipartUpload{Key: aws.String(u.key), UploadId: aws.String(u.id)})
		}
	}
	return out, nil
}

// ---- fake presigner ----------------------------------------------------------

type fakePresigner struct {
	bucket, key, disposition string
	ttl                      time.Duration
}

func (f *fakePresigner) PresignGetObject(_ context.Context, in *s3.GetObjectInput, opts ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error) {
	var o s3.PresignOptions
	for _, fn := range opts {
		fn(&o)
	}
	f.bucket, f.key, f.ttl = *in.Bucket, *in.Key, o.Expires
	f.disposition = aws.ToString(in.ResponseContentDisposition)
	return &v4.PresignedHTTPRequest{URL: "http://localhost:4566/" + *in.Bucket + "/" + *in.Key + "?signed"}, nil
}

// ---- fake workflows ----------------------------------------------------------

type fakeWorkflows struct {
	available bool
	startErr  error
	stopErr   error
	started   []string
	stopped   []string
}

func (f *fakeWorkflows) RestoreAvailable() bool { return f.available }
func (f *fakeWorkflows) StartRestore(_ context.Context, id string) (string, error) {
	if f.startErr != nil {
		return "", f.startErr
	}
	f.started = append(f.started, id)
	return "arn:exec-" + id, nil
}
func (f *fakeWorkflows) Stop(_ context.Context, arn string) error {
	if f.stopErr != nil {
		return f.stopErr
	}
	f.stopped = append(f.stopped, arn)
	return nil
}

// ---- setup and helpers ---------------------------------------------------------

type rig struct {
	svc *Service
	rec *fakeRecords
	s3  *fakeS3
	ps  *fakePresigner
	wf  *fakeWorkflows
}

func newRig() *rig {
	r := &rig{rec: newRecords(), s3: newS3(), ps: &fakePresigner{}, wf: &fakeWorkflows{available: true}}
	r.svc = &Service{
		Records: r.rec, S3: r.s3, Presign: r.ps, Workflows: r.wf,
		Buckets: Buckets{Originals: "originals", Compressed: "compressed", Restored: "restored"},
		Now:     func() time.Time { return testNow },
	}
	return r
}

func record(status files.Status) files.Record {
	return files.Record{FileID: "f1", FileName: "report.csv", Size: 100, Status: status, CreatedAt: "2026-12-01T00:00:00Z"}
}

func wantAPIError(t *testing.T, err error, status int, code string) {
	t.Helper()
	var ae *apierr.Error
	if !errors.As(err, &ae) {
		t.Fatalf("got %v, want an API error %d %s", err, status, code)
	}
	if ae.Status != status || ae.Code != code {
		t.Fatalf("got %d %s (%s), want %d %s", ae.Status, ae.Code, ae.Message, status, code)
	}
}
