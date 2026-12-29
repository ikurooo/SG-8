package client

import (
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// uploaded puts a file on the server and returns its id and SHA-256.
func (r *rig) uploaded(name string, size int64) (id, sha string) {
	r.t.Helper()
	path, sha := r.file(name, size, "text", 11)
	res, err := r.c.Upload(bg(), path, UploadOptions{})
	if err != nil {
		r.t.Fatal(err)
	}
	return res.FileID, sha
}

func TestDownloadUncompressedFile(t *testing.T) {
	r := newRig(t)
	id, sha := r.uploaded("a.log", 2*MiB)
	dst := filepath.Join(r.dir, "out.log")
	res, err := r.c.Download(bg(), id, dst, DownloadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.SHA256 != sha || res.Bytes != 2*MiB || res.Status != "UPLOADED" {
		t.Errorf("unexpected result: %+v", res)
	}
}

func TestDownloadWaitsForRestore(t *testing.T) {
	r := newRig(t)
	id, sha := r.uploaded("a.log", MiB)
	r.srv.SetStatus(id, "COMPRESSED")
	r.srv.RestoreAfterPolls = 3 // three times 202, then the link

	res, err := r.c.Download(bg(), id, filepath.Join(r.dir, "out.log"), DownloadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.SHA256 != sha || res.Status != "RESTORED" || res.WaitDuration < 3*r.c.PollEvery {
		t.Errorf("unexpected result: %+v", res)
	}
}

func TestDownloadResumesAfterDroppedConnection(t *testing.T) {
	r := newRig(t)
	id, sha := r.uploaded("a.log", 3*MiB)
	r.srv.DropDownloadAfter = 1000 // the first connection breaks after 1000 bytes

	res, err := r.c.Download(bg(), id, filepath.Join(r.dir, "out.log"), DownloadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res.SHA256 != sha || res.Bytes != 3*MiB {
		t.Errorf("the resumed file must be complete and identical: %+v", res)
	}
	if r.srv.RangeRequests() != 1 {
		t.Errorf("range requests = %d, want 1 (continue, do not start over)", r.srv.RangeRequests())
	}
}

func TestDownloadStartsOverWhenServerIgnoresRange(t *testing.T) {
	r := newRig(t)
	id, sha := r.uploaded("a.log", 3*MiB)
	r.srv.DropDownloadAfter = 1000
	r.srv.IgnoreRange = true

	res, err := r.c.Download(bg(), id, filepath.Join(r.dir, "out.log"), DownloadOptions{})
	if err != nil || res.SHA256 != sha || res.Bytes != 3*MiB {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestDownloadFailureRemovesThePartialFile(t *testing.T) {
	r := newRig(t)
	id, _ := r.uploaded("a.log", 3*MiB)
	r.c.Retries = 0
	r.srv.DropDownloadAfter = 1000
	dst := filepath.Join(r.dir, "out.log")
	if _, err := r.c.Download(bg(), id, dst, DownloadOptions{}); err == nil {
		t.Fatal("want an error")
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Error("a partial file must not be left behind")
	}
}

func TestDownloadRestoreUnavailable(t *testing.T) {
	r := newRig(t)
	id, _ := r.uploaded("a.log", MiB)
	r.srv.SetStatus(id, "COMPRESSED")
	r.srv.NoRestore = true
	start := time.Now()
	_, err := r.c.Download(bg(), id, filepath.Join(r.dir, "out.log"), DownloadOptions{})
	if !errors.Is(err, ErrRestoreUnavailable) {
		t.Errorf("got %v", err)
	}
	if time.Since(start) > time.Second {
		t.Error("a deliberate 503 UNAVAILABLE must not be retried")
	}
}

func TestDownloadUnknownFile(t *testing.T) {
	r := newRig(t)
	dst := filepath.Join(r.dir, "out.log")
	_, err := r.c.Download(bg(), "nope", dst, DownloadOptions{})
	var ae *APIError
	if !errors.As(err, &ae) || ae.Code != "NOT_FOUND" || ae.Status != 404 {
		t.Errorf("got %v", err)
	}
	if _, err := os.Stat(dst); !os.IsNotExist(err) {
		t.Error("no file may be created for an unknown id")
	}
}

func TestDownloadGivesUpWaiting(t *testing.T) {
	r := newRig(t)
	id, _ := r.uploaded("a.log", MiB)
	r.srv.SetStatus(id, "COMPRESSED")
	r.srv.RestoreAfterPolls = 1 << 30
	_, err := r.c.Download(bg(), id, filepath.Join(r.dir, "out.log"), DownloadOptions{WaitTimeout: 60 * time.Millisecond})
	if err == nil || !strings.Contains(err.Error(), "not ready") {
		t.Errorf("got %v", err)
	}
}

func TestWaitForStatus(t *testing.T) {
	r := newRig(t)
	id, _ := r.uploaded("a.log", MiB)
	r.srv.CompressAfterPolls = 3
	info, err := r.c.WaitForStatus(bg(), id, "COMPRESSED", "STORED_RAW")
	if err != nil || info.Status != "COMPRESSED" || info.CompressedSize == 0 {
		t.Errorf("got %+v, %v", info, err)
	}

	r.srv.SetStatus(id, "FAILED")
	if _, err := r.c.WaitForStatus(bg(), id, "COMPRESSED"); !errors.Is(err, ErrCompressionFailed) {
		t.Errorf("FAILED must be reported, got %v", err)
	}

	if err := r.c.Delete(bg(), id); err != nil {
		t.Fatal(err)
	}
	if _, err := r.c.WaitForStatus(bg(), id, "COMPRESSED"); err == nil || !strings.Contains(err.Error(), "not in the list") {
		t.Errorf("a deleted file must be reported, got %v", err)
	}
}

func TestListAndDelete(t *testing.T) {
	r := newRig(t)
	id, _ := r.uploaded("a.log", MiB)
	files, err := r.c.List(bg())
	if err != nil || len(files) != 1 || files[0].FileID != id || files[0].FileName != "a.log" {
		t.Fatalf("got %+v, %v", files, err)
	}
	if err := r.c.Delete(bg(), id); err != nil {
		t.Fatal(err)
	}
	var ae *APIError
	if err := r.c.Delete(bg(), id); !errors.As(err, &ae) || ae.Code != "NOT_FOUND" {
		t.Errorf("deleting twice: %v", err)
	}
}

func TestServerErrorsAreRetriedThenReported(t *testing.T) {
	calls := 0
	srv := newFlakyServer(&calls)
	defer srv.Close()
	c := New(srv.URL)
	c.Backoff, c.Retries = time.Millisecond, 2
	if _, err := c.List(bg()); err == nil || calls != 3 {
		t.Errorf("err=%v calls=%d, want an error after 1 try + 2 retries", err, calls)
	}
}

func newFlakyServer(calls *int) *httptestServer {
	return newHTTPTestServer(func(w http.ResponseWriter, r *http.Request) {
		*calls++
		http.Error(w, "down", http.StatusBadGateway)
	})
}
