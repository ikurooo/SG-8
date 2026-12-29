package filesapi

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"filestore/internal/files"
)

func TestListNewestFirstAndEmptyIsAnArray(t *testing.T) {
	r := newRig()
	resp, err := r.svc.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := json.Marshal(resp)
	if string(raw) != `{"files":[]}` {
		t.Errorf("empty list must serialize as an array, got %s", raw)
	}

	a, b := record(files.Uploaded), record(files.Compressed)
	a.FileID, a.CreatedAt = "old", "2026-01-01T00:00:00Z"
	b.FileID, b.CreatedAt = "new", "2026-06-01T00:00:00Z"
	r.rec.put(a)
	r.rec.put(b)
	resp, err = r.svc.List(context.Background())
	if err != nil || len(resp.Files) != 2 || resp.Files[0].FileID != "new" {
		t.Errorf("got %+v, %v", resp, err)
	}
}

func TestListHidesInternalFields(t *testing.T) {
	r := newRig()
	rec := record(files.Compressing)
	rec.ExecutionArn, rec.UploadID, rec.ManifestKey = "arn:secret", "upload-secret", "manifest-secret"
	r.rec.put(rec)
	resp, _ := r.svc.List(context.Background())
	raw, _ := json.Marshal(resp)
	for _, hidden := range []string{"arn:secret", "upload-secret", "manifest-secret"} {
		if strings.Contains(string(raw), hidden) {
			t.Errorf("list leaks %q: %s", hidden, raw)
		}
	}
}

func TestListExpiresRestoredCopiesLazily(t *testing.T) {
	r := newRig()
	expired, valid := record(files.Restored), record(files.Restored)
	expired.FileID, expired.RestoreExpiresAt = "expired", "2026-12-12T09:59:59Z"
	valid.FileID, valid.RestoreExpiresAt = "valid", "2026-12-13T10:00:00Z"
	r.rec.put(expired)
	r.rec.put(valid)

	resp, err := r.svc.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	status := map[string]files.Status{}
	for _, f := range resp.Files {
		status[f.FileID] = f.Status
	}
	if status["expired"] != files.Compressed || status["valid"] != files.Restored {
		t.Errorf("statuses: %v", status)
	}
	if r.rec.items["expired"].Status != files.Compressed || r.rec.items["expired"].RestoreExpiresAt != "" {
		t.Errorf("the record must be updated too: %+v", r.rec.items["expired"])
	}
}

func TestRestoredWithoutExpiryCountsAsExpired(t *testing.T) {
	r := newRig()
	rec := record(files.Restored) // no RestoreExpiresAt
	r.rec.put(rec)
	resp, _ := r.svc.List(context.Background())
	if resp.Files[0].Status != files.Compressed {
		t.Errorf("status = %s, want COMPRESSED", resp.Files[0].Status)
	}
}
