// Package fakeapi is an in-memory stand-in for the file API and for the S3 URLs
// it hands out, so clients can be tested without LocalStack. It can misbehave on
// purpose (server errors, expired URLs, dropped connections, corrupt data) to
// exercise retries and integrity checks. It is for tests only.
package fakeapi

import (
	"bytes"
	"crypto/md5"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sort"
	"strconv"
	"sync"
	"time"
)

// Server is the fake. Set the exported fields before the action you want to
// disturb; do not change them while requests are running.
type Server struct {
	URL      string // base URL of the API; pass it to client.New
	PartSize int64  // size of upload parts, default 1 MiB

	FailPuts           int          // the next N part uploads answer 500
	FailParts          map[int]bool // uploads of these part numbers always answer 500
	ExpireURLs         bool         // the URLs from POST /uploads are rejected (403); URLs from /urls work
	DropDownloadAfter  int64        // the first download connection breaks after this many bytes
	CorruptDownload    bool         // downloads have one flipped byte
	IgnoreRange        bool         // Range headers are ignored (full body, status 200)
	CompressAfterPolls int          // GET /files calls until an UPLOADED file becomes COMPRESSED; -1 = never
	RestoreAfterPolls  int          // download requests answered 202 before a COMPRESSED file is ready
	NoRestore          bool         // downloading a COMPRESSED file answers 503 UNAVAILABLE

	srv *httptest.Server
	mu  sync.Mutex

	files     map[string]*file
	seq       int
	putOK     map[string]int
	urlsCalls int
	rangeReqs int
	dropped   bool
}

type file struct {
	id, name, mime string
	size           int64
	uploadID       string
	parts          map[int][]byte
	status         string
	data           []byte
	polls          int
	restores       int
	compressedSize int64
}

// New starts a server. Call Close when done.
func New() *Server {
	s := &Server{
		PartSize:           1 << 20,
		CompressAfterPolls: -1,
		files:              map[string]*file{},
		putOK:              map[string]int{},
		FailParts:          map[int]bool{},
	}
	mux := http.NewServeMux()
	mux.HandleFunc("POST /uploads", s.createUpload)
	mux.HandleFunc("POST /uploads/{id}/urls", s.urls)
	mux.HandleFunc("POST /uploads/{id}/complete", s.complete)
	mux.HandleFunc("PUT /s3/part/{id}/{n}", s.putPart)
	mux.HandleFunc("GET /files", s.list)
	mux.HandleFunc("GET /files/{id}/download", s.download)
	mux.HandleFunc("DELETE /files/{id}", s.deleteFile)
	mux.HandleFunc("GET /s3/obj/{id}", s.object)
	s.srv = httptest.NewServer(mux)
	s.URL = s.srv.URL
	return s
}

// Close stops the server.
func (s *Server) Close() { s.srv.Close() }

// ---- observations for tests --------------------------------------------------

// File returns the stored bytes and status of a file.
func (s *Server) File(id string) (data []byte, status string, ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[id]
	if f == nil {
		return nil, "", false
	}
	return append([]byte(nil), f.data...), f.status, true
}

// FileCount is the number of files the server holds.
func (s *Server) FileCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.files)
}

// IDs lists the ids of all files, sorted.
func (s *Server) IDs() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	ids := make([]string, 0, len(s.files))
	for id := range s.files {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

// PutOK is how many times a part was uploaded successfully.
func (s *Server) PutOK(id string, part int) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.putOK[fmt.Sprintf("%s/%d", id, part)]
}

// URLsCalls counts POST /uploads/{id}/urls requests.
func (s *Server) URLsCalls() int { s.mu.Lock(); defer s.mu.Unlock(); return s.urlsCalls }

// RangeRequests counts downloads that carried a Range header.
func (s *Server) RangeRequests() int { s.mu.Lock(); defer s.mu.Unlock(); return s.rangeReqs }

// SetStatus forces the status of a file, e.g. to simulate a finished compression.
func (s *Server) SetStatus(id, status string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if f := s.files[id]; f != nil {
		f.status = status
		if status == "COMPRESSED" {
			f.compressedSize = f.size / 3
		}
	}
}

// ---- helpers -------------------------------------------------------------------

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	json.NewEncoder(w).Encode(v)
}

func writeErr(w http.ResponseWriter, status int, code, msg string) {
	writeJSON(w, status, map[string]any{"error": map[string]string{"code": code, "message": msg}})
}

func (s *Server) partURL(id string, n int, sig string) string {
	return fmt.Sprintf("%s/s3/part/%s/%d?sig=%s", s.URL, id, n, sig)
}

func (s *Server) partCount(size int64) int { return int((size + s.PartSize - 1) / s.PartSize) }

func (s *Server) partLen(n int, size int64) int64 {
	off := int64(n-1) * s.PartSize
	if rest := size - off; rest < s.PartSize {
		return rest
	}
	return s.PartSize
}

func info(f *file) map[string]any {
	m := map[string]any{
		"fileId": f.id, "fileName": f.name, "size": f.size, "status": f.status,
		"mimeType": f.mime, "createdAt": "2026-12-12T10:00:00Z", "updatedAt": "2026-12-12T10:00:00Z",
	}
	if f.compressedSize > 0 {
		m["compressedSize"] = f.compressedSize
	}
	return m
}

// ---- handlers --------------------------------------------------------------------

func (s *Server) createUpload(w http.ResponseWriter, r *http.Request) {
	var in struct {
		FileName string `json:"fileName"`
		FileSize int64  `json:"fileSize"`
		MimeType string `json:"mimeType"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil || in.FileName == "" || in.FileSize < 1 {
		writeErr(w, 400, "INVALID_REQUEST", "bad request")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seq++
	id := fmt.Sprintf("file-%d", s.seq)
	f := &file{id: id, name: in.FileName, mime: in.MimeType, size: in.FileSize, uploadID: "up-" + id,
		parts: map[int][]byte{}, status: "UPLOADING"}
	s.files[id] = f

	n := s.partCount(in.FileSize)
	parts := make([]map[string]any, n)
	for i := range parts {
		parts[i] = map[string]any{"partNumber": i + 1, "url": s.partURL(id, i+1, "v1")}
	}
	writeJSON(w, 201, map[string]any{"fileId": id, "uploadId": f.uploadID, "partSize": s.PartSize,
		"partCount": n, "urlExpiresAt": "2026-12-12T11:00:00Z", "parts": parts})
}

func (s *Server) putPart(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	n, _ := strconv.Atoi(r.PathValue("n"))
	body, _ := io.ReadAll(r.Body) // always read the body, so the client sees a clean HTTP answer

	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[id]
	switch {
	case f == nil || f.status != "UPLOADING":
		writeErr(w, 404, "NoSuchUpload", "no such upload")
		return
	case s.ExpireURLs && r.URL.Query().Get("sig") == "v1": // the URLs from POST /uploads have expired
		http.Error(w, "expired", http.StatusForbidden)
		return
	case s.FailParts[n]:
		http.Error(w, "boom", http.StatusInternalServerError)
		return
	case s.FailPuts > 0:
		s.FailPuts--
		http.Error(w, "boom", http.StatusInternalServerError)
		return
	}
	want := s.partLen(n, f.size)
	if r.ContentLength != want || int64(len(body)) != want {
		http.Error(w, fmt.Sprintf("part %d: want %d bytes, got Content-Length %d and %d bytes", n, want, r.ContentLength, len(body)), http.StatusBadRequest)
		return
	}
	f.parts[n] = body
	s.putOK[fmt.Sprintf("%s/%d", id, n)]++
	sum := md5.Sum(body)
	w.Header().Set("ETag", `"`+hex.EncodeToString(sum[:])+`"`)
}

func (s *Server) urls(w http.ResponseWriter, r *http.Request) {
	var in struct {
		PartNumbers []int `json:"partNumbers"`
	}
	json.NewDecoder(r.Body).Decode(&in) // the body is optional

	s.mu.Lock()
	defer s.mu.Unlock()
	s.urlsCalls++
	f := s.files[r.PathValue("id")]
	if f == nil {
		writeErr(w, 404, "NOT_FOUND", "file not found")
		return
	}
	if f.status != "UPLOADING" {
		writeErr(w, 409, "INVALID_STATE", "file is "+f.status)
		return
	}

	completed := []map[string]any{}
	var have []int
	for n := range f.parts {
		have = append(have, n)
	}
	sort.Ints(have)
	for _, n := range have {
		sum := md5.Sum(f.parts[n])
		completed = append(completed, map[string]any{"partNumber": n, "etag": `"` + hex.EncodeToString(sum[:]) + `"`, "size": len(f.parts[n])})
	}
	numbers := in.PartNumbers
	if len(numbers) == 0 {
		for n := 1; n <= s.partCount(f.size); n++ {
			if _, ok := f.parts[n]; !ok {
				numbers = append(numbers, n)
			}
		}
	}
	parts := []map[string]any{}
	for _, n := range numbers {
		parts = append(parts, map[string]any{"partNumber": n, "url": s.partURL(f.id, n, fmt.Sprintf("r%d", s.urlsCalls))})
	}
	writeJSON(w, 200, map[string]any{"fileId": f.id, "uploadId": f.uploadID, "partSize": s.PartSize,
		"partCount": s.partCount(f.size), "completedParts": completed, "urlExpiresAt": "2026-12-12T11:00:00Z", "parts": parts})
}

func (s *Server) complete(w http.ResponseWriter, r *http.Request) {
	var in struct {
		UploadID string `json:"uploadId"`
		Parts    []struct {
			PartNumber int    `json:"partNumber"`
			ETag       string `json:"etag"`
		} `json:"parts"`
	}
	if json.NewDecoder(r.Body).Decode(&in) != nil {
		writeErr(w, 400, "INVALID_REQUEST", "bad json")
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[r.PathValue("id")]
	if f == nil {
		writeErr(w, 404, "NOT_FOUND", "file not found")
		return
	}
	if f.status != "UPLOADING" { // idempotent
		writeJSON(w, 200, info(f))
		return
	}
	if in.UploadID != f.uploadID {
		writeErr(w, 400, "INVALID_REQUEST", "uploadId does not belong to this file")
		return
	}
	if len(in.Parts) != s.partCount(f.size) {
		writeErr(w, 400, "UPLOAD_INCOMPLETE", fmt.Sprintf("expected %d parts but got %d", s.partCount(f.size), len(in.Parts)))
		return
	}
	var data []byte
	for i, p := range in.Parts {
		if p.PartNumber != i+1 {
			writeErr(w, 400, "INVALID_REQUEST", "parts must be sent in order 1..n")
			return
		}
		part, ok := f.parts[p.PartNumber]
		sum := md5.Sum(part)
		if !ok || `"`+hex.EncodeToString(sum[:])+`"` != p.ETag {
			writeErr(w, 400, "UPLOAD_INCOMPLETE", fmt.Sprintf("part %d is missing or its ETag is wrong", p.PartNumber))
			return
		}
		data = append(data, part...)
	}
	if int64(len(data)) != f.size {
		writeErr(w, 400, "UPLOAD_INCOMPLETE", "size mismatch")
		return
	}
	f.data, f.parts, f.status = data, nil, "UPLOADED"
	writeJSON(w, 200, info(f))
}

func (s *Server) list(w http.ResponseWriter, _ *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := []map[string]any{}
	for _, id := range s.sortedIDs() {
		f := s.files[id]
		if f.status == "UPLOADED" && s.CompressAfterPolls >= 0 {
			f.polls++
			if f.polls >= s.CompressAfterPolls {
				f.status, f.compressedSize = "COMPRESSED", f.size/3
			}
		}
		out = append(out, info(f))
	}
	writeJSON(w, 200, map[string]any{"files": out})
}

func (s *Server) sortedIDs() []string {
	ids := make([]string, 0, len(s.files))
	for id := range s.files {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	return ids
}

func (s *Server) download(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f := s.files[r.PathValue("id")]
	if f == nil {
		writeErr(w, 404, "NOT_FOUND", "file not found")
		return
	}
	link := func(status string) {
		writeJSON(w, 200, map[string]any{"fileId": f.id, "status": status, "url": s.URL + "/s3/obj/" + f.id, "urlExpiresAt": "2026-12-12T11:00:00Z"})
	}
	switch f.status {
	case "UPLOADED", "STORED_RAW":
		link(f.status)
	case "COMPRESSED":
		if s.NoRestore {
			writeErr(w, 503, "UNAVAILABLE", "the restore workflow is not deployed yet")
			return
		}
		if f.restores < s.RestoreAfterPolls {
			f.restores++
			writeJSON(w, 202, map[string]any{"fileId": f.id, "status": "RESTORING", "retryAfterSeconds": 1})
			return
		}
		link("RESTORED")
	default:
		writeErr(w, 409, "INVALID_STATE", "file is "+f.status)
	}
}

func (s *Server) object(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	f := s.files[r.PathValue("id")]
	if f == nil {
		s.mu.Unlock()
		http.NotFound(w, r)
		return
	}
	data := append([]byte(nil), f.data...)
	if s.CorruptDownload && len(data) > 0 {
		data[len(data)/2] ^= 0xFF
	}
	hasRange := r.Header.Get("Range") != ""
	if hasRange {
		s.rangeReqs++
	}
	drop := s.DropDownloadAfter > 0 && !s.dropped && !hasRange && int64(len(data)) > s.DropDownloadAfter
	if drop {
		s.dropped = true
	}
	s.mu.Unlock()

	if drop { // send the headers for the whole file, but cut the connection early
		w.Header().Set("Content-Length", strconv.Itoa(len(data)))
		w.WriteHeader(200)
		w.Write(data[:s.DropDownloadAfter])
		w.(http.Flusher).Flush()
		if conn, _, err := w.(http.Hijacker).Hijack(); err == nil {
			conn.Close()
		}
		return
	}
	if s.IgnoreRange {
		r.Header.Del("Range")
	}
	http.ServeContent(w, r, "", time.Time{}, bytes.NewReader(data))
}

func (s *Server) deleteFile(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	defer s.mu.Unlock()
	id := r.PathValue("id")
	if s.files[id] == nil {
		writeErr(w, 404, "NOT_FOUND", "file not found")
		return
	}
	delete(s.files, id)
	w.WriteHeader(204)
}
