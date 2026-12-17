// Package wire builds the services from the environment, so each Lambda's main
// stays a few lines long.
//
// Environment variables (set in Terraform):
//
//	TABLE_NAME                DynamoDB table, e.g. "files"
//	BUCKET_ORIGINALS          S3 bucket for uploads
//	BUCKET_COMPRESSED         S3 bucket for chunks and manifests
//	BUCKET_RESTORED           S3 bucket for restored copies
//	RESTORE_STATE_MACHINE_ARN (optional) restore workflow; empty until it is deployed
//	AWS_ENDPOINT_URL          (LocalStack) injected by LocalStack
//	S3_PUBLIC_ENDPOINT        (LocalStack) S3 address as seen by the browser
//	ALLOWED_ORIGIN            CORS origin of the web app
package wire

import (
	"context"
	"os"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/sfn"

	"filestore/internal/files"
	"filestore/internal/filesapi"
	"filestore/internal/httpx"
)

// FilesService builds the service behind GET /files, the download endpoint and DELETE /files/{id}.
func FilesService(ctx context.Context) *filesapi.Service {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		httpx.Log.Error("load aws config", "error", err)
		os.Exit(1)
	}
	endpoint, publicEndpoint := httpx.Endpoints()

	ddb := dynamodb.NewFromConfig(cfg, func(o *dynamodb.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
	})
	s3Client := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = true
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
	})
	// A second client only for signing: the signature covers the host, so it
	// must be the host the browser will call, not the one this function uses.
	signClient := s3.NewFromConfig(cfg, func(o *s3.Options) {
		o.UsePathStyle = true
		if publicEndpoint != "" {
			o.BaseEndpoint = aws.String(publicEndpoint)
		}
	})
	sfnClient := sfn.NewFromConfig(cfg, func(o *sfn.Options) {
		if endpoint != "" {
			o.BaseEndpoint = aws.String(endpoint)
		}
	})

	return &filesapi.Service{
		Records: &files.Store{DB: ddb, Table: httpx.MustEnv("TABLE_NAME")},
		S3:      s3Client,
		Presign: s3.NewPresignClient(signClient),
		Workflows: &filesapi.StepFunctions{
			Client:     sfnClient,
			RestoreARN: os.Getenv("RESTORE_STATE_MACHINE_ARN"),
		},
		Buckets: filesapi.Buckets{
			Originals:  httpx.MustEnv("BUCKET_ORIGINALS"),
			Compressed: httpx.MustEnv("BUCKET_COMPRESSED"),
			Restored:   httpx.MustEnv("BUCKET_RESTORED"),
		},
	}
}
