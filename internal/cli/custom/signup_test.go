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
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google-gemini/gemini-api-cli/internal/clierrors"
	"github.com/google-gemini/gemini-api-cli/internal/config"
	"github.com/google-gemini/gemini-api-cli/internal/flagutil"
	"github.com/google-gemini/gemini-api-cli/internal/output"
	"github.com/spf13/cobra"
	"github.com/zalando/go-keyring"
)

type stubSignupKeyring struct {
	secrets   map[string]string
	available bool
	getErr    error
	setErr    error
	deleteErr error
	getDelay  time.Duration
	gets      int
	sets      int
	deletes   int
}

func newStubSignupKeyring(available bool) *stubSignupKeyring {
	return &stubSignupKeyring{
		secrets:   map[string]string{},
		available: available,
	}
}

func (k *stubSignupKeyring) Get(_, key string) (string, error) {
	k.gets++
	if k.getDelay > 0 {
		time.Sleep(k.getDelay)
	}
	if !k.available {
		if k.getErr != nil {
			return "", k.getErr
		}
		return "", errors.New("secret service unavailable")
	}
	if v, ok := k.secrets[key]; ok {
		return v, nil
	}
	return "", keyring.ErrNotFound
}

func (k *stubSignupKeyring) Set(_, key, value string) error {
	k.sets++
	if k.setErr != nil {
		return k.setErr
	}
	if !k.available {
		return errors.New("secret service unavailable")
	}
	k.secrets[key] = value
	return nil
}

func (k *stubSignupKeyring) Delete(_, key string) error {
	k.deletes++
	if k.deleteErr != nil {
		return k.deleteErr
	}
	if _, ok := k.secrets[key]; !ok {
		return keyring.ErrNotFound
	}
	delete(k.secrets, key)
	return nil
}

type signupTestHarness struct {
	home       string
	keyring    *stubSignupKeyring
	env        map[string]string
	files      map[string]string
	deps       signupDeps
	openedURLs []string
	started    []browserCommand
}

func newSignupTestHarness(t *testing.T, kr *stubSignupKeyring) *signupTestHarness {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	for _, key := range []string{
		"GEMINI_API_KEY",
		"GEMINI_ACCESS_TOKEN",
		"GEMINI_NO_KEYRING",
		"GEMINI_OUTPUT_FORMAT",
		"GEMINI_API_VERSION",
		"GEMINI_TIMEOUT",
		"NO_COLOR",
		"FORCE_COLOR",
		"CI",
		"GITHUB_ACTIONS",
		"GITLAB_CI",
		"BUILDKITE",
		"JENKINS_URL",
		"CLOUD_BUILD",
	} {
		t.Setenv(key, "")
	}
	config.Reset()
	t.Cleanup(config.Reset)
	output.ResetAgentMode()
	t.Cleanup(output.ResetAgentMode)
	output.ResetPreparsedRendering()
	t.Cleanup(output.ResetPreparsedRendering)
	config.SetKeyringBackend(kr)
	t.Cleanup(config.ResetKeyring)
	t.Cleanup(func() { config.SetKeyringWarningOutput(os.Stderr) })

	h := &signupTestHarness{
		home:    home,
		keyring: kr,
		env:     map[string]string{},
		files:   map[string]string{},
	}
	h.deps = signupDeps{
		goos: "darwin",
		getenv: func(k string) string {
			return h.env[k]
		},
		lookupEnv: func(k string) (string, bool) {
			v, ok := h.env[k]
			return v, ok
		},
		stat: func(path string) (os.FileInfo, error) {
			if _, ok := h.files[path]; ok {
				return nil, nil
			}
			return nil, os.ErrNotExist
		},
		readFile: func(path string) ([]byte, error) {
			if v, ok := h.files[path]; ok {
				return []byte(v), nil
			}
			return nil, os.ErrNotExist
		},
		lookPath: func(string) (string, error) {
			return "", errors.New("not found")
		},
		startCommand: func(name string, args ...string) error {
			h.started = append(h.started, browserCommand{name: name, args: append([]string(nil), args...)})
			return nil
		},
		openBrowser: func(targetURL string) error {
			if err := validateSignupBrowserURL(targetURL); err != nil {
				return err
			}
			h.openedURLs = append(h.openedURLs, targetURL)
			return nil
		},
		isInteractive: func(*cobra.Command) bool { return true },
		isTerminal:    func(io.Writer) bool { return false },
		readLine:      readPromptLine,
		readPassword: func(_ context.Context, _ io.Reader) ([]byte, error) {
			return nil, io.EOF
		},
		httpClient: defaultSignupHTTPClient,
		userAgent:  func() string { return "google-genai-cli/0.5.1 gl-go/go1.26.10" },
	}
	return h
}

func (h *signupTestHarness) buildRoot(t *testing.T) *cobra.Command {
	t.Helper()
	root := &cobra.Command{
		Use:           "gemini-api",
		Long:          "Gemini API CLI",
		SilenceUsage:  true,
		SilenceErrors: true,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if v, _ := cmd.Flags().GetBool("version"); v {
				fmt.Fprintln(cmd.OutOrStdout(), "gemini-api version 0.5.1")
				return nil
			}
			if hg, _ := cmd.Flags().GetBool("help-global"); hg {
				fmt.Fprintln(cmd.OutOrStdout(), "Global flags (apply to every command):")
				return nil
			}
			return cmd.Help()
		},
		PersistentPreRunE: func(cmd *cobra.Command, _ []string) error {
			if hg, _ := cmd.Flags().GetBool("help-global"); hg {
				return nil
			}
			if u, _ := flagutil.GetBoolFlag(cmd, "usage"); u {
				return nil
			}
			if err := config.Init("gemini-api", "GEMINI"); err != nil {
				return err
			}
			config.SetKeyringWarningOutput(cmd.ErrOrStderr())
			if noKeyring, changed := flagutil.GetBoolFlag(cmd, "no-keyring"); changed {
				if noKeyring {
					config.DisableKeyring()
				}
			} else if config.GetString("no-keyring") == "true" {
				config.DisableKeyring()
			}
			output.InitAgentMode(cmd)
			return nil
		},
	}
	root.Flags().BoolP("version", "v", false, "Print version")
	root.Flags().Bool("help-global", false, "Print global flags")
	root.PersistentFlags().StringP("output-format", "o", "pretty", "")
	root.PersistentFlags().String("color", "auto", "")
	root.PersistentFlags().StringP("jq", "q", "", "")
	root.PersistentFlags().Bool("raw-output", true, "")
	root.PersistentFlags().String("server-url", "", "")
	root.PersistentFlags().String("timeout", "", "")
	root.PersistentFlags().Bool("interactive", false, "")
	root.PersistentFlags().Bool("no-interactive", false, "")
	root.PersistentFlags().Bool("usage", false, "")
	root.PersistentFlags().Bool("dry-run", false, "")
	root.PersistentFlags().BoolP("debug", "d", false, "")
	root.PersistentFlags().Bool("agent-mode", false, "")
	root.PersistentFlags().String("api-key", "", "")
	root.PersistentFlags().String("access-token", "", "")
	root.PersistentFlags().Bool("no-keyring", false, "")
	root.PersistentFlags().String("api-version", "v1beta", "")

	auth := &cobra.Command{
		Use:   "auth",
		Short: "Manage authentication credentials",
		Long:  "Manage authentication credentials for gemini-api.\n\nSubcommands:\n  login   - Interactively configure credentials\n  whoami  - Display current authentication status\n  logout  - Clear all stored credentials",
	}
	auth.AddCommand(&cobra.Command{
		Use:  "login",
		RunE: func(cmd *cobra.Command, _ []string) error { fmt.Fprintln(cmd.OutOrStdout(), "login-ok"); return nil },
	})
	root.AddCommand(auth)

	if err := attachSignupWithDeps(root, h.deps); err != nil {
		t.Fatalf("attachSignupWithDeps() unexpected error: %v", err)
	}
	return root
}

func (h *signupTestHarness) exec(t *testing.T, stdin string, args ...string) (stdout, stderr string, exitCode int, err error) {
	t.Helper()
	return h.execContext(t.Context(), t, stdin, args...)
}

func (h *signupTestHarness) execContext(ctx context.Context, t *testing.T, stdin string, args ...string) (stdout, stderr string, exitCode int, err error) {
	t.Helper()
	root := h.buildRoot(t)
	var outBuf, errBuf bytes.Buffer
	root.SetIn(strings.NewReader(stdin))
	root.SetOut(&outBuf)
	root.SetErr(&errBuf)
	output.PreparseRenderingFlags(root, args)
	root.SetArgs(args)
	executed, runErr := root.ExecuteContextC(ctx)
	if executed == nil {
		executed = root
	}
	rendered := output.CLIError(executed, runErr)
	return outBuf.String(), errBuf.String(), clierrors.ExitCode(rendered), rendered
}

func TestSignupInteractiveDesktopStoresInKeyringAndClearsStaleToken(t *testing.T) {
	const rawKey = "AIzaSyTestSecretDesktopKey1234567890ab"
	var gotPath, gotQuery, gotKey, gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotQuery = r.URL.RawQuery
		gotKey = r.Header.Get("x-goog-api-key")
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"models":[{"name":"models/gemini-4-hydrogen"}]}`)
	}))
	t.Cleanup(srv.Close)

	kr := newStubSignupKeyring(true)
	kr.secrets["access-token"] = "stale-oauth-access-token"
	h := newSignupTestHarness(t, kr)

	// Pre-populate a plaintext config file with loose permissions and a stale access token.
	cfgDir := filepath.Join(h.home, ".config", "gemini-api")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatalf("MkdirAll(%q) failed: %v", cfgDir, err)
	}
	cfgPath := filepath.Join(cfgDir, "config.yaml")
	if err := os.WriteFile(cfgPath, []byte("version: 1\nsecurity:\n  access_token: old-config-token\n"), 0o644); err != nil {
		t.Fatalf("WriteFile(%q) failed: %v", cfgPath, err)
	}

	h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
		return []byte("  " + rawKey + "\r\n"), nil
	}

	stdout, stderr, code, err := h.exec(t, "", "--signup", "--server-url", srv.URL, "--debug")
	if err != nil || code != 0 {
		t.Fatalf("runSignup(--signup) = (code %d, err %v), want (0, nil)\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
	}
	if gotPath != "/v1beta/models" || gotQuery != "pageSize=1" {
		t.Errorf("verification request = %s?%s, want /v1beta/models?pageSize=1", gotPath, gotQuery)
	}
	if gotKey != rawKey {
		t.Errorf("verification x-goog-api-key = %q, want pasted key", gotKey)
	}
	if !strings.HasPrefix(gotUA, "google-genai-cli/") {
		t.Errorf("verification User-Agent = %q, want google-genai-cli/* prefix", gotUA)
	}
	if !slices.Equal(h.openedURLs, []string{signupURL}) {
		t.Errorf("openedURLs = %v, want [%s]", h.openedURLs, signupURL)
	}
	if kr.secrets["api-key"] != rawKey {
		t.Errorf("keyring api-key = %q, want stored key", kr.secrets["api-key"])
	}
	if _, exists := kr.secrets["access-token"]; exists {
		t.Errorf("keyring access-token still present after signup, want deleted")
	}

	saved, readErr := os.ReadFile(cfgPath)
	if readErr != nil {
		t.Fatalf("ReadFile(%q) failed: %v", cfgPath, readErr)
	}
	if strings.Contains(string(saved), rawKey) || strings.Contains(string(saved), "old-config-token") {
		t.Errorf("config.yaml = %q, want neither raw api key nor stale access token", string(saved))
	}
	if runtime.GOOS != "windows" {
		info, statErr := os.Stat(cfgPath)
		if statErr != nil {
			t.Fatalf("Stat(%q) failed: %v", cfgPath, statErr)
		}
		if gotPerm := info.Mode().Perm(); gotPerm != 0o600 {
			t.Errorf("config.yaml mode = %04o, want 0600", gotPerm)
		}
	}

	// The raw API key must never appear anywhere in stdout or stderr, even with --debug.
	if strings.Contains(stdout, rawKey) || strings.Contains(stderr, rawKey) {
		t.Fatalf("raw API key leaked in output\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if gotScrubbed := config.ScrubSecrets("key=" + rawKey); gotScrubbed != "key=[REDACTED]" {
		t.Errorf("ScrubSecrets() = %q, want %q", gotScrubbed, "key=[REDACTED]")
	}
	wantDesktopBanner := "Get a Gemini API key in Google AI Studio (opening browser):\n  " + signupURL
	if !strings.Contains(stderr, wantDesktopBanner) {
		t.Errorf("stderr missing desktop banner %q:\n%s", wantDesktopBanner, stderr)
	}
	if !strings.Contains(stderr, "Paste your API key: ") {
		t.Errorf("stderr missing password prompt:\n%s", stderr)
	}
	if !strings.Contains(stderr, "Cleared a previously stored OAuth access token") {
		t.Errorf("stderr missing cleared access-token warning:\n%s", stderr)
	}
	for _, want := range []string{
		"API key verified and saved to OS keychain (AI******ab).",
		"Free Tier:  " + signupFreeTierExample,
		"Paid Tier:  " + signupPaidTierExample + "  (add billing: " + signupBillingURL + ")",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("stdout missing %q:\n%s", want, stdout)
		}
	}
}

func TestSignupInteractiveHeadlessAndStructuredOutput(t *testing.T) {
	const rawKey = "AIzaSyHeadlessStructuredKey9876543210zz"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		// Echo the raw key in the body to verify debug/output never leaks it.
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"models":[{"name":"models/gemini-4-hydrogen","note":%q}]}`, rawKey)
	}))
	t.Cleanup(srv.Close)

	kr := newStubSignupKeyring(true)
	h := newSignupTestHarness(t, kr)
	h.env["SSH_CONNECTION"] = "10.0.0.1 54321 10.0.0.2 22"
	h.env["GEMINI_API_KEY"] = "AIzaSyExistingEnvOverrideKey000011"
	h.env["GEMINI_ACCESS_TOKEN"] = "ya29.existing-env-token"
	h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
		return []byte(rawKey), nil
	}

	stdout, stderr, code, err := h.exec(t, "", "auth", "signup", "--server-url", srv.URL, "--no-keyring", "-o", "json", "--color", "never", "--debug")
	if err != nil || code != 0 {
		t.Fatalf("runSignup(auth signup -o json) = (code %d, err %v), want (0, nil)\nstdout:\n%s\nstderr:\n%s", code, err, stdout, stderr)
	}
	if len(h.openedURLs) != 0 {
		t.Errorf("openedURLs = %v, want empty in SSH session", h.openedURLs)
	}
	wantHeadlessBanner := "Open this link in any browser to get a Gemini API key:\n  " + signupURL
	if !strings.Contains(stderr, wantHeadlessBanner) {
		t.Errorf("stderr missing headless banner %q:\n%s", wantHeadlessBanner, stderr)
	}
	if strings.Contains(stdout, rawKey) || strings.Contains(stderr, rawKey) {
		t.Fatalf("raw API key leaked in output\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}
	if strings.Contains(stdout, "AIzaSyExistingEnvOverrideKey000011") || strings.Contains(stderr, "AIzaSyExistingEnvOverrideKey000011") {
		t.Fatalf("shadowing env value leaked in output\nstdout:\n%s\nstderr:\n%s", stdout, stderr)
	}

	var got struct {
		Status             string   `json:"status"`
		APIKeyMasked       string   `json:"api_key_masked"`
		Storage            string   `json:"storage"`
		KeychainStored     bool     `json:"keychain_stored"`
		ConfigFile         string   `json:"config_file"`
		Verified           bool     `json:"verified"`
		AccessTokenCleared bool     `json:"access_token_cleared"`
		SignupURL          string   `json:"signup_url"`
		BillingURL         string   `json:"billing_url"`
		FreeTierExample    string   `json:"free_tier_example"`
		PaidTierExample    string   `json:"paid_tier_example"`
		ShadowedByEnv      []string `json:"shadowed_by_env"`
		Warnings           []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("json.Unmarshal(%q) failed: %v", stdout, err)
	}
	wantCfg := filepath.Join(h.home, ".config", "gemini-api", "config.yaml")
	if got.Status != "authenticated" || got.APIKeyMasked != "AI******zz" || got.Storage != "config_file" || got.KeychainStored || !got.Verified || got.AccessTokenCleared {
		t.Errorf("signup JSON result = %+v, want authenticated/AI******zz/config_file/keychain_stored=false/verified=true/access_token_cleared=false", got)
	}
	if got.ConfigFile != wantCfg || got.SignupURL != signupURL || got.BillingURL != signupBillingURL {
		t.Errorf("signup JSON paths/URLs = %+v, want config %q signup %q billing %q", got, wantCfg, signupURL, signupBillingURL)
	}
	if got.FreeTierExample != signupFreeTierExample || got.PaidTierExample != signupPaidTierExample {
		t.Errorf("signup JSON examples = (%q, %q), want (%q, %q)", got.FreeTierExample, got.PaidTierExample, signupFreeTierExample, signupPaidTierExample)
	}
	if !slices.Equal(got.ShadowedByEnv, []string{"GEMINI_API_KEY", "GEMINI_ACCESS_TOKEN"}) {
		t.Errorf("shadowed_by_env = %v, want [GEMINI_API_KEY GEMINI_ACCESS_TOKEN]", got.ShadowedByEnv)
	}
	// Explicit --no-keyring should not emit a keychain-unavailable warning; only the env-shadow warning should appear.
	if len(got.Warnings) != 1 || !strings.Contains(got.Warnings[0], "GEMINI_API_KEY and GEMINI_ACCESS_TOKEN") {
		t.Errorf("warnings = %v, want single env-override warning", got.Warnings)
	}
}

func TestSignupExistingKeyPrompt(t *testing.T) {
	const oldKey = "AIzaSyExistingStoredKey1111111111old"
	const newKey = "AIzaSyReplacementKey2222222222222new"

	tests := []struct {
		name        string
		input       string
		wantKey     string
		wantBrowser bool
	}{
		{name: "default_no_on_enter", input: "\n", wantKey: oldKey, wantBrowser: false},
		{name: "explicit_no", input: "n\n", wantKey: oldKey, wantBrowser: false},
		{name: "eof_keeps_existing", input: "", wantKey: oldKey, wantBrowser: false},
		{name: "yes_short", input: "y\n", wantKey: newKey, wantBrowser: true},
		{name: "yes_full_uppercase", input: "YES\n", wantKey: newKey, wantBrowser: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprint(w, `{"models":[]}`)
			}))
			t.Cleanup(srv.Close)

			kr := newStubSignupKeyring(true)
			kr.secrets["api-key"] = oldKey
			h := newSignupTestHarness(t, kr)
			h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
				return []byte(newKey), nil
			}

			stdout, stderr, code, err := h.exec(t, tc.input, "--signup", "--server-url", srv.URL)
			if err != nil || code != 0 {
				t.Fatalf("runSignup(input=%q) = (code %d, err %v), want (0, nil)\nstderr:\n%s", tc.input, code, err, stderr)
			}
			wantPrompt := "An API key is already saved (AI******ld). Replace it? [y/N]: "
			if !strings.Contains(stderr, wantPrompt) {
				t.Errorf("stderr missing %q:\n%s", wantPrompt, stderr)
			}
			if kr.secrets["api-key"] != tc.wantKey {
				t.Errorf("stored api-key after input %q = %q, want %q", tc.input, kr.secrets["api-key"], tc.wantKey)
			}
			if gotBrowser := len(h.openedURLs) > 0; gotBrowser != tc.wantBrowser {
				t.Errorf("browser opened for input %q = %v, want %v", tc.input, gotBrowser, tc.wantBrowser)
			}
			if strings.Contains(stdout, oldKey) || strings.Contains(stderr, oldKey) || strings.Contains(stdout, newKey) || strings.Contains(stderr, newKey) {
				t.Errorf("raw key leaked in stdout/stderr")
			}
		})
	}
}

func TestSignupValidationRejectsMalformedInput(t *testing.T) {
	tests := []struct {
		name  string
		input string
	}{
		{name: "empty", input: ""},
		{name: "whitespace_only", input: "   \t  "},
		{name: "internal_space", input: "AIzaSy part2"},
		{name: "internal_tab", input: "AIzaSy\tpart2"},
		{name: "internal_newline", input: "AIzaSy\npart2"},
		{name: "control_char", input: "AIzaSy\x00key"},
		{name: "escape_char", input: "AIzaSy\x1b[31m"},
		{name: "non_ascii", input: "AIzaSy\u200bkey"},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var serverHits atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				serverHits.Add(1)
				w.WriteHeader(http.StatusOK)
			}))
			t.Cleanup(srv.Close)

			kr := newStubSignupKeyring(true)
			h := newSignupTestHarness(t, kr)
			h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
				return []byte(tc.input), nil
			}

			_, stderr, code, err := h.exec(t, "", "--signup", "--server-url", srv.URL)
			if err == nil || code != 2 {
				t.Fatalf("runSignup(%s) = (code %d, err %v), want exit code 2\nstderr:\n%s", tc.name, code, err, stderr)
			}
			if serverHits.Load() != 0 {
				t.Errorf("server hits for invalid input %s = %d, want 0", tc.name, serverHits.Load())
			}
			if len(kr.secrets) != 0 {
				t.Errorf("keyring mutated on invalid input %s: %v", tc.name, kr.secrets)
			}
			if strings.Contains(stderr, "AIzaSy") {
				t.Errorf("stderr echoed candidate key fragment for %s:\n%s", tc.name, stderr)
			}
		})
	}
}

func TestSignupVerificationRejectsInvalidKeysWithoutOverwritingExisting(t *testing.T) {
	const existingKey = "AIzaSyKeepThisWorkingKey1111111111ok"
	const badKey = "AIzaSyRejectedCandidateKey9999999bad"

	tests := []struct {
		name   string
		status int
		body   string
	}{
		{
			name:   "http_400_api_key_invalid_reason",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":400,"message":"API key not valid. Please pass a valid API key.","status":"INVALID_ARGUMENT","details":[{"@type":"type.googleapis.com/google.rpc.ErrorInfo","reason":"API_KEY_INVALID"}]}}`,
		},
		{
			name:   "http_400_invalid_key_message_only",
			status: http.StatusBadRequest,
			body:   `{"error":{"code":"invalid_request","message":"API key is invalid. Please pass a valid API key."}}`,
		},
		{
			name:   "http_401_unauthorized",
			status: http.StatusUnauthorized,
			body:   `{"error":{"code":401,"message":"Request had invalid authentication credentials.","status":"UNAUTHENTICATED"}}`,
		},
		{
			name:   "http_403_service_blocked",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"message":"Requests to this API generativelanguage.googleapis.com method are blocked.","status":"PERMISSION_DENIED","details":[{"reason":"API_KEY_SERVICE_BLOCKED"}]}}`,
		},
		{
			name:   "http_403_leaked_key",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"message":"Your API key was reported as leaked. Please use another API key.","status":"PERMISSION_DENIED"}}`,
		},
		{
			name:   "http_403_service_disabled",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"message":"Generative Language API has not been used in project 123 before or it is disabled.","status":"PERMISSION_DENIED","details":[{"reason":"SERVICE_DISABLED"}]}}`,
		},
		{
			name:   "http_403_deleted_or_generic_denied",
			status: http.StatusForbidden,
			body:   `{"error":{"code":403,"message":"Permission denied: Consumer 'api_key:` + badKey + `' has been suspended.","status":"PERMISSION_DENIED"}}`,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			kr := newStubSignupKeyring(true)
			kr.secrets["api-key"] = existingKey
			h := newSignupTestHarness(t, kr)
			h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
				return []byte(badKey), nil
			}

			stdout, stderr, code, err := h.exec(t, "y\n", "--signup", "--server-url", srv.URL)
			if err == nil || code != 3 {
				t.Fatalf("runSignup(%s) = (code %d, err %v), want exit code 3\nstderr:\n%s", tc.name, code, err, stderr)
			}
			if kr.secrets["api-key"] != existingKey {
				t.Errorf("existing key after rejected %s = %q, want preserved %q", tc.name, kr.secrets["api-key"], existingKey)
			}
			if !strings.Contains(stderr, signupURL) {
				t.Errorf("stderr for %s missing %q:\n%s", tc.name, signupURL, stderr)
			}
			if strings.Contains(stdout, badKey) || strings.Contains(stderr, badKey) {
				t.Errorf("rejected key leaked in output for %s:\n%s", tc.name, stderr)
			}
		})
	}
}

func TestSignupVerificationSavesOnTransientOrNonAuthErrors(t *testing.T) {
	const validKey = "AIzaSyTransientValidKey1234567890ok"

	tests := []struct {
		name          string
		status        int
		body          string
		delay         time.Duration
		timeoutFlag   string
		wantWarning   string
		forbidWarning string
	}{
		{
			name:        "http_503_unavailable",
			status:      http.StatusServiceUnavailable,
			body:        `{"error":{"code":503,"message":"Service temporarily unavailable."}}`,
			wantWarning: "HTTP 503",
		},
		{
			name:        "http_429_rate_limited",
			status:      http.StatusTooManyRequests,
			body:        `{"error":{"code":429,"message":"Rate limit exceeded."}}`,
			wantWarning: "HTTP 429",
		},
		{
			name:        "http_400_billed_only_country",
			status:      http.StatusBadRequest,
			body:        `{"error":{"code":"invalid_request","message":"Gemini API free tier is not available in your country. Please enable billing on your project in Google AI Studio to proceed."}}`,
			wantWarning: signupBillingURL,
		},
		{
			name:        "http_400_location_not_supported",
			status:      http.StatusBadRequest,
			body:        `{"error":{"code":400,"message":"User location is not supported for the API use.","status":"FAILED_PRECONDITION"}}`,
			wantWarning: "not available in your current location",
		},
		{
			name:        "http_400_current_location_unavailable",
			status:      http.StatusBadRequest,
			body:        `{"error":{"code":"invalid_request","message":"This API is not available in your current location."}}`,
			wantWarning: "not available in your current location",
		},
		{
			name:        "http_403_verification_required",
			status:      http.StatusForbidden,
			body:        `{"error":{"code":403,"message":"Your project must be verified before it can use the Gemini API Free tier.","status":"PERMISSION_DENIED","details":[{"reason":"FREE_TIER_VERIFICATION_REQUIRED"}]}}`,
			wantWarning: "verification is required",
		},
		{
			name:        "http_403_billing_disabled",
			status:      http.StatusForbidden,
			body:        `{"error":{"code":403,"message":"This API method requires billing to be enabled.","status":"PERMISSION_DENIED","details":[{"reason":"BILLING_DISABLED"}]}}`,
			wantWarning: signupBillingURL,
		},
		{
			name:        "http_402_prepay_depleted",
			status:      http.StatusPaymentRequired,
			body:        `{"error":{"code":"payment_required","message":"Your prepayment credits are depleted."}}`,
			wantWarning: "Prepay credits are depleted",
		},
		{
			name:          "http_402_non_depletion_payment_required",
			status:        http.StatusPaymentRequired,
			body:          `{"error":{"code":"payment_required","message":"Prepay is not enabled for this project."}}`,
			wantWarning:   "payment is required",
			forbidWarning: "credits are depleted",
		},
		{
			name:          "http_402_subscription_limit_not_reported_as_prepay",
			status:        http.StatusPaymentRequired,
			body:          `{"error":{"code":"payment_required","message":"You've reached today's AI Pro limit for gemini-4-neon in third-party apps."}}`,
			wantWarning:   "HTTP 402",
			forbidWarning: "Prepay",
		},
		{
			name:        "network_timeout",
			status:      http.StatusOK,
			delay:       200 * time.Millisecond,
			timeoutFlag: "40ms",
			wantWarning: "timed out",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			done := make(chan struct{})
			t.Cleanup(func() { close(done) })
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if tc.delay > 0 {
					select {
					case <-time.After(tc.delay):
					case <-r.Context().Done():
						return
					case <-done:
						return
					}
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.status)
				fmt.Fprint(w, tc.body)
			}))
			t.Cleanup(srv.Close)

			kr := newStubSignupKeyring(true)
			h := newSignupTestHarness(t, kr)
			h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
				return []byte(validKey), nil
			}

			args := []string{"--signup", "--server-url", srv.URL, "-o", "json", "--color", "never"}
			if tc.timeoutFlag != "" {
				args = append(args, "--timeout", tc.timeoutFlag)
			}
			stdout, stderr, code, err := h.exec(t, "", args...)
			if err != nil || code != 0 {
				t.Fatalf("runSignup(%s) = (code %d, err %v), want (0, nil)\nstderr:\n%s", tc.name, code, err, stderr)
			}
			if kr.secrets["api-key"] != validKey {
				t.Errorf("keyring api-key for %s = %q, want saved", tc.name, kr.secrets["api-key"])
			}
			var got struct {
				Verified bool     `json:"verified"`
				Warnings []string `json:"warnings"`
			}
			if err := json.Unmarshal([]byte(stdout), &got); err != nil {
				t.Fatalf("json.Unmarshal(%q) failed: %v", stdout, err)
			}
			if got.Verified {
				t.Errorf("verified for %s = true, want false", tc.name)
			}
			joined := strings.Join(got.Warnings, "\n")
			if !strings.Contains(joined, tc.wantWarning) {
				t.Errorf("warnings for %s = %v, want substring %q", tc.name, got.Warnings, tc.wantWarning)
			}
			if tc.forbidWarning != "" && strings.Contains(joined, tc.forbidWarning) {
				t.Errorf("warnings for %s = %v, unexpected substring %q", tc.name, got.Warnings, tc.forbidWarning)
			}
			if strings.Contains(stdout, validKey) || strings.Contains(stderr, validKey) {
				t.Errorf("raw key leaked for %s", tc.name)
			}
		})
	}
}

func TestSignupKeyringUnavailableAndTimeoutWarnAboutPrecedence(t *testing.T) {
	const rawKey = "AIzaSyFallbackConfigKey1234567890cfg"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"models":[]}`)
	}))
	t.Cleanup(srv.Close)

	tests := []struct {
		name            string
		simulateLatched bool
	}{
		{name: "backend_unavailable", simulateLatched: false},
		{name: "latched_timeout_disabled", simulateLatched: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			kr := newStubSignupKeyring(false)
			h := newSignupTestHarness(t, kr)
			if tc.simulateLatched {
				// Mirrors keyring.go latching keyringDisabled=true after a 2s D-Bus timeout
				// when --no-keyring and GEMINI_NO_KEYRING were NOT set.
				config.DisableKeyring()
			}
			h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
				return []byte(rawKey), nil
			}

			stdout, stderr, code, err := h.exec(t, "", "--signup", "--server-url", srv.URL, "-o", "json", "--color", "never")
			if err != nil || code != 0 {
				t.Fatalf("runSignup(%s) = (code %d, err %v), want (0, nil)\nstderr:\n%s", tc.name, code, err, stderr)
			}
			var got struct {
				Storage        string   `json:"storage"`
				KeychainStored bool     `json:"keychain_stored"`
				ConfigFile     string   `json:"config_file"`
				Warnings       []string `json:"warnings"`
			}
			if err := json.Unmarshal([]byte(stdout), &got); err != nil {
				t.Fatalf("json.Unmarshal(%q) failed: %v", stdout, err)
			}
			if got.Storage != "config_file" || got.KeychainStored {
				t.Errorf("storage for %s = (%q, %v), want (config_file, false)", tc.name, got.Storage, got.KeychainStored)
			}
			if joined := strings.Join(got.Warnings, "\n"); !strings.Contains(joined, "take precedence") {
				t.Errorf("warnings for %s = %v, want keychain precedence warning", tc.name, got.Warnings)
			}
			data, readErr := os.ReadFile(got.ConfigFile)
			if readErr != nil {
				t.Fatalf("ReadFile(%q) failed: %v", got.ConfigFile, readErr)
			}
			if !strings.Contains(string(data), rawKey) {
				t.Errorf("config file for %s did not contain saved fallback key", tc.name)
			}
			if runtime.GOOS != "windows" {
				info, statErr := os.Stat(got.ConfigFile)
				if statErr != nil {
					t.Fatalf("Stat(%q) failed: %v", got.ConfigFile, statErr)
				}
				if info.Mode().Perm() != 0o600 {
					t.Errorf("config file mode = %04o, want 0600", info.Mode().Perm())
				}
			}
		})
	}
}

func TestSignupStaleAccessTokenDeleteFailureWarns(t *testing.T) {
	const rawKey = "AIzaSyKeyringDeleteWarn1234567890wrn"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"models":[]}`)
	}))
	t.Cleanup(srv.Close)

	kr := newStubSignupKeyring(true)
	kr.secrets["access-token"] = "stale"
	kr.deleteErr = errors.New("keychain locked")
	h := newSignupTestHarness(t, kr)
	h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
		return []byte(rawKey), nil
	}

	stdout, stderr, code, err := h.exec(t, "", "--signup", "--server-url", srv.URL, "-o", "json", "--color", "never")
	if err != nil || code != 0 {
		t.Fatalf("runSignup() = (code %d, err %v), want (0, nil)\nstderr: %s", code, err, stderr)
	}
	var got struct {
		AccessTokenCleared bool     `json:"access_token_cleared"`
		Warnings           []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("json.Unmarshal(%q) failed: %v", stdout, err)
	}
	if got.AccessTokenCleared {
		t.Errorf("access_token_cleared = true, want false when keychain delete failed")
	}
	joinedWarnings := strings.Join(got.Warnings, "\n")
	if !strings.Contains(joinedWarnings, "Could not remove stale access-token from OS keychain") {
		t.Errorf("warnings = %v, want stale access-token warning", got.Warnings)
	}
	if strings.Contains(joinedWarnings, "Cleared a previously stored OAuth access token") {
		t.Errorf("warnings = %v, must not claim access token was cleared when delete failed", got.Warnings)
	}

	// Reset and also verify human stderr rendering.
	kr2 := newStubSignupKeyring(true)
	kr2.secrets["access-token"] = "stale"
	kr2.deleteErr = errors.New("keychain locked")
	h2 := newSignupTestHarness(t, kr2)
	h2.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
		return []byte(rawKey), nil
	}
	_, humanStderr, humanCode, humanErr := h2.exec(t, "", "--signup", "--server-url", srv.URL)
	if humanErr != nil || humanCode != 0 {
		t.Fatalf("runSignup(human) = (code %d, err %v), want (0, nil)", humanCode, humanErr)
	}
	if !strings.Contains(humanStderr, "Could not remove stale access-token from OS keychain") {
		t.Errorf("stderr = %q, want stale access-token warning", humanStderr)
	}
	if strings.Contains(humanStderr, "Cleared a previously stored OAuth access token") {
		t.Errorf("stderr = %q, must not claim access token was cleared when delete failed", humanStderr)
	}
}

func TestSignupKeyringSetFailureClearsStaleKeyringCredentials(t *testing.T) {
	const (
		oldKey = "AIzaSyPreviousKeyringKey1111111111old"
		newKey = "AIzaSyReplacementConfigKey2222222new"
	)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"models":[]}`)
	}))
	t.Cleanup(srv.Close)

	t.Run("deletes_existing_keyring_key_and_token_so_config_key_wins", func(t *testing.T) {
		kr := newStubSignupKeyring(true)
		kr.secrets["api-key"] = oldKey
		kr.secrets["access-token"] = "stale-keyring-token"
		kr.setErr = errors.New("keychain write denied")
		h := newSignupTestHarness(t, kr)
		h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
			return []byte(newKey), nil
		}

		stdout, stderr, code, err := h.exec(t, "y\n", "--signup", "--server-url", srv.URL, "-o", "json", "--color", "never")
		if err != nil || code != 0 {
			t.Fatalf("runSignup() = (code %d, err %v), want (0, nil)\nstderr: %s", code, err, stderr)
		}
		var got struct {
			Storage            string   `json:"storage"`
			KeychainStored     bool     `json:"keychain_stored"`
			ConfigFile         string   `json:"config_file"`
			Verified           bool     `json:"verified"`
			AccessTokenCleared bool     `json:"access_token_cleared"`
			Warnings           []string `json:"warnings"`
		}
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("json.Unmarshal(%q) failed: %v", stdout, err)
		}
		if got.Storage != "config_file" || got.KeychainStored || !got.Verified {
			t.Errorf("result = (storage=%q, keychain_stored=%v, verified=%v), want (config_file, false, true)", got.Storage, got.KeychainStored, got.Verified)
		}
		if !got.AccessTokenCleared {
			t.Errorf("access_token_cleared = false, want true after deleting stale keychain access-token")
		}
		if _, exists := kr.secrets["api-key"]; exists {
			t.Errorf("stale keychain api-key still present: %q", kr.secrets["api-key"])
		}
		if _, exists := kr.secrets["access-token"]; exists {
			t.Errorf("stale keychain access-token still present: %q", kr.secrets["access-token"])
		}
		joined := strings.Join(got.Warnings, "\n")
		if !strings.Contains(joined, "Could not store API key in OS keychain") {
			t.Errorf("warnings = %v, want keychain store failure warning", got.Warnings)
		}
		if strings.Contains(joined, "unlocks later") {
			t.Errorf("warnings = %v, unexpected 'unlocks later' wording for readable keychain", got.Warnings)
		}

		// Subsequent commands must resolve the new config-file key, not the replaced keychain key.
		resolvedKey, resolvedSource := config.ResolveSecurityCredential(&cobra.Command{}, "api-key")
		if resolvedKey != newKey || resolvedSource != "config" {
			t.Errorf("ResolveSecurityCredential(api-key) = (%q, %q), want (%q, config)", resolvedKey, resolvedSource, newKey)
		}
		if tok, src := config.ResolveSecurityCredential(&cobra.Command{}, "access-token"); tok != "" || src != "unset" {
			t.Errorf("ResolveSecurityCredential(access-token) = (%q, %q), want (\"\", unset)", tok, src)
		}
	})

	t.Run("warns_when_stale_keyring_delete_also_fails", func(t *testing.T) {
		kr := newStubSignupKeyring(true)
		kr.secrets["api-key"] = oldKey
		kr.secrets["access-token"] = "stale-keyring-token"
		kr.setErr = errors.New("keychain write denied")
		kr.deleteErr = errors.New("keychain read-only")
		h := newSignupTestHarness(t, kr)

		// Also seed a config-file access token to ensure access_token_cleared stays
		// false when the higher-precedence keychain access-token could not be deleted.
		cfgDir := filepath.Join(h.home, ".config", "gemini-api")
		if err := os.MkdirAll(cfgDir, 0o700); err != nil {
			t.Fatalf("MkdirAll(%q) failed: %v", cfgDir, err)
		}
		cfgPath := filepath.Join(cfgDir, "config.yaml")
		if err := os.WriteFile(cfgPath, []byte("version: 1\nsecurity:\n  access_token: old-config-token\n"), 0o600); err != nil {
			t.Fatalf("WriteFile(%q) failed: %v", cfgPath, err)
		}
		h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
			return []byte(newKey), nil
		}

		stdout, stderr, code, err := h.exec(t, "y\n", "--signup", "--server-url", srv.URL, "-o", "json", "--color", "never")
		if err != nil || code != 0 {
			t.Fatalf("runSignup() = (code %d, err %v), want (0, nil)\nstderr: %s", code, err, stderr)
		}
		var got struct {
			Storage            string   `json:"storage"`
			KeychainStored     bool     `json:"keychain_stored"`
			AccessTokenCleared bool     `json:"access_token_cleared"`
			Warnings           []string `json:"warnings"`
		}
		if err := json.Unmarshal([]byte(stdout), &got); err != nil {
			t.Fatalf("json.Unmarshal(%q) failed: %v", stdout, err)
		}
		if got.Storage != "config_file" || got.KeychainStored {
			t.Errorf("storage = (%q, %v), want (config_file, false)", got.Storage, got.KeychainStored)
		}
		if got.AccessTokenCleared {
			t.Errorf("access_token_cleared = true, want false when keychain access-token remains")
		}
		joined := strings.Join(got.Warnings, "\n")
		for _, want := range []string{
			"Could not store API key in OS keychain",
			"Could not remove existing api-key from OS keychain",
			"takes precedence",
			"Could not remove stale access-token from OS keychain",
		} {
			if !strings.Contains(joined, want) {
				t.Errorf("warnings = %v, want substring %q", got.Warnings, want)
			}
		}
		if strings.Contains(joined, "Cleared a previously stored OAuth access token") || strings.Contains(joined, "unlocks later") {
			t.Errorf("warnings = %v, unexpected cleared-token or unlocks-later message", got.Warnings)
		}
		saved, readErr := os.ReadFile(cfgPath)
		if readErr != nil {
			t.Fatalf("ReadFile(%q) failed: %v", cfgPath, readErr)
		}
		if !strings.Contains(string(saved), newKey) || strings.Contains(string(saved), "old-config-token") {
			t.Errorf("saved config missing new key or still contains old-config-token")
		}
	})
}

func TestSignupVerificationRefusesRedirectsWithoutForwardingKey(t *testing.T) {
	const rawKey = "AIzaSyRedirectGuardTestKey1234567890"
	var leakedHits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1beta/models":
			if got := r.Header.Get("x-goog-api-key"); got != rawKey {
				t.Errorf("initial request x-goog-api-key = %q, want candidate key", got)
			}
			http.Redirect(w, r, "/leaked", http.StatusFound)
		case "/leaked":
			leakedHits.Add(1)
			t.Errorf("redirect target /leaked was hit (x-goog-api-key=%q)", r.Header.Get("x-goog-api-key"))
			w.WriteHeader(http.StatusOK)
		default:
			t.Errorf("unexpected request path %q", r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	t.Cleanup(srv.Close)

	kr := newStubSignupKeyring(true)
	h := newSignupTestHarness(t, kr)
	h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
		return []byte(rawKey), nil
	}

	stdout, stderr, code, err := h.exec(t, "", "--signup", "--server-url", srv.URL, "-o", "json", "--color", "never")
	if err != nil || code != 0 {
		t.Fatalf("runSignup(302) = (code %d, err %v), want (0, nil)\nstderr: %s", code, err, stderr)
	}
	if leakedHits.Load() != 0 {
		t.Fatalf("/leaked received %d requests, want 0", leakedHits.Load())
	}
	var got struct {
		Verified bool     `json:"verified"`
		Warnings []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("json.Unmarshal(%q) failed: %v", stdout, err)
	}
	if got.Verified {
		t.Errorf("verified = true on 302 redirect, want false")
	}
	if !strings.Contains(strings.Join(got.Warnings, "\n"), "HTTP 302") {
		t.Errorf("warnings = %v, want HTTP 302 warning", got.Warnings)
	}
}

func TestAttachSignupAuthHelpIdempotencyAndDefaultDeps(t *testing.T) {
	if defaultSignupDeps().openBrowser == nil {
		t.Errorf("defaultSignupDeps().openBrowser = nil, want launchBrowser hook")
	}

	kr := newStubSignupKeyring(true)
	h := newSignupTestHarness(t, kr)
	root := h.buildRoot(t)
	// Attaching a second time must be a clean no-op rather than duplicating auth signup.
	if err := attachSignupWithDeps(root, h.deps); err != nil {
		t.Fatalf("second attachSignupWithDeps() failed: %v", err)
	}
	auth := findChild(root, "auth")
	if auth == nil {
		t.Fatal("auth command missing")
	}
	if auth.Long != "Manage authentication credentials for gemini-api." {
		t.Errorf("auth.Long = %q, want single-line summary without duplicated Subcommands block", auth.Long)
	}
	signupCount := 0
	for _, sub := range auth.Commands() {
		if sub.Name() == "signup" {
			signupCount++
		}
	}
	if signupCount != 1 {
		t.Fatalf("auth has %d signup subcommands, want 1", signupCount)
	}
}

func TestSignupAccessTokenClearedInJSONAndCancelMessage(t *testing.T) {
	const rawKey = "AIzaSyClearTokenAndCancel1234567890ok"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"models":[]}`)
	}))
	t.Cleanup(srv.Close)

	kr := newStubSignupKeyring(true)
	kr.secrets["access-token"] = "ya29.previous-token"
	h := newSignupTestHarness(t, kr)
	h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
		return []byte(rawKey), nil
	}

	stdout, stderr, code, err := h.exec(t, "", "--signup", "--server-url", srv.URL, "-o", "json", "--color", "never")
	if err != nil || code != 0 {
		t.Fatalf("runSignup() = (code %d, err %v), want (0, nil)\nstderr: %s", code, err, stderr)
	}
	var got struct {
		AccessTokenCleared bool     `json:"access_token_cleared"`
		Warnings           []string `json:"warnings"`
	}
	if err := json.Unmarshal([]byte(stdout), &got); err != nil {
		t.Fatalf("json.Unmarshal(%q) failed: %v", stdout, err)
	}
	if !got.AccessTokenCleared {
		t.Errorf("access_token_cleared = false, want true")
	}
	if !strings.Contains(strings.Join(got.Warnings, "\n"), "Cleared a previously stored OAuth access token") {
		t.Errorf("warnings = %v, want cleared access-token warning", got.Warnings)
	}

	// Simulate Ctrl+C at the password prompt: returns a clean cancellation message without modifying stored key.
	h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
		return nil, context.Canceled
	}
	_, cancelStderr, cancelCode, cancelErr := h.exec(t, "y\n", "--signup", "--server-url", srv.URL)
	if cancelErr == nil || cancelCode != 1 {
		t.Fatalf("runSignup(canceled) = (code %d, err %v), want exit code 1", cancelCode, cancelErr)
	}
	if !strings.Contains(cancelStderr, "sign-up cancelled; nothing was changed") {
		t.Errorf("cancel stderr = %q, want clean cancellation message", cancelStderr)
	}
	if strings.Contains(cancelStderr, "context canceled") || strings.Contains(cancelStderr, "Re-run with --debug") {
		t.Errorf("cancel stderr = %q, unexpected raw context canceled or --debug hint", cancelStderr)
	}
	if kr.secrets["api-key"] != rawKey {
		t.Errorf("stored api-key after cancel = %q, want preserved", kr.secrets["api-key"])
	}
}

func TestSignupSaveConfigFailureExitsOne(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("directory-in-place-of-config test targets POSIX paths")
	}
	const rawKey = "AIzaSySaveConfigFailKey1234567890err"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"models":[]}`)
	}))
	t.Cleanup(srv.Close)

	kr := newStubSignupKeyring(false)
	h := newSignupTestHarness(t, kr)
	// Make HOME read-only so config.Init sees ENOENT while config.SaveConfig fails with EACCES.
	if err := os.Chmod(h.home, 0o500); err != nil {
		t.Fatalf("Chmod(%q, 0500) failed: %v", h.home, err)
	}
	t.Cleanup(func() { _ = os.Chmod(h.home, 0o700) })
	h.deps.readPassword = func(context.Context, io.Reader) ([]byte, error) {
		return []byte(rawKey), nil
	}

	stdout, stderr, code, err := h.exec(t, "", "--signup", "--server-url", srv.URL, "--no-keyring")
	if err == nil || code != 1 {
		t.Fatalf("runSignup(unwritable config) = (code %d, err %v), want exit code 1\nstderr:\n%s", code, err, stderr)
	}
	if strings.Contains(stdout, rawKey) || strings.Contains(stderr, rawKey) {
		t.Errorf("raw key leaked on SaveConfig failure")
	}
}

func TestSignupRejectsCleartextRemoteServerURL(t *testing.T) {
	kr := newStubSignupKeyring(true)
	h := newSignupTestHarness(t, kr)
	_, stderr, code, err := h.exec(t, "", "--signup", "--server-url", "http://example.com")
	if err == nil || code != 2 {
		t.Fatalf("runSignup(--server-url http://example.com) = (code %d, err %v), want exit code 2\nstderr:\n%s", code, err, stderr)
	}
	if len(h.openedURLs) != 0 {
		t.Errorf("browser opened before validating --server-url: %v", h.openedURLs)
	}
}

func TestSignupDryRunPerformsZeroSideEffects(t *testing.T) {
	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	t.Cleanup(srv.Close)

	kr := newStubSignupKeyring(true)
	kr.secrets["api-key"] = "existing"
	h := newSignupTestHarness(t, kr)

	stdout, stderr, code, err := h.exec(t, "", "--signup", "--dry-run", "--server-url", srv.URL)
	if err != nil || code != 0 {
		t.Fatalf("runSignup(--dry-run) = (code %d, err %v), want (0, nil)", code, err)
	}
	if stdout != "" || !strings.HasPrefix(stderr, "[DRY-RUN] ") || !strings.Contains(stderr, signupURL) {
		t.Errorf("human --dry-run = (stdout %q, stderr %q), want empty stdout and [DRY-RUN] stderr", stdout, stderr)
	}

	jStdout, jStderr, jCode, jErr := h.exec(t, "", "--signup", "--dry-run", "-o", "json", "--server-url", srv.URL)
	if jErr != nil || jCode != 0 || jStderr != "" {
		t.Fatalf("runSignup(--dry-run -o json) = (code %d, err %v, stderr %q), want (0, nil, \"\")", jCode, jErr, jStderr)
	}
	var noop map[string]any
	if err := json.Unmarshal([]byte(jStdout), &noop); err != nil {
		t.Fatalf("json.Unmarshal(%q) failed: %v", jStdout, err)
	}
	if noop["dry_run"] != true || noop["local"] != true || noop["command"] != "gemini-api --signup" || noop["signup_url"] != signupURL {
		t.Errorf("dry-run JSON = %#v, want dry_run/local/command/signup_url", noop)
	}

	if hits.Load() != 0 || len(h.openedURLs) != 0 || kr.gets != 0 || kr.sets != 0 || kr.deletes != 0 {
		t.Errorf("side effects on --dry-run: hits=%d browser=%d gets=%d sets=%d deletes=%d, want all 0",
			hits.Load(), len(h.openedURLs), kr.gets, kr.sets, kr.deletes)
	}
	if _, statErr := os.Stat(filepath.Join(h.home, ".config")); !os.IsNotExist(statErr) {
		t.Errorf("dry-run created .config directory (stat err = %v)", statErr)
	}
}

func TestShouldSkipBrowserOpen(t *testing.T) {
	tests := []struct {
		name     string
		goos     string
		env      map[string]string
		files    map[string]string
		wantSkip bool
	}{
		{name: "macos_desktop", goos: "darwin", wantSkip: false},
		{name: "windows_desktop", goos: "windows", wantSkip: false},
		{name: "linux_x11", goos: "linux", env: map[string]string{"DISPLAY": ":0"}, wantSkip: false},
		{name: "linux_wayland", goos: "linux", env: map[string]string{"WAYLAND_DISPLAY": "wayland-0"}, wantSkip: false},
		{name: "linux_headless", goos: "linux", wantSkip: true},
		{name: "linux_wsl2_osrelease", goos: "linux", files: map[string]string{"/proc/sys/kernel/osrelease": "5.15.167.4-microsoft-standard-WSL2"}, wantSkip: false},
		{name: "linux_wsl2_env", goos: "linux", env: map[string]string{"WSL_DISTRO_NAME": "Ubuntu"}, wantSkip: false},
		{name: "linux_wsl2_inside_docker", goos: "linux", files: map[string]string{"/proc/sys/kernel/osrelease": "5.15.167.4-microsoft-standard-WSL2", "/.dockerenv": ""}, wantSkip: true},
		{name: "docker_container", goos: "linux", env: map[string]string{"DISPLAY": ":0"}, files: map[string]string{"/.dockerenv": ""}, wantSkip: true},
		{name: "podman_container", goos: "linux", env: map[string]string{"DISPLAY": ":0"}, files: map[string]string{"/run/.containerenv": ""}, wantSkip: true},
		{name: "ssh_connection", goos: "darwin", env: map[string]string{"SSH_CONNECTION": "1.2.3.4 1234 5.6.7.8 22"}, wantSkip: true},
		{name: "ssh_client", goos: "windows", env: map[string]string{"SSH_CLIENT": "1.2.3.4 1234 22"}, wantSkip: true},
		{name: "ssh_tty", goos: "linux", env: map[string]string{"DISPLAY": ":0", "SSH_TTY": "/dev/pts/1"}, wantSkip: true},
		{name: "codespaces", goos: "linux", env: map[string]string{"DISPLAY": ":0", "CODESPACES": "true"}, wantSkip: true},
		{name: "remote_containers", goos: "linux", env: map[string]string{"DISPLAY": ":0", "REMOTE_CONTAINERS": "true"}, wantSkip: true},
		{name: "devpod", goos: "linux", env: map[string]string{"DISPLAY": ":0", "DEVPOD": "true"}, wantSkip: true},
		{name: "gitpod", goos: "linux", env: map[string]string{"DISPLAY": ":0", "GITPOD_WORKSPACE_ID": "ws-1"}, wantSkip: true},
		{name: "coder", goos: "linux", env: map[string]string{"DISPLAY": ":0", "CODER": "true"}, wantSkip: true},
		{name: "cloud_shell", goos: "linux", env: map[string]string{"DISPLAY": ":0", "CLOUD_SHELL": "true"}, wantSkip: true},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			d := signupDeps{
				goos: tc.goos,
				getenv: func(k string) string {
					return tc.env[k]
				},
				stat: func(p string) (os.FileInfo, error) {
					if _, ok := tc.files[p]; ok {
						return nil, nil
					}
					return nil, os.ErrNotExist
				},
				readFile: func(p string) ([]byte, error) {
					if v, ok := tc.files[p]; ok {
						return []byte(v), nil
					}
					return nil, os.ErrNotExist
				},
			}
			if got := d.shouldSkipBrowserOpen(); got != tc.wantSkip {
				t.Errorf("shouldSkipBrowserOpen(%s) = %v, want %v", tc.name, got, tc.wantSkip)
			}
		})
	}
}

func TestBrowserCommandsAndURLAllowlist(t *testing.T) {
	for _, rejected := range []string{
		"",
		"http://aistudio.google.com/api-keys",
		"https://aistudio.google.com/api-keys?next=evil",
		"https://aistudio.google.com/api-keys#frag",
		"https://user@aistudio.google.com/api-keys",
		"https://evil.example/api-keys",
		"file:///etc/passwd",
		"https://aistudio.google.com/api-keys & calc.exe",
	} {
		if err := validateSignupBrowserURL(rejected); err == nil {
			t.Errorf("validateSignupBrowserURL(%q) = nil, want error", rejected)
		}
	}

	tests := []struct {
		name        string
		goos        string
		wsl         bool
		hasWSLView  bool
		failFirst   bool
		wantStarted browserCommand
	}{
		{
			name:        "darwin_open",
			goos:        "darwin",
			wantStarted: browserCommand{name: "open", args: []string{signupURL}},
		},
		{
			name:        "windows_rundll32",
			goos:        "windows",
			wantStarted: browserCommand{name: "rundll32", args: []string{"url.dll,FileProtocolHandler", signupURL}},
		},
		{
			name:        "linux_xdg_open",
			goos:        "linux",
			wantStarted: browserCommand{name: "xdg-open", args: []string{signupURL}},
		},
		{
			name:        "wsl2_prefers_wslview",
			goos:        "linux",
			wsl:         true,
			hasWSLView:  true,
			wantStarted: browserCommand{name: "wslview", args: []string{signupURL}},
		},
		{
			name:        "wsl2_falls_back_to_rundll32_when_wslview_missing",
			goos:        "linux",
			wsl:         true,
			hasWSLView:  false,
			wantStarted: browserCommand{name: "rundll32.exe", args: []string{"url.dll,FileProtocolHandler", signupURL}},
		},
		{
			name:        "wsl2_falls_back_to_rundll32_when_wslview_fails",
			goos:        "linux",
			wsl:         true,
			hasWSLView:  true,
			failFirst:   true,
			wantStarted: browserCommand{name: "rundll32.exe", args: []string{"url.dll,FileProtocolHandler", signupURL}},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var last browserCommand
			calls := 0
			d := signupDeps{
				goos: tc.goos,
				getenv: func(k string) string {
					if tc.wsl && k == "WSL_DISTRO_NAME" {
						return "Ubuntu"
					}
					return ""
				},
				readFile: func(string) ([]byte, error) { return nil, os.ErrNotExist },
				lookPath: func(bin string) (string, error) {
					if tc.hasWSLView && bin == "wslview" {
						return "/usr/bin/wslview", nil
					}
					return "", errors.New("not found")
				},
				startCommand: func(name string, args ...string) error {
					calls++
					if tc.failFirst && calls == 1 {
						return errors.New("wslview failed")
					}
					last = browserCommand{name: name, args: append([]string(nil), args...)}
					return nil
				},
			}
			if err := d.launchBrowser(signupURL); err != nil {
				t.Fatalf("launchBrowser(%s) unexpected error: %v", tc.name, err)
			}
			if last.name != tc.wantStarted.name || !slices.Equal(last.args, tc.wantStarted.args) {
				t.Errorf("launchBrowser(%s) started %+v, want %+v", tc.name, last, tc.wantStarted)
			}
		})
	}
}

func TestFormatSignupLinkOSC8(t *testing.T) {
	cmd := &cobra.Command{Use: "gemini-api"}
	cmd.Flags().String("color", "auto", "")

	var buf bytes.Buffer
	d := signupDeps{
		getenv:     func(string) string { return "" },
		lookupEnv:  func(string) (string, bool) { return "", false },
		isTerminal: func(io.Writer) bool { return true },
	}
	got := d.formatSignupLink(cmd, &buf, signupURL)
	want := "\x1b]8;;" + signupURL + "\x1b\\" + signupURL + "\x1b]8;;\x1b\\"
	if got != want {
		t.Errorf("formatSignupLink(color TTY) = %q, want %q", got, want)
	}

	// NO_COLOR disables OSC-8 markup, leaving the bare URL.
	dNoColor := d
	dNoColor.lookupEnv = func(k string) (string, bool) {
		if k == "NO_COLOR" {
			return "", true
		}
		return "", false
	}
	if got := dNoColor.formatSignupLink(cmd, &buf, signupURL); got != signupURL {
		t.Errorf("formatSignupLink(NO_COLOR) = %q, want %q", got, signupURL)
	}

	// --color=never disables OSC-8 markup.
	if err := cmd.Flags().Set("color", "never"); err != nil {
		t.Fatalf("Set(color=never) failed: %v", err)
	}
	if got := d.formatSignupLink(cmd, &buf, signupURL); got != signupURL {
		t.Errorf("formatSignupLink(--color=never) = %q, want %q", got, signupURL)
	}
}

func TestReadPasswordWithRestoreOnInterrupt(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	var restored atomic.Int32
	started := make(chan struct{})
	unblock := make(chan struct{})
	t.Cleanup(func() { close(unblock) })

	done := make(chan error, 1)
	go func() {
		_, err := readPasswordWithRestore(
			ctx,
			func() { restored.Add(1) },
			func() ([]byte, error) {
				close(started)
				<-unblock
				return nil, errors.New("interrupted")
			},
		)
		done <- err
	}()

	<-started
	cancel()
	err := <-done
	if !errors.Is(err, context.Canceled) {
		t.Errorf("readPasswordWithRestore(canceled) error = %v, want context.Canceled", err)
	}
	if got := restored.Load(); got != 1 {
		t.Errorf("terminal restore calls = %d, want 1", got)
	}
}
