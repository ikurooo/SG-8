package filesapi

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"filestore/internal/apierr"
	"filestore/internal/files"
)

func TestDownloadOriginalForUploadedStoredRawAndFailed(t *testing.T) {
	for _, st := range []files.Status{files.Uploaded, files.StoredRaw, files.Failed} {
		r := newRig()
		r.rec.put(record(st))
		resp, err := r.svc.Download(context.Background(), "f1")
		if err != nil || !resp.Ready() || resp.Status != st {
			t.Fatalf("%s: got %+v, %v", st, resp, err)
		}
		if r.ps.bucket != "originals" || r.ps.key != "f1" || r.ps.ttl != time.Hour {
			t.Errorf("%s: signed %s/%s ttl %v", st, r.ps.bucket, r.ps.key, r.ps.ttl)
		}
		if !strings.Contains(r.ps.disposition, `filename="report.csv"`) {
			t.Errorf("%s: the browser must save the real file name, got %q", st, r.ps.disposition)
		}
		if resp.URLExpiresAt != "2026-12-12T11:00:00Z" {
			t.Errorf("%s: urlExpiresAt = %s", st, resp.URLExpiresAt)
		}
	}
}

func TestDownloadPendingStatuses(t *testing.T) {
	for _, st := range []files.Status{files.Compressing, files.Restoring} {
		r := newRig()
		r.rec.put(record(st))
		resp, err := r.svc.Download(context.Background(), "f1")
		if err != nil || resp.Ready() || resp.Status != st || resp.RetryAfterSeconds != RetryAfterSeconds {
			t.Errorf("%s: got %+v, %v", st, resp, err)
		}
		if len(r.wf.started) != 0 {
			t.Errorf("%s: no restore may start", st)
		}
	}
}

func TestDownloadRejectsUploadingAndDeleting(t *testing.T) {
	for _, st := range []files.Status{files.Uploading, files.Deleting} {
		r := newRig()
		r.rec.put(record(st))
		_, err := r.svc.Download(context.Background(), "f1")
		wantAPIError(t, err, http.StatusConflict, apierr.CodeInvalidState)
	}
}

func TestDownloadNotFound(t *testing.T) {
	_, err := newRig().svc.Download(context.Background(), "nope")
	wantAPIError(t, err, http.StatusNotFound, apierr.CodeNotFound)
}

func TestDownloadCompressedStartsOneRestore(t *testing.T) {
	r := newRig()
	r.rec.put(record(files.Compressed))

	resp, err := r.svc.Download(context.Background(), "f1")
	if err != nil || resp.Ready() || resp.Status != files.Restoring {
		t.Fatalf("got %+v, %v", resp, err)
	}
	if len(r.wf.started) != 1 || r.wf.started[0] != "f1" {
		t.Errorf("started: %v", r.wf.started)
	}
	if got := r.rec.items["f1"]; got.Status != files.Restoring || got.ExecutionArn != "arn:exec-f1" {
		t.Errorf("record: %+v", got)
	}

	// The client polls: the second call must not start another restore.
	resp, err = r.svc.Download(context.Background(), "f1")
	if err != nil || resp.Status != files.Restoring || len(r.wf.started) != 1 {
		t.Errorf("poll: %+v, %v, started %v", resp, err, r.wf.started)
	}
}

func TestDownloadConcurrentRestoreRequest(t *testing.T) {
	// Between our read and our update, another request already started the restore.
	r := newRig()
	r.rec.put(record(files.Compressed))
	r.rec.transitionFn = func(items map[string]files.Record) {
		x := items["f1"]
		x.Status = files.Restoring
		items["f1"] = x
	}
	resp, err := r.svc.Download(context.Background(), "f1")
	if err != nil || resp.Status != files.Restoring {
		t.Fatalf("got %+v, %v", resp, err)
	}
	if len(r.wf.started) != 0 {
		t.Error("the loser must not start a second workflow")
	}
}

func TestDownloadRestoreUnavailable(t *testing.T) {
	for name, wf := range map[string]bool{"workflow not configured": false} {
		r := newRig()
		r.wf.available = wf
		r.rec.put(record(files.Compressed))
		_, err := r.svc.Download(context.Background(), "f1")
		wantAPIError(t, err, http.StatusServiceUnavailable, apierr.CodeUnavailable)
		if r.rec.items["f1"].Status != files.Compressed {
			t.Errorf("%s: the file must stay COMPRESSED", name)
		}
	}
	r := newRig()
	r.svc.Workflows = nil
	r.rec.put(record(files.Compressed))
	_, err := r.svc.Download(context.Background(), "f1")
	wantAPIError(t, err, http.StatusServiceUnavailable, apierr.CodeUnavailable)
}

func TestDownloadRestoreStartFailureRollsBack(t *testing.T) {
	r := newRig()
	r.wf.startErr = errors.New("step functions down")
	r.rec.put(record(files.Compressed))
	_, err := r.svc.Download(context.Background(), "f1")
	var ae *apierr.Error
	if err == nil || errors.As(err, &ae) {
		t.Fatalf("want a server error, got %v", err)
	}
	if r.rec.items["f1"].Status != files.Compressed {
		t.Errorf("status = %s; the file must be given back as COMPRESSED so the client can retry", r.rec.items["f1"].Status)
	}
}

func TestDownloadRestoredGivesRestoredCopy(t *testing.T) {
	r := newRig()
	rec := record(files.Restored)
	rec.RestoreExpiresAt = "2026-12-12T10:20:00Z" // 20 minutes left
	r.rec.put(rec)
	r.s3.add("restored", "f1/report.csv")

	resp, err := r.svc.Download(context.Background(), "f1")
	if err != nil || !resp.Ready() || resp.Status != files.Restored {
		t.Fatalf("got %+v, %v", resp, err)
	}
	if r.ps.bucket != "restored" || r.ps.key != "f1/report.csv" {
		t.Errorf("signed %s/%s", r.ps.bucket, r.ps.key)
	}
	if r.ps.ttl != 20*time.Minute || resp.URLExpiresAt != "2026-12-12T10:20:00Z" {
		t.Errorf("the URL must not outlive the copy: ttl %v, expires %s", r.ps.ttl, resp.URLExpiresAt)
	}
}

func TestDownloadExpiredRestoreStartsANewOne(t *testing.T) {
	r := newRig()
	rec := record(files.Restored)
	rec.RestoreExpiresAt = "2026-12-12T09:00:00Z"
	r.rec.put(rec)
	r.s3.add("restored", "f1/report.csv") // still there, but time is up

	resp, err := r.svc.Download(context.Background(), "f1")
	if err != nil || resp.Status != files.Restoring {
		t.Fatalf("got %+v, %v", resp, err)
	}
	if len(r.wf.started) != 1 {
		t.Errorf("a new restore must start, started %v", r.wf.started)
	}
}

func TestDownloadRestoredButObjectMissing(t *testing.T) {
	// The lifecycle rule (or anyone) removed the copy early; time is not up yet.
	r := newRig()
	rec := record(files.Restored)
	rec.RestoreExpiresAt = "2026-12-12T20:00:00Z"
	r.rec.put(rec)

	resp, err := r.svc.Download(context.Background(), "f1")
	if err != nil || resp.Status != files.Restoring || len(r.wf.started) != 1 {
		t.Fatalf("got %+v, %v, started %v", resp, err, r.wf.started)
	}
}

func TestDownloadHeadErrorIsAServerError(t *testing.T) {
	r := newRig()
	rec := record(files.Restored)
	rec.RestoreExpiresAt = "2026-12-12T20:00:00Z"
	r.rec.put(rec)
	r.s3.headErr = errors.New("s3 down")
	_, err := r.svc.Download(context.Background(), "f1")
	var ae *apierr.Error
	if err == nil || errors.As(err, &ae) {
		t.Fatalf("want a server error, got %v", err)
	}
}

func TestContentDisposition(t *testing.T) {
	tests := []struct{ name, want string }{
		{"report.csv", `attachment; filename="report.csv"; filename*=UTF-8''report.csv`},
		{"my file.txt", `attachment; filename="my file.txt"; filename*=UTF-8''my%20file.txt`},
		{`a"b.txt`, `attachment; filename="a_b.txt"; filename*=UTF-8''a%22b.txt`},
		{"Übersicht.txt", `attachment; filename="_bersicht.txt"; filename*=UTF-8''%C3%9Cbersicht.txt`},
		{"a\r\nb", `attachment; filename="a__b"; filename*=UTF-8''a%0D%0Ab`},
	}
	for _, tc := range tests {
		if got := contentDisposition(tc.name); got != tc.want {
			t.Errorf("%q:\n got  %s\n want %s", tc.name, got, tc.want)
		}
	}
}
