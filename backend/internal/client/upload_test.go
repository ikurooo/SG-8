package client

import (
	"bytes"
	"strings"
	"testing"
)

func TestUploadParallelAndComplete(t *testing.T) {
	r := newRig(t)
	path, _ := r.file("data.log", 5*MiB+MiB/2, "text", 1) // 6 parts, the last one half full
	var progress []int
	res, err := r.c.Upload(bg(), path, UploadOptions{Progress: func(done, total int) { progress = append(progress, done) }})
	if err != nil {
		t.Fatal(err)
	}
	if res.Parts != 6 || res.Reused != 0 || res.Info.Status != "UPLOADED" || res.Info.FileName != "data.log" || res.Info.Size != 5*MiB+MiB/2 {
		t.Errorf("unexpected result: %+v", res)
	}
	data, status, ok := r.srv.File(res.FileID)
	if !ok || status != "UPLOADED" || !bytes.Equal(data, read(t, path)) {
		t.Error("the server must hold exactly the local file")
	}
	if len(progress) != 6 || progress[5] != 6 {
		t.Errorf("progress calls: %v", progress)
	}
}

func TestUploadSinglePartFile(t *testing.T) {
	r := newRig(t)
	path, _ := r.file("tiny.bin", 10, "random", 2)
	res, err := r.c.Upload(bg(), path, UploadOptions{})
	if err != nil || res.Parts != 1 {
		t.Fatalf("got %+v, %v", res, err)
	}
}

func TestUploadRetriesServerErrors(t *testing.T) {
	r := newRig(t)
	r.srv.FailPuts = 3 // three part uploads answer 500, the client retries them
	path, _ := r.file("data.bin", 3*MiB, "random", 3)
	res, err := r.c.Upload(bg(), path, UploadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	data, _, _ := r.srv.File(res.FileID)
	if !bytes.Equal(data, read(t, path)) {
		t.Error("data differs after retries")
	}
}

func TestUploadRefreshesExpiredURLs(t *testing.T) {
	r := newRig(t)
	r.srv.ExpireURLs = true // every first URL is rejected with 403
	path, _ := r.file("data.bin", 2*MiB, "random", 4)
	res, err := r.c.Upload(bg(), path, UploadOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if r.srv.URLsCalls() == 0 {
		t.Error("the client must ask for new URLs")
	}
	data, _, _ := r.srv.File(res.FileID)
	if !bytes.Equal(data, read(t, path)) {
		t.Error("data differs")
	}
}

func TestUploadFailureKeepsResumeInfo(t *testing.T) {
	r := newRig(t)
	r.c.Retries = 1
	r.srv.FailParts[2] = true
	path, _ := r.file("data.bin", 3*MiB, "random", 5)
	res, err := r.c.Upload(bg(), path, UploadOptions{})
	if err == nil {
		t.Fatal("want an error")
	}
	if res == nil || res.FileID == "" || !strings.Contains(err.Error(), "resume with: upload -resume "+res.FileID) {
		t.Errorf("the error must say how to resume: %v (%+v)", err, res)
	}
}

func TestResumeSkipsFinishedParts(t *testing.T) {
	r := newRig(t)
	r.c.Parallel, r.c.Retries = 1, 0 // one worker, so parts 1 and 2 are done before part 3 fails
	r.srv.FailParts[3] = true
	path, _ := r.file("data.bin", 4*MiB, "random", 6) // 4 parts
	res, err := r.c.Upload(bg(), path, UploadOptions{})
	if err == nil {
		t.Fatal("first attempt must fail")
	}
	id := res.FileID

	delete(r.srv.FailParts, 3)
	res, err = r.c.Upload(bg(), path, UploadOptions{ResumeFileID: id})
	if err != nil {
		t.Fatal(err)
	}
	if res.Reused != 2 {
		t.Errorf("reused = %d, want 2 (parts 1 and 2)", res.Reused)
	}
	for n := 1; n <= 4; n++ {
		if got := r.srv.PutOK(id, n); got != 1 {
			t.Errorf("part %d was uploaded %d times, want exactly 1", n, got)
		}
	}
	data, _, _ := r.srv.File(id)
	if !bytes.Equal(data, read(t, path)) {
		t.Error("data differs after resuming")
	}
}

func TestResumeWithADifferentFileReuploadsWrongParts(t *testing.T) {
	r := newRig(t)
	r.c.Parallel, r.c.Retries = 1, 0
	r.srv.FailParts[3] = true
	first, _ := r.file("first.bin", 4*MiB, "random", 7)
	res, err := r.c.Upload(bg(), first, UploadOptions{})
	if err == nil {
		t.Fatal("first attempt must fail")
	}
	id := res.FileID

	// Same size, different content: the finished parts must not be trusted.
	second, _ := r.file("second.bin", 4*MiB, "random", 8)
	delete(r.srv.FailParts, 3)
	if _, err := r.c.Upload(bg(), second, UploadOptions{ResumeFileID: id}); err != nil {
		t.Fatal(err)
	}
	data, _, _ := r.srv.File(id)
	if !bytes.Equal(data, read(t, second)) {
		t.Error("the stored file must be the second file, not a mix")
	}
	if r.srv.PutOK(id, 1) != 2 || r.srv.PutOK(id, 2) != 2 {
		t.Errorf("parts 1 and 2 must have been uploaded again: %d, %d", r.srv.PutOK(id, 1), r.srv.PutOK(id, 2))
	}
}

func TestResumeRejectsAFileOfAnotherSize(t *testing.T) {
	r := newRig(t)
	r.c.Parallel, r.c.Retries = 1, 0
	r.srv.FailParts[2] = true
	first, _ := r.file("first.bin", 3*MiB, "random", 9)
	res, _ := r.c.Upload(bg(), first, UploadOptions{})

	other, _ := r.file("other.bin", 7*MiB, "random", 10)
	_, err := r.c.Upload(bg(), other, UploadOptions{ResumeFileID: res.FileID})
	if err == nil || !strings.Contains(err.Error(), "does not match") {
		t.Errorf("got %v", err)
	}
}

func TestUploadRejectsEmptyAndMissingFiles(t *testing.T) {
	r := newRig(t)
	empty, _ := r.file("empty", 0, "text", 1)
	if _, err := r.c.Upload(bg(), empty, UploadOptions{}); err == nil || !strings.Contains(err.Error(), "empty") {
		t.Errorf("empty file: %v", err)
	}
	if _, err := r.c.Upload(bg(), r.dir+"/does-not-exist", UploadOptions{}); err == nil {
		t.Error("a missing file must be an error")
	}
	if _, err := r.c.Upload(bg(), r.dir, UploadOptions{}); err == nil {
		t.Error("a directory must be an error")
	}
	if r.srv.FileCount() != 0 {
		t.Error("nothing may be created on the server")
	}
}

func TestPartLen(t *testing.T) {
	tests := []struct {
		n              int
		partSize, size int64
		want           int64
	}{
		{1, 10, 25, 10}, {2, 10, 25, 10}, {3, 10, 25, 5}, {1, 10, 10, 10}, {1, 10, 3, 3},
	}
	for _, tc := range tests {
		if got := partLen(tc.n, tc.partSize, tc.size); got != tc.want {
			t.Errorf("partLen(%d, %d, %d) = %d, want %d", tc.n, tc.partSize, tc.size, got, tc.want)
		}
	}
}
