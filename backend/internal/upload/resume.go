package upload

import (
	"context"
	"fmt"
	"sort"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"filestore/internal/files"
)

// UploadURLsRequest is the optional body of POST /uploads/{fileId}/urls.
type UploadURLsRequest struct {
	// PartNumbers restricts signing to these parts. When empty, every part
	// that S3 does not have yet is signed.
	PartNumbers []int `json:"partNumbers"`
}

// CompletedPart is a part that S3 already holds.
type CompletedPart struct {
	PartNumber int    `json:"partNumber"`
	ETag       string `json:"etag"`
	Size       int64  `json:"size"`
}

// UploadURLsResponse is the body of the 200 response of POST /uploads/{fileId}/urls.
type UploadURLsResponse struct {
	FileID         string          `json:"fileId"`
	UploadID       string          `json:"uploadId"`
	PartSize       int64           `json:"partSize"`
	PartCount      int             `json:"partCount"`
	CompletedParts []CompletedPart `json:"completedParts"`
	URLExpiresAt   string          `json:"urlExpiresAt"`
	Parts          []PartURL       `json:"parts"`
}

// URLs reports which parts S3 already has and returns fresh pre-signed URLs
// for the others. It serves both resuming an interrupted upload and replacing
// expired URLs. Only valid while the file is UPLOADING.
func (s *Service) URLs(ctx context.Context, fileID string, req UploadURLsRequest) (*UploadURLsResponse, error) {
	rec, err := s.load(ctx, fileID)
	if err != nil {
		return nil, err
	}
	if rec.Status != files.Uploading {
		return nil, conflict("file is %s; upload URLs are only available while it is %s", rec.Status, files.Uploading)
	}

	completed, err := s.listParts(ctx, rec)
	if err != nil {
		return nil, err
	}

	numbers, err := selectParts(req.PartNumbers, rec.PartCount, completed)
	if err != nil {
		return nil, err
	}
	parts, err := s.signParts(ctx, rec.FileID, rec.UploadID, numbers)
	if err != nil {
		return nil, err
	}

	return &UploadURLsResponse{
		FileID:         rec.FileID,
		UploadID:       rec.UploadID,
		PartSize:       rec.PartSize,
		PartCount:      rec.PartCount,
		CompletedParts: completed,
		URLExpiresAt:   s.urlExpiry(),
		Parts:          parts,
	}, nil
}

// listParts returns every part S3 holds for the record's upload, sorted by part number.
func (s *Service) listParts(ctx context.Context, rec files.Record) ([]CompletedPart, error) {
	out := []CompletedPart{}
	var marker *string
	for {
		res, err := s.S3.ListParts(ctx, &s3.ListPartsInput{
			Bucket:           &s.Bucket,
			Key:              &rec.FileID,
			UploadId:         &rec.UploadID,
			PartNumberMarker: marker,
		})
		if err != nil {
			if hasCode(err, "NoSuchUpload") {
				return nil, conflict("the multipart upload no longer exists. If it was already assembled, call /complete again; otherwise delete this file and upload it again")
			}
			return nil, fmt.Errorf("list parts: %w", err)
		}
		for _, p := range res.Parts {
			out = append(out, CompletedPart{
				PartNumber: int(aws.ToInt32(p.PartNumber)),
				ETag:       aws.ToString(p.ETag),
				Size:       aws.ToInt64(p.Size),
			})
		}
		if !aws.ToBool(res.IsTruncated) {
			break
		}
		marker = res.NextPartNumberMarker
	}
	sort.Slice(out, func(i, j int) bool { return out[i].PartNumber < out[j].PartNumber })
	return out, nil
}

// selectParts decides which part numbers to sign. Explicit numbers win (and may
// include parts S3 already has, to re-upload them). Otherwise: all missing parts.
func selectParts(requested []int, partCount int, completed []CompletedPart) ([]int, error) {
	if len(requested) > 0 {
		seen := map[int]bool{}
		for _, n := range requested {
			if n < 1 || n > partCount {
				return nil, badRequest(CodeInvalidRequest, "part number %d is outside 1..%d", n, partCount)
			}
			seen[n] = true
		}
		out := make([]int, 0, len(seen))
		for n := range seen {
			out = append(out, n)
		}
		sort.Ints(out)
		return out, nil
	}

	have := make(map[int]bool, len(completed))
	for _, p := range completed {
		have[p.PartNumber] = true
	}
	out := []int{}
	for n := 1; n <= partCount; n++ {
		if !have[n] {
			out = append(out, n)
		}
	}
	return out, nil
}
