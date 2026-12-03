// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package hooks

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/google-gemini/gemini-api-cli/internal/sdk/sdkinternal/config"
)

type closeTrackingBody struct {
	io.Reader
	closed bool
}

func (b *closeTrackingBody) Close() error {
	b.closed = true
	return nil
}

type failingBody struct {
	closed bool
}

func (b *failingBody) Read([]byte) (int, error) {
	return 0, errors.New("read body")
}

func (b *failingBody) Close() error {
	b.closed = true
	return nil
}

func TestNormalizeSingletonInteractionError(t *testing.T) {
	const arrayBody = `[{"error":{"code":403,"message":"insufficient scope"}}]`
	sentinel := errors.New("original error")

	tests := []struct {
		name        string
		operationID string
		statusCode  int
		contentType string
		body        string
		wantHandled bool
	}{
		{
			name:        "singleton interaction error array",
			operationID: "CreateInteraction",
			statusCode:  http.StatusForbidden,
			contentType: "application/json; charset=utf-8",
			body:        arrayBody,
			wantHandled: true,
		},
		{
			name:        "get interaction operation",
			operationID: "getInteractionById",
			statusCode:  http.StatusInternalServerError,
			contentType: "application/json",
			body:        arrayBody,
			wantHandled: true,
		},
		{
			name:        "delete interaction operation",
			operationID: "deleteInteraction",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        arrayBody,
			wantHandled: true,
		},
		{
			name:        "cancel interaction operation",
			operationID: "cancelInteractionById",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        arrayBody,
			wantHandled: true,
		},
		{
			name:        "non-interaction operation",
			operationID: "listAgents",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        arrayBody,
		},
		{
			name:        "successful response",
			operationID: "CreateInteraction",
			statusCode:  http.StatusOK,
			contentType: "application/json",
			body:        arrayBody,
		},
		{
			name:        "non-JSON response",
			operationID: "CreateInteraction",
			statusCode:  http.StatusForbidden,
			contentType: "text/plain",
			body:        arrayBody,
		},
		{
			name:        "vendor JSON response",
			operationID: "CreateInteraction",
			statusCode:  http.StatusForbidden,
			contentType: "application/problem+json",
			body:        arrayBody,
		},
		{
			name:        "object response",
			operationID: "CreateInteraction",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        `{"error":{"message":"normal shape"}}`,
		},
		{
			name:        "empty array",
			operationID: "CreateInteraction",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        `[]`,
		},
		{
			name:        "malformed JSON",
			operationID: "CreateInteraction",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        `[`,
		},
		{
			name:        "null error",
			operationID: "CreateInteraction",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        `[{"error":null}]`,
		},
		{
			name:        "multiple array entries",
			operationID: "CreateInteraction",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        `[{"error":{"message":"first"}},{"error":{"message":"second"}}]`,
		},
		{
			name:        "singleton array without error",
			operationID: "CreateInteraction",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        `[{"message":"not an error envelope"}]`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			originalBody := &closeTrackingBody{Reader: strings.NewReader(tt.body)}
			res := &http.Response{
				StatusCode: tt.statusCode,
				Header:     http.Header{"Content-Type": []string{tt.contentType}},
				Body:       originalBody,
			}

			gotRes, gotErr := normalizeSingletonInteractionError(tt.operationID, res, sentinel)
			if tt.wantHandled {
				if gotRes != nil {
					t.Fatalf("response = %#v, want nil", gotRes)
				}
				var apiErr *apiHTTPError
				if !errors.As(gotErr, &apiErr) {
					t.Fatalf("error = %T %v, want *apiHTTPError", gotErr, gotErr)
				}
				if apiErr.StatusCode != tt.statusCode {
					t.Errorf("status code = %d, want %d", apiErr.StatusCode, tt.statusCode)
				}
				if apiErr.Body != tt.body {
					t.Errorf("error body = %q, want %q", apiErr.Body, tt.body)
				}
				if apiErr.RawResponse != res {
					t.Error("raw response was not preserved")
				}
			} else {
				if gotRes != res {
					t.Error("response identity changed")
				}
				if !errors.Is(gotErr, sentinel) {
					t.Errorf("error = %v, want original error", gotErr)
				}
			}

			wantClosed := isInteractionOperation(tt.operationID) && tt.statusCode >= http.StatusBadRequest && isInteractionErrorContentType(tt.contentType)
			if originalBody.closed != wantClosed {
				t.Errorf("original body closed = %t, want %t", originalBody.closed, wantClosed)
			}

			body, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(body) != tt.body {
				t.Errorf("response body = %q, want %q", body, tt.body)
			}
		})
	}
}

func TestNormalizeInteractionErrorUnframesEventStream(t *testing.T) {
	const errorDocument = `{"error":{"code":400,"message":"unsupported processing mode","status":"INVALID_ARGUMENT"}}`
	sentinel := errors.New("original error")

	tests := []struct {
		name            string
		operationID     string
		statusCode      int
		contentType     string
		body            string
		wantBody        string
		wantContentType string
	}{
		{
			name:        "framed error labelled as JSON",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        "event: error\ndata: " + errorDocument + "\n\n",
			wantBody:    errorDocument,
		},
		{
			name:        "framed error labelled as event stream",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadRequest,
			contentType: "text/event-stream; charset=utf-8",
			body:        "event: error\ndata: " + errorDocument + "\n\n",
			wantBody:    errorDocument,
		},
		{
			name:        "ErrorEvent with string code and event_id",
			operationID: "CreateInteraction",
			statusCode:  http.StatusTooManyRequests,
			contentType: "application/json",
			body:        "event: error\ndata: {\"event_type\":\"error\",\"event_id\":\"evt_1\",\"error\":{\"code\":\"rate_limited\",\"message\":\"Too many requests\"}}\n\n",
			wantBody:    `{"error":{"code":"rate_limited","message":"Too many requests"}}`,
		},
		{
			name:        "CRLF framing followed by done sentinel",
			operationID: "getInteractionById",
			statusCode:  http.StatusInternalServerError,
			contentType: "text/event-stream",
			body:        "event: error\r\ndata: " + errorDocument + "\r\n\r\ndata: [DONE]\r\n\r\n",
			wantBody:    errorDocument,
		},
		{
			name:        "data split across lines without trailing blank line",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        "data: {\"error\":\ndata: {\"message\":\"split\"}}",
			wantBody:    `{"error":{"message":"split"}}`,
		},
		{
			name:        "event fields beside the error are dropped",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadRequest,
			contentType: "text/event-stream",
			body:        ": keep-alive\n\ndata: {\"event_type\":\"error\",\"error\":{\"message\":\"typed event\"}}\n\n",
			wantBody:    `{"error":{"message":"typed event"}}`,
		},
		{
			name:        "bare carriage return line endings",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadRequest,
			contentType: "text/event-stream",
			body:        "event: error\rdata: " + errorDocument + "\r\r",
			wantBody:    errorDocument,
		},
		{
			name:        "leading UTF-8 BOM before data line",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadRequest,
			contentType: "text/event-stream",
			body:        "\uFEFFdata: {\"event_type\":\"error\",\"error\":{\"code\":\"bad_request\",\"message\":\"with bom\"}}\n\n",
			wantBody:    `{"error":{"code":"bad_request","message":"with bom"}}`,
		},
		{
			name:        "angle brackets and ampersands are not HTML-escaped",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadRequest,
			contentType: "text/event-stream",
			body:        "event: error\ndata: {\"event_type\":\"error\",\"error\":{\"code\":\"bad_request\",\"message\":\"Use files/<id>?a=1&b=2\"}}\n\n",
			wantBody:    `{"error":{"code":"bad_request","message":"Use files/<id>?a=1&b=2"}}`,
		},
		{
			name:        "singleton array inside SSE data frame",
			operationID: "CreateInteraction",
			statusCode:  http.StatusForbidden,
			contentType: "text/event-stream",
			body:        "data: [{\"error\":{\"code\":403,\"message\":\"denied\",\"status\":\"PERMISSION_DENIED\"}}]\n\n",
			wantBody:    `{"error":{"code":403,"message":"denied","status":"PERMISSION_DENIED"}}`,
		},
		{
			name:        "error follows an event without one",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadRequest,
			contentType: "text/event-stream",
			body:        "data: {\"event_type\":\"interaction.created\"}\n\ndata: not json\n\nevent: error\ndata: " + errorDocument + "\n\n",
			wantBody:    errorDocument,
		},
		{
			name:        "blobstore URI is redacted before unframing",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        "data: {\"error\":{\"message\":\"cannot read blobstore:///bucket/object\"}}\n\n",
			wantBody:    `{"error":{"message":"cannot read [internal-file-uri]"}}`,
		},
		{
			name:            "raw JSON error labelled as event stream",
			operationID:     "CreateInteraction",
			statusCode:      http.StatusBadRequest,
			contentType:     "text/event-stream",
			body:            `{"error":{"code":"bad_request","message":"unframed json"}}`,
			wantContentType: "application/json",
		},
		{
			name:        "framed event without an error",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadRequest,
			contentType: "text/event-stream",
			body:        "data: {\"event_type\":\"interaction.completed\"}\n\n",
		},
		{
			name:        "framed null error",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadRequest,
			contentType: "text/event-stream",
			body:        "data: {\"error\":null}\n\n",
		},
		{
			name:        "unframed text",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadGateway,
			contentType: "application/json",
			body:        "upstream connect error",
		},
		{
			name:        "successful event stream",
			operationID: "CreateInteraction",
			statusCode:  http.StatusOK,
			contentType: "text/event-stream",
			body:        "event: error\ndata: " + errorDocument + "\n\n",
		},
		{
			name:        "non-interaction operation",
			operationID: "listAgents",
			statusCode:  http.StatusBadRequest,
			contentType: "text/event-stream",
			body:        "event: error\ndata: " + errorDocument + "\n\n",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := &http.Response{
				StatusCode: tt.statusCode,
				Header:     http.Header{"Content-Type": []string{tt.contentType}, "Content-Length": []string{fmt.Sprint(len(tt.body))}},
				Body:       io.NopCloser(strings.NewReader(tt.body)),
			}

			gotRes, gotErr := normalizeSingletonInteractionError(tt.operationID, res, sentinel)
			if gotRes != res {
				t.Fatal("response identity changed")
			}
			if !errors.Is(gotErr, sentinel) {
				t.Errorf("error = %v, want original error", gotErr)
			}

			wantBody, wantContentType := tt.body, tt.contentType
			if tt.wantContentType != "" {
				wantContentType = tt.wantContentType
			}
			if tt.wantBody != "" {
				wantBody, wantContentType = tt.wantBody, "application/json"
				if res.ContentLength != int64(len(wantBody)) {
					t.Errorf("content length = %d, want %d", res.ContentLength, len(wantBody))
				}
				if got := res.Header.Get("Content-Length"); got != "" {
					t.Errorf("Content-Length header = %q, want it removed", got)
				}
			}
			if got := res.Header.Get("Content-Type"); got != wantContentType {
				t.Errorf("content type = %q, want %q", got, wantContentType)
			}
			body, err := io.ReadAll(res.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(body) != wantBody {
				t.Errorf("response body = %q, want %q", body, wantBody)
			}
		})
	}
}

func TestNormalizeInteractionErrorAgenticVideoHints(t *testing.T) {
	const (
		modelMessage   = "Agentic video processing is not enabled for this model"
		versionMessage = "AGENTIC VIDEO PROCESSING IS NOT ENABLED for API version v1"
	)

	tests := []struct {
		name        string
		statusCode  int
		contentType string
		body        string
		wantBody    string
		wantHints   []string
	}{
		{
			name:        "framed model rejection",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        "event: error\ndata: {\"error\":{\"message\":\"" + modelMessage + "\",\"code\":\"invalid_request\"},\"event_type\":\"error\"}\n\n",
			wantBody:    `{"error":{"message":"` + modelMessage + `","code":"invalid_request"}}`,
			wantHints:   []string{agenticVideoModelHint},
		},
		{
			name:        "framed API version rejection",
			statusCode:  http.StatusBadRequest,
			contentType: "text/event-stream",
			body:        "data: {\"error\":{\"message\":\"" + versionMessage + "\"}}\n\n",
			wantBody:    `{"error":{"message":"` + versionMessage + `"}}`,
			wantHints:   []string{agenticVideoVersionHint},
		},
		{
			name:        "rejection naming both the model and the API version",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":{"message":"` + modelMessage + ` on API version v1"}}`,
			wantBody:    `{"error":{"message":"` + modelMessage + ` on API version v1"}}`,
			wantHints:   []string{agenticVideoVersionHint, agenticVideoModelHint},
		},
		{
			name:        "rejection naming neither",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":{"message":"Agentic video processing is not enabled"}}`,
			wantBody:    `{"error":{"message":"Agentic video processing is not enabled"}}`,
			wantHints:   []string{agenticVideoModelHint},
		},
		{
			name:        "unframed JSON rejection",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":{"code":400,"message":"` + modelMessage + `","status":"INVALID_ARGUMENT"}}`,
			wantBody:    `{"error":{"code":400,"message":"` + modelMessage + `","status":"INVALID_ARGUMENT"}}`,
			wantHints:   []string{agenticVideoModelHint},
		},
		{
			name:        "singleton array rejection",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        `[{"error":{"message":"` + modelMessage + `"}}]`,
			wantBody:    `[{"error":{"message":"` + modelMessage + `"}}]`,
			wantHints:   []string{agenticVideoModelHint},
		},
		{
			name:        "unrelated bad request",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        "data: {\"error\":{\"message\":\"Media resolution ultra_high is not supported for video\"}}\n\n",
		},
		{
			name:        "message that only mentions the rejection",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":{"message":"Tool failed: ` + modelMessage + `"}}`,
		},
		{
			name:        "same message on a server error",
			statusCode:  http.StatusInternalServerError,
			contentType: "application/json",
			body:        `{"error":{"message":"` + modelMessage + `"}}`,
		},
		{
			name:        "string error",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":"` + modelMessage + `"}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := &http.Response{
				StatusCode: tt.statusCode,
				Header:     http.Header{"Content-Type": []string{tt.contentType}},
				Body:       io.NopCloser(strings.NewReader(tt.body)),
			}

			gotRes, gotErr := normalizeSingletonInteractionError("CreateInteraction", res, nil)
			if tt.wantHints == nil {
				if gotRes != res || gotErr != nil {
					t.Fatalf("got response %v and error %v, want the original response and no error", gotRes, gotErr)
				}
				return
			}
			if gotRes != nil {
				t.Fatal("response was returned alongside a hinted error")
			}
			var apiErr *apiHTTPError
			if !errors.As(gotErr, &apiErr) {
				t.Fatalf("error = %T %v, want *apiHTTPError", gotErr, gotErr)
			}
			if apiErr.StatusCode != tt.statusCode || apiErr.RawResponse != res || apiErr.Body != tt.wantBody {
				t.Errorf("error = %+v, want status %d and body %s for the original response", apiErr, tt.statusCode, tt.wantBody)
			}
			if !slices.Equal(apiErr.CLIHints(), tt.wantHints) {
				t.Errorf("hints = %q, want %q", apiErr.CLIHints(), tt.wantHints)
			}
		})
	}

	t.Run("preserves existing error", func(t *testing.T) {
		sentinel := errors.New("original error")
		body := "event: error\ndata: {\"error\":{\"message\":\"" + modelMessage + "\",\"code\":\"invalid_request\"},\"event_type\":\"error\"}\n\n"
		res := &http.Response{
			StatusCode: http.StatusBadRequest,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}

		gotRes, gotErr := normalizeSingletonInteractionError("CreateInteraction", res, sentinel)
		if gotRes != res {
			t.Fatal("response identity changed")
		}
		if !errors.Is(gotErr, sentinel) {
			t.Errorf("error = %v, want original error", gotErr)
		}
	})
}

func TestNormalizeSingletonInteractionErrorMissingResponseBody(t *testing.T) {
	sentinel := errors.New("original error")
	for _, res := range []*http.Response{
		nil,
		{StatusCode: http.StatusForbidden, Header: http.Header{"Content-Type": []string{"application/json"}}},
	} {
		gotRes, err := normalizeSingletonInteractionError("CreateInteraction", res, sentinel)
		if gotRes != res {
			t.Fatalf("response = %#v, want %#v", gotRes, res)
		}
		if !errors.Is(err, sentinel) {
			t.Fatalf("error = %v, want original error", err)
		}
	}
}

func TestNormalizeSingletonInteractionErrorPreservesIncomingErrorOnReadFailure(t *testing.T) {
	sentinel := errors.New("original error")
	body := &failingBody{}
	res := &http.Response{
		StatusCode: http.StatusForbidden,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       body,
	}

	gotRes, err := normalizeSingletonInteractionError("CreateInteraction", res, sentinel)
	if gotRes != res {
		t.Fatalf("response = %#v, want original response", gotRes)
	}
	if !errors.Is(err, sentinel) {
		t.Fatalf("error = %v, want original error", err)
	}
	if !body.closed {
		t.Fatal("response body was not closed")
	}
}

func TestInteractionErrorHookLifecycleMethods(t *testing.T) {
	const body = `[{"error":{"message":"insufficient scope"}}]`
	newResponse := func() *http.Response {
		return &http.Response{
			StatusCode: http.StatusForbidden,
			Header:     http.Header{"Content-Type": []string{"application/json"}},
			Body:       io.NopCloser(strings.NewReader(body)),
		}
	}
	hook := &interactionErrorHook{}

	t.Run("after success", func(t *testing.T) {
		res, err := hook.AfterSuccess(AfterSuccessContext{HookContext: HookContext{OperationID: "CreateInteraction"}}, newResponse())
		if res != nil {
			t.Error("response is non-nil")
		}
		var apiErr *apiHTTPError
		if !errors.As(err, &apiErr) {
			t.Fatalf("error = %T %v, want *apiHTTPError", err, err)
		}
	})

	t.Run("after error", func(t *testing.T) {
		res, err := hook.AfterError(AfterErrorContext{HookContext: HookContext{OperationID: "CreateInteraction"}}, newResponse(), errors.New("original error"))
		if res != nil {
			t.Error("response is non-nil")
		}
		var failEarly *FailEarly
		if !errors.As(err, &failEarly) {
			t.Fatalf("error = %T %v, want *FailEarly", err, err)
		}
		var apiErr *apiHTTPError
		if !errors.As(failEarly.Cause, &apiErr) {
			t.Fatalf("cause = %T %v, want *apiHTTPError", failEarly.Cause, failEarly.Cause)
		}
	})
}

func TestSanitizeInteractionErrorBody(t *testing.T) {
	tests := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "passes Unsupported file URI type message through unchanged",
			in:   `{"error":{"code":400,"message":"Unsupported file URI type: files/abc123. File URI must be a File API (e.g. https://generativelanguage.googleapis.com/files/<id>), Youtube (e.g. https://www.youtube.com/watch?v=<id>), or HTTPS (e.g. http://path/to/file).), or a valid gURI (e.g. gs://bucket/object","status":"INVALID_ARGUMENT"}}`,
			want: `{"error":{"code":400,"message":"Unsupported file URI type: files/abc123. File URI must be a File API (e.g. https://generativelanguage.googleapis.com/files/<id>), Youtube (e.g. https://www.youtube.com/watch?v=<id>), or HTTPS (e.g. http://path/to/file).), or a valid gURI (e.g. gs://bucket/object","status":"INVALID_ARGUMENT"}}`,
		},
		{
			name: "redacts leaked internal blobstore URI",
			in:   `{"error":{"code":400,"message":"Failed to load media from blobstore:///genai-api/blobref/global::abcdef0123456789 for video generation","status":"INVALID_ARGUMENT"}}`,
			want: `{"error":{"code":400,"message":"Failed to load media from [internal-file-uri] for video generation","status":"INVALID_ARGUMENT"}}`,
		},
		{
			name: "keeps the separator after a redacted blobstore URI",
			in:   `{"error":{"code":400,"message":"Failed to read blobstore:///genai-api/blobref/global::abcdef0123456789: Unsupported file","status":"INVALID_ARGUMENT"}}`,
			want: `{"error":{"code":400,"message":"Failed to read [internal-file-uri]: Unsupported file","status":"INVALID_ARGUMENT"}}`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			res := &http.Response{
				StatusCode: http.StatusBadRequest,
				Header:     http.Header{"Content-Type": []string{"application/json"}},
				Body:       io.NopCloser(strings.NewReader(tt.in)),
			}
			gotRes, gotErr := normalizeSingletonInteractionError("CreateInteraction", res, nil)
			if gotErr != nil {
				t.Fatalf("unexpected error: %v", gotErr)
			}
			body, err := io.ReadAll(gotRes.Body)
			if err != nil {
				t.Fatal(err)
			}
			if string(body) != tt.want {
				t.Errorf("sanitized body = %q, want %q", string(body), tt.want)
			}
		})
	}
}

func TestRequestContractHookAPIVersionValidation(t *testing.T) {
	h := New()
	req, err := http.NewRequest(http.MethodGet, "https://example.com/v1/models", nil)
	if err != nil {
		t.Fatal(err)
	}

	for _, invalid := range []*string{
		nil,
		func() *string { s := ""; return &s }(),
		func() *string { s := "."; return &s }(),
		func() *string { s := ".."; return &s }(),
		func() *string { s := "../x"; return &s }(),
		func() *string { s := "v1/x"; return &s }(),
		func() *string { s := "v1 beta"; return &s }(),
	} {
		cfg := config.SDKConfiguration{}
		cfg.Globals.APIVersion = invalid
		cfg = h.SDKInit(cfg)
		_, gotErr := h.BeforeRequest(BeforeRequestContext{
			HookContext: HookContext{
				SDKConfiguration: cfg,
				OperationID:      "ModelsList",
			},
		}, req)
		if gotErr == nil {
			t.Fatalf("expected validation error for APIVersion=%v", invalid)
		}
		wrapped := fmt.Errorf("sdk wrapper: %w", gotErr)
		var typed interface{ CLIReason() string }
		if !errors.As(wrapped, &typed) || typed.CLIReason() != "CLI_VALIDATION" {
			t.Errorf("wrapped error %T (%v) did not unwrap to CLIReason()==CLI_VALIDATION", wrapped, wrapped)
		}
	}

	for _, valid := range []string{"v1", "v1beta", "v1alpha", "v1_2-3.4"} {
		v := valid
		cfg := config.SDKConfiguration{}
		cfg.Globals.APIVersion = &v
		cfg = h.SDKInit(cfg)
		gotReq, gotErr := h.BeforeRequest(BeforeRequestContext{
			HookContext: HookContext{
				SDKConfiguration: cfg,
				OperationID:      "ModelsList",
			},
		}, req.Clone(req.Context()))
		if gotErr != nil || gotReq == nil {
			t.Errorf("unexpected error for valid APIVersion=%q: %v", valid, gotErr)
		}
	}
}

type countingReader struct {
	r    io.Reader
	read int64
}

func (c *countingReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.read += int64(n)
	return n, err
}

func TestRequestContractHookCreateInteractionSizeLimit(t *testing.T) {
	h := New()
	v1 := "v1"
	cfg := config.SDKConfiguration{}
	cfg.Globals.APIVersion = &v1
	hookCtx := BeforeRequestContext{
		HookContext: HookContext{
			SDKConfiguration: cfg,
			OperationID:      "CreateInteraction",
		},
	}

	assertValidationErr := func(t *testing.T, err error) {
		t.Helper()
		if err == nil {
			t.Fatal("expected validation error, got nil")
		}
		wrapped := fmt.Errorf("sdk wrapper: %w", err)
		var reason interface{ CLIReason() string }
		if !errors.As(wrapped, &reason) || reason.CLIReason() != "CLI_VALIDATION" {
			t.Errorf("wrapped error %T (%v) did not unwrap to CLIReason()==CLI_VALIDATION", wrapped, wrapped)
		}
		var hinted interface{ CLIHints() []string }
		if !errors.As(wrapped, &hinted) || len(hinted.CLIHints()) == 0 || !strings.Contains(hinted.CLIHints()[0], "gemini-api files upload") {
			t.Errorf("wrapped error hints = %v, want files upload hint", hinted)
		}
	}

	t.Run("known ContentLength at exact limit passes and preserves body", func(t *testing.T) {
		prefix := `{"stream":true,"input":"`
		suffix := `"}`
		fillLen := maxInlineRequestBytes - len(prefix) - len(suffix)
		payload := make([]byte, maxInlineRequestBytes)
		copy(payload, prefix)
		bytes.Repeat([]byte{'a'}, 1)
		for i := len(prefix); i < len(prefix)+fillLen; i++ {
			payload[i] = 'a'
		}
		copy(payload[len(prefix)+fillLen:], suffix)

		req, err := http.NewRequest(http.MethodPost, "https://example.com/v1/interactions", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		origBody := &closeTrackingBody{Reader: bytes.NewReader(payload)}
		req.Body = origBody

		gotReq, err := h.BeforeRequest(hookCtx, req)
		if err != nil {
			t.Fatalf("unexpected error at exact limit: %v", err)
		}
		if origBody.closed {
			t.Error("original body was unexpectedly closed")
		}
		if got := gotReq.Header.Get("Accept"); got != "text/event-stream" {
			t.Errorf("Accept = %q, want text/event-stream", got)
		}
		readBack, err := io.ReadAll(gotReq.Body)
		if err != nil || int64(len(readBack)) != maxInlineRequestBytes {
			t.Errorf("read back %d bytes (err=%v), want %d", len(readBack), err, maxInlineRequestBytes)
		}
	})

	t.Run("known ContentLength one byte over limit fails and closes body", func(t *testing.T) {
		payload := make([]byte, maxInlineRequestBytes+1)
		req, err := http.NewRequest(http.MethodPost, "https://example.com/v1/interactions", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		origBody := &closeTrackingBody{Reader: bytes.NewReader(payload)}
		req.Body = origBody

		_, err = h.BeforeRequest(hookCtx, req)
		assertValidationErr(t, err)
		if !origBody.closed {
			t.Error("expected original body to be closed on rejection")
		}
	})

	t.Run("unknown ContentLength uses bounded GetBody copy and preserves original body", func(t *testing.T) {
		payload := bytes.Repeat([]byte{'x'}, maxInlineRequestBytes)
		origCounter := &countingReader{r: bytes.NewReader(payload)}
		origBody := &closeTrackingBody{Reader: origCounter}
		var copyBody *closeTrackingBody

		req, err := http.NewRequest(http.MethodPost, "https://example.com/v1/interactions", origBody)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = -1
		req.GetBody = func() (io.ReadCloser, error) {
			c := &closeTrackingBody{Reader: bytes.NewReader(payload)}
			copyBody = c
			return c, nil
		}

		gotReq, err := h.BeforeRequest(hookCtx, req)
		if err != nil {
			t.Fatalf("unexpected error: %v", err)
		}
		if origCounter.read != 0 || origBody.closed {
			t.Errorf("original body read=%d closed=%v, want untouched", origCounter.read, origBody.closed)
		}
		if copyBody == nil || !copyBody.closed {
			t.Error("expected GetBody copy to be closed")
		}
		replayed, err := gotReq.GetBody()
		if err != nil {
			t.Fatalf("GetBody replay failed: %v", err)
		}
		_ = replayed.Close()
	})

	t.Run("unknown ContentLength over limit stops reading at limit+1 and closes bodies", func(t *testing.T) {
		huge := bytes.Repeat([]byte{'x'}, maxInlineRequestBytes+1024)
		origBody := &closeTrackingBody{Reader: bytes.NewReader(huge)}
		copyCounter := &countingReader{r: bytes.NewReader(huge)}
		copyBody := &closeTrackingBody{Reader: copyCounter}

		req, err := http.NewRequest(http.MethodPost, "https://example.com/v1/interactions", origBody)
		if err != nil {
			t.Fatal(err)
		}
		req.ContentLength = -1
		req.GetBody = func() (io.ReadCloser, error) {
			return copyBody, nil
		}

		_, err = h.BeforeRequest(hookCtx, req)
		assertValidationErr(t, err)
		if copyCounter.read != maxInlineRequestBytes+1 {
			t.Errorf("GetBody copy read %d bytes, want bounded read of %d", copyCounter.read, maxInlineRequestBytes+1)
		}
		if !copyBody.closed {
			t.Error("expected GetBody copy to be closed")
		}
		if !origBody.closed {
			t.Error("expected original body to be closed on rejection")
		}
	})

	t.Run("non-CreateInteraction operation ignores inline limit", func(t *testing.T) {
		payload := make([]byte, maxInlineRequestBytes+100)
		req, err := http.NewRequest(http.MethodPost, "https://example.com/upload/v1/files", bytes.NewReader(payload))
		if err != nil {
			t.Fatal(err)
		}
		otherCtx := BeforeRequestContext{
			HookContext: HookContext{
				SDKConfiguration: cfg,
				OperationID:      "FilesUpload",
			},
		}
		if _, err := h.BeforeRequest(otherCtx, req); err != nil {
			t.Fatalf("unexpected error on non-CreateInteraction operation: %v", err)
		}
	})

	t.Run("dry-run delta accumulates and is consumed on CreateInteraction size check", func(t *testing.T) {
		body := []byte(`{"model":"gemini-3.8-flash","input":[{"type":"text","text":"\u003cbytes:4000000\u003e"}]}`)
		ctx := WithDryRunBodyDelta(context.Background(), 100)
		ctx = WithDryRunBodyDelta(ctx, maxInlineRequestBytes-int64(len(body))-100+1)
		req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com/v1/interactions", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		_, err = h.BeforeRequest(hookCtx, req)
		assertValidationErr(t, err)

		// Second request on the same context starts with a fresh 0 delta.
		req2, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://example.com/v1/interactions", bytes.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := h.BeforeRequest(hookCtx, req2); err != nil {
			t.Fatalf("unexpected error after delta was consumed: %v", err)
		}
	})
}

func TestUserAgentBuilderAndHook(t *testing.T) {
	const ver = "0.4.5"
	want := fmt.Sprintf("google-genai-cli/%s gl-go/%s", ver, runtime.Version())
	if got := UserAgent(ver); got != want {
		t.Errorf("UserAgent(%q) = %q, want %q", ver, got, want)
	}
	wantDefault := fmt.Sprintf("google-genai-cli/%s gl-go/%s", Version, runtime.Version())
	if got := UserAgent(""); got != wantDefault {
		t.Errorf("UserAgent(\"\") = %q, want %q", got, wantDefault)
	}
	cfg := New().SDKInit(config.SDKConfiguration{
		UserAgent:  "speakeasy-sdk/go 0.4.5 internal v1beta",
		SDKVersion: ver,
	})
	if cfg.SDKVersion != Version {
		t.Errorf("SDKInit SDKVersion = %q, want %q", cfg.SDKVersion, Version)
	}
	if cfg.UserAgent != wantDefault {
		t.Errorf("SDKInit UserAgent = %q, want %q", cfg.UserAgent, wantDefault)
	}
}
