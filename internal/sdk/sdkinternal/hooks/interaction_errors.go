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

// Package hooks implements custom SDK request and response hooks for the Gemini API CLI.
package hooks

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"
)

var internalBlobstoreURIPattern = regexp.MustCompile(`blobstore:///[^\s"'\\]*[^\s"'\\:]`)

func sanitizeInteractionErrorBody(body []byte) []byte {
	return internalBlobstoreURIPattern.ReplaceAll(body, []byte("[internal-file-uri]"))
}

type interactionErrorHook struct{}

func (h *interactionErrorHook) BeforeRequest(hookCtx BeforeRequestContext, req *http.Request) (*http.Request, error) {
	if hookCtx.OperationID == "GetEnvironmentFiles" && req != nil && req.URL != nil && strings.HasSuffix(req.URL.Path, "/files/__gemini_cli_env_root__") {
		req.URL.Path = strings.TrimSuffix(req.URL.Path, "/__gemini_cli_env_root__")
		if req.URL.RawPath != "" {
			req.URL.RawPath = strings.TrimSuffix(req.URL.RawPath, "/__gemini_cli_env_root__")
		}
	}
	return req, nil
}

func (h *interactionErrorHook) AfterSuccess(hookCtx AfterSuccessContext, res *http.Response) (*http.Response, error) {
	return normalizeSingletonInteractionError(hookCtx.OperationID, res, nil)
}

func (h *interactionErrorHook) AfterError(hookCtx AfterErrorContext, res *http.Response, err error) (*http.Response, error) {
	originalRes := res
	res, normalizedErr := normalizeSingletonInteractionError(hookCtx.OperationID, res, err)
	var apiErr *apiHTTPError
	if originalRes != nil && res == nil && errors.As(normalizedErr, &apiErr) && apiErr.RawResponse == originalRes {
		return nil, &FailEarly{Cause: apiErr}
	}
	return res, normalizedErr
}

func normalizeSingletonInteractionError(operationID string, res *http.Response, err error) (*http.Response, error) {
	if !isInteractionOperation(operationID) || res == nil || res.StatusCode < http.StatusBadRequest || res.Body == nil || !isInteractionErrorContentType(res.Header.Get("Content-Type")) {
		return res, err
	}

	body, readErr := io.ReadAll(res.Body)
	closeErr := res.Body.Close()
	if readErr == nil {
		body = sanitizeInteractionErrorBody(body)
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	res.ContentLength = int64(len(body))
	if readErr != nil {
		if err != nil {
			return res, err
		}
		return res, readErr
	}
	if closeErr != nil {
		if err != nil {
			return res, err
		}
		return res, closeErr
	}

	if unframed, ok := unframeEventStreamError(body); ok {
		res.Body = io.NopCloser(bytes.NewReader(unframed))
		res.ContentLength = int64(len(unframed))
		res.Header.Set("Content-Type", "application/json")
		res.Header.Del("Content-Length")
		return hintedInteractionError(res, unframed, err)
	}

	var envelope []json.RawMessage
	if json.Unmarshal(body, &envelope) != nil || len(envelope) != 1 {
		if isEventStreamContentType(res.Header.Get("Content-Type")) {
			var payload struct {
				Error json.RawMessage `json:"error"`
			}
			if json.Unmarshal(body, &payload) == nil {
				rawErr := bytes.TrimSpace(payload.Error)
				if len(rawErr) > 0 && !bytes.Equal(rawErr, []byte("null")) {
					res.Header.Set("Content-Type", "application/json")
				}
			}
		}
		return hintedInteractionError(res, body, err)
	}

	var payload struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(envelope[0], &payload) != nil || len(payload.Error) == 0 || bytes.Equal(payload.Error, []byte("null")) {
		return res, err
	}

	return nil, &apiHTTPError{
		StatusCode:  res.StatusCode,
		Body:        string(body),
		RawResponse: res,
		Hints:       interactionErrorHints(res.StatusCode, envelope[0]),
	}
}

func hintedInteractionError(res *http.Response, body []byte, err error) (*http.Response, error) {
	hints := interactionErrorHints(res.StatusCode, body)
	if err != nil || len(hints) == 0 {
		return res, err
	}
	return nil, &apiHTTPError{
		StatusCode:  res.StatusCode,
		Body:        string(body),
		RawResponse: res,
		Hints:       hints,
	}
}

const (
	agenticVideoDisabledPrefix = "agentic video processing is not enabled"
	agenticVideoVersionHint    = "Agentic video processing is not available on this API version; retry with --api-version v1beta"
	agenticVideoModelHint      = "Choose a model that supports agentic video processing; see https://aistudio.google.com/docs/video-understanding"
)

func interactionErrorHints(statusCode int, body []byte) []string {
	if statusCode != http.StatusBadRequest {
		return nil
	}
	var document struct {
		Error struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &document) != nil {
		return nil
	}
	message := strings.ToLower(strings.TrimSpace(document.Error.Message))
	if !strings.HasPrefix(message, agenticVideoDisabledPrefix) {
		return nil
	}
	var hints []string
	if strings.Contains(message, "version") {
		hints = append(hints, agenticVideoVersionHint)
	}
	if strings.Contains(message, "model") || hints == nil {
		hints = append(hints, agenticVideoModelHint)
	}
	return hints
}

func isInteractionOperation(operationID string) bool {
	switch operationID {
	case "CreateInteraction", "getInteractionById", "deleteInteraction", "cancelInteractionById":
		return true
	default:
		return false
	}
}

func isInteractionErrorContentType(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && (mediaType == "application/json" || mediaType == "text/event-stream")
}

func isEventStreamContentType(contentType string) bool {
	mediaType, _, err := mime.ParseMediaType(contentType)
	return err == nil && mediaType == "text/event-stream"
}

var eventStreamLineEndings = strings.NewReplacer("\r\n", "\n", "\r", "\n")

func unframeEventStreamError(body []byte) ([]byte, bool) {
	stream := strings.TrimPrefix(string(body), "\uFEFF")
	for _, event := range strings.Split(eventStreamLineEndings.Replace(stream), "\n\n") {
		var data []string
		for _, line := range strings.Split(event, "\n") {
			if value, ok := strings.CutPrefix(line, "data:"); ok {
				data = append(data, strings.TrimPrefix(value, " "))
			}
		}
		if unframed, ok := extractErrorEnvelope([]byte(strings.Join(data, "\n"))); ok {
			return unframed, true
		}
	}
	return nil, false
}

func extractErrorEnvelope(payload []byte) ([]byte, bool) {
	var document struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(payload, &document) != nil {
		var envelope []json.RawMessage
		if json.Unmarshal(payload, &envelope) != nil || len(envelope) != 1 || json.Unmarshal(envelope[0], &document) != nil {
			return nil, false
		}
	}
	rawErr := bytes.TrimSpace(document.Error)
	if bytes.Equal(rawErr, []byte("null")) {
		return nil, false
	}
	var buf bytes.Buffer
	buf.WriteString(`{"error":`)
	if err := json.Compact(&buf, rawErr); err != nil {
		return nil, false
	}
	buf.WriteByte('}')
	return buf.Bytes(), true
}
