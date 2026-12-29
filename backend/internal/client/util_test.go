package client

import (
	"bytes"
	"compress/gzip"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestParseSize(t *testing.T) {
	good := map[string]int64{
		"1": 1, "500": 500, "64KiB": 64 << 10, "64 kib": 64 << 10, "1MiB": 1 << 20, "1.5GiB": 3 << 29,
		"100MB": 100e6, "2gb": 2e9, "5KB": 5000, "10B": 10,
	}
	for in, want := range good {
		if got, err := ParseSize(in); err != nil || got != want {
			t.Errorf("ParseSize(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, bad := range []string{"", "abc", "0", "-5MB", "MB", "1.2.3GB", "NaN", "Inf"} {
		if _, err := ParseSize(bad); err == nil {
			t.Errorf("ParseSize(%q) should fail", bad)
		}
	}
}

func TestFormatSize(t *testing.T) {
	tests := map[int64]string{0: "0 B", 1023: "1023 B", 1024: "1.0 KiB", 64 << 20: "64.0 MiB", 3 << 29: "1.5 GiB", 50 << 30: "50.0 GiB"}
	for in, want := range tests {
		if got := FormatSize(in); got != want {
			t.Errorf("FormatSize(%d) = %q, want %q", in, got, want)
		}
	}
}

func gzipRatio(t *testing.T, path string) float64 {
	t.Helper()
	data := read(t, path)
	var b bytes.Buffer
	zw := gzip.NewWriter(&b)
	zw.Write(data)
	zw.Close()
	return float64(b.Len()) / float64(len(data))
}

func TestGenerateFile(t *testing.T) {
	dir := t.TempDir()
	a, b, c := filepath.Join(dir, "a"), filepath.Join(dir, "b"), filepath.Join(dir, "c")

	for _, kind := range []string{"text", "random"} {
		shaA, err := GenerateFile(a, 3*MiB+17, kind, 1) // not a multiple of the 1 MiB buffer
		if err != nil {
			t.Fatal(err)
		}
		if st, _ := os.Stat(a); st.Size() != 3*MiB+17 {
			t.Errorf("%s: size %d", kind, st.Size())
		}
		if got, _, _ := hashFile(a); got != shaA {
			t.Errorf("%s: the returned SHA-256 must match the file", kind)
		}
		shaB, _ := GenerateFile(b, 3*MiB+17, kind, 1)
		shaC, _ := GenerateFile(c, 3*MiB+17, kind, 2)
		if shaA != shaB || shaA == shaC {
			t.Errorf("%s: same seed must repeat, another seed must differ", kind)
		}
	}

	if _, err := GenerateFile(a, 2*MiB, "text", 5); err != nil {
		t.Fatal(err)
	}
	if ratio := gzipRatio(t, a); ratio > 0.5 {
		t.Errorf("text data must compress well, gzip ratio %.2f", ratio)
	}
	if _, err := GenerateFile(a, 2*MiB, "random", 5); err != nil {
		t.Fatal(err)
	}
	if ratio := gzipRatio(t, a); ratio < 0.95 {
		t.Errorf("random data must not compress, gzip ratio %.2f", ratio)
	}
	if _, err := GenerateFile(a, 10, "zeros", 1); err == nil {
		t.Error("an unknown kind must be rejected")
	}
	if _, err := GenerateFile(filepath.Join(dir, "no", "such", "dir"), 10, "text", 1); err == nil {
		t.Error("an unwritable path must be an error")
	}
}

func TestPercentile(t *testing.T) {
	v := []float64{5, 1, 4, 2, 3, 10, 9, 8, 7, 6} // 1..10, unsorted
	tests := []struct{ p, want float64 }{{0.5, 5}, {0.95, 10}, {0.1, 1}, {1, 10}, {0, 1}}
	for _, tc := range tests {
		if got := percentile(v, tc.p); got != tc.want {
			t.Errorf("percentile(%v) = %v, want %v", tc.p, got, tc.want)
		}
	}
	if percentile(nil, 0.5) != 0 {
		t.Error("an empty list gives 0")
	}
	if v[0] != 5 {
		t.Error("percentile must not reorder its input")
	}
}

func TestSummarizeAndFormat(t *testing.T) {
	rs := []Result{
		{OK: true, UploadSec: 1, DownloadSec: 2, UploadMBps: 100, DownloadMBps: 50, SpaceSavingPct: 70},
		{OK: true, UploadSec: 3, DownloadSec: 4, UploadMBps: 40, DownloadMBps: 25, SpaceSavingPct: 60},
		{OK: false, FailedStage: "download", UploadSec: 2},
		{OK: false, FailedStage: "upload"},
	}
	s := Summarize(rs)
	if s.Total != 4 || s.OK != 2 || s.SuccessRate != 50 || s.Failures["download"] != 1 || s.Failures["upload"] != 1 {
		t.Errorf("%+v", s)
	}
	if s.Upload.N != 3 || s.Download.N != 2 {
		t.Errorf("a phase counts only rounds in which it ran: %+v", s)
	}
	out := s.Format()
	for _, want := range []string{"2 ok of 4 (50.00 %)", "failed at download:", "failed at upload:", "upload speed", "download+restore", "space saving"} {
		if !strings.Contains(out, want) {
			t.Errorf("summary text misses %q:\n%s", want, out)
		}
	}
	if strings.Contains(out, "compression wait") {
		t.Error("a phase that never ran must not be printed")
	}
	if e := Summarize(nil); e.Total != 0 || e.SuccessRate != 0 {
		t.Errorf("empty: %+v", e)
	}
}
