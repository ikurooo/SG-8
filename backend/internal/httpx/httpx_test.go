package httpx

import (
	"encoding/base64"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/aws/aws-lambda-go/events"

	"filestore/internal/apierr"
)

func TestFailMapsClientErrorsAndHidesServerErrors(t *testing.T) {
	a := &API{Origin: "http://app"}

	r := a.Fail(apierr.Conflict("nope %d", 1))
	if r.StatusCode != http.StatusConflict || !strings.Contains(r.Body, `"INVALID_STATE"`) || !strings.Contains(r.Body, "nope 1") {
		t.Errorf("client error: %d %s", r.StatusCode, r.Body)
	}

	r = a.Fail(errors.New("secret database detail"))
	if r.StatusCode != http.StatusInternalServerError || strings.Contains(r.Body, "secret") || !strings.Contains(r.Body, `"INTERNAL"`) {
		t.Errorf("server error must be generic: %d %s", r.StatusCode, r.Body)
	}
}

func TestResponsesCarryCORSHeaders(t *testing.T) {
	a := &API{Origin: "http://app"}
	for name, r := range map[string]events.APIGatewayProxyResponse{
		"json": a.JSON(200, map[string]string{"a": "b"}), "empty": a.NoContent(), "error": a.RouteNotFound(),
	} {
		if r.Headers["Access-Control-Allow-Origin"] != "http://app" {
			t.Errorf("%s: missing CORS header", name)
		}
	}
	if a.NoContent().StatusCode != 204 || a.NoContent().Body != "" {
		t.Error("NoContent must be an empty 204")
	}
}

func TestParseBody(t *testing.T) {
	a := &API{}
	var v struct{ N int }

	if _, bad := a.ParseBody(events.APIGatewayProxyRequest{Body: `{"N":3}`}, &v, true); bad || v.N != 3 {
		t.Errorf("valid body: bad=%v v=%+v", bad, v)
	}
	enc := base64.StdEncoding.EncodeToString([]byte(`{"N":4}`))
	if _, bad := a.ParseBody(events.APIGatewayProxyRequest{Body: enc, IsBase64Encoded: true}, &v, true); bad || v.N != 4 {
		t.Errorf("base64 body: bad=%v v=%+v", bad, v)
	}
	if r, bad := a.ParseBody(events.APIGatewayProxyRequest{Body: "nope"}, &v, true); !bad || r.StatusCode != 400 {
		t.Error("invalid JSON must be rejected")
	}
	if _, bad := a.ParseBody(events.APIGatewayProxyRequest{}, &v, true); !bad {
		t.Error("an empty body must be rejected when required")
	}
	if _, bad := a.ParseBody(events.APIGatewayProxyRequest{}, &v, false); bad {
		t.Error("an empty body must be accepted when optional")
	}
	if _, bad := a.ParseBody(events.APIGatewayProxyRequest{Body: "!!!", IsBase64Encoded: true}, &v, true); !bad {
		t.Error("broken base64 must be rejected")
	}
}
