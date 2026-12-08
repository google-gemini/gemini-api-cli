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

package custom

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"math/rand/v2"
	"net"
	"net/http"
	"net/url"
	"runtime"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/google-gemini/gemini-api-cli/internal/client"
	"github.com/google-gemini/gemini-api-cli/internal/config"
	"github.com/google-gemini/gemini-api-cli/internal/flagutil"
	"github.com/google-gemini/gemini-api-cli/internal/output"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/operations"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/sdkerrors"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/retry"
	"github.com/google-gemini/gemini-api-cli/internal/sdk"
	"github.com/spf13/cobra"
)

const (
	maxRetryAfterSeconds = math.MaxInt64 / int64(time.Second)
	maxRetryAfterMillis  = math.MaxInt64 / int64(time.Millisecond)

	// Windows Winsock TCP reset / abort errnos (not aliased to POSIX syscall.ECONNRESET/ECONNABORTED).
	wsaeConnAborted syscall.Errno = 10053
	wsaeConnReset   syscall.Errno = 10054
)

var decideBlockedCodes = map[string]bool{
	"safety":             true,
	"prohibited_content": true,
	"blocklist":          true,
	"image_safety":       true,
	"content_blocked":    true,
	"jailbreak":          true,
	"model_armor":        true,
}

type decideClassifiedError struct {
	err            error
	classification output.Classification
}

func (e decideClassifiedError) Error() string                         { return e.err.Error() }
func (e decideClassifiedError) Unwrap() error                         { return e.err }
func (e decideClassifiedError) Classification() output.Classification { return e.classification }

// classifyDecideAPIError maps Decisions HTTP 400 safety-block codes to exit
// code 1 (api_error) with a non-retryable hint, without installing a global
// $.code probe that would promote unrelated Interactions error codes.
func classifyDecideAPIError(cmd *cobra.Command, err error) error {
	var sdkErr *sdkerrors.SDKDefaultError
	if !errors.As(err, &sdkErr) || sdkErr.StatusCode != http.StatusBadRequest {
		return err
	}
	var parsed map[string]any
	if decodeErr := decodeBodyJSON([]byte(sdkErr.Body), &parsed); decodeErr != nil || parsed == nil {
		return err
	}
	errObj := parsed
	if nested, ok := parsed["error"].(map[string]any); ok && nested != nil {
		errObj = nested
	}
	code, ok := errObj["code"].(string)
	if !ok || !decideBlockedCodes[code] {
		return err
	}
	base := output.Classify(cmd, err)
	base.Type = output.ErrorTypeAPI
	base.Reason = code
	base.Origin = output.ErrorOriginAPI
	base.Hints = []string{
		"The input or question was blocked by safety filters; sending the same request again will not succeed",
	}
	return decideClassifiedError{err: err, classification: base}
}

type decideRetryPolicy struct {
	enabled               bool
	maxRetries            int
	initialInterval       time.Duration
	maxInterval           time.Duration
	exponent              float64
	maxElapsedTime        time.Duration
	retryConnectionErrors bool
}

func defaultDecideRetryPolicy() decideRetryPolicy {
	return decideRetryPolicy{
		enabled:               true,
		maxRetries:            decideDefaultMaxRetry,
		initialInterval:       decideDefaultInitialMs * time.Millisecond,
		maxInterval:           decideDefaultMaxMs * time.Millisecond,
		exponent:              decideDefaultExponent,
		maxElapsedTime:        decideDefaultBudgetMs * time.Millisecond,
		retryConnectionErrors: true,
	}
}

func resolveDecideTimeout(cmd *cobra.Command) (time.Duration, error) {
	timeoutStr := ""
	if val, changed := flagutil.GetStringFlag(cmd, "timeout"); changed && val != "" {
		timeoutStr = val
	} else if val := config.GetString("timeout"); val != "" {
		timeoutStr = val
	}
	if timeoutStr == "" {
		return 0, nil
	}
	d, err := time.ParseDuration(timeoutStr)
	if err != nil {
		return 0, flagutil.WithCLIValidation(fmt.Errorf("invalid --timeout value %q: %w", timeoutStr, err))
	}
	if d <= 0 {
		return 0, flagutil.WithCLIValidation(fmt.Errorf("invalid --timeout value %q: must be a positive Go duration", timeoutStr))
	}
	return d, nil
}

// resolveDecideRetryPolicy resolves the Decisions-specific retry defaults
// (up to 4 retries, 500ms..8s backoff, 30s budget, connection retries enabled)
// layered under --no-retries, --retry-config, --retry-max-elapsed-time, and
// --retry-connection-errors.
func resolveDecideRetryPolicy(cmd *cobra.Command) (decideRetryPolicy, error) {
	policy := defaultDecideRetryPolicy()
	if isDryRun(cmd) {
		policy.enabled = false
		return policy, nil
	}
	if noRetries, changed := flagutil.GetBoolFlag(cmd, "no-retries"); changed {
		if noRetries {
			policy.enabled = false
			return policy, nil
		}
	} else if config.GetString("no-retries") == "true" {
		policy.enabled = false
		return policy, nil
	}

	configJSON := ""
	if val, changed := flagutil.GetStringFlag(cmd, "retry-config"); changed && val != "" {
		configJSON = val
	} else if val := config.GetString("retry-config"); val != "" {
		configJSON = val
	}
	if configJSON != "" {
		cfg := retry.Config{RetryConnectionErrors: true}
		if err := json.Unmarshal([]byte(configJSON), &cfg); err != nil {
			return policy, flagutil.WithCLIValidation(fmt.Errorf("invalid --retry-config JSON: %w", err))
		}
		switch cfg.Strategy {
		case "", "none":
			policy.enabled = false
			return policy, nil
		case "backoff", "attempt-count-backoff":
		default:
			return policy, flagutil.WithCLIValidation(fmt.Errorf("invalid --retry-config strategy %q (supported: backoff, attempt-count-backoff, none)", cfg.Strategy))
		}
		if cfg.MaxRetries != nil {
			policy.maxRetries = max(*cfg.MaxRetries, 0)
		}
		if cfg.Backoff != nil {
			if cfg.Backoff.InitialInterval > 0 {
				policy.initialInterval = time.Duration(cfg.Backoff.InitialInterval) * time.Millisecond
			}
			if cfg.Backoff.MaxInterval > 0 {
				policy.maxInterval = time.Duration(cfg.Backoff.MaxInterval) * time.Millisecond
			}
			if cfg.Backoff.Exponent > 0 {
				policy.exponent = cfg.Backoff.Exponent
			}
			if cfg.Backoff.MaxElapsedTime > 0 {
				policy.maxElapsedTime = time.Duration(cfg.Backoff.MaxElapsedTime) * time.Millisecond
			}
		}
		policy.retryConnectionErrors = cfg.RetryConnectionErrors
		return policy, nil
	}

	maxElapsedStr := ""
	if val, changed := flagutil.GetStringFlag(cmd, "retry-max-elapsed-time"); changed && val != "" {
		maxElapsedStr = val
	} else if val := config.GetString("retry-max-elapsed-time"); val != "" {
		maxElapsedStr = val
	}
	if maxElapsedStr != "" {
		dur, err := time.ParseDuration(maxElapsedStr)
		if err != nil {
			return policy, flagutil.WithCLIValidation(fmt.Errorf("invalid --retry-max-elapsed-time value %q: %w", maxElapsedStr, err))
		}
		if dur <= 0 {
			policy.enabled = false
			return policy, nil
		}
		policy.maxElapsedTime = dur
	}
	if retryConn, changed := flagutil.GetBoolFlag(cmd, "retry-connection-errors"); changed {
		policy.retryConnectionErrors = retryConn
	} else if val := strings.ToLower(strings.TrimSpace(config.GetString("retry-connection-errors"))); val == "true" || val == "false" {
		policy.retryConnectionErrors = val == "true"
	}
	return policy, nil
}

func remainingRetryBudget(ctx context.Context, start time.Time, maxElapsed time.Duration) time.Duration {
	remaining := maxElapsed - time.Since(start)
	if deadline, ok := ctx.Deadline(); ok {
		if until := time.Until(deadline); until < remaining {
			remaining = until
		}
	}
	return remaining
}

func callDecideWithRetry(
	ctx context.Context,
	s *sdk.GeminiAPI,
	req operations.CreateDecisionRequest,
	opts []operations.Option,
	policy decideRetryPolicy,
	bufferRawBody bool,
) (*operations.CreateDecisionResponse, error) {
	start := time.Now()
	for attempt := 0; ; attempt++ {
		res, err := s.Decisions.Create(ctx, req, opts...)
		if err == nil && bufferRawBody && res != nil && res.HTTPMeta.Response != nil && res.HTTPMeta.Response.Body != nil {
			// Buffer raw body inside the retry loop so mid-body disconnects under
			// -o json / --jq retry the same way as deserialized formats.
			raw, readErr := io.ReadAll(res.HTTPMeta.Response.Body)
			_ = res.HTTPMeta.Response.Body.Close()
			if readErr != nil {
				err = fmt.Errorf("error reading response body: %w", readErr)
				res = nil
			} else {
				res.HTTPMeta.Response.Body = io.NopCloser(bytes.NewReader(raw))
			}
		}
		if err == nil {
			return res, nil
		}
		if !policy.enabled || attempt >= policy.maxRetries {
			return nil, err
		}
		retryable, retryAfter := classifyDecideRetry(ctx, err, policy.retryConnectionErrors)
		if !retryable || ctx.Err() != nil {
			return nil, err
		}
		remaining := remainingRetryBudget(ctx, start, policy.maxElapsedTime)
		if remaining <= 0 {
			return nil, err
		}
		var wait time.Duration
		if retryAfter > 0 {
			if retryAfter >= remaining {
				return nil, err
			}
			wait = retryAfter
		} else {
			wait = decideBackoffDuration(policy, attempt)
			if wait >= remaining {
				return nil, err
			}
		}
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		case <-timer.C:
		}
	}
}

func classifyDecideRetry(ctx context.Context, err error, retryConn bool) (retryable bool, retryAfter time.Duration) {
	if err == nil || ctx.Err() != nil {
		return false, 0
	}
	var refused *client.RedirectRefusedError
	if errors.As(err, &refused) {
		return false, 0
	}
	var sdkErr *sdkerrors.SDKDefaultError
	if errors.As(err, &sdkErr) {
		code := sdkErr.StatusCode
		if code == http.StatusRequestTimeout || code == http.StatusTooManyRequests || (code >= 500 && code <= 599) {
			return true, parseRetryAfter(sdkErr.RawResponse)
		}
		return false, 0
	}
	if !retryConn {
		return false, 0
	}
	if errors.Is(err, context.Canceled) {
		return false, 0
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, net.ErrClosed) ||
		errors.Is(err, syscall.EPIPE) || errors.Is(err, syscall.ECONNRESET) || errors.Is(err, syscall.ECONNABORTED) ||
		isWinsockResetErrno(runtime.GOOS, err) || errors.Is(err, context.DeadlineExceeded) {
		return true, 0
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) && (urlErr.Timeout() || urlErr.Temporary()) {
		return true, 0
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return true, 0
	}
	// Match HTTP/2 transport connection drops and server stream resets.
	msg := err.Error()
	if strings.Contains(msg, "http2: client connection lost") ||
		strings.Contains(msg, "http2: server sent GOAWAY") ||
		strings.Contains(msg, "stream error:") {
		return true, 0
	}
	return false, 0
}

func isWinsockResetErrno(goos string, err error) bool {
	if goos != "windows" {
		return false
	}
	var errno syscall.Errno
	return errors.As(err, &errno) && (errno == wsaeConnReset || errno == wsaeConnAborted)
}

func parseRetryAfter(res *http.Response) time.Duration {
	if res == nil {
		return 0
	}
	if rawMs := strings.TrimSpace(res.Header.Get("Retry-After-Ms")); rawMs != "" {
		if ms, err := strconv.ParseInt(rawMs, 10, 64); err == nil && ms > 0 {
			if ms >= maxRetryAfterMillis {
				return time.Duration(math.MaxInt64)
			}
			return time.Duration(ms) * time.Millisecond
		}
	}
	raw := strings.TrimSpace(res.Header.Get("Retry-After"))
	if raw == "" {
		return 0
	}
	if secs, err := strconv.ParseInt(raw, 10, 64); err == nil {
		if secs <= 0 {
			return 0
		}
		if secs >= maxRetryAfterSeconds {
			return time.Duration(math.MaxInt64)
		}
		return time.Duration(secs) * time.Second
	}
	if t, err := http.ParseTime(raw); err == nil {
		if delta := time.Until(t); delta > 0 {
			return delta
		}
		return 0
	}
	if t, err := time.Parse(time.RFC1123Z, raw); err == nil {
		if delta := time.Until(t); delta > 0 {
			return delta
		}
		return 0
	}
	return 0
}

func decideBackoffDuration(policy decideRetryPolicy, attempt int) time.Duration {
	base := float64(policy.initialInterval) * math.Pow(policy.exponent, float64(attempt))
	// Full jitter down by up to 25% to avoid synchronized retries.
	base *= 1 - (rand.Float64() * 0.25)
	if base <= 0 {
		base = float64(policy.initialInterval)
	}
	if policy.maxInterval > 0 && base > float64(policy.maxInterval) {
		base = float64(policy.maxInterval)
	}
	return time.Duration(base)
}
