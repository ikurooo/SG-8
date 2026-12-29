// Package httpx holds what all Lambda handlers share: JSON responses with CORS
// headers, error mapping, body parsing, environment helpers and logging.
package httpx

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"os"

	"github.com/aws/aws-lambda-go/events"

	"filestore/internal/apierr"
)

// Log writes JSON lines to stdout, which CloudWatch collects.
var Log = slog.New(slog.NewJSONHandler(os.Stdout, nil))

// API builds API Gateway proxy responses.
type API struct {
	Origin string // CORS origin of the web app
}

// New reads ALLOWED_ORIGIN (default http://localhost:5173).
func New() *API { return &API{Origin: Getenv("ALLOWED_ORIGIN", "http://localhost:5173")} }

func (a *API) headers() map[string]string {
	return map[string]string{
		"Content-Type":                 "application/json",
		"Access-Control-Allow-Origin":  a.Origin,
		"Access-Control-Allow-Headers": "Content-Type",
	}
}

// JSON answers with the given status and a JSON body.
func (a *API) JSON(status int, v any) events.APIGatewayProxyResponse {
	b, err := json.Marshal(v)
	if err != nil {
		return a.Error(http.StatusInternalServerError, apierr.CodeInternal, "internal error")
	}
	return events.APIGatewayProxyResponse{StatusCode: status, Body: string(b), Headers: a.headers()}
}

// NoContent answers 204.
func (a *API) NoContent() events.APIGatewayProxyResponse {
	return events.APIGatewayProxyResponse{StatusCode: http.StatusNoContent, Headers: a.headers()}
}

// Error answers with the standard error body.
func (a *API) Error(status int, code, message string) events.APIGatewayProxyResponse {
	return a.JSON(status, map[string]any{"error": map[string]string{"code": code, "message": message}})
}

// Fail turns an error into a response: client errors keep their message,
// everything else is logged and answered with a generic 500.
func (a *API) Fail(err error) events.APIGatewayProxyResponse {
	var ae *apierr.Error
	if errors.As(err, &ae) {
		return a.Error(ae.Status, ae.Code, ae.Message)
	}
	Log.Error("internal error", "error", err)
	return a.Error(http.StatusInternalServerError, apierr.CodeInternal, "internal error")
}

// RouteNotFound answers for an unknown method/resource combination.
func (a *API) RouteNotFound() events.APIGatewayProxyResponse {
	return a.Error(http.StatusNotFound, apierr.CodeNotFound, "route not found")
}

// ParseBody decodes the JSON request body into v. It returns (response, true)
// when the body is invalid. With required=false an empty body is accepted.
func (a *API) ParseBody(req events.APIGatewayProxyRequest, v any, required bool) (events.APIGatewayProxyResponse, bool) {
	body := []byte(req.Body)
	if req.IsBase64Encoded {
		decoded, err := base64.StdEncoding.DecodeString(req.Body)
		if err != nil {
			return a.Error(http.StatusBadRequest, apierr.CodeInvalidRequest, "body is not valid base64"), true
		}
		body = decoded
	}
	if len(body) == 0 && !required {
		return events.APIGatewayProxyResponse{}, false
	}
	if err := json.Unmarshal(body, v); err != nil {
		return a.Error(http.StatusBadRequest, apierr.CodeInvalidRequest, "body must be valid JSON"), true
	}
	return events.APIGatewayProxyResponse{}, false
}

// Endpoints returns the endpoint the function uses to reach AWS and the one the
// browser uses to reach S3. Both are empty on real AWS. On LocalStack the first
// is injected by LocalStack itself; the second comes from S3_PUBLIC_ENDPOINT
// and defaults to the first.
func Endpoints() (internal, public string) {
	internal = os.Getenv("AWS_ENDPOINT_URL")
	public = os.Getenv("S3_PUBLIC_ENDPOINT")
	if public == "" {
		public = internal
	}
	return internal, public
}

// Getenv returns the variable or a default.
func Getenv(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// MustEnv returns the variable or stops the function with a log line.
func MustEnv(k string) string {
	v := os.Getenv(k)
	if v == "" {
		Log.Error("missing environment variable", "name", k)
		os.Exit(1)
	}
	return v
}
