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
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/google-gemini/gemini-api-cli/internal/client"
	"github.com/google-gemini/gemini-api-cli/internal/config"
	"github.com/google-gemini/gemini-api-cli/internal/flagutil"
	"github.com/google-gemini/gemini-api-cli/internal/output"
	"github.com/google-gemini/gemini-api-cli/internal/sdk"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/sdkinternal/hooks"
	"github.com/google-gemini/gemini-api-cli/internal/testclient"
	"github.com/google-gemini/gemini-api-cli/internal/usage"
	"github.com/spf13/cobra"
	"golang.org/x/term"
)

const (
	aiStudioAPIKeysURL         = "https://aistudio.google.com/api-keys"
	aiStudioBillingURL         = "https://aistudio.google.com/spend"
	authLoginFreeTierExample   = `gemini-api generate -m gemini-4-hydrogen "Hello from Gemini"`
	authLoginPaidTierExample   = `gemini-api generate "Hello from Gemini"`
	authLoginCommand           = "gemini-api auth login"
	authLoginAgentInstruction  = "Ask the user to run 'gemini-api auth login' in their terminal (or pass --api-key), or create a key at https://aistudio.google.com/api-keys and set GEMINI_API_KEY. Do not paste raw API keys into chat."
	authLoginVerifyTimeout     = 5 * time.Second
	authLoginWrappedAnnotation = "gemini_auth_login_wrapped"
	maxVerifyBodyBytes         = 64 << 10
	maxConfirmLineBytes        = 256
)

// remoteSessionEnvVars indicate an SSH, cloud IDE, or remote container session
// where launching a local GUI browser is either impossible or undesirable.
var remoteSessionEnvVars = []string{
	"SSH_CONNECTION",
	"SSH_CLIENT",
	"SSH_TTY",
	"CODESPACES",
	"REMOTE_CONTAINERS",
	"DEVPOD",
	"GITPOD_WORKSPACE_ID",
	"CODER",
	"CLOUD_SHELL",
}

// containerMarkerFiles exist inside standard Docker and Podman/OCI containers.
var containerMarkerFiles = []string{
	"/.dockerenv",
	"/run/.containerenv",
}

// truthyCIEnvVars indicate a non-interactive CI environment when set to "true" or "1".
var truthyCIEnvVars = []string{
	"CI",
	"GITHUB_ACTIONS",
	"GITLAB_CI",
	"BUILDKITE",
	"CLOUD_BUILD",
}

// authLoginDeps holds OS, terminal, browser, and HTTP hooks so tests exercise
// the full auth login flow hermetically across platforms without mutating
// global state.
type authLoginDeps struct {
	goos          string
	getenv        func(string) string
	lookupEnv     func(string) (string, bool)
	stat          func(string) (os.FileInfo, error)
	readFile      func(string) ([]byte, error)
	lookPath      func(string) (string, error)
	startCommand  func(name string, args ...string) error
	openBrowser   func(targetURL string) error
	isInteractive func(*cobra.Command) bool
	isTerminal    func(io.Writer) bool
	readLine      func(ctx context.Context, in io.Reader) (string, error)
	readPassword  func(ctx context.Context, in io.Reader) ([]byte, error)
	httpClient    func(*cobra.Command) client.HTTPClient
	userAgent     func() string
}

func defaultAuthLoginDeps() authLoginDeps {
	d := authLoginDeps{
		goos:          runtime.GOOS,
		getenv:        os.Getenv,
		lookupEnv:     os.LookupEnv,
		stat:          os.Stat,
		readFile:      os.ReadFile,
		lookPath:      exec.LookPath,
		startCommand:  startDetachedCommand,
		isInteractive: defaultAuthLoginInteractive,
		isTerminal:    isWriterTerminal,
		readLine:      readPromptLine,
		readPassword:  readPasswordFromTTY,
		httpClient:    defaultAuthLoginHTTPClient,
		userAgent:     defaultUserAgent,
	}
	d.openBrowser = d.launchBrowser
	return d
}

// attachAuthLogin upgrades the generated "auth login" command in place so bare
// interactive invocations guide API key setup through Google AI Studio while
// explicit --api-key / --access-token invocations delegate unchanged to the
// generated handler. "auth whoami", "auth logout", and "configure" stay as-is.
func attachAuthLogin(root *cobra.Command) error {
	return attachAuthLoginWithDeps(root, defaultAuthLoginDeps())
}

func attachAuthLoginWithDeps(root *cobra.Command, deps authLoginDeps) error {
	if root == nil {
		return errors.New("root command is nil")
	}
	auth := findChild(root, "auth")
	if auth == nil {
		return errors.New("expected the generated auth group to configure auth login")
	}
	login := findChild(auth, "login")
	if login == nil {
		return errors.New("command is not registered under auth")
	}
	if login.Annotations[authLoginWrappedAnnotation] == "true" {
		return nil
	}
	originalRunE := login.RunE
	if originalRunE == nil {
		return errors.New("command has no RunE")
	}

	// Cobra renders Available Commands directly from auth.Commands(); drop the
	// generated Subcommands list so help neither duplicates entries nor drifts.
	auth.Long = "Manage authentication credentials for gemini-api."

	login.Short = "Get a Gemini API key in Google AI Studio or store credentials"
	login.Long = "Guide through getting a Gemini API key in Google AI Studio\n" +
		"(" + aiStudioAPIKeysURL + "), verifying it with a read-only check, and\n" +
		"saving it to the OS keychain (with fallback to ~/.config/gemini-api/config.yaml).\n\n" +
		"On desktop terminals, opens Google AI Studio in your default browser; over SSH,\n" +
		"containers, or headless sessions, prints the link instead. Pass --api-key or\n" +
		"--access-token to store an existing credential directly without verification, or\n" +
		"use --agent-mode for a non-blocking structured setup prompt."
	login.Example = "  gemini-api auth login\n" +
		"  gemini-api auth login --no-keyring\n" +
		"  gemini-api auth login --api-key \"$GEMINI_API_KEY\"\n" +
		"  gemini-api auth login --access-token \"$GEMINI_ACCESS_TOKEN\""
	usage.MarkDynamic(login)
	login.Annotations[authLoginWrappedAnnotation] = "true"
	login.RunE = func(cmd *cobra.Command, args []string) error {
		if usageRequested(cmd) {
			return emitUsageKDL(cmd, cmd.OutOrStdout())
		}
		if flagutil.AnyFlagChanged(cmd, "api-key", "access-token") {
			return originalRunE(cmd, args)
		}
		return runAuthLogin(cmd, deps)
	}
	return nil
}

type authLoginAuthError struct {
	message      string
	leadingHints []string
}

func (e *authLoginAuthError) Error() string { return e.message }

func (e *authLoginAuthError) CLIReason() string { return output.ReasonCLIAuthentication }

func (e *authLoginAuthError) CLILeadingHints() []string { return e.leadingHints }

func newAuthLoginAuthError(message string, hints ...string) error {
	return &authLoginAuthError{message: message, leadingHints: hints}
}

type authLoginCancelledError struct{}

func (authLoginCancelledError) Error() string { return "login cancelled; nothing was changed" }

func (authLoginCancelledError) CLIOmitTypeHints() bool { return true }

func wrapAuthLoginCancel(err error) error {
	if errors.Is(err, context.Canceled) {
		return authLoginCancelledError{}
	}
	return err
}

func runAuthLogin(cmd *cobra.Command, deps authLoginDeps) error {
	output.InitAgentMode(cmd)
	if emitAuthLoginDryRun(cmd) {
		return nil
	}
	if !shouldRunInteractiveAuthLogin(cmd, deps) {
		return runNonInteractiveAuthLogin(cmd, deps)
	}
	return runInteractiveAuthLogin(cmd, deps)
}

func emitAuthLoginDryRun(cmd *cobra.Command) bool {
	if !client.IsDryRun(cmd) {
		return false
	}
	commandPath := cmd.CommandPath()
	message := fmt.Sprintf("%s guides API key setup via %s and saves the key locally; nothing was changed.", commandPath, aiStudioAPIKeysURL)
	if client.IsJSONDryRun(cmd) {
		_ = json.NewEncoder(cmd.OutOrStdout()).Encode(struct {
			DryRun    bool   `json:"dry_run"`
			Local     bool   `json:"local"`
			Command   string `json:"command"`
			SignupURL string `json:"signup_url"`
			Message   string `json:"message"`
		}{
			DryRun:    true,
			Local:     true,
			Command:   commandPath,
			SignupURL: aiStudioAPIKeysURL,
			Message:   message,
		})
		return true
	}
	fmt.Fprintln(cmd.ErrOrStderr(), "[DRY-RUN] "+message)
	return true
}

func isExplicitNonInteractive(cmd *cobra.Command) bool {
	if noInteractive, _ := flagutil.GetBoolFlag(cmd, "no-interactive"); noInteractive {
		return true
	}
	interactiveFlag, changed := flagutil.GetBoolFlag(cmd, "interactive")
	return changed && !interactiveFlag
}

func shouldRunInteractiveAuthLogin(cmd *cobra.Command, deps authLoginDeps) bool {
	if output.IsAgentMode() || isExplicitNonInteractive(cmd) || deps.inCI() {
		return false
	}
	return deps.isInteractive(cmd)
}

func runNonInteractiveAuthLogin(cmd *cobra.Command, deps authLoginDeps) error {
	if output.IsAgentMode() {
		return output.LocalResult(cmd, map[string]any{
			"status":       "action_required",
			"signup_url":   aiStudioAPIKeysURL,
			"billing_url":  aiStudioBillingURL,
			"next_step":    authLoginCommand,
			"instructions": authLoginAgentInstruction,
		})
	}
	if deps.inCI() {
		return newAuthLoginAuthError(
			"interactive login is not available in CI; set GEMINI_API_KEY as a CI secret",
			fmt.Sprintf("Create a Gemini API key at %s and configure GEMINI_API_KEY in your CI secrets, or pass --api-key / --access-token", aiStudioAPIKeysURL),
		)
	}
	hint := fmt.Sprintf("Run %q in an interactive terminal, pass --api-key or --access-token, or set GEMINI_API_KEY (get a key at %s)", authLoginCommand, aiStudioAPIKeysURL)
	if isExplicitNonInteractive(cmd) {
		return usageError("auth login requires --api-key or --access-token when interactive prompts are disabled", hint)
	}
	return usageError("interactive login requires a terminal; pass --api-key or --access-token, or set GEMINI_API_KEY", hint)
}

func runInteractiveAuthLogin(cmd *cobra.Command, deps authLoginDeps) error {
	verifyEndpoint, verifyTimeout, err := resolveAuthLoginVerifyTarget(cmd)
	if err != nil {
		return err
	}

	explicitNoKeyring := isExplicitNoKeyring(cmd)
	cfg := config.GetConfig()
	if cfg == nil {
		cfg = &config.Config{}
	}

	errOut := cmd.ErrOrStderr()
	existingKey := config.GetStoredSecret("api-key", cfg.Security.ApiKey)
	if existingKey != "" {
		config.RegisterSecret(existingKey)
		maskedExisting := maskAPIKey(existingKey)
		fmt.Fprintf(errOut, "An API key is already saved (%s). Replace it? [y/N]: ", maskedExisting)
		answer, readErr := deps.readLine(cmd.Context(), cmd.InOrStdin())
		if readErr != nil {
			if errors.Is(readErr, io.EOF) {
				fmt.Fprintln(errOut)
				return nil
			}
			return wrapAuthLoginCancel(readErr)
		}
		if !isAffirmativeAnswer(answer) {
			if !output.IsMachineMode(cmd) {
				fmt.Fprintln(errOut, "Kept existing API key; nothing was changed.")
			}
			return nil
		}
	}

	link := deps.formatAuthLoginLink(cmd, errOut, aiStudioAPIKeysURL)
	if deps.shouldSkipBrowserOpen() {
		fmt.Fprintf(errOut, "Open this link in any browser to get a Gemini API key:\n  %s\n", link)
	} else {
		fmt.Fprintf(errOut, "Get a Gemini API key in Google AI Studio (opening browser):\n  %s\n", link)
		if deps.openBrowser != nil {
			// Ignore launcher failures because the URL is already printed above.
			_ = deps.openBrowser(aiStudioAPIKeysURL)
		}
	}

	fmt.Fprint(errOut, "Paste your API key: ")
	rawKey, err := deps.readPassword(cmd.Context(), cmd.InOrStdin())
	fmt.Fprintln(errOut)
	if err != nil {
		if errors.Is(err, io.EOF) && len(rawKey) == 0 {
			return usageError("no API key entered", fmt.Sprintf("Create or copy a Gemini API key at %s and run %q again", aiStudioAPIKeysURL, authLoginCommand))
		}
		return wrapAuthLoginCancel(err)
	}

	apiKey, err := validatePastedAPIKey(string(rawKey))
	// Clear the raw byte buffer as soon as the string has been validated.
	clear(rawKey)
	if err != nil {
		return err
	}
	// Register the key for redaction immediately before any network call, storage, or logging.
	config.RegisterSecret(apiKey)

	verified, verifyWarning, err := verifyAuthLoginAPIKey(cmd.Context(), cmd, deps, verifyEndpoint, verifyTimeout, apiKey)
	if err != nil {
		return wrapAuthLoginCancel(err)
	}

	var warnings []string
	if verifyWarning != "" {
		warnings = append(warnings, verifyWarning)
	}

	hadConfigAccessToken := cfg.Security.AccessToken != ""
	updatedCfg := *cfg
	storeErr := config.StoreSecret("api-key", apiKey, &updatedCfg.Security.ApiKey)
	keychainStored := storeErr == nil
	updatedCfg.Security.AccessToken = ""

	configPath := config.GetConfigPath()
	if deps.goos != "windows" && configPath != "" && !keychainStored {
		// Tighten permissions on any pre-existing config file before writing the fallback key.
		_ = os.Chmod(configPath, 0o600)
	}
	if err := config.SaveConfig(&updatedCfg); err != nil {
		return runtimeError(fmt.Sprintf("saving configuration: %v", err))
	}
	if configPath == "" {
		configPath = config.GetConfigPath()
	}
	if deps.goos != "windows" && configPath != "" {
		if err := os.Chmod(configPath, 0o600); err != nil {
			warnings = append(warnings, fmt.Sprintf("Could not restrict permissions on %s to 0600: %v", configPath, err))
		}
	}

	keyringTokenCleared := false
	keyringReadable := config.KeyringAvailable()
	keyringTokenAbsent := explicitNoKeyring || (!keychainStored && !keyringReadable && !config.KeyringDisabled())
	if !keychainStored {
		if keyringReadable {
			warnings = append(warnings, fmt.Sprintf("Could not store API key in OS keychain (%v); saved API key to %s.", storeErr, configPath))
			hadKeyringAPIKey := config.GetKeyringValue("api-key") != ""
			if err := config.DeleteStoredSecret("api-key"); err != nil {
				warnings = append(warnings, fmt.Sprintf("Could not remove existing api-key from OS keychain: %v. While present, it takes precedence over %s (pass --no-keyring to use the config file).", err, configPath))
			} else if !config.KeyringAvailable() {
				if hadKeyringAPIKey {
					warnings = append(warnings, fmt.Sprintf("OS keychain stopped responding before the previous keychain api-key could be cleared; if it unlocks later, it may take precedence over %s.", configPath))
				} else {
					warnings = append(warnings, fmt.Sprintf("OS keychain stopped responding while clearing stale keychain credentials; if it unlocks later, an older keychain credential may take precedence over %s.", configPath))
				}
			}
			// Re-check in case GetKeyringValue or DeleteStoredSecret timed out and disabled the keychain.
			keyringReadable = config.KeyringAvailable()
		} else if !explicitNoKeyring {
			warnings = append(warnings, fmt.Sprintf("OS keychain was unavailable; saved API key to %s. If the OS keychain unlocks later, an older keychain credential may take precedence over the config file.", configPath))
		}
	}
	if keychainStored || keyringReadable {
		hadKeyringAccessToken := config.GetKeyringValue("access-token") != ""
		if err := config.DeleteStoredSecret("access-token"); err != nil {
			warnings = append(warnings, fmt.Sprintf("Could not remove stale access-token from OS keychain: %v", err))
		} else if !config.KeyringAvailable() {
			warnings = append(warnings, accessTokenTimeoutWarning(keychainStored, hadKeyringAccessToken, configPath))
		} else {
			keyringTokenAbsent = true
			keyringTokenCleared = hadKeyringAccessToken
		}
	}

	accessTokenCleared := keyringTokenCleared || (hadConfigAccessToken && keyringTokenAbsent)
	if accessTokenCleared {
		warnings = append(warnings, "Cleared a previously stored OAuth access token so the saved API key is used.")
	}

	shadowedByEnv := detectShadowingEnvVars(deps.getenv)
	if len(shadowedByEnv) == 1 {
		warnings = append(warnings, fmt.Sprintf("%s is set in your environment and currently overrides the saved API key.", shadowedByEnv[0]))
	} else if len(shadowedByEnv) > 1 {
		warnings = append(warnings, fmt.Sprintf("%s are set in your environment and currently override the saved API key.", strings.Join(shadowedByEnv, " and ")))
	}
	for i, w := range warnings {
		warnings[i] = config.ScrubSecrets(w)
	}

	masked := maskAPIKey(apiKey)
	storage := "config_file"
	if keychainStored {
		storage = "keyring"
	}

	if output.IsMachineMode(cmd) {
		return output.LocalResult(cmd, map[string]any{
			"status":               "authenticated",
			"api_key_masked":       masked,
			"storage":              storage,
			"keychain_stored":      keychainStored,
			"config_file":          configPath,
			"verified":             verified,
			"access_token_cleared": accessTokenCleared,
			"signup_url":           aiStudioAPIKeysURL,
			"billing_url":          aiStudioBillingURL,
			"free_tier_example":    authLoginFreeTierExample,
			"paid_tier_example":    authLoginPaidTierExample,
			"shadowed_by_env":      nonNilSlice(shadowedByEnv),
			"warnings":             nonNilSlice(warnings),
		})
	}

	for _, w := range warnings {
		fmt.Fprintf(errOut, "Warning: %s\n", w)
	}

	location := configPath
	if keychainStored {
		location = "OS keychain"
	}
	out := cmd.OutOrStdout()
	if verified {
		fmt.Fprintf(out, "API key verified and saved to %s (%s).\n", location, masked)
	} else {
		fmt.Fprintf(out, "API key saved to %s (%s) (unverified).\n", location, masked)
	}
	fmt.Fprintln(out)
	fmt.Fprintln(out, "Next steps:")
	fmt.Fprintf(out, "  Free Tier:  %s\n", authLoginFreeTierExample)
	fmt.Fprintf(out, "  Paid Tier:  %s  (add billing: %s)\n", authLoginPaidTierExample, aiStudioBillingURL)
	return nil
}

func isAffirmativeAnswer(answer string) bool {
	switch strings.ToLower(strings.TrimSpace(answer)) {
	case "y", "yes":
		return true
	default:
		return false
	}
}

func isExplicitNoKeyring(cmd *cobra.Command) bool {
	if noKeyring, changed := flagutil.GetBoolFlag(cmd, "no-keyring"); changed {
		return noKeyring
	}
	return config.GetString("no-keyring") == "true"
}

func accessTokenTimeoutWarning(keychainStored, hadKeyringAccessToken bool, configPath string) string {
	if keychainStored {
		if hadKeyringAccessToken {
			return `OS keychain stopped responding before the stale keychain access-token could be cleared; if it unlocks later, that token may still be used (run "gemini-api configure --clear access-token" to clear it).`
		}
		return `OS keychain stopped responding while clearing any stale keychain access-token; if it unlocks later, an older token may still be used (run "gemini-api configure --clear access-token" to clear it).`
	}
	if hadKeyringAccessToken {
		return fmt.Sprintf("OS keychain stopped responding before the stale keychain access-token could be cleared; if it unlocks later, it may take precedence over %s.", configPath)
	}
	return fmt.Sprintf("OS keychain stopped responding while clearing any stale keychain access-token; if it unlocks later, an older keychain credential may take precedence over %s.", configPath)
}

func detectShadowingEnvVars(getenv func(string) string) []string {
	var shadowed []string
	for _, name := range []string{"GEMINI_API_KEY", "GEMINI_ACCESS_TOKEN"} {
		if getenv(name) != "" {
			shadowed = append(shadowed, name)
		}
	}
	return shadowed
}

func nonNilSlice(items []string) []string {
	if items == nil {
		return []string{}
	}
	return items
}

// maskAPIKey returns a fixed-width masked representation matching whoami,
// revealing at most the first 2 and last 2 characters without leaking length.
func maskAPIKey(key string) string {
	if key == "" {
		return "(not set)"
	}
	runes := []rune(key)
	if len(runes) <= 4 {
		return "****"
	}
	return string(runes[:2]) + "******" + string(runes[len(runes)-2:])
}

// validatePastedAPIKey trims surrounding whitespace and rejects empty input or
// keys containing internal whitespace, control, or non-printable ASCII characters.
// It never echoes the candidate key in returned error messages.
func validatePastedAPIKey(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	hint := fmt.Sprintf("Create or copy a Gemini API key at %s and run %q again", aiStudioAPIKeysURL, authLoginCommand)
	if trimmed == "" {
		return "", usageError("no API key entered", hint)
	}
	for _, r := range trimmed {
		if unicode.IsSpace(r) || unicode.IsControl(r) {
			return "", usageError("API key must not contain whitespace or control characters", hint)
		}
		if r > unicode.MaxASCII || !unicode.IsPrint(r) {
			return "", usageError("API key contains invalid non-ASCII characters", hint)
		}
	}
	return trimmed, nil
}

func resolveAuthLoginVerifyTarget(cmd *cobra.Command) (string, time.Duration, error) {
	baseURL := sdk.ServerList[0]
	if serverURL, _ := flagutil.GetStringFlag(cmd, "server-url"); serverURL != "" {
		if err := flagutil.ValidateServerURL(serverURL); err != nil {
			return "", 0, err
		}
		parsed, err := url.Parse(serverURL)
		if err != nil {
			return "", 0, usageError(fmt.Sprintf("invalid --server-url %q", serverURL))
		}
		if parsed.User != nil || parsed.RawQuery != "" || parsed.Fragment != "" {
			return "", 0, usageError("--server-url must not include userinfo, query parameters, or fragments")
		}
		if strings.EqualFold(parsed.Scheme, "http") && !isLoopbackHost(parsed.Hostname()) {
			return "", 0, usageError("--server-url must use https:// when verifying an API key (http:// is allowed only for localhost)")
		}
		baseURL = serverURL
	}
	baseURL = strings.TrimRight(baseURL, "/")

	apiVersion := resolveAPIVersion(cmd)
	if !validAPIVersion(apiVersion) {
		return "", 0, usageError("--api-version must be non-empty, contain only letters, numbers, '.', '_', or '-', and cannot be '.' or '..'")
	}

	timeout := authLoginVerifyTimeout
	timeoutStr, changed := flagutil.GetStringFlag(cmd, "timeout")
	if !changed || timeoutStr == "" {
		timeoutStr = config.GetString("timeout")
	}
	if timeoutStr != "" {
		d, err := time.ParseDuration(timeoutStr)
		if err != nil {
			return "", 0, flagutil.WithCLIValidation(fmt.Errorf("invalid --timeout value %q: %w", timeoutStr, err))
		}
		if d <= 0 {
			return "", 0, flagutil.WithCLIValidation(fmt.Errorf("invalid --timeout value %q: must be a positive Go duration", timeoutStr))
		}
		if d < timeout {
			timeout = d
		}
	}

	endpoint := fmt.Sprintf("%s/%s/models?pageSize=1", baseURL, apiVersion)
	return endpoint, timeout, nil
}

func isLoopbackHost(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}

func defaultAuthLoginHTTPClient(cmd *cobra.Command) client.HTTPClient {
	// Refuse redirects so the candidate API key is never forwarded to another location.
	var httpClient client.HTTPClient = &http.Client{
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
	if tc := testclient.NewTestHTTPClient(); tc != nil {
		httpClient = tc
	}
	return client.WrapClientForDiagnostics(cmd, httpClient)
}

// verifyAuthLoginAPIKey performs a bounded read-only GET /{apiVersion}/models?pageSize=1
// check. Definitive credential rejections return an exit-3 authentication error
// without saving; transient, network, and non-auth account/region errors return
// verified=false with a warning so valid keys are still saved.
func verifyAuthLoginAPIKey(ctx context.Context, cmd *cobra.Command, deps authLoginDeps, endpoint string, timeout time.Duration, apiKey string) (bool, string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	verifyCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	req, err := http.NewRequestWithContext(verifyCtx, http.MethodGet, endpoint, nil)
	if err != nil {
		return false, "", runtimeError(fmt.Sprintf("building verification request: %v", err))
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", deps.userAgent())
	req.Header.Set("x-goog-api-key", apiKey)

	res, err := deps.httpClient(cmd).Do(req)
	if err != nil {
		// If the user interrupted the command (Ctrl+C), stop without saving.
		if ctx.Err() != nil {
			return false, "", ctx.Err()
		}
		if errors.Is(err, context.DeadlineExceeded) || isTimeoutError(err) {
			return false, fmt.Sprintf("Could not verify API key (verification request timed out after %s); saved anyway.", timeout), nil
		}
		return false, fmt.Sprintf("Could not verify API key (%s); saved anyway.", config.ScrubSecrets(err.Error())), nil
	}

	body, _ := io.ReadAll(io.LimitReader(res.Body, maxVerifyBodyBytes))
	_, _ = io.Copy(io.Discard, io.LimitReader(res.Body, maxVerifyBodyBytes))
	_ = res.Body.Close()

	return classifyVerifyResponse(res.StatusCode, body)
}

func isTimeoutError(err error) bool {
	var netErr net.Error
	return errors.As(err, &netErr) && netErr.Timeout()
}

type parsedVerifyError struct {
	message string
	status  string
	code    string
	reasons []string
}

func parseVerifyErrorBody(body []byte) parsedVerifyError {
	var parsed parsedVerifyError
	raw := body
	var list []json.RawMessage
	if json.Unmarshal(body, &list) == nil && len(list) == 1 {
		raw = list[0]
	}
	var doc struct {
		Error struct {
			Code    any    `json:"code"`
			Status  string `json:"status"`
			Message string `json:"message"`
			Details []struct {
				Reason string `json:"reason"`
			} `json:"details"`
		} `json:"error"`
	}
	if json.Unmarshal(raw, &doc) != nil {
		return parsed
	}
	parsed.message = strings.TrimSpace(doc.Error.Message)
	parsed.status = strings.TrimSpace(doc.Error.Status)
	if codeStr, ok := doc.Error.Code.(string); ok {
		parsed.code = strings.TrimSpace(codeStr)
	}
	for _, detail := range doc.Error.Details {
		if r := strings.TrimSpace(detail.Reason); r != "" {
			parsed.reasons = append(parsed.reasons, r)
		}
	}
	return parsed
}

func (p parsedVerifyError) hasReason(targets ...string) bool {
	for _, r := range p.reasons {
		for _, target := range targets {
			if strings.EqualFold(r, target) {
				return true
			}
		}
	}
	return false
}

func classifyVerifyResponse(statusCode int, body []byte) (bool, string, error) {
	if statusCode >= http.StatusOK && statusCode < http.StatusMultipleChoices {
		return true, "", nil
	}

	parsed := parseVerifyErrorBody(body)
	lowerMsg := strings.ToLower(parsed.message)
	invalidKeyHint := fmt.Sprintf("Create or copy a valid Gemini API key at %s and run %q again", aiStudioAPIKeysURL, authLoginCommand)

	switch statusCode {
	case http.StatusUnauthorized:
		return false, "", newAuthLoginAuthError(formatRejectedKeyMessage(statusCode, parsed.message), invalidKeyHint)

	case http.StatusBadRequest:
		if isInvalidKeyBadRequest(parsed, lowerMsg) {
			return false, "", newAuthLoginAuthError(formatRejectedKeyMessage(statusCode, parsed.message), invalidKeyHint)
		}
		if strings.Contains(lowerMsg, "free tier is not available in your country") {
			return false, fmt.Sprintf("Saved API key, but the Free Tier is not available in your region. Enable billing at %s before making requests.", aiStudioBillingURL), nil
		}
		if isLocationUnsupportedMessage(lowerMsg) {
			return false, "Saved API key, but the Gemini API is not available in your current location.", nil
		}
		return false, fmt.Sprintf("Could not verify API key (HTTP %d); saved anyway.", statusCode), nil

	case http.StatusPaymentRequired:
		if hooks.IsDepletedPrepayMessage(lowerMsg) {
			return false, fmt.Sprintf("Saved API key, but Prepay credits are depleted. Top up your balance at %s.", aiStudioBillingURL), nil
		}
		if strings.EqualFold(parsed.code, "payment_required") && !hooks.IsSubscriptionQuotaMessage(lowerMsg) {
			return false, fmt.Sprintf("Saved API key, but payment is required — check your Prepay balance or billing at %s.", aiStudioBillingURL), nil
		}
		return false, fmt.Sprintf("Could not verify API key (HTTP %d); saved anyway.", statusCode), nil

	case http.StatusForbidden:
		if warning, ok := nonAuthForbiddenWarning(parsed, lowerMsg); ok {
			return false, warning, nil
		}
		return false, "", newAuthLoginAuthError(formatRejectedKeyMessage(statusCode, parsed.message), forbiddenKeyHint(parsed, invalidKeyHint))

	case http.StatusTooManyRequests:
		return false, "Could not verify API key (HTTP 429 rate limited); saved anyway.", nil

	default:
		return false, fmt.Sprintf("Could not verify API key (HTTP %d); saved anyway.", statusCode), nil
	}
}

func isInvalidKeyBadRequest(parsed parsedVerifyError, lowerMsg string) bool {
	if parsed.hasReason("API_KEY_INVALID", "API_KEY_EXPIRED", "API_KEY_NOT_FOUND", "API_KEY_MISSING", "CREDENTIALS_MISSING") {
		return true
	}
	for _, marker := range []string{
		"api key not valid",
		"api key is invalid",
		"api key expired",
		"api key not found",
		"invalid api key",
		"api_key_invalid",
	} {
		if strings.Contains(lowerMsg, marker) {
			return true
		}
	}
	return false
}

// nonAuthForbiddenWarning identifies 403 responses where the key itself was
// recognized as authentic, such as Free Tier verification gates, billing-only
// project gates, or regional availability blocks. All other 403 responses
// (invalid, leaked, deleted, disabled, suspended, or restricted keys) fail
// closed so they never overwrite an existing working key.
func nonAuthForbiddenWarning(parsed parsedVerifyError, lowerMsg string) (string, bool) {
	if parsed.hasReason("FREE_TIER_VERIFICATION_REQUIRED", "ACCOUNT_VERIFICATION_REQUIRED") || strings.Contains(lowerMsg, "must be verified") {
		return fmt.Sprintf("Saved API key, but verification is required in Google AI Studio (%s), or enable billing at %s.", aiStudioAPIKeysURL, aiStudioBillingURL), true
	}
	if parsed.hasReason("BILLING_DISABLED") || strings.Contains(lowerMsg, "requires billing to be enabled") || strings.Contains(lowerMsg, "free tier is not available") || strings.Contains(lowerMsg, "outstanding balance") {
		return fmt.Sprintf("Saved API key, but billing is required for this project. Enable or update billing at %s.", aiStudioBillingURL), true
	}
	if isLocationUnsupportedMessage(lowerMsg) {
		return "Saved API key, but the Gemini API is not available in your current location.", true
	}
	return "", false
}

func isLocationUnsupportedMessage(lowerMsg string) bool {
	return strings.Contains(lowerMsg, "location is not supported") ||
		strings.Contains(lowerMsg, "not available in your current location") ||
		strings.Contains(lowerMsg, "not available in your country")
}

func forbiddenKeyHint(parsed parsedVerifyError, fallback string) string {
	switch {
	case parsed.hasReason("API_KEY_HTTP_REFERRER_BLOCKED", "API_KEY_IP_ADDRESS_BLOCKED", "API_KEY_ANDROID_APP_BLOCKED", "API_KEY_IOS_APP_BLOCKED", "API_KEY_SERVICE_BLOCKED"):
		return fmt.Sprintf("This key's restrictions block Gemini API CLI calls. Create a Gemini API key without client restrictions at %s and run %q again", aiStudioAPIKeysURL, authLoginCommand)
	case parsed.hasReason("SERVICE_DISABLED"):
		return fmt.Sprintf("The Generative Language API is disabled on this key's project. Enable it or create a key in Google AI Studio at %s and run %q again", aiStudioAPIKeysURL, authLoginCommand)
	default:
		return fallback
	}
}

func formatRejectedKeyMessage(statusCode int, serverMsg string) string {
	clean := strings.TrimSpace(config.ScrubSecrets(serverMsg))
	if clean == "" {
		return fmt.Sprintf("API key was rejected by the Gemini API (HTTP %d); stored credentials were not changed", statusCode)
	}
	return fmt.Sprintf("API key was rejected by the Gemini API (HTTP %d): %s", statusCode, clean)
}

func (d authLoginDeps) inCI() bool {
	for _, name := range truthyCIEnvVars {
		switch strings.ToLower(strings.TrimSpace(d.getenv(name))) {
		case "true", "1":
			return true
		}
	}
	return strings.TrimSpace(d.getenv("JENKINS_URL")) != ""
}

func (d authLoginDeps) shouldSkipBrowserOpen() bool {
	for _, name := range remoteSessionEnvVars {
		if strings.TrimSpace(d.getenv(name)) != "" {
			return true
		}
	}
	for _, marker := range containerMarkerFiles {
		if _, err := d.stat(marker); err == nil { // if NO error: container marker exists
			return true
		}
	}
	switch d.goos {
	case "darwin", "windows":
		return false
	case "linux":
		if d.isWSL() {
			return false
		}
		hasDisplay := strings.TrimSpace(d.getenv("DISPLAY")) != ""
		hasWayland := strings.TrimSpace(d.getenv("WAYLAND_DISPLAY")) != ""
		return !hasDisplay && !hasWayland
	default:
		return true
	}
}

func (d authLoginDeps) isWSL() bool {
	if d.goos != "linux" {
		return false
	}
	if strings.TrimSpace(d.getenv("WSL_DISTRO_NAME")) != "" || strings.TrimSpace(d.getenv("WSL_INTEROP")) != "" {
		return true
	}
	for _, path := range []string{"/proc/sys/kernel/osrelease", "/proc/version"} {
		data, err := d.readFile(path)
		if err == nil && strings.Contains(strings.ToLower(string(data)), "microsoft") {
			return true
		}
	}
	return false
}

// validateAuthLoginBrowserURL enforces that browser launch only ever opens the
// exact pinned HTTPS Google AI Studio API keys URL.
func validateAuthLoginBrowserURL(targetURL string) error {
	if targetURL != aiStudioAPIKeysURL {
		return fmt.Errorf("refusing to open unapproved URL %q", targetURL)
	}
	parsed, err := url.Parse(targetURL)
	if err != nil {
		return fmt.Errorf("invalid Google AI Studio URL: %v", err)
	}
	validTarget := parsed.Scheme == "https" && parsed.Host == "aistudio.google.com" && parsed.Path == "/api-keys"
	cleanTarget := parsed.User == nil && parsed.RawQuery == "" && parsed.Fragment == ""
	if !validTarget || !cleanTarget {
		return fmt.Errorf("refusing to open malformed Google AI Studio URL %q", targetURL)
	}
	return nil
}

type browserCommand struct {
	name string
	args []string
}

func (d authLoginDeps) browserCommands(targetURL string) ([]browserCommand, error) {
	if err := validateAuthLoginBrowserURL(targetURL); err != nil {
		return nil, err
	}
	switch d.goos {
	case "darwin":
		return []browserCommand{{name: "open", args: []string{targetURL}}}, nil
	case "windows":
		// Use rundll32 url.dll,FileProtocolHandler directly; never invoke cmd.exe /c start.
		return []browserCommand{{name: "rundll32", args: []string{"url.dll,FileProtocolHandler", targetURL}}}, nil
	case "linux":
		if d.isWSL() {
			var cmds []browserCommand
			if d.lookPath != nil {
				if _, err := d.lookPath("wslview"); err == nil { // if NO error: wslview is installed
					cmds = append(cmds, browserCommand{name: "wslview", args: []string{targetURL}})
				}
			}
			cmds = append(cmds, browserCommand{name: "rundll32.exe", args: []string{"url.dll,FileProtocolHandler", targetURL}})
			return cmds, nil
		}
		return []browserCommand{{name: "xdg-open", args: []string{targetURL}}}, nil
	default:
		return nil, fmt.Errorf("unsupported operating system %q", d.goos)
	}
}

func (d authLoginDeps) launchBrowser(targetURL string) error {
	cmds, err := d.browserCommands(targetURL)
	if err != nil {
		return err
	}
	var lastErr error
	for _, c := range cmds {
		err := d.startCommand(c.name, c.args...)
		if err == nil { // if NO error: launcher started
			return nil
		}
		lastErr = err
	}
	return lastErr
}

func startDetachedCommand(name string, args ...string) error {
	c := exec.Command(name, args...)
	c.Stdin = nil
	c.Stdout = io.Discard
	c.Stderr = io.Discard
	if err := c.Start(); err != nil {
		return err
	}
	// Reap the launcher process asynchronously so it neither blocks input nor leaves a zombie.
	go func() {
		_ = c.Wait()
	}()
	return nil
}

// formatAuthLoginLink wraps targetURL in an OSC-8 clickable hyperlink when w is
// a color-enabled terminal, keeping the full plain URL as the visible text.
func (d authLoginDeps) formatAuthLoginLink(cmd *cobra.Command, w io.Writer, targetURL string) string {
	if !d.shouldEmitHyperlink(cmd, w) {
		return targetURL
	}
	return "\x1b]8;;" + targetURL + "\x1b\\" + targetURL + "\x1b]8;;\x1b\\"
}

func (d authLoginDeps) shouldEmitHyperlink(cmd *cobra.Command, w io.Writer) bool {
	if output.IsAgentMode() || d.isTerminal == nil || !d.isTerminal(w) {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(d.getenv("TERM")), "dumb") {
		return false
	}
	colorFlag, _ := flagutil.GetStringFlag(cmd, "color")
	switch colorFlag {
	case "never":
		return false
	case "always":
		return true
	default:
		if d.lookupEnv != nil {
			if _, noColor := d.lookupEnv("NO_COLOR"); noColor {
				return false
			}
		}
		return true
	}
}

func defaultAuthLoginInteractive(cmd *cobra.Command) bool {
	if cmd == nil {
		return false
	}
	return isReaderTerminal(cmd.InOrStdin()) && isWriterTerminal(cmd.OutOrStdout())
}

func isReaderTerminal(r io.Reader) bool {
	f, ok := r.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

func isWriterTerminal(w io.Writer) bool {
	f, ok := w.(*os.File)
	return ok && term.IsTerminal(int(f.Fd()))
}

// readPromptLine reads a single newline-terminated line byte-by-byte so it
// never buffers ahead of a subsequent term.ReadPassword call on the same fd.
func readPromptLine(ctx context.Context, in io.Reader) (string, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	type lineResult struct {
		line string
		err  error
	}
	ch := make(chan lineResult, 1)
	go func() {
		var buf []byte
		var one [1]byte
		for {
			n, err := in.Read(one[:])
			if n > 0 {
				if one[0] == '\n' {
					ch <- lineResult{line: strings.TrimSuffix(string(buf), "\r")}
					return
				}
				if len(buf) < maxConfirmLineBytes {
					buf = append(buf, one[0])
				}
			}
			if err != nil {
				if errors.Is(err, io.EOF) && len(buf) > 0 {
					ch <- lineResult{line: strings.TrimSuffix(string(buf), "\r")}
					return
				}
				ch <- lineResult{err: err}
				return
			}
		}
	}()

	select {
	case <-ctx.Done():
		return "", ctx.Err()
	case res := <-ch:
		return res.line, res.err
	}
}

// readPasswordFromTTY reads a hidden secret from a terminal file descriptor and
// restores terminal echo even if interrupted by SIGINT or context cancellation.
func readPasswordFromTTY(ctx context.Context, in io.Reader) ([]byte, error) {
	f, ok := in.(*os.File)
	if !ok {
		return nil, errors.New("standard input is not a terminal")
	}
	fd := int(f.Fd())
	if !term.IsTerminal(fd) {
		return nil, errors.New("standard input is not a terminal")
	}
	savedState, stateErr := term.GetState(fd)
	var restoreFn func()
	if stateErr == nil && savedState != nil {
		restoreFn = func() { _ = term.Restore(fd, savedState) }
	}
	return readPasswordWithRestore(ctx, restoreFn, func() ([]byte, error) {
		return term.ReadPassword(fd)
	})
}

func readPasswordWithRestore(ctx context.Context, restore func(), readFn func() ([]byte, error)) ([]byte, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	sigCtx, stop := signal.NotifyContext(ctx, os.Interrupt)
	defer stop()

	var once sync.Once
	restoreOnce := func() {
		if restore != nil {
			once.Do(restore)
		}
	}
	defer restoreOnce()

	type passwordResult struct {
		data []byte
		err  error
	}
	ch := make(chan passwordResult, 1)
	go func() {
		data, err := readFn()
		ch <- passwordResult{data: data, err: err}
	}()

	select {
	case <-sigCtx.Done():
		restoreOnce()
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		return nil, sigCtx.Err()
	case res := <-ch:
		restoreOnce()
		return res.data, res.err
	}
}
