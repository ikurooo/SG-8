package upload

import (
	"context"
	"errors"
	"net/http"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/aws"

	"filestore/internal/files"
)

func twoParts() CompleteRequest {
	return CompleteRequest{UploadID: "upload-1", Parts: []CompletePart{{1, `"e1"`}, {2, `"e2"`}}}
}

// 100 MiB in two parts: the common case for most tests below.
func setup2() (*Service, *fakeS3, *fakeRecords) {
	svc, s3f, _, rf := newService()
	seed(rf, 100*MiB, 2)
	s3f.headSize = 100 * MiB
	return svc, s3f, rf
}

func TestCompleteHappyPath(t *testing.T) {
	svc, s3f, rf := setup2()
	req := twoParts()
	req.Parts[0], req.Parts[1] = req.Parts[1], req.Parts[0] // client sends them out of order

	info, err := svc.Complete(context.Background(), "file-1", req)
	if err != nil {
		t.Fatal(err)
	}
	if info.Status != files.Uploaded || info.FileID != "file-1" {
		t.Errorf("unexpected info: %+v", info)
	}
	if len(s3f.completed) != 1 {
		t.Fatalf("CompleteMultipartUpload calls: %d", len(s3f.completed))
	}
	in := s3f.completed[0]
	if *in.Bucket != "originals" || *in.Key != "file-1" || *in.UploadId != "upload-1" {
		t.Errorf("unexpected input: %+v", in)
	}
	var order []int32
	for _, p := range in.MultipartUpload.Parts {
		order = append(order, aws.ToInt32(p.PartNumber))
	}
	if !reflect.DeepEqual(order, []int32{1, 2}) {
		t.Errorf("parts must reach S3 sorted, got %v", order)
	}
	if got := rf.items["file-1"]; got.Status != files.Uploaded || got.UploadID != "" {
		t.Errorf("record: %+v", got)
	}
}

func TestCompleteIsIdempotent(t *testing.T) {
	for _, st := range []files.Status{files.Uploaded, files.Compressing, files.Compressed, files.StoredRaw} {
		svc, s3f, rf := setup2()
		r := rf.items["file-1"]
		r.Status = st
		rf.put(r)

		info, err := svc.Complete(context.Background(), "file-1", twoParts())
		if err != nil || info.Status != st {
			t.Errorf("%s: got %+v, %v", st, info, err)
		}
		if len(s3f.completed) != 0 || len(rf.transitions) != 0 {
			t.Errorf("%s: a repeated call must not touch S3 or the record", st)
		}
	}
}

func TestCompleteNotFoundAndDeleting(t *testing.T) {
	svc, _, rf := setup2()
	_, err := svc.Complete(context.Background(), "nope", twoParts())
	wantAPIError(t, err, http.StatusNotFound, CodeNotFound)

	r := rf.items["file-1"]
	r.Status = files.Deleting
	rf.put(r)
	_, err = svc.Complete(context.Background(), "file-1", twoParts())
	wantAPIError(t, err, http.StatusConflict, CodeInvalidState)
}

func TestCompleteWrongUploadID(t *testing.T) {
	svc, s3f, _ := setup2()
	req := twoParts()
	req.UploadID = "someone-elses"
	_, err := svc.Complete(context.Background(), "file-1", req)
	wantAPIError(t, err, http.StatusBadRequest, CodeInvalidRequest)
	if len(s3f.completed) != 0 {
		t.Error("S3 must not be called")
	}
}

func TestCompleteRejectsBadPartLists(t *testing.T) {
	tests := []struct {
		name  string
		parts []CompletePart
		code  string
	}{
		{"missing part", []CompletePart{{1, "a"}}, CodeUploadIncomplete},
		{"no parts", nil, CodeUploadIncomplete},
		{"too many parts", []CompletePart{{1, "a"}, {2, "b"}, {3, "c"}}, CodeInvalidRequest},
		{"duplicate", []CompletePart{{1, "a"}, {1, "b"}}, CodeInvalidRequest},
		{"part 0", []CompletePart{{0, "a"}, {1, "b"}}, CodeInvalidRequest},
		{"empty etag", []CompletePart{{1, "a"}, {2, ""}}, CodeInvalidRequest},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			svc, s3f, rf := setup2()
			_, err := svc.Complete(context.Background(), "file-1", CompleteRequest{UploadID: "upload-1", Parts: tc.parts})
			wantAPIError(t, err, http.StatusBadRequest, tc.code)
			if len(s3f.completed) != 0 || len(rf.transitions) != 0 {
				t.Error("nothing may change")
			}
		})
	}
}

func TestCompleteS3RejectsParts(t *testing.T) {
	for _, code := range []string{"InvalidPart", "InvalidPartOrder", "EntityTooSmall"} {
		svc, s3f, rf := setup2()
		s3f.completeErr = apiErr(code)
		_, err := svc.Complete(context.Background(), "file-1", twoParts())
		wantAPIError(t, err, http.StatusBadRequest, CodeUploadIncomplete)
		if rf.items["file-1"].Status != files.Uploading {
			t.Errorf("%s: record must stay UPLOADING so the client can fix and retry", code)
		}
	}
}

func TestCompleteSizeMismatchDeletesObject(t *testing.T) {
	svc, s3f, rf := setup2()
	s3f.headSize = 99 * MiB // the client uploaded less than it announced
	_, err := svc.Complete(context.Background(), "file-1", twoParts())
	wantAPIError(t, err, http.StatusBadRequest, CodeUploadIncomplete)
	if len(s3f.deleted) != 1 || *s3f.deleted[0].Key != "file-1" {
		t.Errorf("the object must be deleted, got %+v", s3f.deleted)
	}
	if rf.items["file-1"].Status != files.Uploading {
		t.Error("record must not become UPLOADED")
	}
}

func TestCompleteRecoversWhenS3AlreadyAssembled(t *testing.T) {
	// An earlier call assembled the object, then died before updating DynamoDB.
	svc, s3f, rf := setup2()
	s3f.completeErr = apiErr("NoSuchUpload")

	info, err := svc.Complete(context.Background(), "file-1", twoParts())
	if err != nil || info.Status != files.Uploaded {
		t.Fatalf("got %+v, %v", info, err)
	}
	if rf.items["file-1"].Status != files.Uploaded {
		t.Error("record must be UPLOADED")
	}
}

func TestCompleteNoSuchUploadAndNoObject(t *testing.T) {
	svc, s3f, rf := setup2()
	s3f.completeErr = apiErr("NoSuchUpload")
	s3f.headErr = apiErr("NotFound")
	_, err := svc.Complete(context.Background(), "file-1", twoParts())
	wantAPIError(t, err, http.StatusConflict, CodeInvalidState)
	if rf.items["file-1"].Status != files.Uploading {
		t.Error("record must stay UPLOADING")
	}
}

func TestCompleteServerErrorsAreNotClientErrors(t *testing.T) {
	svc, s3f, _ := setup2()
	s3f.completeErr = errors.New("s3 exploded")
	_, err := svc.Complete(context.Background(), "file-1", twoParts())
	var ae *Error
	if err == nil || errors.As(err, &ae) {
		t.Fatalf("want a server error, got %v", err)
	}
}

func TestCompleteParallelCallWins(t *testing.T) {
	// Between our check and our update, an identical call already completed the file.
	svc, _, rf := setup2()
	rf.beforeTransition = func(items map[string]files.Record) {
		r := items["file-1"]
		r.Status = files.Uploaded
		items["file-1"] = r
	}
	info, err := svc.Complete(context.Background(), "file-1", twoParts())
	if err != nil || info.Status != files.Uploaded {
		t.Fatalf("got %+v, %v", info, err)
	}
}

func TestCompleteDeletedWhileCompleting(t *testing.T) {
	svc, _, rf := setup2()
	rf.beforeTransition = func(items map[string]files.Record) {
		r := items["file-1"]
		r.Status = files.Deleting
		items["file-1"] = r
	}
	_, err := svc.Complete(context.Background(), "file-1", twoParts())
	wantAPIError(t, err, http.StatusConflict, CodeInvalidState)
}
