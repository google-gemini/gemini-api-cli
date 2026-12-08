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
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"github.com/google-gemini/gemini-api-cli/internal/flagutil"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/decisions"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/interactions"
	"github.com/spf13/cobra"
)

const (
	decideMinCriteriaCount = 2
	decideMaxCriteriaCount = 255
	decideMaxErrorLen      = 512
)

var (
	// decideQuestionIDShape matches the Decisions API question key contract:
	// 1-64 ASCII letters, digits, hyphens, or underscores.
	decideQuestionIDShape = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

	// Mirrors flagutil.decodeErrorMessage (unexported in generated metadata.go)
	// so union decode failures never dump raw base64/text payloads to stderr.
	decideUnionDecodePrefix   = "could not unmarshal `"
	decideUnionDecodeSuffixes = []string{"` into expected (", "` into any supported union types for "}
	decideQuotedParsePatterns = []struct {
		pattern *regexp.Regexp
		repl    string
	}{
		{regexp.MustCompile(`parsing time "(?:[^"\\]|\\.)*"`), "parsing time value"},
		{regexp.MustCompile(`cannot parse "(?:[^"\\]|\\.)*" as`), "cannot parse value as"},
		{regexp.MustCompile(`extra text: "(?:[^"\\]|\\.)*"`), "extra text"},
		{regexp.MustCompile(`(strconv\.\w+): parsing "(?:[^"\\]|\\.)*"`), "$1: parsing value"},
	}

	decideContentBlockTypes = map[string]reflect.Type{
		"text":     reflect.TypeFor[interactions.TextContent](),
		"image":    reflect.TypeFor[interactions.ImageContent](),
		"audio":    reflect.TypeFor[interactions.AudioContent](),
		"video":    reflect.TypeFor[interactions.VideoContent](),
		"document": reflect.TypeFor[interactions.DocumentContent](),
	}
	decideAnyMediaBlockKeys = unionJSONFieldNames(
		reflect.TypeFor[interactions.ImageContent](),
		reflect.TypeFor[interactions.AudioContent](),
		reflect.TypeFor[interactions.VideoContent](),
		reflect.TypeFor[interactions.DocumentContent](),
	)
)

func decodeDecideBodyJSON(raw []byte, source string, dst *map[string]any) error {
	var parsed map[string]any
	if err := decodeBodyJSON(raw, &parsed); err != nil {
		if source == "stdin" {
			return usageError(fmt.Sprintf("failed to parse stdin as JSON: %v", err),
				"Piped stdin is read as the JSON request body; add --stdin to send it as input text instead")
		}
		return usageError(fmt.Sprintf("failed to parse %s as JSON: %v", source, err))
	}
	if parsed == nil {
		return usageError(fmt.Sprintf("%s must be a JSON object", source))
	}
	*dst = parsed
	return nil
}

// sanitizeDecodeError strips raw JSON payloads embedded by generated union
// unmarshalers and masks quoted parse inputs so megabytes of base64, stdin
// text, or signed URLs are never written to stderr.
func sanitizeDecodeError(err error) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	for _, p := range decideQuotedParsePatterns {
		msg = p.pattern.ReplaceAllString(msg, p.repl)
	}
	if start := strings.Index(msg, decideUnionDecodePrefix); start >= 0 {
		rest := msg[start+len(decideUnionDecodePrefix):]
		end := -1
		for _, suffix := range decideUnionDecodeSuffixes {
			if i := strings.LastIndex(rest, suffix); i > end {
				end = i
			}
		}
		if end < 0 {
			msg = msg[:start] + "could not unmarshal value"
		} else {
			msg = msg[:start] + "could not unmarshal value" + rest[end+1:]
		}
	}
	if len(msg) > decideMaxErrorLen {
		msg = msg[:decideMaxErrorLen] + "... (truncated)"
	}
	return msg
}

func validateDecideTopLevelKeys(bodyMap map[string]any) error {
	allowed := structJSONFields(reflect.TypeFor[decisions.CreateDecisionRequest]())
	return checkUnknownKeys("request body", bodyMap, allowed)
}

func validateDecideContentBlockKeys(path string, typ string, obj map[string]any) error {
	if typ == "" {
		// Untyped Files API reference: reject any key absent from every media
		// block right away; strict per-variant checks run once files.get
		// resolves the concrete type.
		return checkUnknownKeys(path, obj, decideAnyMediaBlockKeys)
	}
	t, ok := decideContentBlockTypes[typ]
	if !ok {
		return nil
	}
	return validateObjectKeysForType(path, obj, t)
}

func validateBodyQuestions(raw any, present bool) error {
	if !present || raw == nil {
		return usageError("missing question: pass a yes/no question as an argument or provide \"questions\" in --body")
	}
	qMap, ok := raw.(map[string]any)
	if !ok {
		return usageError("\"questions\" in request body must be a JSON object keyed by question ID")
	}
	if len(qMap) == 0 {
		return usageError("\"questions\" in request body must contain at least one question")
	}
	ids := slices.Sorted(maps.Keys(qMap))
	for _, id := range ids {
		if strings.TrimSpace(id) == "" {
			return usageError("question ID in \"questions\" cannot be empty")
		}
		if !decideQuestionIDShape.MatchString(id) {
			return usageError(fmt.Sprintf("question ID %q is invalid: must be 1-64 characters matching [A-Za-z0-9_-]", id))
		}
		qRaw := qMap[id]
		qObj, ok := qRaw.(map[string]any)
		if !ok || qObj == nil {
			return usageError(fmt.Sprintf("question %q must be a JSON object", id))
		}
		instr, hasInstr := qObj["instructions"]
		if !hasInstr || instr == nil {
			if _, hasSingular := qObj["instruction"]; hasSingular {
				return usageError(fmt.Sprintf("question %q is missing \"instructions\" (note: the field name is plural \"instructions\", not \"instruction\")", id))
			}
			return usageError(fmt.Sprintf("question %q is missing required \"instructions\"", id))
		}
		if err := validateDecisionInstructions(id, instr); err != nil {
			return err
		}
		qType, _ := qObj["type"].(string)
		qType = strings.TrimSpace(qType)
		qPath := fmt.Sprintf("questions.%s", id)
		switch qType {
		case "noul":
			if err := validateObjectKeysForType(qPath, qObj, reflect.TypeFor[decisions.NoulQuestion]()); err != nil {
				return err
			}
			if crit, hasCrit := qObj["criteria"]; hasCrit && crit != nil {
				cObj, ok := crit.(map[string]any)
				if !ok {
					return usageError(fmt.Sprintf("question %q \"criteria\" must be a JSON object with optional \"true_description\" and \"false_description\"", id), decideSchemaHint)
				}
				for _, field := range []string{"true_description", "false_description"} {
					if v, exists := cObj[field]; exists && v != nil {
						if _, ok := v.(string); !ok {
							return usageError(fmt.Sprintf("question %q criteria.%s must be a string", id, field), decideSchemaHint)
						}
					}
				}
			}
		case "choice":
			if err := validateObjectKeysForType(qPath, qObj, reflect.TypeFor[decisions.ChoiceQuestion]()); err != nil {
				return err
			}
			if err := validateChoiceCriteria(id, qObj); err != nil {
				return err
			}
		case "score":
			if err := validateObjectKeysForType(qPath, qObj, reflect.TypeFor[decisions.ScoreQuestion]()); err != nil {
				return err
			}
			if err := validateScoreCriteria(id, qObj); err != nil {
				return err
			}
		default:
			return usageError(fmt.Sprintf("invalid \"questions\": question %q has unsupported or missing \"type\" %q (expected \"noul\", \"choice\", or \"score\")", id, qType), decideSchemaHint)
		}
	}
	// Validate the questions structure against the SDK types up front so any
	// remaining schema issues fail with exit 2 before any Files API lookups run.
	encoded, err := json.Marshal(qMap)
	if err != nil {
		return usageError(fmt.Sprintf("invalid \"questions\" in request body: %v", err))
	}
	var typed map[string]decisions.Question
	if err := json.Unmarshal(encoded, &typed); err != nil {
		return usageError(fmt.Sprintf("invalid \"questions\" in request body: %s", sanitizeDecodeError(err)), decideSchemaHint)
	}
	return nil
}

func validateChoiceCriteria(questionID string, qObj map[string]any) error {
	raw, exists := qObj["criteria"]
	if !exists || raw == nil {
		return usageError(fmt.Sprintf("question %q (type \"choice\") is missing required \"criteria\" map", questionID), decideSchemaHint)
	}
	crit, ok := raw.(map[string]any)
	if !ok {
		return usageError(fmt.Sprintf("question %q (type \"choice\") \"criteria\" must be a JSON object mapping option IDs to string descriptions", questionID), decideSchemaHint)
	}
	if len(crit) < decideMinCriteriaCount || len(crit) > decideMaxCriteriaCount {
		return usageError(fmt.Sprintf("question %q (type \"choice\") \"criteria\" must contain between %d and %d options (got %d)", questionID, decideMinCriteriaCount, decideMaxCriteriaCount, len(crit)), decideSchemaHint)
	}
	for _, optID := range slices.Sorted(maps.Keys(crit)) {
		if optID == "" || strings.TrimSpace(optID) != optID || containsControlRune(optID) {
			return usageError(fmt.Sprintf("question %q choice option ID %q must be non-empty with no control characters or leading/trailing whitespace", questionID, optID), decideSchemaHint)
		}
		if _, ok := crit[optID].(string); !ok {
			return usageError(fmt.Sprintf("question %q choice option %q description must be a string", questionID, optID), decideSchemaHint)
		}
	}
	return nil
}

func validateScoreCriteria(questionID string, qObj map[string]any) error {
	raw, exists := qObj["criteria"]
	if !exists || raw == nil {
		return usageError(fmt.Sprintf("question %q (type \"score\") is missing required \"criteria\" array", questionID), decideSchemaHint)
	}
	levels, ok := raw.([]any)
	if !ok {
		return usageError(fmt.Sprintf("question %q (type \"score\") \"criteria\" must be a JSON array of level description strings", questionID), decideSchemaHint)
	}
	if len(levels) < decideMinCriteriaCount || len(levels) > decideMaxCriteriaCount {
		return usageError(fmt.Sprintf("question %q (type \"score\") \"criteria\" must contain between %d and %d levels (got %d)", questionID, decideMinCriteriaCount, decideMaxCriteriaCount, len(levels)), decideSchemaHint)
	}
	for i, item := range levels {
		s, ok := item.(string)
		if !ok || strings.TrimSpace(s) == "" {
			return usageError(fmt.Sprintf("question %q score criteria[%d] must be a non-empty string", questionID, i), decideSchemaHint)
		}
	}
	return nil
}

func containsControlRune(s string) bool {
	for _, r := range s {
		if unicode.IsControl(r) {
			return true
		}
	}
	return false
}

func validateDecisionInstructions(questionID string, raw any) error {
	switch v := raw.(type) {
	case string:
		if strings.TrimSpace(v) == "" {
			return usageError(fmt.Sprintf("question %q has blank instructions", questionID))
		}
		return nil
	case map[string]any:
		return validateInstructionBlock(questionID, fmt.Sprintf("questions.%s.instructions", questionID), v, true)
	case []any:
		if len(v) == 0 {
			return usageError(fmt.Sprintf("question %q has empty instructions", questionID))
		}
		hasNonBlank := false
		for i, item := range v {
			blk, ok := item.(map[string]any)
			if !ok || blk == nil {
				return usageError(fmt.Sprintf("question %q instructions elements must be text content block objects", questionID))
			}
			if err := validateInstructionBlock(questionID, fmt.Sprintf("questions.%s.instructions[%d]", questionID, i), blk, false); err != nil {
				return err
			}
			if text, _ := blk["text"].(string); strings.TrimSpace(text) != "" {
				hasNonBlank = true
			}
		}
		if !hasNonBlank {
			return usageError(fmt.Sprintf("question %q has blank instructions", questionID))
		}
		return nil
	default:
		return usageError(fmt.Sprintf("question %q \"instructions\" must be a string, a text content block, or a list of text content blocks", questionID))
	}
}

func validateInstructionBlock(questionID, path string, blk map[string]any, requireNonBlank bool) error {
	if objectType(blk) != "text" {
		return usageError(fmt.Sprintf("question %q instruction blocks must have \"type\": \"text\"", questionID))
	}
	text, ok := blk["text"].(string)
	if !ok {
		return usageError(fmt.Sprintf("question %q instruction text block must carry a string \"text\" field", questionID))
	}
	if requireNonBlank && strings.TrimSpace(text) == "" {
		return usageError(fmt.Sprintf("question %q has blank instructions", questionID))
	}
	return validateObjectKeysForType(path, blk, reflect.TypeFor[interactions.TextContent]())
}

func resolveDecideModel(cmd *cobra.Command, bodyMap map[string]any, bodySource string) error {
	existing, hasExisting := bodyMap["model"]
	if flagutil.FlagChanged(cmd, "model") {
		if hasExisting && existing != nil {
			return usageError(fmt.Sprintf("key \"model\" is set both by --model and by %s; pass exactly one", bodySource))
		}
		rawModel, _ := flagutil.GetStringFlag(cmd, "model")
		id, err := normalizeModelPositional(rawModel)
		if err != nil {
			return usageError("--model: " + err.Error())
		}
		bodyMap["model"] = id
		return nil
	}
	if hasExisting && existing != nil {
		s, ok := existing.(string)
		if !ok {
			return usageError("\"model\" in request body must be a non-empty string")
		}
		id, err := normalizeModelPositional(s)
		if err != nil {
			return usageError("\"model\" in request body: " + err.Error())
		}
		bodyMap["model"] = id
		return nil
	}
	bodyMap["model"] = defaultDecisionModel
	return nil
}

// validateObjectKeysForType recursively rejects unknown JSON keys against the
// generated Go SDK struct tags, leaving free-form maps (such as choice
// criteria) open.
func validateObjectKeysForType(path string, obj map[string]any, t reflect.Type) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch t.Kind() {
	case reflect.Map:
		for _, k := range slices.Sorted(maps.Keys(obj)) {
			if obj[k] == nil {
				continue
			}
			if err := validateValueKeysForType(path+"."+k, obj[k], t.Elem()); err != nil {
				return err
			}
		}
		return nil
	case reflect.Struct:
		if isUnionStruct(t) {
			members := collectUnionStructMembers(t)
			if len(members) == 0 {
				return nil
			}
			if typ := objectType(obj); typ != "" {
				for _, m := range members {
					if structConstType(m) == typ {
						return validateObjectKeysForType(path, obj, m)
					}
				}
				return usageError(fmt.Sprintf("%s: unsupported \"type\" %q", path, typ), decideSchemaHint)
			}
			if len(members) == 1 {
				return validateObjectKeysForType(path, obj, members[0])
			}
			return checkUnknownKeys(path, obj, unionJSONFieldNames(members...))
		}
		fields := structJSONFields(t)
		if err := checkUnknownKeys(path, obj, fields); err != nil {
			return err
		}
		for _, k := range slices.Sorted(maps.Keys(obj)) {
			if obj[k] == nil {
				continue
			}
			if err := validateValueKeysForType(path+"."+k, obj[k], fields[k]); err != nil {
				return err
			}
		}
		return nil
	default:
		return nil
	}
}

func validateValueKeysForType(path string, val any, t reflect.Type) error {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	switch v := val.(type) {
	case map[string]any:
		return validateObjectKeysForType(path, v, t)
	case []any:
		elemType := sliceElemType(t)
		if elemType == nil {
			return nil
		}
		for i, item := range v {
			if item == nil {
				continue
			}
			if err := validateValueKeysForType(fmt.Sprintf("%s[%d]", path, i), item, elemType); err != nil {
				return err
			}
		}
	}
	return nil
}

func sliceElemType(t reflect.Type) reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	if t.Kind() == reflect.Slice {
		return t.Elem()
	}
	if t.Kind() == reflect.Struct && isUnionStruct(t) {
		for i := range t.NumField() {
			f := t.Field(i)
			if f.Tag.Get("union") != "member" {
				continue
			}
			ft := f.Type
			for ft.Kind() == reflect.Pointer {
				ft = ft.Elem()
			}
			if ft.Kind() == reflect.Slice {
				return ft.Elem()
			}
		}
	}
	return nil
}

func isUnionStruct(t reflect.Type) bool {
	for i := range t.NumField() {
		if t.Field(i).Tag.Get("union") == "member" {
			return true
		}
	}
	return false
}

func collectUnionStructMembers(t reflect.Type) []reflect.Type {
	var out []reflect.Type
	for i := range t.NumField() {
		f := t.Field(i)
		if f.Tag.Get("union") != "member" {
			continue
		}
		ft := f.Type
		for ft.Kind() == reflect.Pointer {
			ft = ft.Elem()
		}
		if ft.Kind() != reflect.Struct {
			continue
		}
		if isUnionStruct(ft) {
			out = append(out, collectUnionStructMembers(ft)...)
		} else {
			out = append(out, ft)
		}
	}
	return out
}

func structConstType(t reflect.Type) string {
	for i := range t.NumField() {
		f := t.Field(i)
		name, _, _ := strings.Cut(f.Tag.Get("json"), ",")
		if name == "type" {
			return f.Tag.Get("const")
		}
	}
	return ""
}

func structJSONFields(t reflect.Type) map[string]reflect.Type {
	for t.Kind() == reflect.Pointer {
		t = t.Elem()
	}
	fields := make(map[string]reflect.Type, t.NumField())
	for i := range t.NumField() {
		f := t.Field(i)
		tag := f.Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" || name == "-" {
			continue
		}
		fields[name] = f.Type
	}
	return fields
}

func unionJSONFieldNames(types ...reflect.Type) map[string]reflect.Type {
	out := map[string]reflect.Type{}
	for _, t := range types {
		for k, ft := range structJSONFields(t) {
			out[k] = ft
		}
	}
	return out
}

func checkUnknownKeys(path string, obj map[string]any, allowed map[string]reflect.Type) error {
	var unknown []string
	for k := range obj {
		if _, ok := allowed[k]; !ok {
			unknown = append(unknown, k)
		}
	}
	if len(unknown) == 0 {
		return nil
	}
	slices.Sort(unknown)
	known := slices.Sorted(maps.Keys(allowed))
	quoted := make([]string, 0, len(unknown))
	var suggestions []string
	for _, k := range unknown {
		quoted = append(quoted, strconv.Quote(k))
		if s := closestAllowedKey(k, known); s != "" {
			suggestions = append(suggestions, fmt.Sprintf("did you mean %q instead of %q?", s, k))
		}
	}
	noun := "unknown key"
	if len(unknown) > 1 {
		noun = "unknown keys"
	}
	msg := fmt.Sprintf("%s: %s %s", path, noun, strings.Join(quoted, ", "))
	if len(suggestions) > 0 {
		msg += " (" + strings.Join(suggestions, "; ") + ")"
	}
	return usageError(msg, decideSchemaHint)
}

func closestAllowedKey(target string, candidates []string) string {
	best := ""
	bestDist := 3 // suggest only within edit distance <= 2
	for _, c := range candidates {
		d := editDistance(strings.ToLower(target), strings.ToLower(c))
		if d > 0 && d < bestDist {
			bestDist = d
			best = c
		}
	}
	return best
}

func editDistance(a, b string) int {
	ra, rb := []rune(a), []rune(b)
	if len(ra) == 0 {
		return len(rb)
	}
	if len(rb) == 0 {
		return len(ra)
	}
	prev := make([]int, len(rb)+1)
	for j := range prev {
		prev[j] = j
	}
	for i := 1; i <= len(ra); i++ {
		cur := make([]int, len(rb)+1)
		cur[0] = i
		for j := 1; j <= len(rb); j++ {
			cost := 0
			if ra[i-1] != rb[j-1] {
				cost = 1
			}
			cur[j] = min(cur[j-1]+1, prev[j]+1, prev[j-1]+cost)
		}
		prev = cur
	}
	return prev[len(rb)]
}
