package filesapi

import (
	"context"
	"errors"
	"fmt"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"

	"filestore/internal/apierr"
	"filestore/internal/files"
)

// Delete removes a file and everything that belongs to it, in this order:
//
//  1. status -> DELETING (decision D2), which blocks downloads and new jobs
//  2. stop a running workflow
//  3. abort an open upload
//  4. delete the objects in all three buckets
//  5. delete the record
//
// Every step is safe to repeat. If one fails, the record stays in DELETING and
// the same call can simply be made again.
func (s *Service) Delete(ctx context.Context, fileID string) error {
	rec, err := s.load(ctx, fileID)
	if err != nil {
		return err
	}

	if rec.Status != files.Deleting {
		if _, err := s.Records.Transition(ctx, fileID, files.Deleting); err != nil {
			if errors.Is(err, files.ErrNotFound) {
				return apierr.NotFound()
			}
			return fmt.Errorf("mark deleting: %w", err)
		}
	}

	if rec.ExecutionArn != "" && s.Workflows != nil {
		if err := s.Workflows.Stop(ctx, rec.ExecutionArn); err != nil {
			return fmt.Errorf("stop execution: %w", err)
		}
	}

	if rec.UploadID != "" {
		_, err := s.S3.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
			Bucket: &s.Buckets.Originals, Key: &rec.FileID, UploadId: &rec.UploadID,
		})
		if err != nil && !apierr.HasCode(err, "NoSuchUpload") {
			return fmt.Errorf("abort upload: %w", err)
		}
	}

	if _, err := s.S3.DeleteObject(ctx, &s3.DeleteObjectInput{Bucket: &s.Buckets.Originals, Key: &rec.FileID}); err != nil {
		return fmt.Errorf("delete original: %w", err)
	}
	prefix := rec.FileID + "/"
	if err := s.deletePrefix(ctx, s.Buckets.Compressed, prefix); err != nil {
		return err
	}
	if err := s.abortUploadsUnder(ctx, s.Buckets.Restored, prefix); err != nil {
		return err
	}
	if err := s.deletePrefix(ctx, s.Buckets.Restored, prefix); err != nil {
		return err
	}

	if err := s.Records.Delete(ctx, fileID); err != nil {
		return fmt.Errorf("delete record: %w", err)
	}
	return nil
}

// deletePrefix removes every object under a prefix. It always lists from the
// start, because what was deleted no longer shows up; this does not depend on
// how a continuation token behaves while keys disappear. A guard stops the
// loop if a page does not shrink after it was deleted.
func (s *Service) deletePrefix(ctx context.Context, bucket, prefix string) error {
	previousFirst := ""
	for {
		res, err := s.S3.ListObjectsV2(ctx, &s3.ListObjectsV2Input{Bucket: &bucket, Prefix: &prefix})
		if err != nil {
			return fmt.Errorf("list %s/%s: %w", bucket, prefix, err)
		}
		if len(res.Contents) == 0 {
			return nil
		}
		first := aws.ToString(res.Contents[0].Key)
		if first == previousFirst {
			return fmt.Errorf("%s/%s is still there after it was deleted", bucket, first)
		}
		previousFirst = first

		ids := make([]types.ObjectIdentifier, len(res.Contents))
		for i, o := range res.Contents {
			ids[i] = types.ObjectIdentifier{Key: o.Key}
		}
		out, err := s.S3.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: &bucket,
			Delete: &types.Delete{Objects: ids, Quiet: aws.Bool(true)},
		})
		if err != nil {
			return fmt.Errorf("delete objects in %s: %w", bucket, err)
		}
		if len(out.Errors) > 0 {
			return fmt.Errorf("delete %s/%s: %s", bucket, aws.ToString(out.Errors[0].Key), aws.ToString(out.Errors[0].Message))
		}
	}
}

// abortUploadsUnder aborts unfinished multipart uploads (a restore that was running).
func (s *Service) abortUploadsUnder(ctx context.Context, bucket, prefix string) error {
	var keyMarker, idMarker *string
	for {
		res, err := s.S3.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{
			Bucket: &bucket, Prefix: &prefix, KeyMarker: keyMarker, UploadIdMarker: idMarker,
		})
		if err != nil {
			return fmt.Errorf("list uploads in %s: %w", bucket, err)
		}
		for _, u := range res.Uploads {
			_, err := s.S3.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{Bucket: &bucket, Key: u.Key, UploadId: u.UploadId})
			if err != nil && !apierr.HasCode(err, "NoSuchUpload") {
				return fmt.Errorf("abort upload in %s: %w", bucket, err)
			}
		}
		if !aws.ToBool(res.IsTruncated) {
			return nil
		}
		keyMarker, idMarker = res.NextKeyMarker, res.NextUploadIdMarker
	}
}
