package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"filestore/internal/fakeapi"
)

const MiB = int64(1 << 20)

// rig is a client wired to a fresh fake server, with waits shortened for tests.
type rig struct {
	t   *testing.T
	srv *fakeapi.Server
	c   *Client
	dir string
}

func newRig(t *testing.T) *rig {
	t.Helper()
	srv := fakeapi.New()
	t.Cleanup(srv.Close)
	c := New(srv.URL)
	c.Parallel = 3
	c.Retries = 3
	c.Backoff = time.Millisecond
	c.PollEvery = 2 * time.Millisecond
	return &rig{t: t, srv: srv, c: c, dir: t.TempDir()}
}

// file creates a test file and returns its path and SHA-256.
func (r *rig) file(name string, size int64, kind string, seed int64) (string, string) {
	r.t.Helper()
	p := filepath.Join(r.dir, name)
	sha, err := GenerateFile(p, size, kind, seed)
	if err != nil {
		r.t.Fatal(err)
	}
	return p, sha
}

func read(t *testing.T, path string) []byte {
	t.Helper()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func bg() context.Context { return context.Background() }

type httptestServer = httptest.Server

func newHTTPTestServer(h http.HandlerFunc) *httptestServer { return httptest.NewServer(h) }

func contextWithCancel() (context.Context, context.CancelFunc) {
	return context.WithCancel(context.Background())
}
