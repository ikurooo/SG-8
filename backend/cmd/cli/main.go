// Command cli is a command line client of the file API. It uploads and
// downloads files, lists and deletes them, and runs repeated round trips
// (upload -> compress -> download -> compare SHA-256) for the reliability
// measurements (KPI-06).
//
// Build: make cli   (creates bin/fcli)
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"text/tabwriter"
	"time"

	"filestore/internal/client"
)

const usage = `Usage: fcli <command> [flags] [arguments]

Commands:
  upload     [-resume FILE_ID] [-q] PATH      upload a file (parallel parts, resumable)
  download   [-o PATH] [-f] FILE_ID           download a file (restores compressed files first)
  list                                        list all files with their status
  delete     FILE_ID                          delete a file and everything that belongs to it
  roundtrip  [-n 5] [-size 100MB] ...         repeated upload -> compress -> download -> compare

Flags for every command (put them before the arguments):
  -api URL        API address (default: environment variable API_URL)
  -parallel N     parts uploaded at the same time (default 4)
  -retries N      extra attempts per request (default 3)
  -backoff D      first wait between attempts, doubled each time (default 500ms)
  -poll D         polling interval while waiting (default: the server's hint)
  -v              log every step to stderr

Get the API address with:  terraform -chdir=infra output -raw api_url
Run "fcli roundtrip -h" for the measurement options.
`

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	code := run(ctx, os.Args[1:], os.Stdout, os.Stderr)
	stop()
	os.Exit(code)
}

// Exit codes: 0 success, 1 a command failed (or a round trip failed), 2 wrong usage.
func run(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stderr, usage)
		return 2
	}
	cmd, rest := args[0], args[1:]
	switch cmd {
	case "upload":
		return cmdUpload(ctx, rest, stdout, stderr)
	case "download":
		return cmdDownload(ctx, rest, stdout, stderr)
	case "list":
		return cmdList(ctx, rest, stdout, stderr)
	case "delete":
		return cmdDelete(ctx, rest, stdout, stderr)
	case "roundtrip":
		return cmdRoundtrip(ctx, rest, stdout, stderr)
	case "help", "-h", "-help", "--help":
		fmt.Fprint(stdout, usage)
		return 0
	}
	fmt.Fprintf(stderr, "unknown command %q\n\n%s", cmd, usage)
	return 2
}

// common holds the flags every command shares.
type common struct {
	api      string
	parallel int
	retries  int
	backoff  time.Duration
	poll     time.Duration
	verbose  bool
}

func (c *common) add(fs *flag.FlagSet) {
	fs.StringVar(&c.api, "api", os.Getenv("API_URL"), "API address (default: $API_URL)")
	fs.IntVar(&c.parallel, "parallel", 4, "parts uploaded at the same time")
	fs.IntVar(&c.retries, "retries", 3, "extra attempts per request")
	fs.DurationVar(&c.backoff, "backoff", 500*time.Millisecond, "first wait between attempts")
	fs.DurationVar(&c.poll, "poll", 0, "polling interval (0 = the server's hint)")
	fs.BoolVar(&c.verbose, "v", false, "log every step to stderr")
}

// client builds the API client, or explains what is missing.
func (c *common) client(stderr io.Writer) (*client.Client, bool) {
	if strings.TrimSpace(c.api) == "" {
		fmt.Fprintln(stderr, "error: no API address. Use -api URL or set API_URL, e.g.\n  export API_URL=$(terraform -chdir=infra output -raw api_url)")
		return nil, false
	}
	cl := client.New(c.api)
	cl.Parallel, cl.Retries, cl.Backoff, cl.PollEvery = c.parallel, c.retries, c.backoff, c.poll
	if c.verbose {
		cl.Logf = func(format string, args ...any) { fmt.Fprintf(stderr, "  "+format+"\n", args...) }
	}
	return cl, true
}

// newFlags makes a flag set that reports to stderr and does not exit by itself.
func newFlags(name string, stderr io.Writer) *flag.FlagSet {
	fs := flag.NewFlagSet(name, flag.ContinueOnError)
	fs.SetOutput(stderr)
	return fs
}

// parse returns (exitCode, true) when the caller should stop.
func parse(fs *flag.FlagSet, args []string) (int, bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, true
		}
		return 2, true
	}
	return 0, false
}

func fail(stderr io.Writer, err error) int {
	fmt.Fprintf(stderr, "error: %v\n", err)
	return 1
}

func mbps(bytes int64, d time.Duration) float64 {
	if d <= 0 {
		return 0
	}
	return float64(bytes) / 1e6 / d.Seconds()
}

// ---------------------------------------------------------------------------

func cmdUpload(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("upload", stderr)
	var cm common
	cm.add(fs)
	resume := fs.String("resume", "", "continue an interrupted upload of this file id")
	quiet := fs.Bool("q", false, "print only the file id")
	if code, stop := parse(fs, args); stop {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: fcli upload [-resume FILE_ID] [-q] PATH")
		return 2
	}
	cl, ok := cm.client(stderr)
	if !ok {
		return 2
	}

	opt := client.UploadOptions{ResumeFileID: *resume}
	if !*quiet {
		opt.Progress = func(done, total int) { fmt.Fprintf(stderr, "\r  %d/%d parts", done, total) }
	}
	res, err := cl.Upload(ctx, fs.Arg(0), opt)
	if !*quiet {
		fmt.Fprintln(stderr)
	}
	if err != nil {
		return fail(stderr, err)
	}

	if *quiet {
		fmt.Fprintln(stdout, res.FileID)
		return 0
	}
	fmt.Fprintf(stdout, "file id:  %s\n", res.FileID)
	fmt.Fprintf(stdout, "status:   %s\n", res.Info.Status)
	fmt.Fprintf(stdout, "size:     %s\n", client.FormatSize(res.Bytes))
	fmt.Fprintf(stdout, "parts:    %d (%d were already uploaded)\n", res.Parts, res.Reused)
	fmt.Fprintf(stdout, "time:     %s (%.1f MB/s)\n", res.Duration.Round(time.Millisecond), mbps(res.Bytes, res.Duration))
	return 0
}

func cmdDownload(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("download", stderr)
	var cm common
	cm.add(fs)
	out := fs.String("o", "", "where to save the file (default: its original name in the current folder)")
	force := fs.Bool("f", false, "overwrite an existing file")
	timeout := fs.Duration("timeout", 10*time.Minute, "how long to wait while the server prepares the file")
	if code, stop := parse(fs, args); stop {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: fcli download [-o PATH] [-f] FILE_ID")
		return 2
	}
	cl, ok := cm.client(stderr)
	if !ok {
		return 2
	}
	id := fs.Arg(0)

	dest := *out
	if dest == "" { // use the file's own name
		dest = id
		if files, err := cl.List(ctx); err == nil {
			for _, f := range files {
				if f.FileID == id && filepath.Base(f.FileName) != "." && filepath.Base(f.FileName) != string(filepath.Separator) {
					dest = filepath.Base(f.FileName)
				}
			}
		}
	}
	if _, err := os.Stat(dest); err == nil && !*force {
		return fail(stderr, fmt.Errorf("%s already exists (use -f to overwrite or -o to choose another path)", dest))
	}

	res, err := cl.Download(ctx, id, dest, client.DownloadOptions{WaitTimeout: *timeout})
	if err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "saved:    %s\n", res.Path)
	fmt.Fprintf(stdout, "size:     %s\n", client.FormatSize(res.Bytes))
	fmt.Fprintf(stdout, "sha256:   %s\n", res.SHA256)
	fmt.Fprintf(stdout, "status:   %s (waited %s)\n", res.Status, res.WaitDuration.Round(time.Millisecond))
	fmt.Fprintf(stdout, "time:     %s (%.1f MB/s)\n", res.Duration.Round(time.Millisecond), mbps(res.Bytes, res.Duration))
	return 0
}

func cmdList(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("list", stderr)
	var cm common
	cm.add(fs)
	if code, stop := parse(fs, args); stop {
		return code
	}
	cl, ok := cm.client(stderr)
	if !ok {
		return 2
	}
	files, err := cl.List(ctx)
	if err != nil {
		return fail(stderr, err)
	}
	tw := tabwriter.NewWriter(stdout, 0, 4, 2, ' ', 0)
	fmt.Fprintln(tw, "ID\tSTATUS\tSIZE\tCOMPRESSED\tNAME")
	for _, f := range files {
		compressed := "-"
		if f.CompressedSize > 0 {
			compressed = client.FormatSize(f.CompressedSize)
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\n", f.FileID, f.Status, client.FormatSize(f.Size), compressed, f.FileName)
	}
	tw.Flush()
	return 0
}

func cmdDelete(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("delete", stderr)
	var cm common
	cm.add(fs)
	if code, stop := parse(fs, args); stop {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "usage: fcli delete FILE_ID")
		return 2
	}
	cl, ok := cm.client(stderr)
	if !ok {
		return 2
	}
	if err := cl.Delete(ctx, fs.Arg(0)); err != nil {
		return fail(stderr, err)
	}
	fmt.Fprintf(stdout, "deleted %s\n", fs.Arg(0))
	return 0
}

func cmdRoundtrip(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	fs := newFlags("roundtrip", stderr)
	var cm common
	cm.add(fs)
	rounds := fs.Int("n", 5, "number of round trips")
	size := fs.String("size", "100MB", "size of the generated data (KiB/MiB/GiB are powers of 1024, KB/MB/GB of 1000)")
	kind := fs.String("kind", "text", "generated data: text (compressible) or random (incompressible)")
	file := fs.String("file", "", "use this file in every round instead of generated data")
	seed := fs.Int64("seed", 1, "seed of the generated data (every round gets a different file)")
	wait := fs.Bool("wait-compress", true, "wait until the file is compressed before downloading it")
	ctimeout := fs.Duration("compress-timeout", 10*time.Minute, "how long to wait for the compression")
	dtimeout := fs.Duration("download-timeout", 10*time.Minute, "how long to wait for download and restore")
	keep := fs.Bool("keep", false, "keep the uploaded files and the local copies")
	tmp := fs.String("tmp", "", "folder for generated data (default: a temporary folder)")
	outPath := fs.String("out", "", "append one JSON line per round to this file")
	if code, stop := parse(fs, args); stop {
		return code
	}
	cl, ok := cm.client(stderr)
	if !ok {
		return 2
	}

	opt := client.RoundtripOptions{
		Rounds: *rounds, Kind: *kind, File: *file, Seed: *seed, WaitCompress: *wait,
		CompressTimeout: *ctimeout, DownloadTimeout: *dtimeout, Keep: *keep, TempDir: *tmp,
	}
	if *file == "" {
		n, err := client.ParseSize(*size)
		if err != nil {
			fmt.Fprintf(stderr, "error: -size: %v\n", err)
			return 2
		}
		opt.Size = n
	}
	if *kind != "text" && *kind != "random" {
		fmt.Fprintln(stderr, `error: -kind must be "text" or "random"`)
		return 2
	}

	var jsonl *os.File
	if *outPath != "" {
		f, err := os.OpenFile(*outPath, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o644)
		if err != nil {
			return fail(stderr, err)
		}
		defer f.Close()
		jsonl = f
	}
	opt.OnResult = func(r client.Result) {
		fmt.Fprintln(stdout, formatResult(r, *rounds))
		if jsonl != nil {
			if b, err := json.Marshal(r); err == nil {
				fmt.Fprintf(jsonl, "%s\n", b)
			}
		}
	}

	results, err := cl.Roundtrip(ctx, opt)
	if err != nil && len(results) == 0 {
		return fail(stderr, err)
	}
	fmt.Fprintln(stdout)
	fmt.Fprint(stdout, client.Summarize(results).Format())
	if err != nil { // interrupted
		fmt.Fprintf(stderr, "stopped: %v\n", err)
		return 1
	}
	for _, r := range results {
		if !r.OK {
			return 1
		}
	}
	return 0
}

func formatResult(r client.Result, total int) string {
	head := fmt.Sprintf("round %d/%d  %s", r.Round, total, client.FormatSize(r.SizeBytes))
	if !r.OK {
		return fmt.Sprintf("%s  FAILED at %s: %s", head, r.FailedStage, r.Error)
	}
	line := fmt.Sprintf("%s  ok  upload %.1fs (%.1f MB/s)", head, r.UploadSec, r.UploadMBps)
	if r.CompressWaitSec > 0 {
		line += fmt.Sprintf("  compress-wait %.1fs", r.CompressWaitSec)
	}
	line += fmt.Sprintf("  download %.1fs (%.1f MB/s)", r.DownloadSec, r.DownloadMBps)
	if r.SpaceSavingPct > 0 {
		line += fmt.Sprintf("  saved %.1f%%", r.SpaceSavingPct)
	}
	if r.Warning != "" {
		line += "  [" + r.Warning + "]"
	}
	return line
}
