//go:build e2e

// End-to-end tests against the DEPLOYED system on LocalStack: real API Gateway,
// real Lambda, real S3 and DynamoDB. Nothing is mocked.
//
//	make up && make deploy
//	make test-e2e
//
// The tests create records named e2e-*. There is no delete endpoint yet, so
// they stay until `make reset`.
//
// When a new endpoint is deployed, extend TestFullRoundTrip step by step.
package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"

	"filestore/internal/files"
	"filestore/internal/upload"
)

const origin = "http://localhost:5173"

var httpClient = &http.Client{Timeout: 60 * time.Second}

func apiURL(t *testing.T) string {
	t.Helper()
	u := strings.TrimRight(os.Getenv("API_URL"), "/")
	if u == "" {
		t.Fatal("API_URL is not set. Run the tests with `make test-e2e` (it reads the URL from Terraform).")
	}
	return u
}

func recordStore(t *testing.T) *files.Store {
	t.Helper()
	endpoint := os.Getenv("AWS_ENDPOINT_URL")
	if endpoint == "" {
		endpoint = "http://localhost:4566"
	}
	client := dynamodb.New(dynamodb.Options{
		Region:       "eu-central-1",
		BaseEndpoint: aws.String(endpoint),
		Credentials: aws.CredentialsProviderFunc(func(context.Context) (aws.Credentials, error) {
			return aws.Credentials{AccessKeyID: "test", SecretAccessKey: "test"}, nil
		}),
	})
	return &files.Store{DB: client, Table: "files"}
}

// call sends a request and returns the response with its body already read.
func call(t *testing.T, method, url string, body any, headers map[string]string) (*http.Response, []byte) {
	t.Helper()
	var rd io.Reader
	switch b := body.(type) {
	case nil:
	case []byte:
		rd = bytes.NewReader(b)
	case string:
		rd = strings.NewReader(b)
	default:
		raw, err := json.Marshal(b)
		if err != nil {
			t.Fatal(err)
		}
		rd = bytes.NewReader(raw)
	}
	req, err := http.NewRequest(method, url, rd)
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		t.Fatalf("%s %s: %v", method, url, err)
	}
	defer resp.Body.Close()
	out, _ := io.ReadAll(resp.Body)
	return resp, out
}

func createUpload(t *testing.T, req upload.CreateRequest) upload.CreateResponse {
	t.Helper()
	resp, body := call(t, http.MethodPost, apiURL(t)+"/uploads", req, map[string]string{"Content-Type": "application/json"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /uploads: status %d, body %s", resp.StatusCode, body)
	}
	var out upload.CreateResponse
	if err := json.Unmarshal(body, &out); err != nil {
		t.Fatalf("response is not valid JSON: %v\n%s", err, body)
	}
	return out
}

func errorCode(t *testing.T, body []byte) string {
	t.Helper()
	var e struct {
		Error struct{ Code, Message string } `json:"error"`
	}
	if err := json.Unmarshal(body, &e); err != nil {
		t.Fatalf("error response is not valid JSON: %v\n%s", err, body)
	}
	return e.Error.Code
}

func postJSON(t *testing.T, path string, body any) (*http.Response, []byte) {
	t.Helper()
	return call(t, http.MethodPost, apiURL(t)+path, body, map[string]string{"Content-Type": "application/json"})
}

// assembled reports whether a status means "upload finished". Other packages
// (trigger, workflows) may move the file on right after completion, so tests
// accept every status that comes after UPLOADED.
func assembled(s files.Status) bool {
	switch s {
	case files.Uploaded, files.Compressing, files.Compressed, files.StoredRaw, files.Failed:
		return true
	}
	return false
}

func completeUpload(t *testing.T, fileID, uploadID string, parts []upload.CompletePart) files.FileInfo {
	t.Helper()
	resp, body := postJSON(t, "/uploads/"+fileID+"/complete", upload.CompleteRequest{UploadID: uploadID, Parts: parts})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("complete: status %d, body %s", resp.StatusCode, body)
	}
	var info files.FileInfo
	if err := json.Unmarshal(body, &info); err != nil {
		t.Fatalf("complete response is not valid JSON: %v\n%s", err, body)
	}
	return info
}

func putPart(t *testing.T, url string, data []byte) string {
	t.Helper()
	resp, body := call(t, http.MethodPut, url, data, nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT part: status %d, body %s", resp.StatusCode, body)
	}
	etag := resp.Header.Get("ETag")
	if etag == "" {
		t.Fatal("S3 returned no ETag for the part")
	}
	return etag
}

// The upload path that exists today: API -> Lambda -> S3 multipart -> DynamoDB,
// and a direct, browser-style PUT of a part to the pre-signed URL.
func TestUploadFlow(t *testing.T) {
	payload := []byte("hello world\n")
	name := fmt.Sprintf("e2e-%d.txt", time.Now().UnixNano())

	created := createUpload(t, upload.CreateRequest{FileName: name, FileSize: int64(len(payload)), MimeType: "text/plain"})
	if created.FileID == "" || created.UploadID == "" {
		t.Fatalf("missing ids: %+v", created)
	}
	if created.PartSize != upload.DefaultPartSize || created.PartCount != 1 || len(created.Parts) != 1 {
		t.Fatalf("unexpected part plan: %+v", created)
	}

	// The URL must point at the host the BROWSER uses, not the Lambda's internal one.
	public := os.Getenv("S3_PUBLIC_ENDPOINT")
	if public == "" {
		public = "http://localhost:4566"
	}
	if !strings.HasPrefix(created.Parts[0].URL, public+"/") {
		t.Fatalf("pre-signed URL should start with %s, got %s", public, created.Parts[0].URL)
	}

	// Upload the part exactly as the browser will, and read the ETag.
	etag := putPart(t, created.Parts[0].URL, payload)

	// The record must exist and still be UPLOADING (nothing has completed it).
	rec, err := recordStore(t).Get(context.Background(), created.FileID)
	if err != nil {
		t.Fatalf("record not found: %v", err)
	}
	if rec.Status != files.Uploading || rec.FileName != name || rec.Size != int64(len(payload)) ||
		rec.UploadID != created.UploadID || rec.PartCount != 1 || rec.MimeType != "text/plain" {
		t.Errorf("unexpected record: %+v", rec)
	}

	// /urls must now report the part as done and have nothing left to sign.
	resp, body := postJSON(t, "/uploads/"+created.FileID+"/urls", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("urls: status %d, body %s", resp.StatusCode, body)
	}
	var urls upload.UploadURLsResponse
	if err := json.Unmarshal(body, &urls); err != nil {
		t.Fatal(err)
	}
	if len(urls.CompletedParts) != 1 || urls.CompletedParts[0].ETag != etag || urls.CompletedParts[0].Size != int64(len(payload)) || len(urls.Parts) != 0 {
		t.Errorf("unexpected /urls answer: %+v", urls)
	}

	// Complete the upload.
	parts := []upload.CompletePart{{PartNumber: 1, ETag: etag}}
	info := completeUpload(t, created.FileID, created.UploadID, parts)
	if !assembled(info.Status) || info.Size != int64(len(payload)) || info.FileName != name {
		t.Errorf("unexpected info after complete: %+v", info)
	}
	rec, err = recordStore(t).Get(context.Background(), created.FileID)
	if err != nil || !assembled(rec.Status) || rec.UploadID != "" {
		t.Errorf("record after complete: %+v, %v", rec, err)
	}

	// A repeated complete must give the same answer (idempotent).
	again := completeUpload(t, created.FileID, created.UploadID, parts)
	if !assembled(again.Status) || again.FileID != created.FileID {
		t.Errorf("repeated complete: %+v", again)
	}

	// Once assembled, no more upload URLs are handed out.
	resp, body = postJSON(t, "/uploads/"+created.FileID+"/urls", nil)
	if resp.StatusCode != http.StatusConflict || errorCode(t, body) != "INVALID_STATE" {
		t.Errorf("urls after complete: status %d, body %s", resp.StatusCode, body)
	}
}

func TestMultiPartPlan(t *testing.T) {
	size := upload.DefaultPartSize + 1 // one byte over a single part
	created := createUpload(t, upload.CreateRequest{FileName: fmt.Sprintf("e2e-multi-%d.bin", time.Now().UnixNano()), FileSize: size})
	if created.PartCount != 2 || len(created.Parts) != 2 {
		t.Fatalf("want 2 parts, got %+v", created)
	}
	for i, p := range created.Parts {
		if p.PartNumber != i+1 || p.URL == "" {
			t.Errorf("part %d: %+v", i, p)
		}
	}
}

func TestValidation(t *testing.T) {
	tests := []struct {
		name string
		body any
		code string
	}{
		{"zero size", upload.CreateRequest{FileName: "a", FileSize: 0}, "INVALID_REQUEST"},
		{"path in name", upload.CreateRequest{FileName: "a/b", FileSize: 1}, "INVALID_REQUEST"},
		{"empty name", upload.CreateRequest{FileName: "", FileSize: 1}, "INVALID_REQUEST"},
		{"too large", upload.CreateRequest{FileName: "a", FileSize: upload.MaxFileSize + 1}, "FILE_TOO_LARGE"},
		{"not json", "this is not json", "INVALID_REQUEST"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp, body := call(t, http.MethodPost, apiURL(t)+"/uploads", tc.body, map[string]string{"Content-Type": "application/json"})
			if resp.StatusCode != http.StatusBadRequest {
				t.Fatalf("status %d, body %s", resp.StatusCode, body)
			}
			if got := errorCode(t, body); got != tc.code {
				t.Errorf("code = %s, want %s", got, tc.code)
			}
		})
	}
}

func TestCORS(t *testing.T) {
	hdr := map[string]string{"Origin": origin, "Access-Control-Request-Method": "POST"}
	resp, _ := call(t, http.MethodOptions, apiURL(t)+"/uploads", nil, hdr)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("preflight status %d", resp.StatusCode)
	}
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != origin {
		t.Errorf("preflight Allow-Origin = %q, want %q", got, origin)
	}

	// Real responses need the header too, or the browser hides them from the app.
	resp, _ = call(t, http.MethodPost, apiURL(t)+"/uploads", upload.CreateRequest{FileName: "a", FileSize: 0},
		map[string]string{"Content-Type": "application/json", "Origin": origin})
	if got := resp.Header.Get("Access-Control-Allow-Origin"); got != origin {
		t.Errorf("POST Allow-Origin = %q, want %q", got, origin)
	}
}

// A real resume: the second (last) part arrives first, the client "loses its
// connection", asks /urls what is missing, uploads the rest and completes.
// Uploads about 64 MiB through LocalStack; skipped with `go test -short`.
func TestResumeAndComplete(t *testing.T) {
	if testing.Short() {
		t.Skip("uploads 64 MiB")
	}
	name := fmt.Sprintf("e2e-resume-%d.bin", time.Now().UnixNano())
	size := upload.DefaultPartSize + 1
	created := createUpload(t, upload.CreateRequest{FileName: name, FileSize: size})
	if created.PartCount != 2 {
		t.Fatalf("want 2 parts, got %+v", created)
	}

	etag2 := putPart(t, created.Parts[1].URL, []byte{0x42}) // last part: 1 byte

	resp, body := postJSON(t, "/uploads/"+created.FileID+"/urls", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("urls: status %d, body %s", resp.StatusCode, body)
	}
	var urls upload.UploadURLsResponse
	if err := json.Unmarshal(body, &urls); err != nil {
		t.Fatal(err)
	}
	if len(urls.CompletedParts) != 1 || urls.CompletedParts[0].PartNumber != 2 || urls.CompletedParts[0].ETag != etag2 {
		t.Fatalf("completedParts: %+v", urls.CompletedParts)
	}
	if len(urls.Parts) != 1 || urls.Parts[0].PartNumber != 1 {
		t.Fatalf("only part 1 should be left to sign: %+v", urls.Parts)
	}

	// Completing too early must fail and leave the upload resumable.
	resp, body = postJSON(t, "/uploads/"+created.FileID+"/complete", upload.CompleteRequest{
		UploadID: created.UploadID, Parts: []upload.CompletePart{{PartNumber: 2, ETag: etag2}},
	})
	if resp.StatusCode != http.StatusBadRequest || errorCode(t, body) != "UPLOAD_INCOMPLETE" {
		t.Fatalf("early complete: status %d, body %s", resp.StatusCode, body)
	}

	etag1 := putPart(t, urls.Parts[0].URL, bytes.Repeat([]byte{0x41}, int(upload.DefaultPartSize)))

	// The client may send the parts in any order.
	info := completeUpload(t, created.FileID, created.UploadID, []upload.CompletePart{
		{PartNumber: 2, ETag: etag2}, {PartNumber: 1, ETag: etag1},
	})
	if !assembled(info.Status) || info.Size != size {
		t.Errorf("unexpected info: %+v", info)
	}
}

func TestUploadErrors(t *testing.T) {
	t.Run("unknown file", func(t *testing.T) {
		for _, path := range []string{"/uploads/does-not-exist/urls", "/uploads/does-not-exist/complete"} {
			resp, body := postJSON(t, path, upload.CompleteRequest{UploadID: "x", Parts: []upload.CompletePart{{PartNumber: 1, ETag: "x"}}})
			if resp.StatusCode != http.StatusNotFound || errorCode(t, body) != "NOT_FOUND" {
				t.Errorf("%s: status %d, body %s", path, resp.StatusCode, body)
			}
		}
	})

	t.Run("complete without parts", func(t *testing.T) {
		created := createUpload(t, upload.CreateRequest{FileName: "e2e-noparts.txt", FileSize: 5})
		resp, body := postJSON(t, "/uploads/"+created.FileID+"/complete", upload.CompleteRequest{UploadID: created.UploadID})
		if resp.StatusCode != http.StatusBadRequest || errorCode(t, body) != "UPLOAD_INCOMPLETE" {
			t.Errorf("status %d, body %s", resp.StatusCode, body)
		}
	})

	t.Run("complete with a foreign uploadId", func(t *testing.T) {
		created := createUpload(t, upload.CreateRequest{FileName: "e2e-foreign.txt", FileSize: 5})
		resp, body := postJSON(t, "/uploads/"+created.FileID+"/complete", upload.CompleteRequest{
			UploadID: "not-mine", Parts: []upload.CompletePart{{PartNumber: 1, ETag: "x"}},
		})
		if resp.StatusCode != http.StatusBadRequest || errorCode(t, body) != "INVALID_REQUEST" {
			t.Errorf("status %d, body %s", resp.StatusCode, body)
		}
	})

	t.Run("part count that does not fit", func(t *testing.T) {
		created := createUpload(t, upload.CreateRequest{FileName: "e2e-range.txt", FileSize: 5})
		resp, body := postJSON(t, "/uploads/"+created.FileID+"/urls", upload.UploadURLsRequest{PartNumbers: []int{2}})
		if resp.StatusCode != http.StatusBadRequest || errorCode(t, body) != "INVALID_REQUEST" {
			t.Errorf("status %d, body %s", resp.StatusCode, body)
		}
	})
}

// TestFullRoundTrip is the target for the whole system:
//
//	upload -> complete -> compression -> download -> byte-identical.
//
// It is skipped until those endpoints are deployed. Enable one step at a time.
func TestFullRoundTrip(t *testing.T) {
	t.Skip("needs the compression workflow, GET /files and GET /files/{id}/download")

	// 1. POST /uploads, PUT all parts, collect ETags            (works today, see TestUploadFlow)
	// 2. POST /uploads/{id}/complete                            (works today) -> status UPLOADED
	// 3. poll GET /files until status is COMPRESSED or STORED_RAW (timeout 2 min)
	// 4. GET /files/{id}/download, poll while 202, then GET the URL
	// 5. compare SHA-256 of the downloaded bytes with the original
	// 6. DELETE /files/{id} and check that the record is gone
}
