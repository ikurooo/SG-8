package upload

import (
	"context"
	"errors"
	"fmt"
	"sort"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"filestore/internal/files"
)

// CompletePart is one uploaded part, as reported by the client.
type CompletePart struct {
	PartNumber int    `json:"partNumber"`
	ETag       string `json:"etag"`
}

// CompleteRequest is the body of POST /uploads/{fileId}/complete.
type CompleteRequest struct {
	UploadID string         `json:"uploadId"`
	Parts    []CompletePart `json:"parts"`
}

// Complete assembles the uploaded parts into the final object, verifies its
// size and moves the file UPLOADING -> UPLOADED.
//
// It is idempotent: if the file is already UPLOADED (or any later status), the
// current record is returned. It also recovers when an earlier call assembled
// the object in S3 but failed before updating the record.
//
// NOTE (decision D8): assembling the object fires the S3 "Object Created"
// event, which starts the compression workflow BEFORE the record becomes
// UPLOADED. The workflow's Claim step must retry while the status is UPLOADING.
func (s *Service) Complete(ctx context.Context, fileID string, req CompleteRequest) (*files.FileInfo, error) {
	rec, err := s.load(ctx, fileID)
	if err != nil {
		return nil, err
	}

	switch rec.Status {
	case files.Uploading:
		// continue below
	case files.Deleting:
		return nil, conflict("file is being deleted")
	default:
		info := rec.Info() // already completed: repeat the answer
		return &info, nil
	}

	if req.UploadID != rec.UploadID {
		return nil, badRequest(CodeInvalidRequest, "uploadId does not belong to this file")
	}
	parts, err := validateParts(req.Parts, rec.PartCount)
	if err != nil {
		return nil, err
	}

	if err := s.assemble(ctx, rec, parts); err != nil {
		return nil, err
	}

	updated, err := s.Records.Transition(ctx, fileID, files.Uploaded, files.Remove("uploadId"))
	if err != nil {
		var te *files.TransitionError
		switch {
		case errors.As(err, &te):
			if te.Current == files.Deleting {
				return nil, conflict("file is being deleted")
			}
			// A parallel identical call won the race; report the current state.
			cur, lerr := s.load(ctx, fileID)
			if lerr != nil {
				return nil, lerr
			}
			info := cur.Info()
			return &info, nil
		case errors.Is(err, files.ErrNotFound):
			return nil, notFound()
		default:
			return nil, fmt.Errorf("mark uploaded: %w", err)
		}
	}
	info := updated.Info()
	return &info, nil
}

// validateParts checks the client's part list and returns it sorted.
func validateParts(in []CompletePart, want int) ([]CompletePart, error) {
	seen := make(map[int]bool, len(in))
	for _, p := range in {
		if p.PartNumber < 1 || p.PartNumber > want {
			return nil, badRequest(CodeInvalidRequest, "part number %d is outside 1..%d", p.PartNumber, want)
		}
		if p.ETag == "" {
			return nil, badRequest(CodeInvalidRequest, "part %d has no etag", p.PartNumber)
		}
		if seen[p.PartNumber] {
			return nil, badRequest(CodeInvalidRequest, "part %d is listed twice", p.PartNumber)
		}
		seen[p.PartNumber] = true
	}
	if len(in) != want {
		return nil, badRequest(CodeUploadIncomplete, "expected %d parts but got %d; call /urls to see which parts are missing", want, len(in))
	}
	out := make([]CompletePart, len(in))
	copy(out, in)
	sort.Slice(out, func(i, j int) bool { return out[i].PartNumber < out[j].PartNumber })
	return out, nil
}

// assemble runs CompleteMultipartUpload and checks the resulting object size.
func (s *Service) assemble(ctx context.Context, rec files.Record, parts []CompletePart) error {
	completed := make([]types.CompletedPart, len(parts))
	for i, p := range parts {
		completed[i] = types.CompletedPart{PartNumber: aws.Int32(int32(p.PartNumber)), ETag: aws.String(p.ETag)}
	}

	_, err := s.S3.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:          &s.Bucket,
		Key:             &rec.FileID,
		UploadId:        &rec.UploadID,
		MultipartUpload: &types.CompletedMultipartUpload{Parts: completed},
	})

	recovering := false
	switch {
	case err == nil:
	case hasCode(err, "InvalidPart", "InvalidPartOrder", "EntityTooSmall"):
		return badRequest(CodeUploadIncomplete, "S3 rejected the parts (wrong ETag, or a part is missing or too small); call /urls and upload the missing parts again")
	case hasCode(err, "NoSuchUpload"):
		// An earlier call may already have assembled the object but failed
		// before updating the record. The size check below decides.
		recovering = true
	default:
		return fmt.Errorf("complete multipart upload: %w", err)
	}
	return s.verifySize(ctx, rec, recovering)
}

// verifySize makes sure the stored object has the announced size. A wrong size
// means the client sent different data than it announced; the object is deleted.
func (s *Service) verifySize(ctx context.Context, rec files.Record, recovering bool) error {
	head, err := s.S3.HeadObject(ctx, &s3.HeadObjectInput{Bucket: &s.Bucket, Key: &rec.FileID})
	if err != nil {
		if recovering && hasCode(err, "NotFound", "NoSuchKey") {
			return conflict("the upload no longer exists; delete this file and upload it again")
		}
		return fmt.Errorf("head object: %w", err)
	}
	if got := aws.ToInt64(head.ContentLength); got != rec.Size {
		_, _ = s.S3.DeleteObject(context.WithoutCancel(ctx), &s3.DeleteObjectInput{Bucket: &s.Bucket, Key: &rec.FileID})
		return badRequest(CodeUploadIncomplete,
			"uploaded size %d does not match the announced size %d; delete this file and upload it again", got, rec.Size)
	}
	return nil
}
