package files

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestInfoHidesInternalFields(t *testing.T) {
	r := Record{
		FileID: "f1", FileName: "a.txt", Size: 5, Status: Compressed,
		UploadID: "secret-upload", ExecutionArn: "arn:secret", ManifestKey: "f1/manifest.json",
		CompressedSize: 3, CreatedAt: "c", UpdatedAt: "u",
	}
	raw, err := json.Marshal(r.Info())
	if err != nil {
		t.Fatal(err)
	}
	s := string(raw)
	for _, hidden := range []string{"secret-upload", "arn:secret", "manifest", "uploadId", "executionArn"} {
		if strings.Contains(s, hidden) {
			t.Errorf("public view leaks %q: %s", hidden, s)
		}
	}
	for _, shown := range []string{`"fileId":"f1"`, `"status":"COMPRESSED"`, `"compressedSize":3`} {
		if !strings.Contains(s, shown) {
			t.Errorf("public view misses %s: %s", shown, s)
		}
	}
}

func TestInfoOmitsEmptyOptionalFields(t *testing.T) {
	raw, _ := json.Marshal(Record{FileID: "f1", Status: Uploaded}.Info())
	for _, key := range []string{"compressedSize", "restoreExpiresAt", "failureReason"} {
		if strings.Contains(string(raw), key) {
			t.Errorf("%s should be omitted when empty: %s", key, raw)
		}
	}
}
