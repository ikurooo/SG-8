package filesapi

import (
	"context"
	"errors"
	"net/http"
	"testing"

	"filestore/internal/apierr"
	"filestore/internal/files"
)

func TestDeleteRemovesEverything(t *testing.T) {
	r := newRig()
	rec := record(files.Restored)
	rec.ExecutionArn = "arn:exec-1"
	r.rec.put(rec)
	r.s3.add("originals", "f1")
	r.s3.add("compressed", "f1/chunks/0")
	r.s3.add("compressed", "f1/chunks/1")
	r.s3.add("compressed", "f1/manifest.json")
	r.s3.add("restored", "f1/report.csv")
	r.s3.add("compressed", "f10/chunks/0") // a different file with a similar id
	r.s3.add("originals", "other")

	if err := r.svc.Delete(context.Background(), "f1"); err != nil {
		t.Fatal(err)
	}
	for _, gone := range [][2]string{{"originals", "f1"}, {"compressed", "f1/chunks/0"}, {"compressed", "f1/chunks/1"}, {"compressed", "f1/manifest.json"}, {"restored", "f1/report.csv"}} {
		if r.s3.has(gone[0], gone[1]) {
			t.Errorf("%s/%s must be deleted", gone[0], gone[1])
		}
	}
	if !r.s3.has("compressed", "f10/chunks/0") || !r.s3.has("originals", "other") {
		t.Error("objects of other files must stay (prefix is f1/, not f1)")
	}
	if _, still := r.rec.items["f1"]; still || len(r.rec.deleted) != 1 {
		t.Error("the record must be deleted")
	}
	if len(r.wf.stopped) != 1 || r.wf.stopped[0] != "arn:exec-1" {
		t.Errorf("the running execution must be stopped: %v", r.wf.stopped)
	}
}

func TestDeleteMarksDeletingFirst(t *testing.T) {
	r := newRig()
	r.rec.put(record(files.Compressed))
	r.rec.failDelete = errors.New("dynamodb down")
	if err := r.svc.Delete(context.Background(), "f1"); err == nil {
		t.Fatal("want error")
	}
	if got := r.rec.items["f1"].Status; got != files.Deleting {
		t.Errorf("status = %s; a failed delete must leave the record DELETING", got)
	}
}

func TestDeleteCanBeRetriedAfterPartialFailure(t *testing.T) {
	r := newRig()
	r.rec.put(record(files.Compressed))
	r.s3.add("originals", "f1")
	r.s3.add("compressed", "f1/chunks/0")
	r.s3.delErr = errors.New("s3 down")
	if err := r.svc.Delete(context.Background(), "f1"); err == nil {
		t.Fatal("first attempt must fail")
	}

	r.s3.delErr = nil
	if err := r.svc.Delete(context.Background(), "f1"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if _, still := r.rec.items["f1"]; still || r.s3.has("originals", "f1") || r.s3.has("compressed", "f1/chunks/0") {
		t.Error("the retry must finish the job")
	}
}

func TestDeleteAbortsOpenUpload(t *testing.T) {
	r := newRig()
	rec := record(files.Uploading)
	rec.UploadID = "upload-9"
	r.rec.put(rec)
	if err := r.svc.Delete(context.Background(), "f1"); err != nil {
		t.Fatal(err)
	}
	if len(r.s3.aborted) != 1 || r.s3.aborted[0] != "originals/f1/upload-9" {
		t.Errorf("aborted: %v", r.s3.aborted)
	}
}

func TestDeleteAbortsRunningRestore(t *testing.T) {
	r := newRig()
	r.rec.put(record(files.Restoring))
	r.s3.uploads = []fakeUpload{{"restored", "f1/report.csv", "u1"}, {"restored", "f2/other.csv", "u2"}}
	if err := r.svc.Delete(context.Background(), "f1"); err != nil {
		t.Fatal(err)
	}
	if len(r.s3.aborted) != 1 || r.s3.aborted[0] != "restored/f1/report.csv/u1" {
		t.Errorf("only the upload of f1 may be aborted: %v", r.s3.aborted)
	}
}

func TestDeleteFollowsPagination(t *testing.T) {
	r := newRig()
	r.rec.put(record(files.Compressed))
	r.s3.pageSize = 2
	for _, k := range []string{"f1/chunks/0", "f1/chunks/1", "f1/chunks/2", "f1/chunks/3", "f1/chunks/4"} {
		r.s3.add("compressed", k)
	}
	if err := r.svc.Delete(context.Background(), "f1"); err != nil {
		t.Fatal(err)
	}
	for k := range r.s3.objects {
		t.Errorf("left behind: %s", k)
	}
}

func TestDeleteNotFound(t *testing.T) {
	wantAPIError(t, newRig().svc.Delete(context.Background(), "nope"), http.StatusNotFound, apierr.CodeNotFound)
}

func TestDeleteWorksWithoutWorkflows(t *testing.T) {
	r := newRig()
	r.svc.Workflows = nil
	rec := record(files.Compressing)
	rec.ExecutionArn = "arn:x"
	r.rec.put(rec)
	if err := r.svc.Delete(context.Background(), "f1"); err != nil {
		t.Fatalf("a missing workflow integration must not block deleting: %v", err)
	}
}

func TestDeleteStopFailureKeepsObjects(t *testing.T) {
	r := newRig()
	rec := record(files.Compressing)
	rec.ExecutionArn = "arn:x"
	r.rec.put(rec)
	r.s3.add("originals", "f1")
	r.wf.stopErr = errors.New("step functions down")
	if err := r.svc.Delete(context.Background(), "f1"); err == nil {
		t.Fatal("want error")
	}
	if !r.s3.has("originals", "f1") {
		t.Error("no object may be deleted while the job might still be running")
	}
}
