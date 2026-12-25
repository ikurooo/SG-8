package client

import (
	"os"
	"strings"
	"testing"
	"time"
)

func (r *rig) opts() RoundtripOptions {
	return RoundtripOptions{
		Rounds: 3, Size: 5 * MiB / 2, Kind: "text", WaitCompress: true,
		CompressTimeout: 2 * time.Second, DownloadTimeout: 2 * time.Second,
		TempDir: r.dir,
	}
}

func TestRoundtripHappyPath(t *testing.T) {
	r := newRig(t)
	r.srv.CompressAfterPolls = 2
	r.srv.RestoreAfterPolls = 1
	var seen int
	opt := r.opts()
	opt.OnResult = func(Result) { seen++ }

	results, err := r.c.Roundtrip(bg(), opt)
	if err != nil {
		t.Fatal(err)
	}
	if len(results) != 3 || seen != 3 {
		t.Fatalf("results=%d callbacks=%d", len(results), seen)
	}
	for _, res := range results {
		if !res.OK || res.StatusBefore != "COMPRESSED" || res.SHA256 == "" || res.SHA256 != res.SHA256Downloaded {
			t.Errorf("round %d: %+v", res.Round, res)
		}
		if res.UploadSec <= 0 || res.DownloadSec <= 0 || res.CompressWaitSec <= 0 || res.UploadMBps <= 0 {
			t.Errorf("round %d: timings missing: %+v", res.Round, res)
		}
		if res.SpaceSavingPct < 60 || res.SpaceSavingPct > 70 {
			t.Errorf("round %d: space saving %.1f%%, the fake compresses to a third", res.Round, res.SpaceSavingPct)
		}
		if res.Warning != "" {
			t.Errorf("round %d: %s", res.Round, res.Warning)
		}
	}
	if results[0].SHA256 == results[1].SHA256 {
		t.Error("every round must use different data")
	}
	if r.srv.FileCount() != 0 {
		t.Error("the uploaded files must be deleted")
	}
	left, _ := os.ReadDir(r.dir)
	if len(left) != 0 {
		t.Errorf("local files left behind: %v", left)
	}

	sum := Summarize(results)
	if sum.OK != 3 || sum.SuccessRate != 100 || sum.Upload.N != 3 {
		t.Errorf("summary: %+v", sum)
	}
}

func TestRoundtripKeep(t *testing.T) {
	r := newRig(t)
	opt := r.opts()
	opt.Rounds, opt.WaitCompress, opt.Keep = 1, false, true
	results, err := r.c.Roundtrip(bg(), opt)
	if err != nil || !results[0].OK {
		t.Fatalf("%+v, %v", results, err)
	}
	if r.srv.FileCount() != 1 {
		t.Error("with Keep the file stays on the server")
	}
}

func TestRoundtripDetectsCorruptedDownload(t *testing.T) {
	r := newRig(t)
	r.srv.CorruptDownload = true
	opt := r.opts()
	opt.Rounds, opt.WaitCompress = 1, false
	results, _ := r.c.Roundtrip(bg(), opt)
	res := results[0]
	if res.OK || res.FailedStage != "verify" || res.SHA256 == res.SHA256Downloaded || !strings.Contains(res.Error, "differs") {
		t.Errorf("a flipped byte must be caught: %+v", res)
	}
	sum := Summarize(results)
	if sum.OK != 0 || sum.Failures["verify"] != 1 {
		t.Errorf("summary: %+v", sum)
	}
	if r.srv.FileCount() != 0 {
		t.Error("a failed round must still clean up")
	}
}

func TestRoundtripCompressionNeverHappens(t *testing.T) {
	r := newRig(t) // CompressAfterPolls is -1: files stay UPLOADED
	opt := r.opts()
	opt.Rounds, opt.CompressTimeout = 1, 80*time.Millisecond
	results, _ := r.c.Roundtrip(bg(), opt)
	if res := results[0]; res.OK || res.FailedStage != "compress" || !strings.Contains(res.Error, "not compressed within") {
		t.Errorf("got %+v", res)
	}

	opt.WaitCompress = false // download the original instead
	results, _ = r.c.Roundtrip(bg(), opt)
	if !results[0].OK || results[0].StatusBefore != "UPLOADED" {
		t.Errorf("without waiting the original is downloaded: %+v", results[0])
	}
}

func TestRoundtripFailureDoesNotStopTheOthers(t *testing.T) {
	r := newRig(t)
	r.c.Retries = 0
	r.srv.FailPuts = 1 // breaks the upload of round 1 only
	opt := r.opts()
	opt.WaitCompress = false
	results, _ := r.c.Roundtrip(bg(), opt)
	if len(results) != 3 || results[0].OK || results[0].FailedStage != "upload" || !results[1].OK || !results[2].OK {
		t.Fatalf("%+v", results)
	}
	if !strings.Contains(results[0].Error, "resume with") {
		t.Errorf("the error should say how to resume: %s", results[0].Error)
	}
	if sum := Summarize(results); sum.OK != 2 || sum.Failures["upload"] != 1 {
		t.Errorf("summary: %+v", sum)
	}
}

func TestRoundtripRestoreUnavailable(t *testing.T) {
	r := newRig(t)
	r.srv.CompressAfterPolls = 0
	r.srv.NoRestore = true
	opt := r.opts()
	opt.Rounds = 1
	results, _ := r.c.Roundtrip(bg(), opt)
	if res := results[0]; res.OK || res.FailedStage != "download" || !strings.Contains(res.Error, "cannot restore") {
		t.Errorf("got %+v", res)
	}
}

func TestRoundtripWithAGivenFile(t *testing.T) {
	r := newRig(t)
	path, sha := r.file("mine.log", 2*MiB, "text", 99)
	opt := r.opts()
	opt.File, opt.Rounds, opt.Size, opt.WaitCompress = path, 2, 0, false
	results, err := r.c.Roundtrip(bg(), opt)
	if err != nil || len(results) != 2 {
		t.Fatalf("%+v, %v", results, err)
	}
	for _, res := range results {
		if !res.OK || res.Kind != "file" || res.Name != "mine.log" || res.SHA256 != sha || res.SizeBytes != 2*MiB {
			t.Errorf("%+v", res)
		}
	}
	if _, err := os.Stat(path); err != nil {
		t.Error("the user's own file must never be deleted")
	}
}

func TestRoundtripNeedsSizeOrFile(t *testing.T) {
	r := newRig(t)
	if _, err := r.c.Roundtrip(bg(), RoundtripOptions{Rounds: 1}); err == nil {
		t.Error("want an error without size and file")
	}
}

func TestRoundtripStopsWhenCancelled(t *testing.T) {
	r := newRig(t)
	ctx, cancel := contextWithCancel()
	opt := r.opts()
	opt.Rounds, opt.WaitCompress = 50, false
	opt.OnResult = func(res Result) {
		if res.Round == 1 {
			cancel()
		}
	}
	results, err := r.c.Roundtrip(ctx, opt)
	if err == nil || len(results) >= 50 {
		t.Errorf("must stop early: %d results, err %v", len(results), err)
	}
}
