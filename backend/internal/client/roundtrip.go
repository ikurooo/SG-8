package client

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"
)

// ---------------------------------------------------------------------------
// Sizes
// ---------------------------------------------------------------------------

var sizeUnits = []struct {
	suffix string
	factor float64
}{
	{"kib", 1 << 10}, {"mib", 1 << 20}, {"gib", 1 << 30},
	{"kb", 1e3}, {"mb", 1e6}, {"gb", 1e9},
	{"b", 1},
}

// ParseSize reads sizes like "500", "64KiB", "100MB" or "1.5GiB". KiB/MiB/GiB are
// powers of 1024, KB/MB/GB powers of 1000. A bare number means bytes.
func ParseSize(s string) (int64, error) {
	t := strings.ToLower(strings.TrimSpace(s))
	factor := 1.0
	for _, u := range sizeUnits {
		if strings.HasSuffix(t, u.suffix) {
			factor = u.factor
			t = strings.TrimSpace(strings.TrimSuffix(t, u.suffix))
			break
		}
	}
	v, err := strconv.ParseFloat(t, 64)
	if err != nil || v <= 0 || math.IsInf(v, 0) || math.IsNaN(v) {
		return 0, fmt.Errorf("invalid size %q (examples: 100MB, 1GiB, 65536)", s)
	}
	return int64(v * factor), nil
}

// FormatSize prints a size with binary units, e.g. "64.0 MiB".
func FormatSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

// ---------------------------------------------------------------------------
// Test data
// ---------------------------------------------------------------------------

// GenerateFile writes size bytes of reproducible test data to path and returns
// their SHA-256. Kind "text" produces log-like lines that compress well; kind
// "random" produces incompressible bytes. The same seed gives the same file.
func GenerateFile(path string, size int64, kind string, seed int64) (string, error) {
	if kind != "text" && kind != "random" {
		return "", fmt.Errorf("unknown kind %q (use text or random)", kind)
	}
	f, err := os.Create(path)
	if err != nil {
		return "", err
	}
	defer f.Close()

	h := sha256.New()
	w := io.MultiWriter(f, h)
	rng := rand.New(rand.NewSource(seed))
	buf := make([]byte, 1<<20)
	var line []byte
	for written := int64(0); written < size; {
		n := int64(len(buf))
		if size-written < n {
			n = size - written
		}
		chunk := buf[:n]
		if kind == "random" {
			rng.Read(chunk)
		} else {
			pos := 0
			for pos < len(chunk) {
				line = appendLogLine(line[:0], rng)
				pos += copy(chunk[pos:], line)
			}
		}
		if _, err := w.Write(chunk); err != nil {
			return "", err
		}
		written += n
	}
	if err := f.Close(); err != nil {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

var (
	logLevels   = []string{"INFO", "INFO", "INFO", "WARN", "ERROR", "DEBUG"}
	logServices = []string{"gateway", "auth", "billing", "search", "inventory", "mailer", "scheduler", "export"}
	logPaths    = []string{"/api/v1/items", "/api/v1/users", "/api/v1/orders", "/api/v1/search", "/health", "/api/v1/export"}
	logCodes    = []int{200, 200, 200, 200, 201, 204, 304, 400, 404, 500}
)

func appendLogLine(b []byte, rng *rand.Rand) []byte {
	return fmt.Appendf(b, "2026-12-12T%02d:%02d:%02dZ %-5s %s req=%08x path=%s/%d status=%d latency_ms=%d\n",
		rng.Intn(24), rng.Intn(60), rng.Intn(60),
		logLevels[rng.Intn(len(logLevels))], logServices[rng.Intn(len(logServices))],
		rng.Uint32(), logPaths[rng.Intn(len(logPaths))], rng.Intn(5000),
		logCodes[rng.Intn(len(logCodes))], rng.Intn(900)+1)
}

// hashFile returns the SHA-256 and size of a file.
func hashFile(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	return hex.EncodeToString(h.Sum(nil)), n, err
}

// ---------------------------------------------------------------------------
// Round trips
// ---------------------------------------------------------------------------

// RoundtripOptions tunes Roundtrip.
type RoundtripOptions struct {
	Rounds          int
	Size            int64         // size of generated data
	Kind            string        // "text" (compressible) or "random"
	File            string        // use this file in every round instead of generated data
	Seed            int64         // data differs per round: seed + round number
	WaitCompress    bool          // wait until the file is COMPRESSED or STORED_RAW before downloading
	CompressTimeout time.Duration // default 10 minutes
	DownloadTimeout time.Duration // default 10 minutes
	Keep            bool          // keep the uploaded file and the local copies
	TempDir         string        // default: a fresh temporary directory
	OnResult        func(Result)  // called after every round
}

// Result is the outcome of one round trip. It is written as one JSON line per
// round, which is the input for the KPI evaluation.
type Result struct {
	Round            int     `json:"round"`
	StartedAt        string  `json:"startedAt"`
	FileID           string  `json:"fileId,omitempty"`
	Name             string  `json:"name"`
	Kind             string  `json:"kind"`
	SizeBytes        int64   `json:"sizeBytes"`
	Parts            int     `json:"parts,omitempty"`
	OK               bool    `json:"ok"`
	FailedStage      string  `json:"failedStage,omitempty"` // upload, compress, download or verify
	Error            string  `json:"error,omitempty"`
	Warning          string  `json:"warning,omitempty"` // e.g. the clean-up delete failed; the round trip itself was fine
	StatusBefore     string  `json:"statusBeforeDownload,omitempty"`
	CompressedSize   int64   `json:"compressedSize,omitempty"`
	SpaceSavingPct   float64 `json:"spaceSavingPct,omitempty"`
	UploadSec        float64 `json:"uploadSec,omitempty"`
	CompressWaitSec  float64 `json:"compressWaitSec,omitempty"` // upload finished -> COMPRESSED/STORED_RAW, includes polling delay
	DownloadSec      float64 `json:"downloadSec,omitempty"`     // download request -> last byte, includes the restore
	UploadMBps       float64 `json:"uploadMBps,omitempty"`      // MB = 10^6 bytes
	DownloadMBps     float64 `json:"downloadMBps,omitempty"`
	SHA256           string  `json:"sha256,omitempty"`
	SHA256Downloaded string  `json:"sha256Downloaded,omitempty"`
}

func mbps(bytes int64, d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return float64(bytes) / 1e6 / d.Seconds()
}

// Roundtrip runs upload -> (wait for compression) -> download -> compare
// SHA-256 -> delete, Rounds times. A failing round does not stop the others.
func (c *Client) Roundtrip(ctx context.Context, opt RoundtripOptions) ([]Result, error) {
	if opt.Rounds < 1 {
		opt.Rounds = 1
	}
	if opt.Kind == "" {
		opt.Kind = "text"
	}
	if opt.CompressTimeout <= 0 {
		opt.CompressTimeout = 10 * time.Minute
	}
	if opt.DownloadTimeout <= 0 {
		opt.DownloadTimeout = 10 * time.Minute
	}
	if opt.File == "" && opt.Size < 1 {
		return nil, errors.New("give a size or a file")
	}

	tmp := opt.TempDir
	if tmp == "" {
		dir, err := os.MkdirTemp("", "fcli-")
		if err != nil {
			return nil, err
		}
		tmp = dir
		if !opt.Keep {
			defer os.RemoveAll(dir)
		}
	}

	var fileSHA string
	var fileSize int64
	if opt.File != "" {
		var err error
		if fileSHA, fileSize, err = hashFile(opt.File); err != nil {
			return nil, err
		}
	}

	var results []Result
	for round := 1; round <= opt.Rounds && ctx.Err() == nil; round++ {
		r := c.oneRound(ctx, opt, tmp, round, fileSHA, fileSize)
		results = append(results, r)
		if opt.OnResult != nil {
			opt.OnResult(r)
		}
	}
	return results, ctx.Err()
}

func (c *Client) oneRound(ctx context.Context, opt RoundtripOptions, tmp string, round int, fileSHA string, fileSize int64) (r Result) {
	r = Result{Round: round, StartedAt: time.Now().UTC().Format(time.RFC3339), Kind: opt.Kind}
	fail := func(stage string, err error) Result {
		r.OK, r.FailedStage, r.Error = false, stage, err.Error()
		return r
	}

	// 1. the data
	src := opt.File
	r.SizeBytes, r.SHA256 = fileSize, fileSHA
	if src == "" {
		src = filepath.Join(tmp, fmt.Sprintf("rt-%d-%d-%s.%s", time.Now().Unix(), round, opt.Kind, map[string]string{"text": "log", "random": "bin"}[opt.Kind]))
		sha, err := GenerateFile(src, opt.Size, opt.Kind, opt.Seed+int64(round))
		if err != nil {
			return fail("upload", fmt.Errorf("generate data: %w", err))
		}
		r.SizeBytes, r.SHA256 = opt.Size, sha
		if !opt.Keep {
			defer os.Remove(src)
		}
	} else {
		r.Kind = "file"
	}
	r.Name = filepath.Base(src)

	// 2. upload
	up, err := c.Upload(ctx, src, UploadOptions{})
	if up != nil {
		r.FileID, r.Parts = up.FileID, up.Parts
	}
	if err != nil {
		return fail("upload", err)
	}
	r.UploadSec = up.Duration.Seconds()
	r.UploadMBps = mbps(r.SizeBytes, up.Duration)
	r.StatusBefore = up.Info.Status

	// 3. compression
	if opt.WaitCompress {
		cctx, cancel := context.WithTimeout(ctx, opt.CompressTimeout)
		t0 := time.Now()
		info, err := c.WaitForStatus(cctx, r.FileID, "COMPRESSED", "STORED_RAW")
		cancel()
		r.CompressWaitSec = time.Since(t0).Seconds()
		if err != nil {
			if cctx.Err() != nil && ctx.Err() == nil {
				err = fmt.Errorf("not compressed within %s (status %s): %w", opt.CompressTimeout, info.Status, err)
			}
			return c.finish(ctx, opt, r, fail("compress", err))
		}
		r.StatusBefore, r.CompressedSize = info.Status, info.CompressedSize
		if info.CompressedSize > 0 && r.SizeBytes > 0 {
			r.SpaceSavingPct = float64(r.SizeBytes-info.CompressedSize) / float64(r.SizeBytes) * 100
		}
	}

	// 4. download and verify
	dst := filepath.Join(tmp, fmt.Sprintf("rt-%d-%s.downloaded", round, r.FileID))
	if !opt.Keep {
		defer os.Remove(dst)
	}
	dl, err := c.Download(ctx, r.FileID, dst, DownloadOptions{WaitTimeout: opt.DownloadTimeout})
	if err != nil {
		return c.finish(ctx, opt, r, fail("download", err))
	}
	r.DownloadSec = dl.Duration.Seconds()
	r.DownloadMBps = mbps(dl.Bytes, dl.Duration)
	r.SHA256Downloaded = dl.SHA256
	if dl.Bytes != r.SizeBytes || dl.SHA256 != r.SHA256 {
		return c.finish(ctx, opt, r, fail("verify", fmt.Errorf("the downloaded file differs: %d bytes, sha256 %s (expected %d bytes, %s)",
			dl.Bytes, dl.SHA256, r.SizeBytes, r.SHA256)))
	}

	r.OK = true
	return c.finish(ctx, opt, r, r)
}

// finish deletes the uploaded file (unless asked to keep it). A failing delete
// is only a warning: the round trip itself is judged by the verify step.
func (c *Client) finish(ctx context.Context, opt RoundtripOptions, r, out Result) Result {
	if opt.Keep || r.FileID == "" {
		return out
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Minute)
	defer cancel()
	if err := c.Delete(dctx, r.FileID); err != nil {
		out.Warning = "delete failed: " + err.Error()
	}
	return out
}

// ---------------------------------------------------------------------------
// Statistics
// ---------------------------------------------------------------------------

// Stat is the median and 95th percentile (nearest rank) of a measurement.
type Stat struct {
	N      int
	Median float64
	P95    float64
}

// Summary condenses the results of several rounds.
type Summary struct {
	Total        int
	OK           int
	SuccessRate  float64 // percent
	Failures     map[string]int
	Upload       Stat // seconds
	CompressWait Stat // seconds
	Download     Stat // seconds
	UploadMBps   Stat
	DownloadMBps Stat
	SpaceSaving  Stat // percent
}

func percentile(values []float64, p float64) float64 {
	if len(values) == 0 {
		return 0
	}
	s := append([]float64(nil), values...)
	sort.Float64s(s)
	rank := int(math.Ceil(p * float64(len(s))))
	if rank < 1 {
		rank = 1
	}
	return s[rank-1]
}

func stat(values []float64) Stat {
	return Stat{N: len(values), Median: percentile(values, 0.5), P95: percentile(values, 0.95)}
}

// Summarize computes success rate and timing statistics. Timings only count
// rounds in which that phase actually ran.
func Summarize(rs []Result) Summary {
	s := Summary{Total: len(rs), Failures: map[string]int{}}
	var up, cw, dl, upm, dlm, sav []float64
	add := func(dst *[]float64, v float64) {
		if v > 0 {
			*dst = append(*dst, v)
		}
	}
	for _, r := range rs {
		if r.OK {
			s.OK++
		} else {
			s.Failures[r.FailedStage]++
		}
		add(&up, r.UploadSec)
		add(&cw, r.CompressWaitSec)
		add(&dl, r.DownloadSec)
		add(&upm, r.UploadMBps)
		add(&dlm, r.DownloadMBps)
		add(&sav, r.SpaceSavingPct)
	}
	if s.Total > 0 {
		s.SuccessRate = float64(s.OK) / float64(s.Total) * 100
	}
	s.Upload, s.CompressWait, s.Download = stat(up), stat(cw), stat(dl)
	s.UploadMBps, s.DownloadMBps, s.SpaceSaving = stat(upm), stat(dlm), stat(sav)
	return s
}

// Format prints the summary as a small text table.
func (s Summary) Format() string {
	var b strings.Builder
	fmt.Fprintf(&b, "round trips: %d ok of %d (%.2f %%)\n", s.OK, s.Total, s.SuccessRate)
	if len(s.Failures) > 0 {
		stages := make([]string, 0, len(s.Failures))
		for st := range s.Failures {
			stages = append(stages, st)
		}
		sort.Strings(stages)
		for _, st := range stages {
			fmt.Fprintf(&b, "  failed at %-9s %d\n", st+":", s.Failures[st])
		}
	}
	row := func(name, unit string, st Stat) {
		if st.N > 0 {
			fmt.Fprintf(&b, "  %-18s median %8.2f   p95 %8.2f   %s   (n=%d)\n", name, st.Median, st.P95, unit, st.N)
		}
	}
	row("upload", "s", s.Upload)
	row("upload speed", "MB/s", s.UploadMBps)
	row("compression wait", "s", s.CompressWait)
	row("download+restore", "s", s.Download)
	row("download speed", "MB/s", s.DownloadMBps)
	row("space saving", "%", s.SpaceSaving)
	return b.String()
}
