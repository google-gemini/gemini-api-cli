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

package contract_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	contractAPIKeysURL = "https://aistudio.google.com/api-keys"
	contractBillingURL = "https://aistudio.google.com/spend"
)

// nonCIEnv clears ambient CI environment variables so tests behave identically
// on developer workstations, Blaze sandboxes, and GitHub Actions runners.
func nonCIEnv(extra map[string]string) map[string]string {
	env := map[string]string{
		"GEMINI_NO_KEYRING": "true",
		"CI":                "",
		"GITHUB_ACTIONS":    "",
		"GITLAB_CI":         "",
		"BUILDKITE":         "",
		"JENKINS_URL":       "",
		"CLOUD_BUILD":       "",
	}
	for k, v := range extra {
		env[k] = v
	}
	return env
}

func availableCommandNames(helpOut string) []string {
	var names []string
	inSection := false
	for _, line := range strings.Split(helpOut, "\n") {
		if line == "Available Commands:" {
			inSection = true
			continue
		}
		if !inSection {
			continue
		}
		if strings.TrimSpace(line) == "" {
			break
		}
		if fields := strings.Fields(line); len(fields) > 0 {
			names = append(names, fields[0])
		}
	}
	return names
}

func TestAuthLoginHelpUsageAndDirectCredentialDelegation(t *testing.T) {
	home := t.TempDir()
	env := nonCIEnv(nil)

	for _, args := range [][]string{{"auth"}, {"auth", "login"}, {"auth", "whoami"}, {"auth", "logout"}} {
		name := strings.Join(args, "_")
		t.Run(name, func(t *testing.T) {
			res := runCLI(t, home, env, append(args, "--help")...)
			if res.err != nil {
				t.Fatalf("%v --help failed: %v\nstderr: %s", args, res.err, res.stderr)
			}
			if n := helpLines(res.stdout); n > 40 {
				t.Errorf("%v --help is %d lines, want <= 40:\n%s", args, n, res.stdout)
			}
			for _, footer := range []string{helpMachineLine, helpGlobalsLine} {
				if !strings.Contains(res.stdout, footer) {
					t.Errorf("%v --help missing %q:\n%s", args, footer, res.stdout)
				}
			}
			switch name {
			case "auth":
				if strings.Contains(res.stdout, "Subcommands:") {
					t.Errorf("auth --help still contains duplicated Subcommands block:\n%s", res.stdout)
				}
				if got := availableCommandNames(res.stdout); strings.Join(got, ",") != "login,logout,whoami" {
					t.Errorf("auth --help Available Commands = %v, want [login logout whoami]:\n%s", got, res.stdout)
				}
			case "auth_login":
				for _, want := range []string{
					contractAPIKeysURL,
					"Settings Flags:",
					"--api-key string",
					"--access-token string",
					"See also: gemini-api configure · gemini-api whoami · gemini-api auth logout",
				} {
					if !strings.Contains(res.stdout, want) {
						t.Errorf("auth login --help missing %q:\n%s", want, res.stdout)
					}
				}
			}
		})
	}

	rootHelp := runCLI(t, home, env, "--help")
	if rootHelp.err != nil || !strings.Contains(rootHelp.stdout, "Run: gemini-api auth login") {
		t.Errorf("--help = (err %v), want Get started pointing to gemini-api auth login:\n%s", rootHelp.err, rootHelp.stdout)
	}

	rootUsage := runCLI(t, home, env, "--usage")
	if rootUsage.err != nil {
		t.Fatalf("--usage failed: %v\nstderr: %s", rootUsage.err, rootUsage.stderr)
	}
	for _, want := range []string{"Run: gemini-api auth login", `cmd "auth"`, `cmd "login" help="Get a Gemini API key in Google AI Studio or store credentials"`} {
		if !strings.Contains(rootUsage.stdout, want) {
			t.Errorf("--usage missing %q", want)
		}
	}

	loginUsage := runCLI(t, home, env, "auth", "login", "--usage")
	if loginUsage.err != nil {
		t.Fatalf("auth login --usage failed: %v\nstderr: %s", loginUsage.err, loginUsage.stderr)
	}
	for _, want := range []string{`cmd "login"`, `flag "--api-key <api_key>"`, `flag "--access-token <access_token>"`} {
		if !strings.Contains(loginUsage.stdout, want) {
			t.Errorf("auth login --usage missing %q:\n%s", want, loginUsage.stdout)
		}
	}

	// Explicit --api-key and --access-token delegate unchanged to the generated
	// auth login handler (including in CI, --agent-mode, and root-flag position)
	// without issuing any network verification call.
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusUnauthorized)
	}))
	t.Cleanup(srv.Close)

	login := runCLI(t, home, nonCIEnv(map[string]string{"CI": "true"}),
		"--server-url", srv.URL, "auth", "login", "--api-key", "AIzaSyDirectLoginKey1234567890ab", "-o", "json")
	if login.err != nil {
		t.Fatalf("auth login --api-key failed: %v\nstderr: %s", login.err, login.stderr)
	}
	whoami := runCLI(t, home, env, "auth", "whoami", "-o", "json")
	if whoami.err != nil || !strings.Contains(whoami.stdout, "AI******ab") {
		t.Fatalf("auth whoami = (err %v, stdout %q), want masked saved key", whoami.err, whoami.stdout)
	}

	// Root-position --api-key and --access-token also delegate directly.
	rootFlagLogin := runCLI(t, home, env,
		"--server-url", srv.URL, "--api-key", "AIzaSyRootPositionKey123456789xy", "auth", "login", "--agent-mode", "-o", "json")
	if rootFlagLogin.err != nil {
		t.Fatalf("--api-key auth login failed: %v\nstderr: %s", rootFlagLogin.err, rootFlagLogin.stderr)
	}
	tokenLogin := runCLI(t, home, env,
		"--server-url", srv.URL, "auth", "login", "--access-token", "ya29.DirectAccessToken12345678zz", "-o", "json")
	if tokenLogin.err != nil {
		t.Fatalf("auth login --access-token failed: %v\nstderr: %s", tokenLogin.err, tokenLogin.stderr)
	}
	whoamiBoth := runCLI(t, home, env, "auth", "whoami", "-o", "json")
	if whoamiBoth.err != nil || !strings.Contains(whoamiBoth.stdout, "AI******xy") || !strings.Contains(whoamiBoth.stdout, "ya******zz") {
		t.Fatalf("auth whoami after key+token = (err %v, stdout %q), want both masked credentials", whoamiBoth.err, whoamiBoth.stdout)
	}
	if hits.Load() != 0 {
		t.Errorf("direct flag auth login issued %d HTTP requests, want 0", hits.Load())
	}

	logout := runCLI(t, home, env, "auth", "logout", "-o", "json")
	if logout.err != nil {
		t.Fatalf("auth logout failed: %v\nstderr: %s", logout.err, logout.stderr)
	}
	var logoutPayload map[string]any
	if err := json.Unmarshal([]byte(logout.stdout), &logoutPayload); err != nil || logoutPayload["cleared"] != true {
		t.Fatalf("auth logout JSON = (%#v, err %v), want cleared=true (raw: %q)", logoutPayload, err, logout.stdout)
	}
}

func TestAuthLoginDryRunContract(t *testing.T) {
	t.Run("guided_flow_human_and_machine", func(t *testing.T) {
		home := t.TempDir()
		human := runCLI(t, home, nonCIEnv(nil), "auth", "login", "--dry-run")
		if human.err != nil || human.stdout != "" || !strings.HasPrefix(human.stderr, "[DRY-RUN] ") || !strings.Contains(human.stderr, contractAPIKeysURL) {
			t.Errorf("auth login --dry-run = (err %v, stdout %q, stderr %q), want [DRY-RUN] on stderr only", human.err, human.stdout, human.stderr)
		}

		for _, tc := range []struct {
			name string
			args []string
			env  map[string]string
		}{
			{name: "json", args: []string{"auth", "login", "--dry-run", "-o", "json"}},
			{name: "jq", args: []string{"auth", "login", "--dry-run", "--jq", ".signup_url"}},
			{name: "agent_mode", args: []string{"auth", "login", "--dry-run", "--agent-mode"}},
			{name: "ci_json", args: []string{"auth", "login", "--dry-run", "-o", "json"}, env: map[string]string{"CI": "true"}},
		} {
			machine := runCLI(t, home, nonCIEnv(tc.env), tc.args...)
			if machine.err != nil || machine.stderr != "" {
				t.Fatalf("%s = (err %v, stderr %q), want exit 0 empty stderr", tc.name, machine.err, machine.stderr)
			}
			var got map[string]any
			if err := json.Unmarshal([]byte(strings.TrimSpace(machine.stdout)), &got); err != nil {
				t.Fatalf("%s json.Unmarshal(%q) failed: %v", tc.name, machine.stdout, err)
			}
			if got["dry_run"] != true || got["local"] != true || got["command"] != "gemini-api auth login" || got["signup_url"] != contractAPIKeysURL {
				t.Errorf("%s JSON = %#v, want dry_run/local/command=gemini-api auth login/signup_url=%q", tc.name, got, contractAPIKeysURL)
			}
			if _, hasReq := got["request"]; hasReq {
				t.Errorf("%s JSON unexpectedly contains request field: %#v", tc.name, got)
			}
		}
		if _, err := os.Stat(filepath.Join(home, ".config")); !os.IsNotExist(err) {
			t.Errorf("auth login --dry-run touched %s/.config (err=%v)", home, err)
		}
	})

	t.Run("delegated_credential_flags_dry_run", func(t *testing.T) {
		home := t.TempDir()
		const rawKey = "AIzaSyDryRunDirectKey1234567890"
		res := runCLI(t, home, nonCIEnv(nil), "auth", "login", "--api-key", rawKey, "--dry-run", "-o", "json")
		if res.err != nil || res.stderr != "" {
			t.Fatalf("auth login --api-key --dry-run -o json = (err %v, stderr %q), want exit 0 empty stderr", res.err, res.stderr)
		}
		var got map[string]any
		if err := json.Unmarshal([]byte(strings.TrimSpace(res.stdout)), &got); err != nil {
			t.Fatalf("json.Unmarshal(%q) failed: %v", res.stdout, err)
		}
		if got["dry_run"] != true || got["local"] != true || got["command"] != "gemini-api auth login" {
			t.Errorf("delegated dry-run JSON = %#v", got)
		}
		if strings.Contains(res.stdout, rawKey) || strings.Contains(res.stderr, rawKey) {
			t.Errorf("raw key leaked in dry-run output")
		}
		if _, err := os.Stat(filepath.Join(home, ".config")); !os.IsNotExist(err) {
			t.Errorf("auth login --api-key --dry-run touched %s/.config (err=%v)", home, err)
		}
	})
}

func TestAuthLoginAgentAndNonInteractiveFlows(t *testing.T) {
	agentTests := []struct {
		name string
		args []string
		env  map[string]string
	}{
		{name: "agent_mode_json", args: []string{"auth", "login", "--agent-mode", "-o", "json", "--color", "never"}},
		{name: "agent_mode_in_ci_json", args: []string{"auth", "login", "--agent-mode", "-o", "json", "--color", "never"}, env: map[string]string{"CI": "true", "GITHUB_ACTIONS": "true"}},
		{name: "agent_mode_no_interactive_json", args: []string{"auth", "login", "--agent-mode", "--no-interactive", "-o", "json", "--color", "never"}},
		{name: "agent_mode_interactive_json", args: []string{"auth", "login", "--agent-mode", "--interactive", "-o", "json", "--color", "never"}},
	}

	for _, tc := range agentTests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			res := runCLI(t, home, nonCIEnv(tc.env), tc.args...)
			if res.err != nil || res.stderr != "" {
				t.Fatalf("%s = (err %v, stderr %q), want exit 0 and empty stderr", tc.name, res.err, res.stderr)
			}
			var got map[string]string
			if err := json.Unmarshal([]byte(res.stdout), &got); err != nil {
				t.Fatalf("json.Unmarshal(%q) failed: %v", res.stdout, err)
			}
			if got["status"] != "action_required" || got["signup_url"] != contractAPIKeysURL || got["billing_url"] != contractBillingURL || got["next_step"] != "gemini-api auth login" {
				t.Errorf("%s payload = %#v, want action_required with URLs and next_step=gemini-api auth login", tc.name, got)
			}
			if !strings.Contains(got["instructions"], "gemini-api auth login") || !strings.Contains(got["instructions"], "Do not paste raw API keys into chat.") {
				t.Errorf("%s instructions = %q, want auth login command and no-paste safety warning", tc.name, got["instructions"])
			}
			if _, err := os.Stat(filepath.Join(home, ".config")); !os.IsNotExist(err) {
				t.Errorf("%s touched %s/.config (err=%v)", tc.name, home, err)
			}
		})
	}

	// Default --agent-mode emits TOON with action_required, signup_url, and next_step.
	toon := runCLI(t, t.TempDir(), nonCIEnv(nil), "auth", "login", "--agent-mode")
	if toon.err != nil || !strings.Contains(toon.stdout, "action_required") || !strings.Contains(toon.stdout, contractAPIKeysURL) || !strings.Contains(toon.stdout, "gemini-api auth login") {
		t.Errorf("auth login --agent-mode = (err %v, stdout %q, stderr %q), want TOON action_required", toon.err, toon.stdout, toon.stderr)
	}

	// Non-interactive invocations without --agent-mode or credential flags exit 2
	// so $? checks in scripts never mistake an unauthenticated call for success.
	const pipedSecret = "AIzaSyPipedSecretMustNotLeak123456"
	nonInteractiveTests := []struct {
		name  string
		args  []string
		stdin string
		json  bool
	}{
		{name: "bare_non_tty_pretty", args: []string{"auth", "login", "--color", "never"}},
		{name: "bare_non_tty_json", args: []string{"auth", "login", "-o", "json", "--color", "never"}, json: true},
		{name: "no_interactive_json", args: []string{"auth", "login", "--no-interactive", "-o", "json", "--color", "never"}, json: true},
		{name: "interactive_false_json", args: []string{"auth", "login", "--interactive=false", "-o", "json", "--color", "never"}, json: true},
		{name: "interactive_on_non_tty_with_piped_stdin", args: []string{"auth", "login", "--interactive", "-o", "json", "--color", "never"}, stdin: pipedSecret + "\n", json: true},
	}

	for _, tc := range nonInteractiveTests {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			var res commandResult
			if tc.stdin != "" {
				res = runCLIWithStdin(t, home, nonCIEnv(nil), tc.stdin, tc.args...)
			} else {
				res = runCLI(t, home, nonCIEnv(nil), tc.args...)
			}
			if code := exitCode(t, res); code != 2 {
				t.Fatalf("%s exit code = %d, want 2\nstdout: %s\nstderr: %s", tc.name, code, res.stdout, res.stderr)
			}
			if res.stdout != "" {
				t.Errorf("%s stdout = %q, want empty", tc.name, res.stdout)
			}
			if strings.Contains(res.stderr, pipedSecret) {
				t.Fatalf("%s leaked piped stdin in stderr", tc.name)
			}
			if tc.json {
				env := decodeEnvelope(t, res.stderr)
				if env.ErrorType != "validation_error" {
					t.Errorf("%s error_type = %q, want validation_error", tc.name, env.ErrorType)
				}
				hints := strings.Join(env.Hints, "\n")
				for _, want := range []string{"gemini-api auth login", "--api-key", "--access-token", "GEMINI_API_KEY", contractAPIKeysURL} {
					if !strings.Contains(hints, want) {
						t.Errorf("%s hints = %v, want substring %q", tc.name, env.Hints, want)
					}
				}
			} else {
				for _, want := range []string{"gemini-api auth login", "--api-key", "--access-token", "GEMINI_API_KEY", contractAPIKeysURL} {
					if !strings.Contains(res.stderr, want) {
						t.Errorf("%s stderr missing %q:\n%s", tc.name, want, res.stderr)
					}
				}
			}
			if _, err := os.Stat(filepath.Join(home, ".config")); !os.IsNotExist(err) {
				t.Errorf("%s touched %s/.config (err=%v)", tc.name, home, err)
			}
		})
	}
}

func TestAuthLoginCIDetectionReturnsAuthExitThree(t *testing.T) {
	tests := []struct {
		name string
		env  map[string]string
	}{
		{name: "ci_true", env: map[string]string{"CI": "true"}},
		{name: "ci_one", env: map[string]string{"CI": "1"}},
		{name: "github_actions", env: map[string]string{"GITHUB_ACTIONS": "true"}},
		{name: "gitlab_ci", env: map[string]string{"GITLAB_CI": "true"}},
		{name: "buildkite", env: map[string]string{"BUILDKITE": "true"}},
		{name: "jenkins_url", env: map[string]string{"JENKINS_URL": "https://ci.example.com/"}},
		{name: "cloud_build", env: map[string]string{"CLOUD_BUILD": "true"}},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			res := runCLI(t, t.TempDir(), nonCIEnv(tc.env), "auth", "login", "-o", "json", "--color", "never")
			if code := exitCode(t, res); code != 3 {
				t.Fatalf("CI %s exit code = %d, want 3\nstdout: %s\nstderr: %s", tc.name, code, res.stdout, res.stderr)
			}
			if res.stdout != "" {
				t.Errorf("CI %s stdout = %q, want empty", tc.name, res.stdout)
			}
			env := decodeEnvelope(t, res.stderr)
			if env.ErrorType != "authentication_error" {
				t.Errorf("CI %s error_type = %q, want authentication_error", tc.name, env.ErrorType)
			}
			hints := strings.Join(env.Hints, "\n")
			if !strings.Contains(hints, "GEMINI_API_KEY") || !strings.Contains(hints, contractAPIKeysURL) {
				t.Errorf("CI %s hints = %v, want GEMINI_API_KEY and %s", tc.name, env.Hints, contractAPIKeysURL)
			}
		})
	}
}

func TestAuthenticationErrorHintsSteerToAuthLogin(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "api_key_invalid",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":400,"message":"API key not valid.","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID"}]}}`,
		},
		{
			name:   "api_key_missing",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"message":"Method doesn't allow unregistered callers.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_MISSING"}]}}`,
		},
		{
			name:   "generic_unauthenticated",
			status: http.StatusUnauthorized,
			body:   `{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			res := runCLI(t, t.TempDir(), nonCIEnv(nil), append(append(prettyArgs(srv.URL), "--output-format", "json"), "models", "list")...)
			if code := exitCode(t, res); code != 3 {
				t.Fatalf("%s exit code = %d, want 3\nstderr: %s", tc.name, code, res.stderr)
			}
			env := decodeEnvelope(t, res.stderr)
			joined := strings.Join(env.Hints, "\n")
			for _, want := range []string{"gemini-api auth login", contractAPIKeysURL} {
				if !strings.Contains(joined, want) {
					t.Errorf("%s hints = %v, want substring %q", tc.name, env.Hints, want)
				}
			}
		})
	}
}

func TestFreeTierAndBillingErrorHintsContract(t *testing.T) {
	tests := []struct {
		name        string
		command     []string
		status      int
		contentType string
		retryAfter  string
		body        string
		wantType    string
		wantExit    int
		wantHints   []string
		forbidHints []string
	}{
		{
			name:        "free_tier_zero_quota_429_with_retry_after",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusTooManyRequests,
			contentType: "application/json",
			retryAfter:  "60",
			body:        `{"error":{"code":"too_many_requests","message":"Rate limit exceeded for model gemini-4-neon (limit: 0 requests per minute on Free Tier). Please upgrade your tier at https://ai.dev/rate-limit."}}`,
			wantType:    "rate_limit_error",
			wantExit:    1,
			wantHints:   []string{"Paid API key", contractBillingURL, "-m gemini-4-hydrogen"},
			forbidHints: []string{"Rate limited — retry after a delay"},
		},
		{
			name:        "free_tier_zero_quota_429_hidden_limit_sse",
			command:     []string{"generate", "hello"},
			status:      http.StatusTooManyRequests,
			contentType: "text/event-stream",
			retryAfter:  "45",
			body:        "event: error\ndata: {\"error\":{\"code\":\"rate_limit_exceeded\",\"message\":\"Rate limit exceeded for model gemini-nano-banana-2.1 (requests per day on Free Tier). Please upgrade your tier at https://ai.dev/rate-limit.\"}}\n\n",
			wantType:    "rate_limit_error",
			wantExit:    1,
			wantHints:   []string{"Paid API key", contractBillingURL, "-m gemini-4-hydrogen"},
			forbidHints: []string{"Rate limited — retry after a delay"},
		},
		{
			name:        "free_tier_zero_quota_429_rpc_status_shape",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":429,"message":"You exceeded your current quota.\n* Quota exceeded for metric: generativelanguage.googleapis.com/generate_content_free_tier_requests, limit: 0, model: gemini-4-neon","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.QuotaFailure","violations":[{"quotaMetric":"generativelanguage.googleapis.com/generate_content_free_tier_requests","quotaValue":"0"}]}]}}`,
			wantType:    "rate_limit_error",
			wantExit:    1,
			wantHints:   []string{"Paid API key", contractBillingURL, "-m gemini-4-hydrogen"},
			forbidHints: []string{"Rate limited — retry after a delay"},
		},
		{
			name:        "project_monthly_spend_cap_429",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusTooManyRequests,
			contentType: "application/json",
			retryAfter:  "60",
			body:        `{"error":{"code":"too_many_requests","message":"Your project has exceeded its monthly spending cap. Please go to AI Studio at https://ai.studio/spend to manage your project spend cap. Learn more at https://ai.google.dev/gemini-api/docs/billing#project-spend-caps. "}}`,
			wantType:    "rate_limit_error",
			wantExit:    1,
			wantHints:   []string{"Monthly spending cap", contractBillingURL},
			forbidHints: []string{"Rate limited — retry after a delay"},
		},
		{
			name:        "billing_account_monthly_spend_cap_429",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":"too_many_requests","message":"Your billing account has exceeded its monthly spending cap. Please go to AI Studio at https://ai.studio/billing to manage your billing. "}}`,
			wantType:    "rate_limit_error",
			wantExit:    1,
			wantHints:   []string{"Monthly spending cap", contractBillingURL},
			forbidHints: []string{"Rate limited — retry after a delay"},
		},
		{
			name:        "depleted_prepay_402",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusPaymentRequired,
			contentType: "application/json",
			body:        `{"error":{"code":"payment_required","message":"Your prepayment credits are depleted. Please go to AI Studio at https://ai.studio/projects to manage your project and billing. Learn more at https://ai.google.dev/gemini-api/docs/billing#prepay. "}}`,
			wantType:    "api_error",
			wantExit:    1,
			wantHints:   []string{"Prepay credits are depleted", contractBillingURL},
			forbidHints: []string{"retry with --debug", "Rate limited — retry after a delay"},
		},
		{
			name:        "non_depletion_payment_required_402",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusPaymentRequired,
			contentType: "application/json",
			body:        `{"error":{"code":"payment_required","message":"Prepay is not enabled for this project."}}`,
			wantType:    "api_error",
			wantExit:    1,
			wantHints:   []string{"Payment is required", contractBillingURL},
			forbidHints: []string{"credits are depleted", "retry with --debug"},
		},
		{
			name:        "quota_exceeded_error_info_tier_neutral",
			command:     []string{"models", "list"},
			status:      http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":429,"message":"Quota exceeded.","status":"RESOURCE_EXHAUSTED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"QUOTA_EXCEEDED"}]}}`,
			wantType:    "rate_limit_error",
			wantExit:    1,
			wantHints:   []string{"review limits/billing at " + contractBillingURL, "Free Tier: try -m gemini-4-hydrogen"},
			forbidHints: []string{"add billing"},
		},
		{
			name:        "depleted_prepay_429_fallback",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusTooManyRequests,
			contentType: "application/json",
			retryAfter:  "60",
			body:        `{"error":{"code":429,"message":"Your prepayment credits are depleted. Please go to AI Studio at https://ai.studio/projects to manage your project and billing. Learn more at https://ai.google.dev/gemini-api/docs/billing#prepay. ","status":"RESOURCE_EXHAUSTED"}}`,
			wantType:    "rate_limit_error",
			wantExit:    1,
			wantHints:   []string{"Prepay", contractBillingURL},
			forbidHints: []string{"Rate limited — retry after a delay"},
		},
		{
			name:        "free_tier_unavailable_for_project_403",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusForbidden,
			contentType: "application/json",
			body:        `{"error":{"code":"permission_denied","message":"The Gemini API free tier is not available for this project. To use the Gemini API, please set up billing to upgrade to the paid tier at https://aistudio.google.com/billing."}}`,
			wantType:    "authorization_error",
			wantExit:    3,
			wantHints:   []string{"not available for this project", contractBillingURL},
			forbidHints: []string{"The caller is not permitted to access this resource"},
		},
		{
			name:        "billing_account_delinquent_403",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusForbidden,
			contentType: "application/json",
			body:        `{"error":{"code":"permission_denied","message":"Your billing account has an outstanding balance. Make a payment at https://aistudio.google.com/billing to restore service."}}`,
			wantType:    "authorization_error",
			wantExit:    3,
			wantHints:   []string{"outstanding balance", contractBillingURL},
			forbidHints: []string{"The caller is not permitted to access this resource"},
		},
		{
			name:        "billed_only_country_400",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":{"code":"invalid_request","message":"Gemini API free tier is not available in your country. Please enable billing on your project in Google AI Studio to proceed."}}`,
			wantType:    "validation_error",
			wantExit:    2,
			wantHints:   []string{"Free Tier is not available in your country", contractBillingURL},
			forbidHints: []string{"Use --dry-run", "check parameters"},
		},
		{
			name:        "project_verification_required_403_interactions",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusForbidden,
			contentType: "application/json",
			body:        `{"error":{"code":"permission_denied","message":"Project 123456789012 must be verified before it can use the Gemini API Free tier. Verify the project at https://aistudio.google.com/verify?project=123456789012, or set up billing at https://aistudio.google.com/billing to use the paid tier instead."}}`,
			wantType:    "authorization_error",
			wantExit:    3,
			wantHints:   []string{"https://aistudio.google.com/verify?project=123456789012", contractBillingURL},
			forbidHints: []string{"The caller is not permitted to access this resource"},
		},
		{
			name:        "project_verification_required_403_error_info",
			command:     []string{"models", "list"},
			status:      http.StatusForbidden,
			contentType: "application/json",
			body:        `{"error":{"code":403,"message":"Your project must be verified before it can use the Gemini API Free tier.","status":"PERMISSION_DENIED","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"FREE_TIER_VERIFICATION_REQUIRED"}]}}`,
			wantType:    "authorization_error",
			wantExit:    3,
			wantHints:   []string{contractAPIKeysURL, contractBillingURL},
			forbidHints: []string{"The caller is not permitted to access this resource"},
		},
		{
			name:        "account_verification_required_403",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusForbidden,
			contentType: "application/json",
			body:        `{"error":{"code":"permission_denied","message":"Your account must be verified before it can continue using the Gemini API. Verify your account at https://aistudio.google.com/verify-account."}}`,
			wantType:    "authorization_error",
			wantExit:    3,
			wantHints:   []string{"https://aistudio.google.com/verify-account", contractAPIKeysURL},
			forbidHints: []string{"The caller is not permitted to access this resource"},
		},
		// Negative cases: real transient 429s and real parameter-validation 400s stay untouched.
		{
			name:        "burst_rpm_429_preserves_retry_hint",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusTooManyRequests,
			contentType: "application/json",
			retryAfter:  "51",
			body:        `{"error":{"code":"too_many_requests","message":"Rate limit exceeded for model gemini-4-hydrogen (limit: 5 requests per minute on Free Tier). Please retry in 51s or upgrade your tier at https://ai.dev/rate-limit."}}`,
			wantType:    "rate_limit_error",
			wantExit:    1,
			wantHints:   []string{"Rate limited — retry after a delay"},
			forbidHints: []string{"Paid API key", "Monthly spending cap"},
		},
		{
			name:        "daily_rpd_hidden_limit_429_preserves_retry_hint",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":"too_many_requests","message":"Rate limit exceeded for model gemini-4-hydrogen (requests per day on Free Tier). Please retry later or upgrade your tier at https://ai.dev/rate-limit."}}`,
			wantType:    "rate_limit_error",
			wantExit:    1,
			wantHints:   []string{"Rate limited — retry after a delay"},
			forbidHints: []string{"Paid API key", "Monthly spending cap"},
		},
		{
			name:        "velocity_qps_429_preserves_retry_hint",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":"too_many_requests","message":"The query-per-second (QPS) limit for identical or near-identical request payloads has been exceeded. See https://ai.dev/rate-limit to manage your rate limits."}}`,
			wantType:    "rate_limit_error",
			wantExit:    1,
			wantHints:   []string{"Rate limited — retry after a delay"},
			forbidHints: []string{"Paid API key", "Monthly spending cap"},
		},
		{
			name:        "spend_cap_10min_throttle_429_preserves_retry_hint",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusTooManyRequests,
			contentType: "application/json",
			body:        `{"error":{"code":"too_many_requests","message":"Your project is temporarily rate-limited to prevent exceeding its monthly spending cap. Please raise your project spend cap or wait before retrying."}}`,
			wantType:    "rate_limit_error",
			wantExit:    1,
			wantHints:   []string{"Rate limited — retry after a delay"},
			forbidHints: []string{"Paid API key", "Monthly spending cap reached"},
		},
		{
			name:        "real_validation_400_preserves_dry_run_hint",
			command:     []string{"generate", "hello", "--stream=false"},
			status:      http.StatusBadRequest,
			contentType: "application/json",
			body:        `{"error":{"code":"invalid_request","message":"Invalid value at 'generation_config.temperature': must be between 0.0 and 2.0."}}`,
			wantType:    "validation_error",
			wantExit:    2,
			wantHints:   []string{"Use --dry-run to preview the request and check parameters"},
			forbidHints: []string{"not available in your country", contractBillingURL},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", tc.contentType)
				if tc.retryAfter != "" {
					w.Header().Set("Retry-After", tc.retryAfter)
				}
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			// Verify both structured (--output-format json) and human (pretty) output.
			jsonArgs := append(append(prettyArgs(srv.URL), "--output-format", "json"), tc.command...)
			jsonRes := runCLI(t, t.TempDir(), nonCIEnv(nil), jsonArgs...)
			if gotExit := exitCode(t, jsonRes); gotExit != tc.wantExit {
				t.Fatalf("%s exit code = %d, want %d\nstderr:\n%s", tc.name, gotExit, tc.wantExit, jsonRes.stderr)
			}
			env := decodeEnvelope(t, jsonRes.stderr)
			if env.ErrorType != tc.wantType {
				t.Errorf("%s error_type = %q, want %q", tc.name, env.ErrorType, tc.wantType)
			}
			joined := strings.Join(env.Hints, "\n")
			for _, want := range tc.wantHints {
				if !strings.Contains(joined, want) {
					t.Errorf("%s hints = %v, want substring %q", tc.name, env.Hints, want)
				}
			}
			for _, forbid := range tc.forbidHints {
				if strings.Contains(joined, forbid) {
					t.Errorf("%s hints = %v, unexpected substring %q", tc.name, env.Hints, forbid)
				}
			}

			prettyRes := runCLI(t, t.TempDir(), nonCIEnv(nil), append(prettyArgs(srv.URL), tc.command...)...)
			for _, want := range tc.wantHints {
				if !strings.Contains(prettyRes.stderr, want) {
					t.Errorf("%s pretty stderr missing %q:\n%s", tc.name, want, prettyRes.stderr)
				}
			}
			for _, forbid := range tc.forbidHints {
				if strings.Contains(prettyRes.stderr, forbid) {
					t.Errorf("%s pretty stderr contains %q:\n%s", tc.name, forbid, prettyRes.stderr)
				}
			}
		})
	}
}

func TestPermanentQuotaAndSpendCap429FailFastWithoutRetries(t *testing.T) {
	permanent := []struct {
		name      string
		body      string
		retryArgs []string
	}{
		{
			name:      "zero_quota_429_default_retry_policy",
			body:      `{"error":{"code":"too_many_requests","message":"Rate limit exceeded for model gemini-4-neon (limit: 0 requests per minute on Free Tier). Please upgrade your tier at https://ai.dev/rate-limit."}}`,
			retryArgs: nil, // exercises default SDK retry policy (including retryConnectionErrors: true)
		},
		{
			name:      "zero_quota_429_retry_connection_errors_true",
			body:      `{"error":{"code":"too_many_requests","message":"Rate limit exceeded for model gemini-4-neon (limit: 0 requests per minute on Free Tier). Please upgrade your tier at https://ai.dev/rate-limit."}}`,
			retryArgs: []string{"--retry-config", `{"strategy":"attempt-count-backoff","backoff":{"initialInterval":10,"maxInterval":20,"exponent":1.5,"maxElapsedTime":5000},"maxRetries":3,"retryConnectionErrors":true}`},
		},
		{
			name:      "monthly_spend_cap_429",
			body:      `{"error":{"code":"too_many_requests","message":"Your project has exceeded its monthly spending cap. Please go to AI Studio at https://ai.studio/spend to manage your project spend cap."}}`,
			retryArgs: []string{"--retry-config", `{"strategy":"attempt-count-backoff","backoff":{"initialInterval":10,"maxInterval":20,"exponent":1.5,"maxElapsedTime":5000},"maxRetries":3,"retryConnectionErrors":true}`},
		},
		{
			name:      "depleted_prepay_429",
			body:      `{"error":{"code":429,"message":"Your prepayment credits are depleted. Please go to AI Studio at https://ai.studio/projects to manage your project and billing.","status":"RESOURCE_EXHAUSTED"}}`,
			retryArgs: []string{"--retry-config", `{"strategy":"attempt-count-backoff","backoff":{"initialInterval":10,"maxInterval":20,"exponent":1.5,"maxElapsedTime":5000},"maxRetries":3,"retryConnectionErrors":true}`},
		},
	}

	for _, tc := range permanent {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				attempts.Add(1)
				w.Header().Set("Content-Type", "application/json")
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			// "models list" has automatic 429 retries enabled by default; omit --no-retries
			// to prove permanent 429s stop on attempt 1 even with retryConnectionErrors=true.
			args := []string{
				"--server-url", srv.URL,
				"--api-version", "v1beta",
				"--api-key", "test-key",
				"--no-interactive",
				"--output-format", "json",
				"--color", "never",
			}
			args = append(args, tc.retryArgs...)
			args = append(args, "models", "list")
			res := runCLI(t, t.TempDir(), nonCIEnv(nil), args...)
			if res.err == nil {
				t.Fatalf("%s unexpectedly succeeded", tc.name)
			}
			if got := attempts.Load(); got != 1 {
				t.Errorf("%s HTTP attempts with retries enabled = %d, want 1 (fail fast)", tc.name, got)
			}
			env := decodeEnvelope(t, res.stderr)
			if !strings.Contains(strings.Join(env.Hints, "\n"), contractBillingURL) {
				t.Errorf("%s hints = %v, want %s", tc.name, env.Hints, contractBillingURL)
			}
		})
	}

	// Permanent 429s on "decide" (which runs its own retry loop) also stop on attempt 1 with billing hints.
	var decideAttempts atomic.Int32
	decideSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		decideAttempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.Header().Set("Retry-After", "0")
		w.WriteHeader(http.StatusTooManyRequests)
		fmt.Fprint(w, `{"error":{"code":"too_many_requests","message":"Your project has exceeded its monthly spending cap. Please go to AI Studio at https://ai.studio/spend to manage your project spend cap."}}`)
	}))
	t.Cleanup(decideSrv.Close)

	sampleInput := filepath.Join(t.TempDir(), "ticket.txt")
	if err := os.WriteFile(sampleInput, []byte("Customer reports billing issue."), 0o600); err != nil {
		t.Fatalf("WriteFile(%q) failed: %v", sampleInput, err)
	}
	decideRes := runCLI(t, t.TempDir(), nonCIEnv(nil),
		"--server-url", decideSrv.URL,
		"--api-version", "v1beta",
		"--api-key", "test-key",
		"--no-interactive",
		"--output-format", "json",
		"--color", "never",
		"decide", "-i", sampleInput, "Is this urgent?",
	)
	if decideRes.err == nil {
		t.Fatal("decide permanent 429 unexpectedly succeeded")
	}
	if got := decideAttempts.Load(); got != 1 {
		t.Errorf("decide permanent 429 HTTP attempts = %d, want 1 (fail fast)", got)
	}
	if decideEnv := decodeEnvelope(t, decideRes.stderr); !strings.Contains(strings.Join(decideEnv.Hints, "\n"), contractBillingURL) {
		t.Errorf("decide permanent 429 hints = %v, want %s", decideEnv.Hints, contractBillingURL)
	}

	// By contrast, a real transient burst 429 continues to retry automatically.
	var burstAttempts atomic.Int32
	burstSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if burstAttempts.Add(1) == 1 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			fmt.Fprint(w, `{"error":{"code":"too_many_requests","message":"Rate limit exceeded for model gemini-4-hydrogen (limit: 5 requests per minute on Free Tier). Please retry in 1s or upgrade your tier at https://ai.dev/rate-limit."}}`)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"models":[]}`)
	}))
	t.Cleanup(burstSrv.Close)

	burstRes := runCLI(t, t.TempDir(), nonCIEnv(nil),
		"--server-url", burstSrv.URL,
		"--api-version", "v1beta",
		"--api-key", "test-key",
		"--no-interactive",
		"--retry-config", `{"strategy":"attempt-count-backoff","backoff":{"initialInterval":10,"maxInterval":20,"exponent":1.5,"maxElapsedTime":5000},"maxRetries":3,"retryConnectionErrors":false}`,
		"--output-format", "json",
		"--color", "never",
		"models", "list",
	)
	if burstRes.err != nil {
		t.Fatalf("transient burst 429 failed instead of retrying: %v\nstderr: %s", burstRes.err, burstRes.stderr)
	}
	if got := burstAttempts.Load(); got != 2 {
		t.Errorf("transient burst 429 HTTP attempts = %d, want 2", got)
	}
}
