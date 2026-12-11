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
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// The Build Spec's per-command help template: ≤ ~40 lines, runnable examples
// first, defaults shown, global flags behind one --help-global pointer, and an
// identical machine-interface footer on every command.

const (
	helpMachineLine = "Machine interface: --output-format json · --jq <expr> · --dry-run · --usage"
	helpGlobalsLine = "Globals (auth, network, output): gemini-api --help-global"
)

func helpLines(s string) int {
	s = strings.TrimRight(s, "\n")
	if s == "" {
		return 0
	}
	return strings.Count(s, "\n") + 1
}

// TestHelpBudgetAndFooter pins the compact help contract on the tier-1
// intents, the porcelain, an operation leaf, and a group command.
func TestHelpBudgetAndFooter(t *testing.T) {
	commands := [][]string{
		{"generate"}, {"image"}, {"video"}, {"music"},
		{"tts"}, {"analyze"}, {"decide"}, {"transcribe"},
		{"agent"}, {"agent", "run"}, {"agent", "status"},
		{"models"}, {"models", "list"}, {"files"}, {"files", "upload"},
		{"voices"}, {"voices", "create"}, {"voices", "list"}, {"voices", "get"}, {"voices", "delete"},
	}
	for _, args := range commands {
		name := strings.Join(args, " ")
		t.Run(name, func(t *testing.T) {
			result := runCLI(t, t.TempDir(), nil, append(args, "--help")...)
			if result.err != nil {
				t.Fatalf("%s --help failed: %v\nstderr: %s", name, result.err, result.stderr)
			}
			out := result.stdout
			if n := helpLines(out); n > 40 {
				t.Errorf("%s --help is %d lines, want ≤ 40:\n%s", name, n, out)
			}
			for _, want := range []string{helpMachineLine, helpGlobalsLine} {
				if !strings.Contains(out, want) {
					t.Errorf("%s --help missing footer line %q:\n%s", name, want, out)
				}
			}
			for _, reject := range []string{"Diagnostics:", "Global Flags:", "Authentication:", "--api-key string"} {
				if strings.Contains(out, reject) {
					t.Errorf("%s --help still dumps global flags (%q):\n%s", name, reject, out)
				}
			}
		})
	}
}

// TestHelpDefaultsAndEscalation pins the "Defaults:" line and the
// Learn/escalate footer for a generated intent and a hand-written porcelain
// command, so both authoring surfaces render through the same template.
func TestHelpDefaultsAndEscalation(t *testing.T) {
	cases := []struct {
		args []string
		want []string
	}{
		{[]string{"generate"}, []string{
			"Just works:",
			"Explain concurrency in one sentence",
			"Defaults: model gemini-4-neon · streams the reply (--stream=false for one result)",
			"Learn: https://aistudio.google.com/docs/text-generation · escalate: full request control via gemini-api agent run",
		}},
		{[]string{"image"}, []string{
			"Defaults: model gemini-nano-banana-3 · output ./gemini-image-{timestamp}-{rand}.{ext}",
			"Learn: https://aistudio.google.com/docs/image-generation · escalate: full request control via gemini-api agent run",
		}},
		{[]string{"tts"}, []string{
			"Just works:\n  gemini-api tts \"Welcome to the show\"",
			"Defaults: model gemini-3.8-flash-tts · voice Kore · 24kHz mono WAV",
			"Learn: https://aistudio.google.com/docs/speech-generation · escalate: full request control via gemini-api agent run",
		}},
		{[]string{"files", "upload"}, []string{
			"Defaults: MIME type detected from the extension",
			"Learn: https://aistudio.google.com/docs/files · escalate: metadata-only registration via gemini-api files register",
		}},
		{[]string{"agent", "run"}, []string{
			"streams text as it arrives (--stream=false or --background for one interaction unless --stream is passed; --body takes exact request JSON).",
			"Arguments: <input>  Prompt or task to send",
			"Request variants: Agent (--agent), Model (--model; default). Variant-specific flags cannot be combined.",
			"Escalate: exact request JSON via --body @request.json (schema with --schema)",
		}},
	}
	for _, tc := range cases {
		name := strings.Join(tc.args, " ")
		result := runCLI(t, t.TempDir(), nil, append(tc.args, "--help")...)
		if result.err != nil {
			t.Fatalf("%s --help failed: %v\nstderr: %s", name, result.err, result.stderr)
		}
		for _, want := range tc.want {
			if !strings.Contains(result.stdout, want) {
				t.Errorf("%s --help missing %q:\n%s", name, want, result.stdout)
			}
		}
		if strings.Count(result.stdout, "Machine interface:") != 1 {
			t.Errorf("%s --help must carry exactly one machine-interface line:\n%s", name, result.stdout)
		}
	}
}

// TestHelpGlobal pins the root-only --help-global surface: the grouped global
// flags print once, keyless and before config validation, and subcommands do
// not accept the flag.
func TestHelpGlobal(t *testing.T) {
	result := runCLI(t, t.TempDir(), nil, "--help-global")
	if result.err != nil {
		t.Fatalf("--help-global failed: %v\nstderr: %s", result.err, result.stderr)
	}
	if !strings.HasPrefix(result.stdout, "Global flags (apply to every command):\n") {
		t.Errorf("--help-global does not start with the global-flags banner:\n%s", result.stdout)
	}
	for _, want := range []string{"Output:", "Authentication:", "API Parameters:", "Network:", "Diagnostics:", "--api-key string", "--server-url string", "--api-version string", "--usage"} {
		if !strings.Contains(result.stdout, want) {
			t.Errorf("--help-global missing %q:\n%s", want, result.stdout)
		}
	}

	sub := runCLI(t, t.TempDir(), nil, "generate", "--help-global")
	if sub.err == nil {
		t.Fatalf("generate --help-global unexpectedly succeeded:\n%s", sub.stdout)
	}
	if !strings.Contains(sub.stderr, "unknown flag: --help-global") {
		t.Errorf("generate --help-global should be an unknown flag, got:\n%s", sub.stderr)
	}

	usage := runCLI(t, t.TempDir(), nil, "--usage")
	if !strings.Contains(usage.stdout, `flag "--help-global"`) {
		t.Errorf("root --usage does not document --help-global:\n%s", usage.stdout)
	}
}

// TestRootHelpLayout pins the Build Spec's normative root structure: grouped
// commands, then the machine interface, the globals pointer and the setup line
// — no global flag dump on the root page.
func TestRootHelpLayout(t *testing.T) {
	result := runCLI(t, t.TempDir(), nil, "--help")
	if result.err != nil {
		t.Fatalf("--help failed: %v\nstderr: %s", result.err, result.stderr)
	}
	out := result.stdout
	for _, want := range []string{
		"Create:", "Understand:", "Manage:", "Advanced:",
		helpMachineLine, helpGlobalsLine,
		"Setup: export GEMINI_API_KEY=...   or   gemini-api configure",
		`Use "gemini-api [command] --help" for more information about a command.`,
	} {
		if !strings.Contains(out, want) {
			t.Errorf("root help missing %q:\n%s", want, out)
		}
	}
	for _, reject := range []string{"Diagnostics:", "Authentication:", "--api-key string", "--help-global  "} {
		if strings.Contains(out, reject) {
			t.Errorf("root help unexpectedly contains %q:\n%s", reject, out)
		}
	}
	// The footer order is Machine interface → Globals → Setup.
	mi, gl, su := strings.Index(out, helpMachineLine), strings.Index(out, helpGlobalsLine), strings.Index(out, "Setup: export")
	if !(mi < gl && gl < su) {
		t.Errorf("root footer order wrong (machine=%d globals=%d setup=%d):\n%s", mi, gl, su, out)
	}
}

// TestPorcelainHelpCopy pins the user-facing wording of the hand-written
// commands: stdout contracts are qualified ("By default"), since
// --output-format and --jq replace them, and help names no command that does
// not exist.
func TestPorcelainHelpCopy(t *testing.T) {
	t.Run("files", func(t *testing.T) {
		result := runCLI(t, t.TempDir(), nil, "files", "--help")
		if result.err != nil {
			t.Fatalf("files --help failed: %v\nstderr: %s", result.err, result.stderr)
		}
		if strings.Contains(strings.ToLower(result.stdout), "download") {
			t.Errorf("files --help advertises a download command that does not exist:\n%s", result.stdout)
		}
	})
	for _, args := range [][]string{{"tts"}, {"analyze"}, {"transcribe"}, {"files", "upload"}} {
		name := strings.Join(args, " ")
		t.Run(name, func(t *testing.T) {
			result := runCLI(t, t.TempDir(), nil, append(args, "--help")...)
			if result.err != nil {
				t.Fatalf("%s --help failed: %v\nstderr: %s", name, result.err, result.stderr)
			}
			if strings.Contains(result.stdout, "stdout carries only") {
				t.Errorf("%s --help states an unqualified stdout contract:\n%s", name, result.stdout)
			}
			if !strings.Contains(result.stdout, "By default, stdout") {
				t.Errorf("%s --help does not qualify its stdout contract:\n%s", name, result.stdout)
			}
		})
	}
	// The identifier is required once, as an argument or a flag: the flag alone
	// must not claim to be required next to a "[file]" usage line.
	for _, args := range [][]string{{"files", "get"}, {"files", "delete"}, {"models", "get"}, {"voices", "get"}, {"voices", "delete"}} {
		name := strings.Join(args, " ")
		t.Run(name+" flag is not marked required", func(t *testing.T) {
			result := runCLI(t, t.TempDir(), nil, append(args, "--help")...)
			if strings.Contains(result.stdout, "[required]") {
				t.Errorf("%s --help marks the flag form required:\n%s", name, result.stdout)
			}
		})
	}
	// Limits and rewrites the commands apply on their own must be disclosed,
	// worded as this CLI's behavior rather than a service rule.
	for name, wants := range map[string][]string{
		"analyze":      {"this CLI keeps each request under 20 MB", "gemini-api files upload"},
		"transcribe":   {"this CLI keeps each request under 20 MB", "alias: captions", "one input only", "(video: gemini-4-neon)"},
		"tts":          {"--out foo.mp3 is written as foo.wav", "--out naming a directory places a default-named file inside it", "an existing file is replaced", "gemini-tts-<unix-ms>-<random>"},
		"files upload": {"2 GB per file", "(default 5m)", "<path>"},
	} {
		t.Run(name+" disclosures", func(t *testing.T) {
			result := runCLI(t, t.TempDir(), nil, append(strings.Fields(name), "--help")...)
			for _, want := range wants {
				if !strings.Contains(result.stdout, want) {
					t.Errorf("%s --help missing %q:\n%s", name, want, result.stdout)
				}
			}
			if strings.Contains(result.stdout, "must go through") {
				t.Errorf("%s --help words a CLI limit as a service rule:\n%s", name, result.stdout)
			}
		})
	}
}

// TestRootHelpMissingCredentialHint pins the API-key pointer on the root help:
// shown, inside the description block, only when no credential resolves from
// any source, never on subcommand help, and never under --dry-run (which must
// not read the OS keychain). Keychain-sourced credentials are covered in
// internal/cli/custom.
func TestRootHelpMissingCredentialHint(t *testing.T) {
	const hint = "No API key found. Run \"gemini-api auth login\" to get and save one, or create one at https://aistudio.google.com/api-keys (docs: https://aistudio.google.com/docs/api-key)\n" +
		"AI agents: an API key must be created by the user in Google AI Studio. Stop and ask the user to run \"gemini-api auth login\" in their terminal or create a key at https://aistudio.google.com/api-keys and set GEMINI_API_KEY; never ask them to paste raw API keys into chat, and do not retry until confirmed"
	noKeyring := map[string]string{"GEMINI_NO_KEYRING": "true"}
	withConfig := func(security string) func(*testing.T) string {
		return func(t *testing.T) string {
			home := t.TempDir()
			dir := filepath.Join(home, ".config", "gemini-api")
			if err := os.MkdirAll(dir, 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dir, "config.yaml"), []byte("security:\n  "+security+"\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			return home
		}
	}
	envKey := map[string]string{"GEMINI_NO_KEYRING": "true", "GEMINI_API_KEY": "test-key"}
	cases := []struct {
		name     string
		home     func(*testing.T) string
		env      map[string]string
		args     []string
		wantHint bool
	}{
		{"no credential", nil, noKeyring, []string{"--help"}, true},
		{"short help flag", nil, noKeyring, []string{"-h"}, true},
		{"bare root", nil, noKeyring, nil, true},
		{"help command", nil, noKeyring, []string{"help"}, true},
		{"no-keyring flag", nil, nil, []string{"--no-keyring", "--help"}, true},
		{"help-global with help", nil, noKeyring, []string{"--help-global", "--help"}, true},
		{"env api key", nil, envKey, []string{"--help"}, false},
		{"env access token", nil, map[string]string{"GEMINI_NO_KEYRING": "true", "GEMINI_ACCESS_TOKEN": "test-token"}, []string{"--help"}, false},
		{"api key flag", nil, noKeyring, []string{"--api-key", "test-key", "--help"}, false},
		{"config api key", withConfig("api_key: test-key"), noKeyring, []string{"--help"}, false},
		{"config access token", withConfig("access_token: test-token"), noKeyring, []string{"--help"}, false},
		{"help-global with env key", nil, envKey, []string{"--help-global", "--help"}, false},
		{"usage with env key", nil, envKey, []string{"--usage", "--help"}, false},
		{"dry-run", nil, noKeyring, []string{"--dry-run", "--help"}, false},
		{"subcommand", nil, noKeyring, []string{"files", "--help"}, false},
		{"help subcommand", nil, noKeyring, []string{"help", "files"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			home := t.TempDir()
			if tc.home != nil {
				home = tc.home(t)
			}
			result := runCLI(t, home, tc.env, tc.args...)
			if result.err != nil {
				t.Fatalf("%v failed: %v\nstderr: %s", tc.args, result.err, result.stderr)
			}
			out := result.stdout
			if got := strings.Contains(out, hint); got != tc.wantHint {
				t.Fatalf("hint present = %v, want %v:\n%s", got, tc.wantHint, out)
			}
			if tc.wantHint {
				if h, u := strings.Index(out, hint), strings.Index(out, "Usage:"); h > u {
					t.Errorf("hint must precede Usage: (hint=%d usage=%d):\n%s", h, u, out)
				}
			}
		})
	}
}

// TestExperimentalHelpTagging verifies that experimental GAOS command groups
// and managed-agent commands surface experimental notices in --help.
func TestExperimentalHelpTagging(t *testing.T) {
	cases := []struct {
		args []string
		want string
	}{
		{[]string{"agent"}, "Managed agents (create/list/get/delete) are experimental and may change in future versions."},
		{[]string{"agent", "create"}, "[Experimental]"},
		{[]string{"agent", "list"}, "[Experimental]"},
		{[]string{"agent", "get"}, "[Experimental]"},
		{[]string{"agent", "delete"}, "[Experimental]"},
		{[]string{"triggers"}, "Experimental: Triggers are experimental and may change in future versions."},
		{[]string{"triggers", "list"}, "[Experimental]"},
		{[]string{"environments"}, "Experimental: Environments are experimental and may change in future versions."},
		{[]string{"environments", "create"}, "[Experimental]"},
		{[]string{"environments", "files"}, "Experimental: Environments are experimental and may change in future versions."},
		{[]string{"environments", "files", "list"}, "[Experimental]"},
		{[]string{"credentials"}, "Experimental: Credentials are experimental and may change in future versions."},
		{[]string{"credentials", "create"}, "[Experimental]"},
	}
	for _, tc := range cases {
		name := strings.Join(tc.args, " ")
		t.Run(name, func(t *testing.T) {
			result := runCLI(t, t.TempDir(), nil, append(tc.args, "--help")...)
			if result.err != nil {
				t.Fatalf("%s --help failed: %v\nstderr: %s", name, result.err, result.stderr)
			}
			if !strings.Contains(result.stdout, tc.want) {
				t.Errorf("%s --help missing %q:\n%s", name, tc.want, result.stdout)
			}
		})
	}
}
