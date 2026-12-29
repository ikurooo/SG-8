package wire

import (
	"context"
	"os"
	"strconv"

	"github.com/aws/aws-lambda-go/lambdacontext"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"filestore/internal/compression"
	"filestore/internal/files"
	"filestore/internal/httpx"
)

func CompressionService(ctx context.Context) *compression.Service {
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		httpx.Log.Error("load aws config", "error", err)
		os.Exit(1)
	}
	endpoint, _ := httpx.Endpoints()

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

	engine := httpx.MustEnv("COMPRESSION_ENGINE")
	level, err := strconv.Atoi(httpx.MustEnv("COMPRESSION_LEVEL"))
	if err == nil {
		err = compression.ValidateEngine(engine, level)
	}
	if err != nil {
		httpx.Log.Error("invalid compression configuration", "error", err)
		os.Exit(1)
	}

	return &compression.Service{
		S3:         s3Client,
		Records:    &files.Store{DB: ddb, Table: httpx.MustEnv("TABLE_NAME")},
		Originals:  httpx.MustEnv("BUCKET_ORIGINALS"),
		Compressed: httpx.MustEnv("BUCKET_COMPRESSED"),
		Restored:   httpx.MustEnv("BUCKET_RESTORED"),
		Engine:     engine,
		Level:      level,
		MemoryMB:   lambdacontext.MemoryLimitInMB,
		Log:        httpx.Log,
	}
}
