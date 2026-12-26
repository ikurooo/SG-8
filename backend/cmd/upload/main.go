// Command upload is the Lambda function behind the /uploads routes.
// Build: GOOS=linux GOARCH=arm64 go build -tags lambda.norpc -o bootstrap ./cmd/upload
package main

import (
	"context"
	"net/http"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"filestore/internal/files"
	"filestore/internal/httpx"
	"filestore/internal/upload"
)

// Environment variables (set in Terraform): TABLE_NAME, BUCKET_ORIGINALS,
// ALLOWED_ORIGIN, and on LocalStack AWS_ENDPOINT_URL (injected) and
// S3_PUBLIC_ENDPOINT (the S3 address as seen by the browser).

type handler struct {
	*httpx.API
	svc *upload.Service
}

func main() {
	ctx := context.Background()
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

	h := &handler{
		API: httpx.New(),
		svc: &upload.Service{
			Records: &files.Store{DB: ddb, Table: httpx.MustEnv("TABLE_NAME")},
			S3:      s3Client,
			Presign: s3.NewPresignClient(signClient),
			Bucket:  httpx.MustEnv("BUCKET_ORIGINALS"),
		},
	}
	lambda.Start(h.handle)
}

func (h *handler) handle(ctx context.Context, req events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	httpx.Log.Info("request", "method", req.HTTPMethod, "resource", req.Resource, "requestId", req.RequestContext.RequestID)

	if req.HTTPMethod != http.MethodPost {
		return h.RouteNotFound(), nil
	}
	id := req.PathParameters["fileId"]

	switch req.Resource {
	case "/uploads":
		var in upload.CreateRequest
		if resp, bad := h.ParseBody(req, &in, true); bad {
			return resp, nil
		}
		out, err := h.svc.Create(ctx, in)
		if err != nil {
			return h.Fail(err), nil
		}
		httpx.Log.Info("upload created", "fileId", out.FileID, "partCount", out.PartCount)
		return h.JSON(http.StatusCreated, out), nil

	case "/uploads/{fileId}/urls":
		var in upload.UploadURLsRequest
		if resp, bad := h.ParseBody(req, &in, false); bad { // the body is optional
			return resp, nil
		}
		out, err := h.svc.URLs(ctx, id, in)
		if err != nil {
			return h.Fail(err), nil
		}
		httpx.Log.Info("upload urls", "fileId", id, "completed", len(out.CompletedParts), "signed", len(out.Parts))
		return h.JSON(http.StatusOK, out), nil

	case "/uploads/{fileId}/complete":
		var in upload.CompleteRequest
		if resp, bad := h.ParseBody(req, &in, true); bad {
			return resp, nil
		}
		out, err := h.svc.Complete(ctx, id, in)
		if err != nil {
			return h.Fail(err), nil
		}
		httpx.Log.Info("upload complete", "fileId", id, "status", out.Status)
		return h.JSON(http.StatusOK, out), nil
	}
	return h.RouteNotFound(), nil
}
