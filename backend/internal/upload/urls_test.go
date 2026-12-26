package upload

import (
	"context"
	"net/http"
	"reflect"
	"testing"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
)

func partNumbers(parts []PartURL) []int {
	out := []int{}
	for _, p := range parts {
		out = append(out, p.PartNumber)
	}
	return out
}

func TestURLsResumeSignsOnlyMissingParts(t *testing.T) {
	svc, s3f, pf, rf := newService()
	seed(rf, 150*MiB, 3)
	s3f.pages = [][]types.Part{{part(1, `"e1"`, 64*MiB)}}

	resp, err := svc.URLs(context.Background(), "file-1", UploadURLsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := partNumbers(resp.Parts); !reflect.DeepEqual(got, []int{2, 3}) {
		t.Errorf("signed parts %v, want [2 3]", got)
	}
	if len(resp.CompletedParts) != 1 || resp.CompletedParts[0] != (CompletedPart{PartNumber: 1, ETag: `"e1"`, Size: 64 * MiB}) {
		t.Errorf("completedParts = %+v", resp.CompletedParts)
	}
	if pf.calls != 2 {
		t.Errorf("presign calls = %d, want 2", pf.calls)
	}
	if resp.UploadID != "upload-1" || resp.PartSize != 64*MiB || resp.PartCount != 3 || resp.URLExpiresAt != "2026-12-12T11:00:00Z" {
		t.Errorf("unexpected response: %+v", resp)
	}
}

func TestURLsNothingUploadedYet(t *testing.T) {
	svc, _, _, rf := newService()
	seed(rf, 150*MiB, 3)
	resp, err := svc.URLs(context.Background(), "file-1", UploadURLsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if got := partNumbers(resp.Parts); !reflect.DeepEqual(got, []int{1, 2, 3}) {
		t.Errorf("signed parts %v, want [1 2 3]", got)
	}
	if resp.CompletedParts == nil || len(resp.CompletedParts) != 0 {
		t.Errorf("completedParts must be an empty list, got %#v", resp.CompletedParts)
	}
}

func TestURLsAllPartsDoneReturnsEmptyList(t *testing.T) {
	svc, s3f, _, rf := newService()
	seed(rf, 100*MiB, 2)
	s3f.pages = [][]types.Part{{part(1, "a", 64*MiB), part(2, "b", 36*MiB)}}
	resp, err := svc.URLs(context.Background(), "file-1", UploadURLsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if resp.Parts == nil || len(resp.Parts) != 0 {
		t.Errorf("parts must be an empty list (JSON []), got %#v", resp.Parts)
	}
}

func TestURLsExplicitPartNumbers(t *testing.T) {
	svc, s3f, _, rf := newService()
	seed(rf, 150*MiB, 3)
	s3f.pages = [][]types.Part{{part(1, "a", 64*MiB)}}

	// Explicit numbers are honoured even for a part S3 already has (re-upload),
	// duplicates are dropped and the result is sorted.
	resp, err := svc.URLs(context.Background(), "file-1", UploadURLsRequest{PartNumbers: []int{3, 1, 3}})
	if err != nil {
		t.Fatal(err)
	}
	if got := partNumbers(resp.Parts); !reflect.DeepEqual(got, []int{1, 3}) {
		t.Errorf("signed parts %v, want [1 3]", got)
	}
}

func TestURLsRejectsPartNumberOutOfRange(t *testing.T) {
	for _, n := range []int{0, -1, 4} {
		svc, _, pf, rf := newService()
		seed(rf, 150*MiB, 3)
		_, err := svc.URLs(context.Background(), "file-1", UploadURLsRequest{PartNumbers: []int{n}})
		wantAPIError(t, err, http.StatusBadRequest, CodeInvalidRequest)
		if pf.calls != 0 {
			t.Errorf("part %d: nothing may be signed", n)
		}
	}
}

func TestURLsFollowsPagination(t *testing.T) {
	svc, s3f, _, rf := newService()
	seed(rf, 250*MiB, 4)
	s3f.pages = [][]types.Part{{part(1, "a", 64*MiB), part(2, "b", 64*MiB)}, {part(3, "c", 64*MiB)}}

	resp, err := svc.URLs(context.Background(), "file-1", UploadURLsRequest{})
	if err != nil {
		t.Fatal(err)
	}
	if s3f.listCalls != 2 || len(resp.CompletedParts) != 3 {
		t.Errorf("listCalls=%d completed=%d, want 2 and 3", s3f.listCalls, len(resp.CompletedParts))
	}
	if got := partNumbers(resp.Parts); !reflect.DeepEqual(got, []int{4}) {
		t.Errorf("signed parts %v, want [4]", got)
	}
}

func TestURLsNotFound(t *testing.T) {
	svc, _, _, _ := newService()
	_, err := svc.URLs(context.Background(), "nope", UploadURLsRequest{})
	wantAPIError(t, err, http.StatusNotFound, CodeNotFound)
}

func TestURLsWrongStatus(t *testing.T) {
	svc, _, _, rf := newService()
	r := seed(rf, 10, 1)
	r.Status = "UPLOADED"
	rf.put(r)
	_, err := svc.URLs(context.Background(), "file-1", UploadURLsRequest{})
	wantAPIError(t, err, http.StatusConflict, CodeInvalidState)
}

func TestURLsMultipartUploadGone(t *testing.T) {
	svc, s3f, _, rf := newService()
	seed(rf, 10, 1)
	s3f.listErr = apiErr("NoSuchUpload")
	_, err := svc.URLs(context.Background(), "file-1", UploadURLsRequest{})
	wantAPIError(t, err, http.StatusConflict, CodeInvalidState)
}
