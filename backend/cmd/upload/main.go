// Command upload is the Lambda function behind the /uploads routes.
// Build: GOOS=linux GOARCH=arm64 go build -tags lambda.norpc -o bootstrap ./cmd/upload
package main

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"log/slog"
	"net/http"
	"os"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/service/dynamodb"
	"github.com/aws/aws-sdk-go-v2/service/s3"

	"filestore/internal/files"
	"filestore/internal/upload"
)

// Environment variables (set in Terraform):
//
//	TABLE_NAME          DynamoDB table, e.g. "files"
//	BUCKET_ORIGINALS    S3 bucket for uploads, e.g. "originals"
//	AWS_ENDPOINT_URL    (LocalStack only) endpoint the function uses to reach AWS
//	S3_PUBLIC_ENDPOINT  (LocalStack only) endpoint the BROWSER uses to reach S3.
//	                    Pre-signed URLs are signed for this host.
//	ALLOWED_ORIGIN      CORS origin of the web app, default http://localhost:5173

var log = slog.New(slog.NewJSONHandler(os.Stdout, nil))

type api struct {
	svc    *upload.Service
	origin string
}

func main() {
	ctx := context.Background()
	cfg, err := config.LoadDefaultConfig(ctx)
	if err != nil {
		log.Error("load aws config", "error", err)
		os.Exit(1)
	}

	endpoint := os.Getenv("AWS_ENDPOINT_URL")
	publicEndpoint := os.Getenv("S3_PUBLIC_ENDPOINT")
	if publicEndpoint == "" {
		publicEndpoint = endpoint
	}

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

	a := &api{
		origin: getenv("ALLOWED_ORIGIN", "http://localhost:5173"),
		svc: &upload.Service{
			Records: &files.Store{DB: ddb, Table: mustEnv("TABLE_NAME")},
			S3:      s3Client,
			Presign: s3.NewPresignClient(signClient),
			Bucket:  mustEnv("BUCKET_ORIGINALS"),
		},
	}
	lambda.Start(a.handle)
}

func (a *api) handle(ctx context.Context, req events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	log.Info("request", "method", req.HTTPMethod, "resource", req.Resource, "requestId", req.RequestContext.RequestID)

	switch {
	case req.HTTPMethod == http.MethodPost && req.Resource == "/uploads":
		return a.createUpload(ctx, req), nil
	default:
		return a.errorResponse(http.StatusNotFound, "NOT_FOUND", "route not found"), nil
	}
}

func (a *api) createUpload(ctx context.Context, req events.APIGatewayProxyRequest) events.APIGatewayProxyResponse {
	body := []byte(req.Body)
	if req.IsBase64Encoded {
		decoded, err := base64.StdEncoding.DecodeString(req.Body)
		if err != nil {
			return a.errorResponse(http.StatusBadRequest, upload.CodeInvalidRequest, "body is not valid base64")
		}
		body = decoded
	}

	var in upload.CreateRequest
	if err := json.Unmarshal(body, &in); err != nil {
		return a.errorResponse(http.StatusBadRequest, upload.CodeInvalidRequest, "body must be valid JSON")
	}

	out, err := a.svc.Create(ctx, in)
	if err != nil {
		return a.fail(err)
	}
	log.Info("upload created", "fileId", out.FileID, "partCount", out.PartCount)
	return a.jsonResponse(http.StatusCreated, out)
}

// fail turns an error into a response: client errors keep their message,
// everything else is logged and answered with a generic 500.
func (a *api) fail(err error) events.APIGatewayProxyResponse {
	if apiErr, ok := err.(*upload.Error); ok {
		return a.errorResponse(apiErr.Status, apiErr.Code, apiErr.Message)
	}
	log.Error("internal error", "error", err)
	return a.errorResponse(http.StatusInternalServerError, "INTERNAL", "internal error")
}

func (a *api) errorResponse(status int, code, message string) events.APIGatewayProxyResponse {
	return a.jsonResponse(status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

func (a *api) jsonResponse(status int, v any) events.APIGatewayProxyResponse {
	b, err := json.Marshal(v)
	if err != nil {
		b, status = []byte(`{"error":{"code":"INTERNAL","message":"internal error"}}`), http.StatusInternalServerError
	}
	return events.APIGatewayProxyResponse{
		StatusCode: status,
		Body:       string(b),
		Headers: map[string]string{
			"Content-Type":                 "application/json",
			"Access-Control-Allow-Origin":  a.origin,
			"Access-Control-Allow-Headers": "Content-Type",
		},
	}
}

func getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

func mustEnv(k string) string {
	v := os.Getenv(k)
	if v == "" {
		log.Error("missing environment variable", "name", k)
		os.Exit(1)
	}
	return v
}
