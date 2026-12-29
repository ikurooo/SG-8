// Command download is the Lambda function behind GET /files/{fileId}/download.
// Build: GOOS=linux GOARCH=arm64 go build -tags lambda.norpc -o bootstrap ./cmd/download
package main

import (
	"context"
	"net/http"

	"github.com/aws/aws-lambda-go/events"
	"github.com/aws/aws-lambda-go/lambda"

	"filestore/internal/filesapi"
	"filestore/internal/httpx"
	"filestore/internal/wire"
)

type handler struct {
	*httpx.API
	svc *filesapi.Service
}

func main() {
	h := &handler{API: httpx.New(), svc: wire.FilesService(context.Background())}
	lambda.Start(h.handle)
}

func (h *handler) handle(ctx context.Context, req events.APIGatewayProxyRequest) (events.APIGatewayProxyResponse, error) {
	httpx.Log.Info("request", "method", req.HTTPMethod, "resource", req.Resource, "requestId", req.RequestContext.RequestID)

	if req.HTTPMethod != http.MethodGet || req.Resource != "/files/{fileId}/download" {
		return h.RouteNotFound(), nil
	}
	id := req.PathParameters["fileId"]
	out, err := h.svc.Download(ctx, id)
	if err != nil {
		return h.Fail(err), nil
	}
	httpx.Log.Info("download", "fileId", id, "status", out.Status, "ready", out.Ready())

	// 200 with a URL, or 202 while the file is being prepared.
	if out.Ready() {
		return h.JSON(http.StatusOK, out), nil
	}
	return h.JSON(http.StatusAccepted, out), nil
}
