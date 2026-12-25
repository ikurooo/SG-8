package main

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"filestore/internal/client"
	"filestore/internal/fakeapi"
)

const mib = int64(1 << 20)

type env struct {
	t   *testing.T
	srv *fakeapi.Server
	dir string
}

func newEnv(t *testing.T) *env {
	srv := fakeapi.New()
	t.Cleanup(srv.Close)
	return &env{t: t, srv: srv, dir: t.TempDir()}
}

// fcli runs the tool like a user would and returns exit code, stdout and stderr.
func (e *env) fcli(args ...string) (int, string, string) {
	var out, errb bytes.Buffer
	full := append([]string{args[0], "-api", e.srv.URL, "-backoff", "1ms", "-poll", "2ms"}, args[1:]...)
	code := run(context.Background(), full, &out, &errb)
	return code, out.String(), errb.String()
}

func (e *env) file(name string, size int64) (string, string) {
	p := filepath.Join(e.dir, name)
	sha, err := client.GenerateFile(p, size, "text", 1)
	if err != nil {
		e.t.Fatal(err)
	}
	return p, sha
}

func TestUsageErrors(t *testing.T) {
	var out, errb bytes.Buffer
	if code := run(context.Background(), nil, &out, &errb); code != 2 || !strings.Contains(errb.String(), "Usage: fcli") {
		t.Errorf("no arguments: %d %q", code, errb.String())
	}
	errb.Reset()
	if code := run(context.Background(), []string{"frobnicate"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), `unknown command "frobnicate"`) {
		t.Errorf("unknown command: %d %q", code, errb.String())
	}
	out.Reset()
	if code := run(context.Background(), []string{"help"}, &out, &errb); code != 0 || !strings.Contains(out.String(), "roundtrip") {
		t.Errorf("help: %d", code)
	}

	t.Setenv("API_URL", "")
	errb.Reset()
	if code := run(context.Background(), []string{"list"}, &out, &errb); code != 2 || !strings.Contains(errb.String(), "no API address") {
		t.Errorf("missing -api: %d %q", code, errb.String())
	}

	e := newEnv(t)
	for _, args := range [][]string{{"upload"}, {"upload", "a", "b"}, {"download"}, {"delete"}, {"roundtrip", "-size", "banana"}, {"roundtrip", "-kind", "zeros"}} {
		if code, _, _ := e.fcli(args...); code != 2 {
			t.Errorf("%v: exit code %d, want 2", args, code)
		}
	}
}

func TestUploadListDownloadDelete(t *testing.T) {
	e := newEnv(t)
	path, sha := e.file("report.log", 2*mib)

	code, out, errb := e.fcli("upload", "-q", path)
	id := strings.TrimSpace(out)
	if code != 0 || !strings.HasPrefix(id, "file-") {
		t.Fatalf("upload -q: %d, stdout %q, stderr %q", code, out, errb)
	}

	code, out, _ = e.fcli("list")
	if code != 0 || !strings.Contains(out, id) || !strings.Contains(out, "report.log") || !strings.Contains(out, "UPLOADED") || !strings.Contains(out, "2.0 MiB") {
		t.Errorf("list: %d\n%s", code, out)
	}

	dest := filepath.Join(e.dir, "copy.log")
	code, out, errb = e.fcli("download", "-o", dest, id)
	if code != 0 || !strings.Contains(out, sha) {
		t.Fatalf("download: %d\n%s\n%s", code, out, errb)
	}
	if got, _ := os.ReadFile(dest); !bytes.Equal(got, mustRead(t, path)) {
		t.Error("downloaded file differs")
	}

	// no overwrite without -f
	if code, _, errb := e.fcli("download", "-o", dest, id); code != 1 || !strings.Contains(errb, "already exists") {
		t.Errorf("overwrite: %d %q", code, errb)
	}
	if code, _, _ := e.fcli("download", "-f", "-o", dest, id); code != 0 {
		t.Errorf("-f must overwrite: %d", code)
	}

	if code, out, _ := e.fcli("delete", id); code != 0 || !strings.Contains(out, "deleted "+id) {
		t.Errorf("delete: %d %q", code, out)
	}
	if code, _, errb := e.fcli("delete", id); code != 1 || !strings.Contains(errb, "NOT_FOUND") {
		t.Errorf("second delete: %d %q", code, errb)
	}
	if _, out, _ := e.fcli("list"); strings.Contains(out, id) {
		t.Error("the file must be gone from the list")
	}
}

func TestDownloadUsesTheFilesOwnName(t *testing.T) {
	e := newEnv(t)
	path, _ := e.file("named.log", mib)
	_, out, _ := e.fcli("upload", "-q", path)
	id := strings.TrimSpace(out)

	wd, _ := os.Getwd()
	os.Chdir(e.dir)
	defer os.Chdir(wd)
	os.Remove(path) // so that the default name is free

	if code, _, errb := e.fcli("download", id); code != 0 {
		t.Fatalf("%d %s", code, errb)
	}
	if _, err := os.Stat(filepath.Join(e.dir, "named.log")); err != nil {
		t.Error("without -o the file is saved under its original name")
	}
}

func TestUploadFailureAndResume(t *testing.T) {
	e := newEnv(t)
	path, _ := e.file("big.bin", 4*mib)
	e.srv.FailParts[3] = true

	code, _, errb := e.fcli("upload", "-retries", "0", "-parallel", "1", path)
	if code != 1 || !strings.Contains(errb, "resume with: upload -resume file-1") {
		t.Fatalf("%d %q", code, errb)
	}
	delete(e.srv.FailParts, 3)
	code, out, errb := e.fcli("upload", "-resume", "file-1", path)
	if code != 0 || !strings.Contains(out, "2 were already uploaded") {
		t.Fatalf("resume: %d\n%s\n%s", code, out, errb)
	}
}

func TestRoundtripWritesJSONLinesAndSummary(t *testing.T) {
	e := newEnv(t)
	jsonl := filepath.Join(e.dir, "results.jsonl")
	code, out, errb := e.fcli("roundtrip", "-n", "2", "-size", "1MiB", "-wait-compress=false", "-out", jsonl, "-tmp", e.dir)
	if code != 0 {
		t.Fatalf("%d\n%s\n%s", code, out, errb)
	}
	for _, want := range []string{"round 1/2", "round 2/2", "2 ok of 2 (100.00 %)", "upload speed"} {
		if !strings.Contains(out, want) {
			t.Errorf("stdout misses %q:\n%s", want, out)
		}
	}
	lines := strings.Split(strings.TrimSpace(string(mustRead(t, jsonl))), "\n")
	if len(lines) != 2 {
		t.Fatalf("want 2 JSON lines, got %d", len(lines))
	}
	for _, l := range lines {
		var r client.Result
		if err := json.Unmarshal([]byte(l), &r); err != nil || !r.OK || r.SHA256 == "" || r.UploadSec <= 0 {
			t.Errorf("bad line %q: %v", l, err)
		}
	}
}

func TestRoundtripExitCodeIsOneOnFailure(t *testing.T) {
	e := newEnv(t)
	e.srv.CorruptDownload = true
	code, out, _ := e.fcli("roundtrip", "-n", "1", "-size", "1MiB", "-wait-compress=false")
	if code != 1 || !strings.Contains(out, "FAILED at verify") || !strings.Contains(out, "0 ok of 1") {
		t.Errorf("%d\n%s", code, out)
	}
}

func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
