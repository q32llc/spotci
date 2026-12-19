// Package runtime adapts the AWS event runtime to SpotCI's HTTP and controller
// contracts. Authentication claims enter only through trusted gateway events.
package runtime

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"github.com/aws/aws-lambda-go/events"
	awsidentity "github.com/q32llc/spotci/internal/providers/aws/identity"
)

type Gateway struct {
	APIID   string
	Origin  string
	Handler http.Handler
}

func (g Gateway) Handle(ctx context.Context, event events.APIGatewayV2HTTPRequest) (events.APIGatewayV2HTTPResponse, error) {
	if event.Version != "2.0" || g.APIID == "" || event.RequestContext.APIID != g.APIID || g.Handler == nil {
		return events.APIGatewayV2HTTPResponse{}, errors.New("unexpected API Gateway invocation")
	}
	path := event.RawPath
	if !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return events.APIGatewayV2HTTPResponse{}, errors.New("invalid gateway path")
	}
	target, err := url.Parse(g.Origin + path)
	if err != nil || target.Scheme != "https" || target.Host == "" {
		return events.APIGatewayV2HTTPResponse{}, errors.New("invalid gateway URL")
	}
	target.RawQuery = event.RawQueryString
	body := []byte(event.Body)
	if event.IsBase64Encoded {
		body, err = base64.StdEncoding.DecodeString(event.Body)
		if err != nil {
			return events.APIGatewayV2HTTPResponse{}, err
		}
	}
	if auth := event.RequestContext.Authorizer; auth != nil && auth.IAM != nil {
		ctx = awsidentity.WithIAMCaller(ctx, auth.IAM.AccountID, auth.IAM.UserARN)
	}
	request, err := http.NewRequestWithContext(ctx, event.RequestContext.HTTP.Method, target.String(), bytes.NewReader(body))
	if err != nil {
		return events.APIGatewayV2HTTPResponse{}, err
	}
	for k, v := range event.Headers {
		request.Header.Set(k, v)
	}
	for _, cookie := range event.Cookies {
		request.Header.Add("Cookie", cookie)
	}
	request.RemoteAddr = event.RequestContext.HTTP.SourceIP
	response := &responseBuffer{header: make(http.Header)}
	g.Handler.ServeHTTP(response, request)
	return response.gatewayResponse(), nil
}

type responseBuffer struct {
	header http.Header
	body   bytes.Buffer
	status int
}

func (w *responseBuffer) Header() http.Header { return w.header }

func (w *responseBuffer) WriteHeader(status int) {
	if w.status == 0 {
		w.status = status
	}
}

func (w *responseBuffer) Write(data []byte) (int, error) {
	if w.status == 0 {
		w.WriteHeader(http.StatusOK)
	}
	return w.body.Write(data)
}

func (w *responseBuffer) gatewayResponse() events.APIGatewayV2HTTPResponse {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	headers := make(map[string]string)
	for k, values := range w.header {
		if strings.EqualFold(k, "Set-Cookie") {
			continue
		}
		headers[k] = strings.Join(values, ", ")
	}
	body := w.body.Bytes()
	result := events.APIGatewayV2HTTPResponse{StatusCode: w.status, Headers: headers, Cookies: w.header.Values("Set-Cookie"), Body: string(body)}
	if !utf8.Valid(body) {
		result.Body = base64.StdEncoding.EncodeToString(body)
		result.IsBase64Encoded = true
	}
	return result
}
