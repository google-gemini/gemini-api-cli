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
	"errors"
	"flag"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"testing"

	"github.com/google-gemini/gemini-api-cli/internal/cli"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// The CLI surface golden records every command, flag, shorthand, flag type
// and default of the gemini-api command tree. Scripts and agents depend on
// all of them, and the generator can change them as a side effect of an
// unrelated spec change: adding a flag that starts with the same letter as
// an existing one silently drops the existing flag's shorthand. Pinning the
// tree makes every such change show up as a reviewed diff.

const surfaceGoldenRel = "testdata/cli_surface.golden"

var enumOptionsPattern = regexp.MustCompile(`\(options: ([^)]*)\)`)

var (
	updateSurface = flag.Bool("update_cli_surface", false, "rewrite "+surfaceGoldenRel+" from the current command tree (additive changes only unless -allow_breaking is set)")
	allowBreaking = flag.Bool("allow_breaking", false, "allow -update_cli_surface to write removed or changed command/flag entries")
)

const surfaceUpdateHelp = `To accept an additive change, regenerate the golden and include it in your change:
  go test ./tests/contract -run TestCLISurfaceGolden -update_cli_surface
(or run this package's test target with -test.run=TestCLISurfaceGolden -update_cli_surface).
Removed or changed lines break existing scripts: pass -allow_breaking only when
the breaking change is intentional, and call it out in the change description.`

// surfaceLine is one golden entry: a stable key (a command path, or a
// command path and a flag name) and the attributes recorded for it.
type surfaceLine struct {
	key, attrs string
}

func (l surfaceLine) String() string {
	if l.attrs == "" {
		return l.key
	}
	return l.key + "  " + l.attrs
}

// isFlagRequired reports whether f is required on cmd via Cobra's standard
// annotation, Speakeasy's flag annotation, or a required positional binding.
func isFlagRequired(cmd *cobra.Command, f *pflag.Flag) bool {
	for _, key := range []string{cobra.BashCompOneRequiredFlag, "speakeasy:required"} {
		if req := f.Annotations[key]; len(req) > 0 && req[0] == "true" {
			return true
		}
	}
	return cmd.Annotations["speakeasy_positional_flag"] == f.Name &&
		cmd.Annotations["speakeasy_positional_required"] == "true"
}

// cliSurface returns the golden lines for root and all its descendants,
// sorted by key. Inherited flags are recorded once, on the command that
// declares them.
func cliSurface(root *cobra.Command) []surfaceLine {
	var lines []surfaceLine
	var walk func(*cobra.Command)
	walk = func(cmd *cobra.Command) {
		path := cmd.CommandPath()
		var attrs []string
		if cmd.Hidden {
			attrs = append(attrs, "hidden")
		}
		if cmd.Deprecated != "" {
			attrs = append(attrs, "deprecated")
		}
		if len(cmd.Aliases) > 0 {
			aliases := append([]string(nil), cmd.Aliases...)
			sort.Strings(aliases)
			attrs = append(attrs, "aliases="+strings.Join(aliases, ","))
		}
		lines = append(lines, surfaceLine{"cmd " + path, strings.Join(attrs, " ")})

		record := func(f *pflag.Flag, persistent bool) {
			short := "-"
			if f.Shorthand != "" {
				short = "-" + f.Shorthand
			}
			fa := []string{"short=" + short, "type=" + f.Value.Type(), fmt.Sprintf("default=%q", f.DefValue)}
			// Enum flags list their accepted values in the usage text.
			if m := enumOptionsPattern.FindStringSubmatch(f.Usage); m != nil {
				opts := strings.Split(m[1], ",")
				for i := range opts {
					opts[i] = strings.TrimSpace(opts[i])
				}
				sort.Strings(opts)
				fa = append(fa, "options="+strings.Join(opts, ","))
			}
			if persistent {
				fa = append(fa, "persistent")
			}
			if f.Hidden {
				fa = append(fa, "hidden")
			}
			if f.Deprecated != "" {
				fa = append(fa, "deprecated")
			}
			if f.ShorthandDeprecated != "" {
				fa = append(fa, "shorthand-deprecated")
			}
			if isFlagRequired(cmd, f) {
				fa = append(fa, "required")
			}
			lines = append(lines, surfaceLine{"flag " + path + " --" + f.Name, strings.Join(fa, " ")})
		}
		cmd.PersistentFlags().VisitAll(func(f *pflag.Flag) { record(f, true) })
		cmd.LocalNonPersistentFlags().VisitAll(func(f *pflag.Flag) { record(f, false) })

		for _, sub := range cmd.Commands() {
			walk(sub)
		}
	}
	walk(root)
	sort.Slice(lines, func(i, j int) bool { return lines[i].key < lines[j].key })
	return lines
}

func formatSurface(lines []surfaceLine) string {
	var b strings.Builder
	b.WriteString("# gemini-api command surface: commands, flags, shorthands, types and defaults.\n")
	b.WriteString("# Generated by TestCLISurfaceGolden (tests/contract/surface_test.go); do not edit by hand.\n")
	for _, l := range lines {
		b.WriteString(l.String())
		b.WriteByte('\n')
	}
	return b.String()
}

func parseSurface(text string) map[string]string {
	entries := make(map[string]string)
	for _, raw := range strings.Split(text, "\n") {
		line := strings.TrimSpace(raw)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		key, attrs, _ := strings.Cut(line, "  ")
		entries[key] = attrs
	}
	return entries
}

// surfaceDiff classifies the difference between the golden (want) and the
// current tree (got). Removed entries, non-additive attribute changes, and new
// required (or unparseable) flags on existing commands are breaking for anyone
// who scripts the CLI; other new entries and strictly additive attribute
// changes (e.g. new enum options/aliases, adding a shorthand, or removing
// hidden/required) are not.
type surfaceDiff struct {
	removed, changed, addedBreaking, updated, added []string
}

func (d surfaceDiff) empty() bool {
	return len(d.removed) == 0 && len(d.changed) == 0 && len(d.addedBreaking) == 0 && len(d.updated) == 0 && len(d.added) == 0
}

func (d surfaceDiff) breaking() bool {
	return len(d.removed) > 0 || len(d.changed) > 0 || len(d.addedBreaking) > 0
}

func shouldRefuseSurfaceUpdate(d surfaceDiff, allowBreaking bool) bool {
	return d.breaking() && !allowBreaking
}

func (d surfaceDiff) String() string {
	var b strings.Builder
	section := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&b, "%s (%d):\n", title, len(items))
		for _, item := range items {
			fmt.Fprintf(&b, "  %s\n", item)
		}
	}
	section("BREAKING: removed", d.removed)
	section("BREAKING: changed", d.changed)
	section("BREAKING: added (required or unparseable)", d.addedBreaking)
	section("Updated (additive)", d.updated)
	section("Added", d.added)
	return b.String()
}

type surfaceAttrs struct {
	kv    map[string]string
	flags map[string]bool
}

func parseSurfaceAttrs(key, raw string) (surfaceAttrs, bool) {
	isCmd := strings.HasPrefix(key, "cmd ")
	isFlag := strings.HasPrefix(key, "flag ")
	if !isCmd && !isFlag {
		return surfaceAttrs{}, false
	}
	a := surfaceAttrs{
		kv:    make(map[string]string),
		flags: make(map[string]bool),
	}
	s := strings.TrimSpace(raw)
	for s != "" {
		var tok string
		if strings.HasPrefix(s, "default=") {
			quoted, err := strconv.QuotedPrefix(s[len("default="):])
			if err != nil {
				return surfaceAttrs{}, false
			}
			tok = "default=" + quoted
			s = s[len(tok):]
			if s != "" && s[0] != ' ' {
				return surfaceAttrs{}, false
			}
		} else if i := strings.IndexByte(s, ' '); i >= 0 {
			tok = s[:i]
			s = s[i+1:]
		} else {
			tok = s
			s = ""
		}
		s = strings.TrimLeft(s, " ")
		if k, v, hasEq := strings.Cut(tok, "="); hasEq {
			if _, dup := a.kv[k]; dup {
				return surfaceAttrs{}, false
			}
			switch {
			case isCmd && k == "aliases":
			case isFlag && (k == "short" || k == "type" || k == "default" || k == "options"):
			default:
				return surfaceAttrs{}, false
			}
			a.kv[k] = v
		} else {
			if a.flags[tok] {
				return surfaceAttrs{}, false
			}
			switch {
			case isCmd && (tok == "hidden" || tok == "deprecated"):
			case isFlag && (tok == "persistent" || tok == "hidden" || tok == "deprecated" || tok == "shorthand-deprecated" || tok == "required"):
			default:
				return surfaceAttrs{}, false
			}
			a.flags[tok] = true
		}
	}
	return a, true
}

func csvSuperset(want, got string) bool {
	if want == "" {
		return true
	}
	if got == "" {
		return false
	}
	gotSet := make(map[string]bool)
	for _, item := range strings.Split(got, ",") {
		gotSet[item] = true
	}
	for _, item := range strings.Split(want, ",") {
		if !gotSet[item] {
			return false
		}
	}
	return true
}

// isAdditiveAttrChange reports whether changing an existing entry's attributes
// from wantAttrs to gotAttrs is strictly backward-compatible. Unknown or
// unparseable attributes conservatively return false (breaking).
func isAdditiveAttrChange(key, wantAttrs, gotAttrs string) bool {
	w, ok := parseSurfaceAttrs(key, wantAttrs)
	if !ok {
		return false
	}
	g, ok := parseSurfaceAttrs(key, gotAttrs)
	if !ok {
		return false
	}
	// Core metadata and deprecation markers must stay unchanged.
	for _, k := range []string{"type", "default"} {
		wv, wOk := w.kv[k]
		gv, gOk := g.kv[k]
		if wOk != gOk || wv != gv {
			return false
		}
	}
	for _, f := range []string{"persistent", "deprecated", "shorthand-deprecated"} {
		if w.flags[f] != g.flags[f] {
			return false
		}
	}
	// Un-hiding or relaxing required -> optional is additive; the reverse breaks callers.
	for _, f := range []string{"hidden", "required"} {
		if !w.flags[f] && g.flags[f] {
			return false
		}
	}
	// Adding a shorthand (short=- -> short=-x) is additive; dropping or changing it breaks callers.
	ws, wHasShort := w.kv["short"]
	gs, gHasShort := g.kv["short"]
	if wHasShort != gHasShort {
		return false
	}
	if wHasShort && ws != gs {
		if ws != "-" || !strings.HasPrefix(gs, "-") || len(gs) <= 1 {
			return false
		}
	}
	// Adding command aliases is additive; removing an alias breaks callers.
	if !csvSuperset(w.kv["aliases"], g.kv["aliases"]) {
		return false
	}
	// Expanding an existing enum's options is additive; introducing, dropping, or narrowing options is breaking.
	wo, wHasOpts := w.kv["options"]
	go_, gHasOpts := g.kv["options"]
	if wHasOpts != gHasOpts {
		return false
	}
	if wHasOpts && !csvSuperset(wo, go_) {
		return false
	}
	return true
}

func isBreakingNewEntry(key, gotAttrs string, want map[string]string) bool {
	if !strings.HasPrefix(key, "flag ") {
		return false
	}
	rest := strings.TrimPrefix(key, "flag ")
	sep := strings.LastIndex(rest, " --")
	if sep < 0 {
		return true
	}
	cmdKey := "cmd " + rest[:sep]
	if _, existed := want[cmdKey]; !existed {
		return false
	}
	attrs, ok := parseSurfaceAttrs(key, gotAttrs)
	return !ok || attrs.flags["required"]
}

func diffSurface(want, got map[string]string) surfaceDiff {
	var d surfaceDiff
	for key, wantAttrs := range want {
		gotAttrs, ok := got[key]
		switch {
		case !ok:
			d.removed = append(d.removed, key+"  "+wantAttrs)
		case gotAttrs != wantAttrs:
			entry := fmt.Sprintf("%s\n      was: %s\n      now: %s", key, wantAttrs, gotAttrs)
			if isAdditiveAttrChange(key, wantAttrs, gotAttrs) {
				d.updated = append(d.updated, entry)
			} else {
				d.changed = append(d.changed, entry)
			}
		}
	}
	for key, gotAttrs := range got {
		if _, ok := want[key]; !ok {
			if isBreakingNewEntry(key, gotAttrs, want) {
				d.addedBreaking = append(d.addedBreaking, key+"  "+gotAttrs)
			} else {
				d.added = append(d.added, key+"  "+gotAttrs)
			}
		}
	}
	sort.Strings(d.removed)
	sort.Strings(d.changed)
	sort.Strings(d.addedBreaking)
	sort.Strings(d.updated)
	sort.Strings(d.added)
	return d
}

// surfaceGoldenPath returns where to read the golden from and, for
// -update_cli_surface, where to write it. A test runner that executes the test
// from a runfiles tree sets BUILD_WORKSPACE_DIRECTORY for "run" invocations;
// the golden is then written to the matching path in the source tree instead
// of the read-only runfiles copy.
func surfaceGoldenPath(t *testing.T, forWrite bool) string {
	t.Helper()
	root, err := repoRoot()
	if err != nil {
		t.Fatal(err)
	}
	inRepo := filepath.Join(root, "tests", "contract", surfaceGoldenRel)
	if !forWrite {
		return inRepo
	}
	path, err := resolveSurfaceGoldenWritePath(
		inRepo,
		os.Getenv("BUILD_WORKSPACE_DIRECTORY"),
		os.Getenv("TEST_SRCDIR"),
		os.Getenv("RUNFILES_DIR"),
		os.Getenv("TEST_WORKSPACE"),
	)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func resolveSurfaceGoldenWritePath(inRepo, ws, testSrcDir, runfilesDir, testWorkspace string) (string, error) {
	if ws == "" {
		return inRepo, nil
	}
	if rel, ok := relWithin(ws, inRepo); ok {
		return filepath.Join(ws, rel), nil
	}
	var wsNames []string
	if testWorkspace != "" {
		wsNames = []string{testWorkspace}
	} else {
		if base := filepath.Base(ws); base != "" && base != "." && base != string(filepath.Separator) {
			wsNames = append(wsNames, base)
		}
		wsNames = append(wsNames, "_main")
	}
	for _, base := range []string{testSrcDir, runfilesDir} {
		if base == "" {
			continue
		}
		for _, wsName := range wsNames {
			candidates := []string{filepath.Join(base, wsName)}
			if filepath.Base(base) == wsName {
				candidates = append(candidates, base)
			}
			for _, runfiles := range candidates {
				if rel, ok := relWithin(runfiles, inRepo); ok {
					return filepath.Join(ws, rel), nil
				}
			}
		}
	}
	return "", fmt.Errorf("cannot map %s into the source tree at %s", inRepo, ws)
}

func relWithin(base, target string) (string, bool) {
	for _, pair := range [][2]string{
		{base, target},
		{evalSymlinksOrSelf(base), evalSymlinksOrSelf(target)},
	} {
		rel, err := filepath.Rel(pair[0], pair[1])
		if err == nil && rel != "." && !strings.HasPrefix(rel, "..") && !filepath.IsAbs(rel) {
			return rel, true
		}
	}
	return "", false
}

func evalSymlinksOrSelf(p string) string {
	if resolved, err := filepath.EvalSymlinks(p); err == nil {
		return resolved
	}
	return p
}

// isolateCLIEnv clears the GEMINI_* environment and points HOME at an empty
// directory so flag defaults cannot pick up the developer's configuration.
func isolateCLIEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(name, "GEMINI_") || strings.HasPrefix(name, "GOOGLE_") {
			value := os.Getenv(name)
			os.Unsetenv(name)
			t.Cleanup(func() { os.Setenv(name, value) })
		}
	}
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, ".config"))
}

func TestCLISurfaceGolden(t *testing.T) {
	isolateCLIEnv(t)
	root, err := cli.NewRootCommand()
	if err != nil {
		t.Fatalf("NewRootCommand() failed: %v", err)
	}
	got := formatSurface(cliSurface(root))

	if *updateSurface {
		path := surfaceGoldenPath(t, true)
		if existing, err := os.ReadFile(path); err == nil {
			d := diffSurface(parseSurface(string(existing)), parseSurface(got))
			if shouldRefuseSurfaceUpdate(d, *allowBreaking) {
				t.Fatalf("Refusing to update %s because the CLI surface has BREAKING changes:\n\n%s\nFix the breaking change, or re-run with -update_cli_surface -allow_breaking if intentional.", surfaceGoldenRel, d)
			}
			if string(existing) == got {
				t.Logf("%s is already up to date", path)
				return
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("read %s: %v", path, err)
		}
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(got), 0o644); err != nil {
			t.Fatalf("write %s: %v", path, err)
		}
		t.Logf("wrote %s", path)
		return
	}

	path := surfaceGoldenPath(t, false)
	wantBytes, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read CLI surface golden: %v\n\n%s", err, surfaceUpdateHelp)
	}
	d := diffSurface(parseSurface(string(wantBytes)), parseSurface(got))
	if d.empty() {
		if string(wantBytes) != got {
			t.Errorf("%s is not in canonical form.\n\n%s", surfaceGoldenRel, surfaceUpdateHelp)
		}
		return
	}
	if outDir := os.Getenv("TEST_UNDECLARED_OUTPUTS_DIR"); outDir != "" {
		_ = os.WriteFile(filepath.Join(outDir, "cli_surface.golden"), []byte(got), 0o644)
	}
	kind := "additive"
	if d.breaking() {
		kind = "BREAKING"
	}
	t.Errorf("The gemini-api command surface changed (%s); it no longer matches %s.\n\n%s\n%s", kind, surfaceGoldenRel, d, surfaceUpdateHelp)
}

// TestCLISurfaceDetectsDroppedShorthand checks the golden machinery itself
// on a synthetic tree: when a new flag collides with an existing shorthand
// and the generator drops it, the diff must report a breaking change.
func TestCLISurfaceDetectsDroppedShorthand(t *testing.T) {
	build := func(withShorthand bool) *cobra.Command {
		root := &cobra.Command{Use: "gemini-api"}
		root.PersistentFlags().StringP("output-format", "o", "pretty", "")
		envs := &cobra.Command{Use: "environments", Aliases: []string{"env"}}
		create := &cobra.Command{Use: "create", Run: func(*cobra.Command, []string) {}}
		if withShorthand {
			create.Flags().StringP("sources", "s", "", "")
			create.Flags().String("mode", "", "Compute mode. (options: on_demand, self_hosted)")
			create.Flags().String("env", "", "")
			_ = create.Flags().SetAnnotation("env", "speakeasy:required", []string{"true"})
			create.Flags().String("id", "", "")
			create.Annotations = map[string]string{
				"speakeasy_positional_flag":     "id",
				"speakeasy_positional_required": "true",
			}
		} else {
			create.Flags().String("sources", "", "")
			create.Flags().String("system-instruction", "", "")
			create.Flags().String("mode", "", "Compute mode. (options: on_demand)")
			create.Flags().String("env", "", "")
			_ = create.Flags().SetAnnotation("env", "speakeasy:required", []string{"true"})
			create.Flags().String("id", "", "")
			create.Annotations = map[string]string{
				"speakeasy_positional_flag":     "id",
				"speakeasy_positional_required": "true",
			}
		}
		envs.AddCommand(create)
		root.AddCommand(envs)
		return root
	}
	before := parseSurface(formatSurface(cliSurface(build(true))))
	after := parseSurface(formatSurface(cliSurface(build(false))))

	if got, want := before["flag gemini-api environments create --sources"], `short=-s type=string default=""`; got != want {
		t.Fatalf("--sources entry = %q, want %q", got, want)
	}
	if got, want := before["flag gemini-api --output-format"], `short=-o type=string default="pretty" persistent`; got != want {
		t.Errorf("--output-format entry = %q, want %q", got, want)
	}
	if got := before["cmd gemini-api environments"]; got != "aliases=env" {
		t.Errorf("environments entry = %q, want aliases=env", got)
	}
	if _, ok := before["flag gemini-api environments create --output-format"]; ok {
		t.Error("inherited persistent flag recorded on a subcommand; want it only on the declaring command")
	}

	if got, want := before["flag gemini-api environments create --mode"], `short=- type=string default="" options=on_demand,self_hosted`; got != want {
		t.Errorf("--mode entry = %q, want %q", got, want)
	}
	if got, want := before["flag gemini-api environments create --env"], `short=- type=string default="" required`; got != want {
		t.Errorf("--env entry = %q, want %q", got, want)
	}
	if got, want := before["flag gemini-api environments create --id"], `short=- type=string default="" required`; got != want {
		t.Errorf("--id entry = %q, want %q", got, want)
	}

	d := diffSurface(before, after)
	if !d.breaking() {
		t.Fatalf("dropping -s from --sources was not reported as breaking:\n%s", d)
	}
	if !shouldRefuseSurfaceUpdate(d, false) {
		t.Error("shouldRefuseSurfaceUpdate(breaking, false) = false, want true")
	}
	if shouldRefuseSurfaceUpdate(d, true) {
		t.Error("shouldRefuseSurfaceUpdate(breaking, true) = true, want false")
	}
	if len(d.changed) != 2 || !strings.Contains(d.changed[0], "--mode") || !strings.Contains(d.changed[1], "--sources") || !strings.Contains(d.changed[1], "short=-s") {
		t.Errorf("changed = %q, want the narrowed --mode options and the lost --sources -s shorthand", d.changed)
	}
	if len(d.added) != 1 || !strings.Contains(d.added[0], "--system-instruction") {
		t.Errorf("added = %q, want the new --system-instruction flag", d.added)
	}

	removed := diffSurface(before, parseSurface(formatSurface(cliSurface(&cobra.Command{Use: "gemini-api"}))))
	if len(removed.removed) == 0 || !removed.breaking() {
		t.Errorf("removing commands was not reported as breaking:\n%s", removed)
	}
	additiveOnly := surfaceDiff{added: []string{"flag gemini-api environments create --label  short=-l type=string default=\"\""}}
	if shouldRefuseSurfaceUpdate(additiveOnly, false) {
		t.Error("shouldRefuseSurfaceUpdate(additive, false) = true, want false")
	}
	if identical := diffSurface(after, after); !identical.empty() {
		t.Errorf("identical surfaces produced a diff:\n%s", identical)
	}
}

func TestDiffSurfaceAttributeClassification(t *testing.T) {
	for _, tc := range []struct {
		name     string
		key      string
		want     string
		got      string
		breaking bool
	}{
		{
			name:     "add enum option",
			key:      "flag gemini-api environments create --mode",
			want:     `short=- type=string default="" options=on_demand`,
			got:      `short=- type=string default="" options=on_demand,self_hosted`,
			breaking: false,
		},
		{
			name:     "remove enum option",
			key:      "flag gemini-api environments create --mode",
			want:     `short=- type=string default="" options=on_demand,self_hosted`,
			got:      `short=- type=string default="" options=on_demand`,
			breaking: true,
		},
		{
			name:     "introduce enum constraint on free-form flag",
			key:      "flag gemini-api environments create --mode",
			want:     `short=- type=string default=""`,
			got:      `short=- type=string default="" options=on_demand`,
			breaking: true,
		},
		{
			name:     "drop enum options altogether",
			key:      "flag gemini-api environments create --mode",
			want:     `short=- type=string default="" options=on_demand`,
			got:      `short=- type=string default=""`,
			breaking: true,
		},
		{
			name:     "add shorthand",
			key:      "flag gemini-api environments create --sources",
			want:     `short=- type=string default=""`,
			got:      `short=-s type=string default=""`,
			breaking: false,
		},
		{
			name:     "change shorthand",
			key:      "flag gemini-api environments create --sources",
			want:     `short=-s type=string default=""`,
			got:      `short=-S type=string default=""`,
			breaking: true,
		},
		{
			name:     "drop shorthand",
			key:      "flag gemini-api environments create --sources",
			want:     `short=-s type=string default=""`,
			got:      `short=- type=string default=""`,
			breaking: true,
		},
		{
			name:     "un-hide flag",
			key:      "flag gemini-api environments create --beta",
			want:     `short=- type=bool default="false" hidden`,
			got:      `short=- type=bool default="false"`,
			breaking: false,
		},
		{
			name:     "hide flag",
			key:      "flag gemini-api environments create --beta",
			want:     `short=- type=bool default="false"`,
			got:      `short=- type=bool default="false" hidden`,
			breaking: true,
		},
		{
			name:     "relax required flag to optional",
			key:      "flag gemini-api environments create --name",
			want:     `short=- type=string default="" required`,
			got:      `short=- type=string default=""`,
			breaking: false,
		},
		{
			name:     "make optional flag required",
			key:      "flag gemini-api environments create --name",
			want:     `short=- type=string default=""`,
			got:      `short=- type=string default="" required`,
			breaking: true,
		},
		{
			name:     "default with spaces and escaped quotes preserved on additive change",
			key:      "flag gemini-api ask --prompt",
			want:     `short=- type=string default="say \"hi\"" hidden`,
			got:      `short=-p type=string default="say \"hi\""`,
			breaking: false,
		},
		{
			name:     "change default value",
			key:      "flag gemini-api ask --prompt",
			want:     `short=- type=string default="a b"`,
			got:      `short=- type=string default="a c"`,
			breaking: true,
		},
		{
			name:     "change flag type",
			key:      "flag gemini-api ask --limit",
			want:     `short=- type=int default="10"`,
			got:      `short=- type=string default="10"`,
			breaking: true,
		},
		{
			name:     "change persistent flag",
			key:      "flag gemini-api --format",
			want:     `short=- type=string default="json" persistent`,
			got:      `short=- type=string default="json"`,
			breaking: true,
		},
		{
			name:     "add command alias from none",
			key:      "cmd gemini-api environments",
			want:     "",
			got:      "aliases=env",
			breaking: false,
		},
		{
			name:     "expand command aliases and un-hide command",
			key:      "cmd gemini-api environments",
			want:     "hidden aliases=env",
			got:      "aliases=env,envs",
			breaking: false,
		},
		{
			name:     "remove command alias",
			key:      "cmd gemini-api environments",
			want:     "aliases=env,envs",
			got:      "aliases=env",
			breaking: true,
		},
		{
			name:     "deprecate command",
			key:      "cmd gemini-api legacy",
			want:     "",
			got:      "deprecated",
			breaking: true,
		},
		{
			name:     "unknown attribute defaults to breaking",
			key:      "flag gemini-api ask --foo",
			want:     `short=- type=string default=""`,
			got:      `short=- type=string default="" mystery`,
			breaking: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			d := diffSurface(map[string]string{tc.key: tc.want}, map[string]string{tc.key: tc.got})
			if d.empty() {
				t.Fatalf("expected non-empty diff for %q -> %q", tc.want, tc.got)
			}
			if got := d.breaking(); got != tc.breaking {
				t.Errorf("breaking() = %v, want %v:\n%s", got, tc.breaking, d)
			}
			if got := shouldRefuseSurfaceUpdate(d, false); got != tc.breaking {
				t.Errorf("shouldRefuseSurfaceUpdate(allowBreaking=false) = %v, want %v", got, tc.breaking)
			}
			if tc.breaking && len(d.changed) != 1 {
				t.Errorf("changed = %v, want 1 entry", d.changed)
			}
			if !tc.breaking && len(d.updated) != 1 {
				t.Errorf("updated = %v, want 1 entry", d.updated)
			}
		})
	}
}

func TestDiffSurfaceNewFlagClassification(t *testing.T) {
	base := map[string]string{
		"cmd gemini-api":                     "",
		"cmd gemini-api environments create": "",
	}
	for _, tc := range []struct {
		name     string
		extra    map[string]string
		breaking bool
	}{
		{
			name: "new optional flag on existing command",
			extra: map[string]string{
				"flag gemini-api environments create --label": `short=-l type=string default=""`,
			},
			breaking: false,
		},
		{
			name: "new required flag on existing command",
			extra: map[string]string{
				"flag gemini-api environments create --project": `short=-p type=string default="" required`,
			},
			breaking: true,
		},
		{
			name: "new persistent required flag on existing parent command",
			extra: map[string]string{
				"flag gemini-api --tenant": `short=- type=string default="" persistent required`,
			},
			breaking: true,
		},
		{
			name: "new unparseable flag on existing command",
			extra: map[string]string{
				"flag gemini-api environments create --weird": `short=- type=string default="" mystery`,
			},
			breaking: true,
		},
		{
			name: "new required flag on brand-new command",
			extra: map[string]string{
				"cmd gemini-api templates create":       "",
				"flag gemini-api templates create --id": `short=-i type=string default="" required`,
			},
			breaking: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := make(map[string]string, len(base)+len(tc.extra))
			for k, v := range base {
				got[k] = v
			}
			for k, v := range tc.extra {
				got[k] = v
			}
			d := diffSurface(base, got)
			if got := d.breaking(); got != tc.breaking {
				t.Errorf("breaking() = %v, want %v:\n%s", got, tc.breaking, d)
			}
			if got := shouldRefuseSurfaceUpdate(d, false); got != tc.breaking {
				t.Errorf("shouldRefuseSurfaceUpdate(false) = %v, want %v", got, tc.breaking)
			}
		})
	}
}

func TestResolveSurfaceGoldenWritePath(t *testing.T) {
	const relGolden = "pkg/cli/tests/contract/testdata/cli_surface.golden"
	for _, tc := range []struct {
		name          string
		inRepo        string
		ws            string
		testSrcDir    string
		runfilesDir   string
		testWorkspace string
		want          string
		wantErr       bool
	}{
		{
			name:   "go test without BUILD_WORKSPACE_DIRECTORY writes in place",
			inRepo: "/repo/tests/contract/testdata/cli_surface.golden",
			want:   "/repo/tests/contract/testdata/cli_surface.golden",
		},
		{
			name:          "run with empty TEST_WORKSPACE strips workspace base dir from runfiles",
			inRepo:        "/execroot/bin.runfiles/myws/" + relGolden,
			ws:            "/src/client/myws",
			testSrcDir:    "/execroot/bin.runfiles",
			runfilesDir:   "/execroot/bin.runfiles",
			testWorkspace: "",
			want:          "/src/client/myws/" + relGolden,
		},
		{
			name:          "run with empty TEST_WORKSPACE and workspace already in TEST_SRCDIR",
			inRepo:        "/execroot/bin.runfiles/myws/" + relGolden,
			ws:            "/src/client/myws",
			testSrcDir:    "/execroot/bin.runfiles/myws",
			runfilesDir:   "/execroot/bin.runfiles",
			testWorkspace: "",
			want:          "/src/client/myws/" + relGolden,
		},
		{
			name:          "run with explicit TEST_WORKSPACE",
			inRepo:        "/execroot/bin.runfiles/custom_ws/" + relGolden,
			ws:            "/checkout/dir",
			testSrcDir:    "",
			runfilesDir:   "/execroot/bin.runfiles",
			testWorkspace: "custom_ws",
			want:          "/checkout/dir/" + relGolden,
		},
		{
			name:          "run with bzlmod _main workspace and empty TEST_WORKSPACE",
			inRepo:        "/execroot/bin.runfiles/_main/" + relGolden,
			ws:            "/checkout/dir",
			testSrcDir:    "",
			runfilesDir:   "/execroot/bin.runfiles",
			testWorkspace: "",
			want:          "/checkout/dir/" + relGolden,
		},
		{
			name:          "unmatched workspace does not leak leading workspace segment",
			inRepo:        "/execroot/bin.runfiles/other_ws/" + relGolden,
			ws:            "/src/client/myws",
			testSrcDir:    "/execroot/bin.runfiles",
			runfilesDir:   "/execroot/bin.runfiles",
			testWorkspace: "",
			wantErr:       true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := resolveSurfaceGoldenWritePath(tc.inRepo, tc.ws, tc.testSrcDir, tc.runfilesDir, tc.testWorkspace)
			if tc.wantErr {
				if err == nil {
					t.Fatalf("resolveSurfaceGoldenWritePath() = %q, want error", got)
				}
				return
			}
			if err != nil {
				t.Fatalf("resolveSurfaceGoldenWritePath() unexpected error: %v", err)
			}
			if got != tc.want {
				t.Errorf("resolveSurfaceGoldenWritePath() = %q, want %q", got, tc.want)
			}
		})
	}
}
