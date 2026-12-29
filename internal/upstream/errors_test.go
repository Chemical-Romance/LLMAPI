package upstream

import (
	"fmt"
	"testing"
)

func TestIsCallerError(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"bad params", &HTTPError{StatusCode: 400, Body: "invalid request: temperature must be <= 2"}, true},
		{"unsupported modality", &HTTPError{StatusCode: 400, Body: "this model does not support image inputs"}, true},
		{"unprocessable", &HTTPError{StatusCode: 422, Body: "invalid field"}, true},
		{"payload too large", &HTTPError{StatusCode: 413, Body: "request entity too large"}, true},
		{"quota 429", &HTTPError{StatusCode: 429, Body: "rate limit reached"}, false},
		{"payment required", &HTTPError{StatusCode: 402, Body: "payment required"}, false},
		{"bad key", &HTTPError{StatusCode: 401, Body: "invalid api key"}, false},
		{"insufficient balance reported as 400", &HTTPError{StatusCode: 400, Body: "insufficient balance"}, false},
		{"server error", &HTTPError{StatusCode: 500, Body: "internal error"}, false},
		{"network error", fmt.Errorf("channel foo: dial tcp: connection refused"), false},
		{"local caller error", NewCallerError("bad request body"), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsCallerError(tt.err); got != tt.want {
				t.Fatalf("IsCallerError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}

func TestIsTransientError(t *testing.T) {
	arkLoading := &HTTPError{
		StatusCode: 500,
		Body:       `{"error":{"code":"ModelLoading","message":"The request cannot be processed at this time because the model is currently being loaded, please retry later"}}`,
	}
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"ark model loading", arkLoading, true},
		{"503 model loading", &HTTPError{StatusCode: 503, Body: "model is currently being loaded"}, true},
		{"500 internal error", &HTTPError{StatusCode: 500, Body: "internal error"}, false},
		{"500 opaque body", &HTTPError{StatusCode: 500, Body: `{"error":{"code":"InternalError"}}`}, false},
		{"400 loading marker", &HTTPError{StatusCode: 400, Body: "ModelLoading"}, false},
		{"rate limit", &HTTPError{StatusCode: 429, Body: "rate limit reached"}, false},
		{"network error", fmt.Errorf("connection reset by peer"), false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsTransientError(tt.err); got != tt.want {
				t.Fatalf("IsTransientError(%v) = %v, want %v", tt.err, got, tt.want)
			}
		})
	}
}
