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

type stubHookHTTPClient struct {
	res *http.Response
	err error
}

func (s stubHookHTTPClient) Do(*http.Request) (*http.Response, error) {
	return s.res, s.err
}

func TestFreeTierAndBillingErrorHints(t *testing.T) {
	tests := []struct {
		name          string
		operationID   string
		statusCode    int
		contentType   string
		retryAfter    string
		body          string
		wantHints     []string
		wantOmitTypes bool
	}{
		{
			name:          "free_tier_zero_limit_429_with_retry_after",
			operationID:   "CreateInteraction",
			statusCode:    http.StatusTooManyRequests,
			contentType:   "application/json",
			retryAfter:    "60",
			body:          `{"error":{"code":"too_many_requests","message":"Rate limit exceeded for model gemini-4-neon (limit: 0 requests per minute on Free Tier). Please upgrade your tier at https://ai.dev/rate-limit."}}`,
			wantHints:     []string{freeTierZeroQuotaHint, freeTierModelFallbackHint},
			wantOmitTypes: true,
		},
		{
			name:          "free_tier_zero_limit_429_hidden_numeric_limit",
			operationID:   "CreateInteraction",
			statusCode:    http.StatusTooManyRequests,
			contentType:   "application/json",
			retryAfter:    "60",
			body:          `{"error":{"code":"rate_limit_exceeded","message":"Rate limit exceeded for model gemini-nano-banana-2.1 (requests per day on Free Tier). Please upgrade your tier at https://ai.dev/rate-limit."}}`,
			wantHints:     []string{freeTierZeroQuotaHint, freeTierModelFallbackHint},
			wantOmitTypes: true,
		},
		{
			name:          "free_tier_zero_limit_429_sse_framed",
			operationID:   "CreateInteraction",
			statusCode:    http.StatusTooManyRequests,
			contentType:   "text/event-stream",
			retryAfter:    "30",
			body:          "event: error\ndata: {\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"Rate limit exceeded for model lyria-3.5 (limit: 0 requests per minute on Free Tier). Please upgrade your tier at https://ai.dev/rate-limit.\"}}\n\n",
			wantHints:     []string{freeTierZeroQuotaHint, freeTierModelFallbackHint},
			wantOmitTypes: true,
		},
		{
			name:          "free_tier_zero_limit_429_legacy_quota_failure",
			operationID:   "CreateInteraction",
			statusCode:    http.StatusTooManyRequests,
			contentType:   "application/json",
			body:          `{"error":{"code":429,"message":"You exceeded your current quota.\n* Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests, limit: 0, model: gemini-4-neon\nPlease retry in 42s.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaValue":"0"}]}]}}`,
			wantHints:     []string{freeTierZeroQuotaHint, freeTierModelFallbackHint},
			wantOmitTypes: true,
		},
		{
			name:          "project_monthly_spend_cap_429",
			operationID:   "CreateInteraction",
			statusCode:    http.StatusTooManyRequests,
			contentType:   "application/json",
			retryAfter:    "60",
			body:          `{"error":{"code":"too_many_requests","message":"Your project has exceeded its monthly spending cap. Please go to AI Studio at https://ai.studio/spend to manage your project spend cap. Learn more at https://ai.google.dev/gemini-api/docs/billing#project-spend-caps. "}}`,
			wantHints:     []string{monthlySpendCapHint},
			wantOmitTypes: true,
		},
		{
			name:          "billing_account_monthly_spend_cap_429",
			operationID:   "ModelsList",
			statusCode:    http.StatusTooManyRequests,
			contentType:   "application/json",
			body:          `{"error":{"code":"too_many_requests","message":"Your billing account has exceeded its monthly spending cap. Please go to AI Studio at https://ai.studio/billing to manage your billing. "}}`,
			wantHints:     []string{monthlySpendCapHint},
			wantOmitTypes: true,
		},
		{
			name:          "depleted_prepay_402",
			operationID:   "CreateInteraction",
			statusCode:    http.StatusPaymentRequired,
			contentType:   "application/json",
			body:          `{"error":{"code":"payment_required","message":"Your prepayment credits are depleted. Please go to AI Studio at https://ai.studio/projects to manage your project and billing. Learn more at https://ai.google.dev/gemini-api/docs/billing#prepay. "}}`,
			wantHints:     []string{depletedPrepayHint},
			wantOmitTypes: true,
		},
		{
			name:          "depleted_prepay_402_non_interaction_rpc_status",
			operationID:   "CreateVoice",
			statusCode:    http.StatusPaymentRequired,
			contentType:   "application/json",
			body:          `{"error":{"code":429,"message":"Your prepayment credits are depleted. Please go to AI Studio at https://ai.studio/projects to manage your project and billing.","status":"RESOURCE_EXHAUSTED"}}`,
			wantHints:     []string{depletedPrepayHint},
			wantOmitTypes: true,
		},
		{
			name:          "generic_payment_required_402_mentions_prepay_without_claiming_depleted",
			operationID:   "CreateInteraction",
			statusCode:    http.StatusPaymentRequired,
			contentType:   "application/json",
			body:          `{"error":{"code":"payment_required","message":"Prepay is not enabled for this project."}}`,
			wantHints:     []string{paymentRequiredHint},
			wantOmitTypes: true,
		},
		{
			name:          "billed_only_region_400",
			operationID:   "CreateInteraction",
			statusCode:    http.StatusBadRequest,
			contentType:   "application/json; charset=utf-8",
			body:          `{"error":{"code":"invalid_request","message":"Gemini API free tier is not available in your country. Please enable billing on your project in Google AI Studio to proceed."}}`,
			wantHints:     []string{billedOnlyRegionHint},
			wantOmitTypes: true,
		},
		{
			name:          "project_verification_required_403_generic",
			operationID:   "CreateInteraction",
			statusCode:    http.StatusForbidden,
			contentType:   "application/json",
			body:          `{"error":{"code":"permission_denied","message":"Your project must be verified before it can use the Gemini API Free tier. Verify the project in Google AI Studio, or set up billing at https://aistudio.google.com/billing to use the paid tier instead."}}`,
			wantHints:     []string{projectVerificationHint},
			wantOmitTypes: true,
		},
		{
			name:          "project_verification_required_403_with_project_link",
			operationID:   "CreateInteraction",
			statusCode:    http.StatusForbidden,
			contentType:   "application/json",
			body:          `{"error":{"code":"permission_denied","message":"Project 987654321 must be verified before it can use the Gemini API Free tier. Verify the project at https://aistudio.google.com/verify?project=987654321, or set up billing at https://aistudio.google.com/billing to use the paid tier instead."}}`,
			wantHints:     []string{"Verify your project in Google AI Studio at https://aistudio.google.com/verify?project=987654321, or enable billing at https://aistudio.google.com/spend"},
			wantOmitTypes: true,
		},
		{
			name:          "depleted_prepay_429_without_http_header_override",
			operationID:   "ModelsList",
			statusCode:    http.StatusTooManyRequests,
			contentType:   "application/json",
			retryAfter:    "60",
			body:          `{"error":{"code":429,"message":"Your prepayment credits are depleted. Please go to AI Studio at https://ai.studio/projects to manage your project and billing. Learn more at https://ai.google.dev/gemini-api/docs/billing#prepay. ","status":"RESOURCE_EXHAUSTED"}}`,
			wantHints:     []string{depletedPrepayHint},
			wantOmitTypes: true,
		},
		{
			name:          "account_verification_required_403",
			operationID:   "CreateInteraction",
			statusCode:    http.StatusForbidden,
			contentType:   "application/json",
			body:          `{"error":{"code":"permission_denied","message":"Your account must be verified before it can continue using the Gemini API. Verify your account at https://aistudio.google.com/verify-account."}}`,
			wantHints:     []string{accountVerificationHint},
			wantOmitTypes: true,
		},
		{
			name:          "free_tier_unavailable_for_project_403",
			operationID:   "CreateInteraction",
			statusCode:    http.StatusForbidden,
			contentType:   "application/json",
			body:          `{"error":{"code":"permission_denied","message":"The Gemini API free tier is not available for this project. To use the Gemini API, please set up billing to upgrade to the paid tier at https://aistudio.google.com/billing. For more information, see https://ai.google.dev/gemini-api/docs/troubleshooting#project-unavailable."}}`,
			wantHints:     []string{projectFreeTierUnavailableHint},
			wantOmitTypes: true,
		},
		{
			name:          "billing_account_delinquent_403",
			operationID:   "CreateInteraction",
			statusCode:    http.StatusForbidden,
			contentType:   "application/json",
			body:          `{"error":{"code":"permission_denied","message":"Your billing account has an outstanding balance. Make a payment at https://aistudio.google.com/billing to restore service. For more information, see https://ai.google.dev/gemini-api/docs/troubleshooting#project-unavailable."}}`,
			wantHints:     []string{billingDelinquentHint},
			wantOmitTypes: true,
		},
		// Negative cases: must return nil hints and leave response untouched.
		{
			name:        "burst_rpm_429_not_misclassified",
			operationID: "CreateInteraction",
			statusCode:  http.StatusTooManyRequests,
			contentType: "application/json",
			retryAfter:  "51",
			body:        `{"error":{"code":"too_many_requests","message":"Rate limit exceeded for model gemini-4-hydrogen (limit: 5 requests per minute on Free Tier). Please retry in 51s or upgrade your tier at https://ai.dev/rate-limit."}}`,
		},
		{
			name:        "burst_tpm_429_not_misclassified",
			operationID: "CreateInteraction",
			statusCode:  http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":"too_many_requests","message":"Rate limit exceeded for model gemini-4-neon (limit: 1000000 input tokens per minute). Please retry in 10s or upgrade your tier at https://ai.dev/rate-limit."}}`,
		},
		{
			name:        "fractional_limit_429_not_misclassified_as_zero",
			operationID: "CreateInteraction",
			statusCode:  http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":"too_many_requests","message":"Rate limit exceeded for model gemini-4-hydrogen (limit: 0.5 requests per second). Please retry in 2s or upgrade your tier at https://ai.dev/rate-limit."}}`,
		},
		{
			name:        "mixed_zero_and_positive_limit_429_not_misclassified_as_zero_only",
			operationID: "CreateInteraction",
			statusCode:  http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":"too_many_requests","message":"Rate limit exceeded (limit: 0 cached, limit: 10 requests per minute). Please upgrade your tier at https://ai.dev/rate-limit."}}`,
		},
		{
			name:        "hidden_daily_limit_429_with_retry_later_not_misclassified",
			operationID: "CreateInteraction",
			statusCode:  http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":"quota_exceeded","message":"Rate limit exceeded for model gemini-4-hydrogen (requests per day on Free Tier). Please retry later or upgrade your tier at https://ai.dev/rate-limit."}}`,
		},
		{
			name:        "velocity_qps_429_not_misclassified",
			operationID: "CreateInteraction",
			statusCode:  http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":"too_many_requests","message":"The query-per-second (QPS) limit for identical or near-identical request payloads has been exceeded. See https://ai.dev/rate-limit to manage your rate limits."}}`,
		},
		{
			name:        "global_qps_429_not_misclassified",
			operationID: "CreateInteraction",
			statusCode:  http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":"too_many_requests","message":"Reached global per-model QPS quota."}}`,
		},
		{
			name:        "ten_minute_project_spend_cap_throttle_429_not_misclassified",
			operationID: "CreateInteraction",
			statusCode:  http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":"too_many_requests","message":"Your project is temporarily rate-limited to prevent exceeding its monthly spending cap. Please raise your project spend cap or wait before retrying."}}`,
		},
		{
			name:        "spend_based_rate_limit_429_not_misclassified",
			operationID: "CreateInteraction",
			statusCode:  http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":"too_many_requests","message":"You exceeded your spend-based rate limit. Please reduce the rate of your requests or wait before retrying."}}`,
		},
		{
			name:        "subscription_402_not_misclassified_as_prepay",
			operationID: "CreateInteraction",
			statusCode:  http.StatusPaymentRequired,
			contentType: "application/json",
			body:        `{"error":{"code":"payment_required","message":"You've reached today's AI Pro limit for gemini-4-neon in third-party apps."}}`,
		},
		{
			name:        "subscription_credits_depleted_402_not_misclassified_as_prepay",
			operationID: "CreateInteraction",
			statusCode:  http.StatusPaymentRequired,
			contentType: "application/json",
			body:        `{"error":{"code":"payment_required","message":"Your AI Ultra subscription credits are depleted for today."}}`,
		},
		{
			name:        "non_depletion_prepay_402_without_payment_required_code_not_misclassified",
			operationID: "ModelsList",
			statusCode:  http.StatusPaymentRequired,
			contentType: "application/json",
			body:        `{"error":{"code":402,"message":"Prepay is not enabled for this project.","status":"FAILED_PRECONDITION"}}`,
		},
		{
			name:        "invalid_argument_400_not_misclassified",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":{"code":"invalid_request","message":"Invalid input received."}}`,
		},
		{
			name:        "unsupported_location_400_not_misclassified_as_free_tier_billing",
			operationID: "CreateInteraction",
			statusCode:  http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":{"code":"invalid_request","message":"This API is not available in your current location. See https://ai.google.dev/gemini-api/docs/available-regions."}}`,
		},
		{
			name:        "verification_403_with_error_info_defers_to_overlay",
			operationID: "ModelsList",
			statusCode:  http.StatusForbidden,
			contentType: "application/json",
			body:        `{"error":{"code":403,"message":"Your project must be verified before it can use the Gemini API Free tier.","status":"PERMISSION_DENIED","details":[{"reason":"FREE_TIER_VERIFICATION_REQUIRED"}]}}`,
		},
	}

	hook := &interactionErrorHook{}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			hdr := http.Header{"Content-Type": []string{tc.contentType}}
			if tc.retryAfter != "" {
				hdr.Set("Retry-After", tc.retryAfter)
			}
			res := &http.Response{
				StatusCode: tc.statusCode,
				Header:     hdr,
				Body:       io.NopCloser(strings.NewReader(tc.body)),
			}

			gotRes, gotErr := hook.AfterError(AfterErrorContext{HookContext: HookContext{OperationID: tc.operationID}}, res, nil)
			if len(tc.wantHints) == 0 {
				if gotErr != nil || gotRes != res {
					t.Fatalf("AfterError(%s) = (%v, %v), want original response and nil error", tc.name, gotRes, gotErr)
				}
				return
			}
			if gotRes != nil {
				t.Fatalf("AfterError(%s) response = %v, want nil", tc.name, gotRes)
			}
			var failEarly *FailEarly
			if !errors.As(gotErr, &failEarly) {
				t.Fatalf("AfterError(%s) error = %T %v, want *FailEarly", tc.name, gotErr, gotErr)
			}
			var apiErr *apiHTTPError
			if !errors.As(failEarly.Cause, &apiErr) {
				t.Fatalf("AfterError(%s) cause = %T %v, want *apiHTTPError", tc.name, failEarly.Cause, failEarly.Cause)
			}
			if !slices.Equal(apiErr.CLIHints(), tc.wantHints) {
				t.Errorf("AfterError(%s) hints = %q, want %q", tc.name, apiErr.CLIHints(), tc.wantHints)
			}
			if apiErr.CLIOmitTypeHints() != tc.wantOmitTypes {
				t.Errorf("AfterError(%s) CLIOmitTypeHints() = %v, want %v", tc.name, apiErr.CLIOmitTypeHints(), tc.wantOmitTypes)
			}
		})
	}
}

func TestNonRetryableQuotaClientShortCircuitsOnlyPermanent429(t *testing.T) {
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/v1beta/models", nil)
	if err != nil {
		t.Fatalf("http.NewRequestWithContext() failed: %v", err)
	}

	// Permanent 429 fails fast at the client layer and unwraps cleanly through AfterError.
	permRes := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "Retry-After": []string{"60"}},
		Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"too_many_requests","message":"Rate limit exceeded for model gemini-4-neon (limit: 0 requests per minute on Free Tier). Please upgrade your tier at https://ai.dev/rate-limit."}}`)),
	}
	h := New()
	cfg := h.SDKInit(config.SDKConfiguration{Client: stubHookHTTPClient{res: permRes}})
	gotRes, gotErr := cfg.Client.Do(req)
	if gotRes != nil || gotErr == nil {
		t.Fatalf("Client.Do(permanent 429) = (%v, %v), want (nil, *apiHTTPError)", gotRes, gotErr)
	}
	wrapped := fmt.Errorf("error sending request: %w", gotErr)
	_, afterErr := h.AfterError(AfterErrorContext{HookContext: HookContext{OperationID: "ModelsList"}}, nil, wrapped)
	var apiErr *apiHTTPError
	if !errors.As(afterErr, &apiErr) || !apiErr.CLIOmitTypeHints() || apiErr.StatusCode != http.StatusTooManyRequests {
		t.Fatalf("AfterError(wrapped permanent 429) = %T %v, want *apiHTTPError with OmitTypeHints=true", afterErr, afterErr)
	}

	// Transient 429 returns the response with its body intact (and any blobstore URI redacted) so utils.Retry can retry.
	const (
		burstBody         = `{"error":{"code":"too_many_requests","message":"Rate limit exceeded for blobstore:///bucket/secret (limit: 5 requests per minute on Free Tier). Please retry in 10s or upgrade your tier at https://ai.dev/rate-limit."}}`
		wantBurstRestored = `{"error":{"code":"too_many_requests","message":"Rate limit exceeded for [internal-file-uri] (limit: 5 requests per minute on Free Tier). Please retry in 10s or upgrade your tier at https://ai.dev/rate-limit."}}`
	)
	burstRes := &http.Response{
		StatusCode:    http.StatusTooManyRequests,
		ContentLength: int64(len(burstBody)),
		Header:        http.Header{"Content-Type": []string{"application/json"}, "Retry-After": []string{"10"}},
		Body:          io.NopCloser(strings.NewReader(burstBody)),
	}
	burstCfg := h.SDKInit(config.SDKConfiguration{Client: stubHookHTTPClient{res: burstRes}})
	passRes, passErr := burstCfg.Client.Do(req)
	if passErr != nil || passRes != burstRes {
		t.Fatalf("Client.Do(burst 429) = (%v, %v), want original response and nil error", passRes, passErr)
	}
	restored, readErr := io.ReadAll(passRes.Body)
	if readErr != nil || string(restored) != wantBurstRestored {
		t.Errorf("restored burst 429 body = (%q, %v), want (%q, nil)", string(restored), readErr, wantBurstRestored)
	}
	if passRes.ContentLength != int64(len(wantBurstRestored)) {
		t.Errorf("passRes.ContentLength = %d, want %d", passRes.ContentLength, len(wantBurstRestored))
	}

	// Verify exact maxRetryInspectBodyBytes inspection boundary and SSE unframing.
	const (
		prefix = `{"error":{"code":"too_many_requests","message":"Rate limit exceeded (limit: 0 requests per minute). Please upgrade your tier.","pad":"`
		suffix = `"}}`
	)
	exactBody := prefix + strings.Repeat("a", maxRetryInspectBodyBytes-len(prefix)-len(suffix)) + suffix
	exactRes := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(exactBody)),
	}
	if r, e := h.SDKInit(config.SDKConfiguration{Client: stubHookHTTPClient{res: exactRes}}).Client.Do(req); r != nil || e == nil {
		t.Errorf("Client.Do(exact maxRetryInspectBodyBytes) = (%v, %v), want (nil, *apiHTTPError)", r, e)
	}

	overBody := prefix + strings.Repeat("a", maxRetryInspectBodyBytes+1-len(prefix)-len(suffix)) + suffix
	overRes := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(overBody)),
	}
	overGot, overErr := h.SDKInit(config.SDKConfiguration{Client: stubHookHTTPClient{res: overRes}}).Client.Do(req)
	if overErr != nil || overGot != overRes {
		t.Fatalf("Client.Do(over maxRetryInspectBodyBytes) = (%v, %v), want original response and nil error", overGot, overErr)
	}
	overRestored, overReadErr := io.ReadAll(overGot.Body)
	if overReadErr != nil || len(overRestored) != len(overBody) {
		t.Errorf("oversized 429 body read = (len %d, err %v), want (len %d, nil)", len(overRestored), overReadErr, len(overBody))
	}
	_ = overGot.Body.Close()

	// SSE-framed permanent 429 is unframed and re-typed as application/json.
	sseRes := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Content-Type": []string{"text/event-stream"}, "Content-Length": []string{"999"}},
		Body:       io.NopCloser(strings.NewReader("event: error\ndata: {\"error\":{\"code\":\"too_many_requests\",\"message\":\"Your project has exceeded its monthly spending cap.\"}}\n\n")),
	}
	_, sseErr := h.SDKInit(config.SDKConfiguration{Client: stubHookHTTPClient{res: sseRes}}).Client.Do(req)
	var sseAPIErr *apiHTTPError
	if !errors.As(sseErr, &sseAPIErr) || sseRes.Header.Get("Content-Type") != "application/json" || sseRes.Header.Get("Content-Length") != "" {
		t.Errorf("SSE 429 = (err %v, ct %q, cl %q), want *apiHTTPError with application/json and cleared Content-Length", sseErr, sseRes.Header.Get("Content-Type"), sseRes.Header.Get("Content-Length"))
	}
}

type failingReadCloser struct {
	prefix   string
	sent     bool
	readErr  error
	closeErr error
	closed   bool
}

func (f *failingReadCloser) Read(p []byte) (int, error) {
	if !f.sent && f.prefix != "" {
		f.sent = true
		n := copy(p, f.prefix)
		return n, nil
	}
	if f.readErr != nil {
		return 0, f.readErr
	}
	return 0, io.EOF
}

func (f *failingReadCloser) Close() error {
	f.closed = true
	return f.closeErr
}

func TestNormalizeBillingOrTierErrorPropagatesBodyErrorsAndPreservesNonNilRes(t *testing.T) {
	const partialPrefix = `{"error":`
	readBoom := errors.New("truncated body read")
	readBody := &failingReadCloser{prefix: partialPrefix, readErr: readBoom}
	readRes := &http.Response{
		StatusCode:    http.StatusPaymentRequired,
		ContentLength: 999,
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          readBody,
	}
	hook := &interactionErrorHook{}
	gotRes, gotErr := hook.AfterError(AfterErrorContext{HookContext: HookContext{OperationID: "ModelsList"}}, readRes, nil)
	if gotRes != readRes || !errors.Is(gotErr, readBoom) {
		t.Fatalf("AfterError(read error) = (%v, %v), want (original res, %v)", gotRes, gotErr, readBoom)
	}
	if !readBody.closed {
		t.Errorf("readBody.closed = false, want true")
	}
	if gotRes.ContentLength != int64(len(partialPrefix)) {
		t.Errorf("gotRes.ContentLength = %d, want %d", gotRes.ContentLength, len(partialPrefix))
	}
	partial, err := io.ReadAll(gotRes.Body)
	if err != nil || string(partial) != partialPrefix {
		t.Errorf("restored partial body = (%q, %v), want (%q, nil)", string(partial), err, partialPrefix)
	}

	// Once io.ReadAll has read the full body, a Close error must not discard
	// billing/tier classification or an otherwise valid HTTP error envelope.
	closeBoom := errors.New("body close failed")
	closeBody := &failingReadCloser{
		prefix:   `{"error":{"code":"payment_required","message":"Your prepayment credits are depleted."}}`,
		closeErr: closeBoom,
	}
	closeRes := &http.Response{
		StatusCode: http.StatusPaymentRequired,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       closeBody,
	}
	gotCloseRes, gotCloseErr := hook.AfterError(AfterErrorContext{HookContext: HookContext{OperationID: "ModelsList"}}, closeRes, nil)
	if gotCloseRes != nil {
		t.Fatalf("AfterError(classified body with close error) res = %v, want nil", gotCloseRes)
	}
	if !closeBody.closed {
		t.Errorf("closeBody.closed = false, want true")
	}
	var failEarly *FailEarly
	var closeAPIErr *apiHTTPError
	if !errors.As(gotCloseErr, &failEarly) || !errors.As(failEarly.Cause, &closeAPIErr) {
		t.Fatalf("AfterError(classified body with close error) err = %T %v, want *FailEarly wrapping *apiHTTPError", gotCloseErr, gotCloseErr)
	}
	if closeAPIErr.StatusCode != http.StatusPaymentRequired || !slices.Equal(closeAPIErr.CLIHints(), []string{depletedPrepayHint}) {
		t.Errorf("closeAPIErr = (status %d, hints %q), want (402, [%q])", closeAPIErr.StatusCode, closeAPIErr.CLIHints(), depletedPrepayHint)
	}

	const (
		unmatchedRaw  = `{"error":{"code":403,"message":"denied for blobstore:///bucket/secret","status":"PERMISSION_DENIED"}}`
		unmatchedWant = `{"error":{"code":403,"message":"denied for [internal-file-uri]","status":"PERMISSION_DENIED"}}`
	)
	unmatchedCloseRes := &http.Response{
		StatusCode:    http.StatusForbidden,
		ContentLength: int64(len(unmatchedRaw)),
		Header:        http.Header{"Content-Type": []string{"application/json"}},
		Body:          &failingReadCloser{prefix: unmatchedRaw, closeErr: closeBoom},
	}
	gotUnmatchedRes, gotUnmatchedErr := hook.AfterError(AfterErrorContext{HookContext: HookContext{OperationID: "ModelsList"}}, unmatchedCloseRes, nil)
	if gotUnmatchedRes != unmatchedCloseRes || gotUnmatchedErr != nil {
		t.Fatalf("AfterError(unmatched body with close error) = (%v, %v), want (original res, nil)", gotUnmatchedRes, gotUnmatchedErr)
	}
	if gotUnmatchedRes.ContentLength != int64(len(unmatchedWant)) {
		t.Errorf("gotUnmatchedRes.ContentLength = %d, want %d", gotUnmatchedRes.ContentLength, len(unmatchedWant))
	}
	unmatchedBody, err := io.ReadAll(gotUnmatchedRes.Body)
	if err != nil || string(unmatchedBody) != unmatchedWant {
		t.Errorf("gotUnmatchedRes body = (%q, %v), want (%q, nil)", string(unmatchedBody), err, unmatchedWant)
	}

	// nonRetryableQuotaClient likewise classifies a fully read permanent 429 even if Close fails.
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "https://example.com/v1beta/models", nil)
	if err != nil {
		t.Fatalf("http.NewRequestWithContext() failed: %v", err)
	}
	close429Body := &failingReadCloser{prefix: `{"error":{"code":"too_many_requests","message":"Your project has exceeded its monthly spending cap."}}`, closeErr: closeBoom}
	close429Res := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Content-Type": []string{"application/json"}, "Retry-After": []string{"60"}},
		Body:       close429Body,
	}
	got429Res, got429Err := New().SDKInit(config.SDKConfiguration{Client: stubHookHTTPClient{res: close429Res}}).Client.Do(req)
	var fast429Err *apiHTTPError
	if got429Res != nil || !errors.As(got429Err, &fast429Err) || !slices.Equal(fast429Err.CLIHints(), []string{monthlySpendCapHint}) {
		t.Errorf("Client.Do(permanent 429 with close error) = (%v, %v), want (nil, *apiHTTPError with monthlySpendCapHint)", got429Res, got429Err)
	}
	if !close429Body.closed {
		t.Errorf("Client.Do(permanent 429) did not close original response body")
	}

	// When both a non-nil response and an *apiHTTPError are passed, AfterError
	// keeps the response rather than short-circuiting as a nil-response transport error.
	existingErr := &apiHTTPError{StatusCode: http.StatusTooManyRequests, Body: "{}"}
	nonNilRes := &http.Response{
		StatusCode: http.StatusTooManyRequests,
		Header:     http.Header{"Content-Type": []string{"application/json"}},
		Body:       io.NopCloser(strings.NewReader(`{}`)),
	}
	keptRes, keptErr := hook.AfterError(AfterErrorContext{HookContext: HookContext{OperationID: "ModelsList"}}, nonNilRes, existingErr)
	if keptRes != nonNilRes || !errors.Is(keptErr, existingErr) {
		t.Errorf("AfterError(non-nil res, *apiHTTPError) = (%v, %v), want (nonNilRes, existingErr)", keptRes, keptErr)
	}
}

func TestSubscriptionAndPrepayMessageHelpers(t *testing.T) {
	tests := []struct {
		name             string
		lowerMsg         string
		wantSubscription bool
		wantDepleted     bool
	}{
		{
			name:             "prepayment_credits_depleted",
			lowerMsg:         "your prepayment credits are depleted.",
			wantSubscription: false,
			wantDepleted:     true,
		},
		{
			name:             "credits_depleted",
			lowerMsg:         "project credits are depleted; top up to continue.",
			wantSubscription: false,
			wantDepleted:     true,
		},
		{
			name:             "subscription_credits_depleted_excluded",
			lowerMsg:         "your ai ultra subscription credits are depleted for today.",
			wantSubscription: true,
			wantDepleted:     false,
		},
		{
			name:             "plan_limit",
			lowerMsg:         "monthly plan limit reached.",
			wantSubscription: true,
			wantDepleted:     false,
		},
		{
			name:             "non_depletion_prepay_message",
			lowerMsg:         "prepay is not enabled for this project.",
			wantSubscription: false,
			wantDepleted:     false,
		},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := IsSubscriptionQuotaMessage(tc.lowerMsg); got != tc.wantSubscription {
				t.Errorf("IsSubscriptionQuotaMessage(%q) = %v, want %v", tc.lowerMsg, got, tc.wantSubscription)
			}
			if got := IsDepletedPrepayMessage(tc.lowerMsg); got != tc.wantDepleted {
				t.Errorf("IsDepletedPrepayMessage(%q) = %v, want %v", tc.lowerMsg, got, tc.wantDepleted)
			}
		})
	}
}
