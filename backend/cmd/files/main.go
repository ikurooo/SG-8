// Command files is the Lambda function behind GET /files and DELETE /files/{fileId}.
// Build: GOOS=linux GOARCH=arm64 go build -tags lambda.norpc -o bootstrap ./cmd/files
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

	switch {
	case req.HTTPMethod == http.MethodGet && req.Resource == "/files":
		out, err := h.svc.List(ctx)
		if err != nil {
			return h.Fail(err), nil
		}
		return h.JSON(http.StatusOK, out), nil

	case req.HTTPMethod == http.MethodDelete && req.Resource == "/files/{fileId}":
		id := req.PathParameters["fileId"]
		if err := h.svc.Delete(ctx, id); err != nil {
			return h.Fail(err), nil
		}
		httpx.Log.Info("file deleted", "fileId", id)
		return h.NoContent(), nil
	}
	return h.RouteNotFound(), nil
}
