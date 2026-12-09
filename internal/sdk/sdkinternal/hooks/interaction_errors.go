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
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"strings"

	"github.com/google-gemini/gemini-api-cli/internal/sdk/sdkinternal/config"
)

var (
	internalBlobstoreURIPattern = regexp.MustCompile(`blobstore:///[^\s"'\\]*[^\s"'\\:]`)
	verifyProjectURLPattern     = regexp.MustCompile(`https://aistudio\.google\.com/verify\?project=[0-9]+`)
)

const maxRetryInspectBodyBytes = 1 << 20

func sanitizeInteractionErrorBody(body []byte) []byte {
	return internalBlobstoreURIPattern.ReplaceAll(body, []byte("[internal-file-uri]"))
}

type interactionErrorHook struct{}

func (h *interactionErrorHook) SDKInit(cfg config.SDKConfiguration) config.SDKConfiguration {
	if cfg.Client != nil {
		if _, ok := cfg.Client.(nonRetryableQuotaClient); !ok {
			cfg.Client = nonRetryableQuotaClient{inner: cfg.Client}
		}
	}
	return cfg
}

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
	var prebuilt *apiHTTPError
	if res == nil && errors.As(err, &prebuilt) {
		return nil, &FailEarly{Cause: prebuilt}
	}
	originalRes := res
	res, normalizedErr := normalizeSingletonInteractionError(hookCtx.OperationID, res, err)
	var apiErr *apiHTTPError
	if originalRes != nil && res == nil && errors.As(normalizedErr, &apiErr) && apiErr.RawResponse == originalRes {
		return nil, &FailEarly{Cause: apiErr}
	}
	return res, normalizedErr
}

// nonRetryableQuotaClient short-circuits SDK 429 retry loops for permanent
// quota and billing rejections (Free Tier zero-limit models and monthly spend
// caps), which include Retry-After headers on the wire even though retrying
// cannot succeed. Transient rate-limit 429s pass through untouched for retry.
type nonRetryableQuotaClient struct {
	inner config.HTTPClient
}

func (c nonRetryableQuotaClient) Do(req *http.Request) (*http.Response, error) {
	res, err := c.inner.Do(req)
	if err != nil || res == nil || res.StatusCode != http.StatusTooManyRequests || res.Body == nil {
		return res, err
	}
	if !isInteractionErrorContentType(res.Header.Get("Content-Type")) {
		return res, nil
	}

	origBody := res.Body
	head, readErr := io.ReadAll(io.LimitReader(origBody, maxRetryInspectBodyBytes+1))
	if readErr != nil || len(head) > maxRetryInspectBodyBytes {
		res.Body = struct {
			io.Reader
			io.Closer
		}{
			Reader: io.MultiReader(bytes.NewReader(head), origBody),
			Closer: origBody,
		}
		return res, nil
	}
	_ = origBody.Close()
	body := sanitizeInteractionErrorBody(head)
	res.Body = io.NopCloser(bytes.NewReader(body))
	res.ContentLength = int64(len(body))

	if apiErr, ok := billingTierError(res, body, true); ok {
		return nil, apiErr
	}
	return res, nil
}

func normalizeSingletonInteractionError(operationID string, res *http.Response, err error) (*http.Response, error) {
	if res == nil || res.StatusCode < http.StatusBadRequest || res.Body == nil || !isInteractionErrorContentType(res.Header.Get("Content-Type")) {
		return res, err
	}
	if !isInteractionOperation(operationID) {
		return normalizeBillingOrTierError(res, err)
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

	single, ok := unwrapSingletonErrorBody(body)
	if !ok {
		if isEventStreamContentType(res.Header.Get("Content-Type")) && hasNonNullErrorField(body) {
			res.Header.Set("Content-Type", "application/json")
		}
		return hintedInteractionError(res, body, err)
	}

	match := matchInteractionErrorHints(res.StatusCode, single)
	return nil, &apiHTTPError{
		StatusCode:    res.StatusCode,
		Body:          string(body),
		RawResponse:   res,
		Hints:         match.hints,
		OmitTypeHints: match.omitTypeHints,
	}
}

func normalizeBillingOrTierError(res *http.Response, err error) (*http.Response, error) {
	if err != nil || !isBillingOrTierStatus(res.StatusCode) {
		return res, err
	}
	body, readErr := io.ReadAll(res.Body)
	_ = res.Body.Close()
	if readErr == nil {
		body = sanitizeInteractionErrorBody(body)
	}
	res.Body = io.NopCloser(bytes.NewReader(body))
	res.ContentLength = int64(len(body))
	if readErr != nil {
		return res, readErr
	}
	if apiErr, ok := billingTierError(res, body, false); ok {
		return nil, apiErr
	}
	return res, nil
}

func billingTierError(res *http.Response, body []byte, requireFailFast bool) (*apiHTTPError, bool) {
	payload := body
	errBody := body
	unframedSSE := false
	if unframed, ok := unframeEventStreamError(body); ok {
		payload = unframed
		errBody = unframed
		unframedSSE = true
	} else if single, ok := unwrapSingletonErrorBody(body); ok {
		payload = single
	}

	match := classifyBillingOrTierError(res.StatusCode, payload)
	if len(match.hints) == 0 || (requireFailFast && !match.failFast) {
		return nil, false
	}
	if unframedSSE {
		res.Body = io.NopCloser(bytes.NewReader(errBody))
		res.ContentLength = int64(len(errBody))
		res.Header.Set("Content-Type", "application/json")
		res.Header.Del("Content-Length")
	}
	return &apiHTTPError{
		StatusCode:    res.StatusCode,
		Body:          string(errBody),
		RawResponse:   res,
		Hints:         match.hints,
		OmitTypeHints: match.omitTypeHints,
	}, true
}

func isBillingOrTierStatus(statusCode int) bool {
	switch statusCode {
	case http.StatusBadRequest, http.StatusPaymentRequired, http.StatusForbidden, http.StatusTooManyRequests:
		return true
	default:
		return false
	}
}

func unwrapSingletonErrorBody(body []byte) (json.RawMessage, bool) {
	var envelope []json.RawMessage
	if json.Unmarshal(body, &envelope) != nil || len(envelope) != 1 {
		return nil, false
	}
	if !hasNonNullErrorField(envelope[0]) {
		return nil, false
	}
	return envelope[0], true
}

func hasNonNullErrorField(body []byte) bool {
	var payload struct {
		Error json.RawMessage `json:"error"`
	}
	if json.Unmarshal(body, &payload) != nil {
		return false
	}
	rawErr := bytes.TrimSpace(payload.Error)
	return len(rawErr) > 0 && !bytes.Equal(rawErr, []byte("null"))
}

func hintedInteractionError(res *http.Response, body []byte, err error) (*http.Response, error) {
	match := matchInteractionErrorHints(res.StatusCode, body)
	if err != nil || len(match.hints) == 0 {
		return res, err
	}
	return nil, &apiHTTPError{
		StatusCode:    res.StatusCode,
		Body:          string(body),
		RawResponse:   res,
		Hints:         match.hints,
		OmitTypeHints: match.omitTypeHints,
	}
}

type errorHintMatch struct {
	hints         []string
	omitTypeHints bool
	failFast      bool
}

const (
	agenticVideoDisabledPrefix = "agentic video processing is not enabled"
	agenticVideoVersionHint    = "Agentic video processing is not available on this API version; retry with --api-version v1beta"
	agenticVideoModelHint      = "Choose a model that supports agentic video processing; see https://aistudio.google.com/docs/video-understanding"

	freeTierZeroQuotaHint          = "This model requires a Paid API key (Free Tier quota limit is 0). Add billing at https://aistudio.google.com/spend"
	freeTierModelFallbackHint      = `Or try a Free Tier model: gemini-api generate -m gemini-4-hydrogen "Hello from Gemini"`
	monthlySpendCapHint            = "Monthly spending cap reached — raise your cap or review spend at https://aistudio.google.com/spend"
	depletedPrepayHint             = "Prepay credits are depleted — top up your Prepay balance at https://aistudio.google.com/spend"
	paymentRequiredHint            = "Payment is required for this project — review billing or Prepay balance at https://aistudio.google.com/spend"
	billedOnlyRegionHint           = "The Gemini API Free Tier is not available in your country — enable billing on your project at https://aistudio.google.com/spend"
	projectFreeTierUnavailableHint = "The Gemini API Free Tier is not available for this project — enable billing at https://aistudio.google.com/spend to upgrade to the Paid Tier"
	billingDelinquentHint          = "Your billing account has an outstanding balance — update payment details or review billing at https://aistudio.google.com/spend"
	projectVerificationHint        = "Verify your project in Google AI Studio at https://aistudio.google.com/api-keys, or enable billing at https://aistudio.google.com/spend"
	accountVerificationHint        = "Verify your account in Google AI Studio at https://aistudio.google.com/verify-account (or visit https://aistudio.google.com/api-keys), then retry"
	billingSpendURL                = "https://aistudio.google.com/spend"
	freeTierVerificationReason     = "FREE_TIER_VERIFICATION_REQUIRED"
	accountVerificationReason      = "ACCOUNT_VERIFICATION_REQUIRED"
)

func matchInteractionErrorHints(statusCode int, body []byte) errorHintMatch {
	if match := classifyBillingOrTierError(statusCode, body); len(match.hints) > 0 {
		return match
	}
	if statusCode != http.StatusBadRequest {
		return errorHintMatch{}
	}
	doc, ok := parseAPIErrorEnvelope(body)
	if !ok {
		return errorHintMatch{}
	}
	message := strings.ToLower(doc.message)
	if !strings.HasPrefix(message, agenticVideoDisabledPrefix) {
		return errorHintMatch{}
	}
	var hints []string
	if strings.Contains(message, "version") {
		hints = append(hints, agenticVideoVersionHint)
	}
	if strings.Contains(message, "model") || hints == nil {
		hints = append(hints, agenticVideoModelHint)
	}
	return errorHintMatch{hints: hints}
}

type apiErrorEnvelope struct {
	code    string
	status  string
	message string
	details []apiErrorDetail
}

type apiErrorDetail struct {
	Reason     string              `json:"reason"`
	Violations []apiQuotaViolation `json:"violations"`
}

type apiQuotaViolation struct {
	QuotaValue json.RawMessage `json:"quotaValue"`
}

func parseAPIErrorEnvelope(body []byte) (apiErrorEnvelope, bool) {
	var raw struct {
		Error struct {
			Code    any              `json:"code"`
			Status  string           `json:"status"`
			Message string           `json:"message"`
			Details []apiErrorDetail `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(body, &raw) != nil {
		return apiErrorEnvelope{}, false
	}
	code, _ := raw.Error.Code.(string)
	env := apiErrorEnvelope{
		code:    strings.TrimSpace(code),
		status:  strings.TrimSpace(raw.Error.Status),
		message: strings.TrimSpace(raw.Error.Message),
		details: raw.Error.Details,
	}
	if env.code == "" && env.status == "" && env.message == "" && len(env.details) == 0 {
		return apiErrorEnvelope{}, false
	}
	return env, true
}

func (e apiErrorEnvelope) hasDetailReason(reason string) bool {
	for _, d := range e.details {
		if strings.EqualFold(strings.TrimSpace(d.Reason), reason) {
			return true
		}
	}
	return false
}

// classifyBillingOrTierError recognizes non-retryable Free Tier, billing, spend
// cap, Prepay, regional billing, and verification errors so the CLI replaces
// misleading generic retry/dry-run hints with specific Google AI Studio links.
func classifyBillingOrTierError(statusCode int, body []byte) errorHintMatch {
	doc, ok := parseAPIErrorEnvelope(body)
	if !ok {
		return errorHintMatch{}
	}
	lowerMsg := strings.ToLower(doc.message)
	lowerCode := strings.ToLower(doc.code)

	switch statusCode {
	case http.StatusTooManyRequests:
		if strings.Contains(lowerMsg, "prepayment credits are depleted") && !IsSubscriptionQuotaMessage(lowerMsg) {
			return errorHintMatch{
				hints:         []string{depletedPrepayHint},
				omitTypeHints: true,
				failFast:      true,
			}
		}
		if strings.Contains(lowerMsg, "exceeded its monthly spending cap") {
			return errorHintMatch{
				hints:         []string{monthlySpendCapHint},
				omitTypeHints: true,
				failFast:      true,
			}
		}
		if isZeroQuotaLimitError(lowerMsg, doc.details) {
			return errorHintMatch{
				hints:         []string{freeTierZeroQuotaHint, freeTierModelFallbackHint},
				omitTypeHints: true,
				failFast:      true,
			}
		}

	case http.StatusPaymentRequired:
		if IsDepletedPrepayMessage(lowerMsg) {
			return errorHintMatch{
				hints:         []string{depletedPrepayHint},
				omitTypeHints: true,
				failFast:      true,
			}
		}
		if lowerCode == "payment_required" && !IsSubscriptionQuotaMessage(lowerMsg) {
			return errorHintMatch{
				hints:         []string{paymentRequiredHint},
				omitTypeHints: true,
				failFast:      true,
			}
		}

	case http.StatusBadRequest:
		if strings.Contains(lowerMsg, "free tier is not available in your country") {
			return errorHintMatch{
				hints:         []string{billedOnlyRegionHint},
				omitTypeHints: true,
				failFast:      true,
			}
		}

	case http.StatusForbidden:
		if strings.Contains(lowerMsg, "must be verified before it can use the gemini api free tier") {
			if doc.hasDetailReason(freeTierVerificationReason) {
				// Leave ErrorInfo-carrying responses to the overlay rule table.
				return errorHintMatch{}
			}
			hint := projectVerificationHint
			if verifyURL := verifyProjectURLPattern.FindString(doc.message); verifyURL != "" {
				hint = fmt.Sprintf("Verify your project in Google AI Studio at %s, or enable billing at %s", verifyURL, billingSpendURL)
			}
			return errorHintMatch{
				hints:         []string{hint},
				omitTypeHints: true,
				failFast:      true,
			}
		}
		if strings.Contains(lowerMsg, "account must be verified before it can continue using the gemini api") {
			if doc.hasDetailReason(accountVerificationReason) {
				return errorHintMatch{}
			}
			return errorHintMatch{
				hints:         []string{accountVerificationHint},
				omitTypeHints: true,
				failFast:      true,
			}
		}
		if strings.Contains(lowerMsg, "free tier is not available for this project") {
			return errorHintMatch{
				hints:         []string{projectFreeTierUnavailableHint},
				omitTypeHints: true,
				failFast:      true,
			}
		}
		if strings.Contains(lowerMsg, "billing account has an outstanding balance") {
			return errorHintMatch{
				hints:         []string{billingDelinquentHint},
				omitTypeHints: true,
				failFast:      true,
			}
		}
	}

	return errorHintMatch{}
}

func isZeroQuotaLimitError(lowerMsg string, details []apiErrorDetail) bool {
	// Exclude transient throttles, duplicate-payload velocity limits, global QPS
	// spikes, and 10-minute spend-cap guardrails, which are all retryable.
	for _, transient := range []string{
		"spending cap",
		"spend cap",
		"spend-based rate limit",
		"identical or near-identical",
		"global per-model qps",
		"overloaded",
		"high demand",
	} {
		if strings.Contains(lowerMsg, transient) {
			return false
		}
	}

	sawZero, sawPositive := scanMessageQuotaLimits(lowerMsg)
	if sawPositive {
		return false
	}
	if sawZero {
		return true
	}

	// Interactions zero-quota errors (including quotas with hidden numeric
	// limits) append "Please upgrade your tier..." without "Please retry...".
	// Non-zero rate limits always include "Please retry in <d> or upgrade..." or
	// "Please retry later or upgrade...".
	if strings.Contains(lowerMsg, "upgrade your tier") && !strings.Contains(lowerMsg, "please retry") {
		return true
	}

	return hasOnlyZeroQuotaViolations(details)
}

// scanMessageQuotaLimits inspects all "limit: <number>" tokens in a lowercased
// error message and reports whether zero and/or positive numeric limits appear.
func scanMessageQuotaLimits(lowerMsg string) (sawZero, sawPositive bool) {
	const marker = "limit: "
	rest := lowerMsg
	for {
		_, after, found := strings.Cut(rest, marker)
		if !found {
			return sawZero, sawPositive
		}
		rest = after
		if len(after) == 0 || after[0] < '0' || after[0] > '9' {
			continue
		}
		i := 0
		nonZero := false
		for i < len(after) && ((after[i] >= '0' && after[i] <= '9') || after[i] == '.') {
			if after[i] >= '1' && after[i] <= '9' {
				nonZero = true
			}
			i++
		}
		// Reject trailing decimal dots like "limit: 0." when followed by digits
		// (already consumed above); a sentence-ending "limit: 0." has nonZero=false.
		if nonZero {
			sawPositive = true
		} else {
			sawZero = true
		}
	}
}

func hasOnlyZeroQuotaViolations(details []apiErrorDetail) bool {
	sawZero := false
	for _, d := range details {
		for _, v := range d.Violations {
			raw := strings.Trim(strings.TrimSpace(string(v.QuotaValue)), `"`)
			if raw == "" || raw == "null" {
				continue
			}
			if raw == "0" {
				sawZero = true
				continue
			}
			return false
		}
	}
	return sawZero
}

// IsSubscriptionQuotaMessage reports whether a lowercased API error message
// describes a consumer subscription or plan limit rather than API billing or
// Prepay quota.
func IsSubscriptionQuotaMessage(lowerMsg string) bool {
	for _, marker := range []string{"in third-party apps", "ai pro", "ai ultra", "subscription", "plan limit"} {
		if strings.Contains(lowerMsg, marker) {
			return true
		}
	}
	return false
}

// IsDepletedPrepayMessage reports whether a lowercased API error message
// indicates that a project's Prepay credit balance is depleted.
func IsDepletedPrepayMessage(lowerMsg string) bool {
	if IsSubscriptionQuotaMessage(lowerMsg) {
		return false
	}
	return strings.Contains(lowerMsg, "prepayment credits are depleted") || strings.Contains(lowerMsg, "credits are depleted")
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
