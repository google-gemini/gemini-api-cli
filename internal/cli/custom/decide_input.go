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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"mime"
	"net/url"
	"os"
	"path"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/google-gemini/gemini-api-cli/internal/config"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/interactions"
	"github.com/google-gemini/gemini-api-cli/internal/sdk"
	"github.com/spf13/cobra"
)

var decideSensitiveQuerySubstrings = []string{
	"key",
	"token",
	"secret",
	"auth",
	"session",
	"cookie",
	"password",
	"passwd",
	"signature",
	"credential",
}

// parsedDecideMIME holds a canonicalized MIME type alongside any audio/l16 PCM
// parameters parsed from the media type string (e.g. "audio/l16;rate=16000").
type parsedDecideMIME struct {
	mimeType   string
	sampleRate int
	channels   int
}

func parseDecideMIME(raw, ref string) (parsedDecideMIME, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return parsedDecideMIME{}, usageError(ref + ": MIME type cannot be empty")
	}
	mediaType, params, err := mime.ParseMediaType(trimmed)
	if err != nil {
		return parsedDecideMIME{}, usageError(fmt.Sprintf("%s: invalid MIME type %q: %v", ref, raw, err))
	}
	mediaType = strings.ToLower(strings.TrimSpace(mediaType))
	if mediaType == "" || !strings.Contains(mediaType, "/") {
		return parsedDecideMIME{}, usageError(fmt.Sprintf("%s: invalid MIME type %q", ref, raw))
	}
	if alias, ok := remoteMIMEAliases[mediaType]; ok {
		mediaType = alias
	}
	out := parsedDecideMIME{mimeType: mediaType}
	if mediaType == "audio/l16" {
		for _, k := range slices.Sorted(maps.Keys(params)) {
			v := strings.TrimSpace(params[k])
			switch k {
			case "rate", "samplerate", "sample_rate":
				n, convErr := strconv.Atoi(v)
				if convErr != nil || n <= 0 {
					return parsedDecideMIME{}, usageError(fmt.Sprintf("%s: invalid %s parameter %q in MIME type %q (must be a positive integer)", ref, k, v, raw))
				}
				if out.sampleRate > 0 && out.sampleRate != n {
					return parsedDecideMIME{}, usageError(fmt.Sprintf("%s: conflicting sample rate parameters in MIME type %q", ref, raw))
				}
				out.sampleRate = n
			case "channels", "channelcount", "channel_count":
				n, convErr := strconv.Atoi(v)
				if convErr != nil || n <= 0 {
					return parsedDecideMIME{}, usageError(fmt.Sprintf("%s: invalid %s parameter %q in MIME type %q (must be a positive integer)", ref, k, v, raw))
				}
				if out.channels > 0 && out.channels != n {
					return parsedDecideMIME{}, usageError(fmt.Sprintf("%s: conflicting channel parameters in MIME type %q", ref, raw))
				}
				out.channels = n
			}
		}
	}
	return out, nil
}

func ensureL16SampleRate(pm parsedDecideMIME, ref string) error {
	if pm.mimeType == "audio/l16" && pm.sampleRate <= 0 {
		return usageError(
			fmt.Sprintf("%s: audio/l16 requires a sample rate", ref),
			`Pass the rate parameter with --mime-type (for example --mime-type "audio/l16;rate=16000")`,
		)
	}
	return nil
}

func isSensitiveQueryKey(key string) bool {
	var b strings.Builder
	for _, r := range strings.ToLower(key) {
		if r != '_' && r != '-' {
			b.WriteRune(r)
		}
	}
	norm := b.String()
	if norm == "sig" {
		return true
	}
	for _, sub := range decideSensitiveQuerySubstrings {
		if strings.Contains(norm, sub) {
			return true
		}
	}
	return false
}

// scrubURLForLog strips userinfo and redacts sensitive query parameter values
// from URLs before printing them in error labels or dry-run previews.
func scrubURLForLog(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return raw
	}
	u, err := url.Parse(raw)
	if err != nil {
		// Fail closed for malformed URLs that may still carry userinfo or query tokens.
		scheme, rest, _ := strings.Cut(raw, "://")
		if q := strings.IndexByte(rest, '?'); q >= 0 {
			rest = rest[:q] + "?[REDACTED]"
		}
		if slash := strings.IndexByte(rest, '/'); slash >= 0 {
			if at := strings.LastIndexByte(rest[:slash], '@'); at >= 0 {
				rest = rest[at+1:]
			}
		} else if at := strings.LastIndexByte(rest, '@'); at >= 0 {
			rest = rest[at+1:]
		}
		return scheme + "://" + rest
	}
	u.User = nil
	if u.RawQuery == "" {
		return u.String()
	}
	parts := strings.Split(u.RawQuery, "&")
	for i, part := range parts {
		key, _, hasEq := strings.Cut(part, "=")
		decoded, err := url.QueryUnescape(key)
		if err != nil || isSensitiveQueryKey(decoded) {
			if hasEq {
				parts[i] = key + "=[REDACTED]"
			} else {
				parts[i] = "[REDACTED]"
			}
		}
	}
	u.RawQuery = strings.Join(parts, "&")
	return u.String()
}

// registerURLSecrets registers any URL password and sensitive query token
// values with config.RegisterSecret so --debug logs and rendered errors redact
// them without altering the live wire URI.
func registerURLSecrets(raw string) {
	lower := strings.ToLower(strings.TrimSpace(raw))
	if !strings.HasPrefix(lower, "http://") && !strings.HasPrefix(lower, "https://") {
		return
	}
	u, err := url.Parse(raw)
	if err != nil {
		return
	}
	if u.User != nil {
		if pw, hasPW := u.User.Password(); hasPW {
			config.RegisterSecret(pw)
		}
		config.RegisterSecret(u.User.String())
	}
	if u.RawQuery == "" {
		return
	}
	for _, part := range strings.Split(u.RawQuery, "&") {
		key, val, hasEq := strings.Cut(part, "=")
		if !hasEq || val == "" {
			continue
		}
		decodedKey, err := url.QueryUnescape(key)
		if err == nil && isSensitiveQueryKey(decodedKey) {
			config.RegisterSecret(val)
			if decodedVal, err := url.QueryUnescape(val); err == nil && decodedVal != val {
				config.RegisterSecret(decodedVal)
			}
		}
	}
}

func scrubDecideBodyURIs(val any) {
	switch v := val.(type) {
	case map[string]any:
		if rawURI, ok := v["uri"].(string); ok && strings.TrimSpace(rawURI) != "" {
			v["uri"] = scrubURLForLog(rawURI)
		}
	case []any:
		for _, item := range v {
			scrubDecideBodyURIs(item)
		}
	}
}

func decideInputRef(index int, arg string) string {
	return inputRef(index, scrubURLForLog(arg))
}

func decideURIRef(rawURI string) string {
	return fmt.Sprintf("uri %q", scrubURLForLog(rawURI))
}

func ensureTrailingNewline(s string) string {
	if s != "" && !strings.HasSuffix(s, "\n") {
		return s + "\n"
	}
	return s
}

// decideContentClassOf classifies MIME types according to the Decisions API:
// images, audio, video, and PDF go in their typed blocks; all text/* (including
// CSV) and text-based application/* formats go in text blocks.
func decideContentClassOf(mimeType string) (class contentClass, sendable bool) {
	switch {
	case strings.HasPrefix(mimeType, "image/"):
		mt := interactions.ImageContentMimeType(mimeType)
		return contentImage, mt.IsExact()
	case strings.HasPrefix(mimeType, "audio/"):
		mt := interactions.AudioContentMimeType(mimeType)
		return contentAudio, mt.IsExact()
	case strings.HasPrefix(mimeType, "video/"):
		mt := interactions.VideoContentMimeType(mimeType)
		return contentVideo, mt.IsExact()
	case mimeType == "application/pdf":
		return contentDocument, true
	case strings.HasPrefix(mimeType, "text/") || textApplicationMIME[mimeType]:
		return contentText, true
	default:
		return contentDocument, false
	}
}

func decideBlockTypeForMIME(mimeType string) string {
	class, _ := decideContentClassOf(mimeType)
	switch class {
	case contentImage:
		return "image"
	case contentAudio:
		return "audio"
	case contentVideo:
		return "video"
	case contentText:
		return "text"
	default:
		return "document"
	}
}

// checkDecideURIMIME validates MIME types for URI-backed Decisions inputs
// (uploaded Files API resources and https:// web links). Text cannot be linked
// because text blocks only carry inline text; PDF is the only document type.
func checkDecideURIMIME(mimeType, ref string) error {
	if mimeType == "" {
		return nil
	}
	class, sendable := decideContentClassOf(mimeType)
	if class == contentText {
		return usageError(
			fmt.Sprintf("%s: text content (%s) cannot be referenced by link", ref, mimeType),
			"Pass it as a local file (-i <path>) or pipe it with --stdin",
		)
	}
	if !sendable {
		return usageError(
			fmt.Sprintf("%s: MIME type %s is not supported by Decisions links", ref, mimeType),
			"Supported linked inputs: images, audio, video, and PDF (application/pdf)",
		)
	}
	return nil
}

func decideMediaBlockMap(pm parsedDecideMIME, payload string, inline bool) map[string]any {
	block := map[string]any{}
	if inline {
		block["data"] = payload
	} else {
		block["uri"] = payload
	}
	blockType := decideBlockTypeForMIME(pm.mimeType)
	block["type"] = blockType
	if pm.mimeType != "" && blockType != "text" {
		block["mime_type"] = pm.mimeType
	}
	if pm.sampleRate > 0 {
		block["sample_rate"] = pm.sampleRate
	}
	if pm.channels > 0 {
		block["channels"] = pm.channels
	}
	return block
}

type decideInputKind int

const (
	decideInputLocal decideInputKind = iota
	decideInputRemoteFile
	decideInputWebURL
)

type decideParsedInput struct {
	kind       decideInputKind
	ref        string
	arg        string
	mime       parsedDecideMIME
	fileName   string // canonical "files/<id>" for remote files
	fileID     string // bare "<id>" for remote files
	inlineCost int64
	// Single-pass cache for local UTF-8 text files read during prevalidation.
	hasCachedText bool
	cachedText    string
	cachedRawSize int64
}

func prevalidateDecideInputs(cmd *cobra.Command, inputs []string, mimeOverride parsedDecideMIME) ([]decideParsedInput, int64, bool, error) {
	if len(inputs) == 0 {
		return nil, 0, false, nil
	}
	parsed := make([]decideParsedInput, 0, len(inputs))
	var inlineBytes int64
	hasNonBlank := false

	for i, raw := range inputs {
		arg := strings.TrimSpace(raw)
		ref := decideInputRef(i+1, arg)
		if arg == "" {
			return nil, 0, false, usageError(ref + ": input cannot be empty")
		}
		registerURLSecrets(arg)
		lower := strings.ToLower(arg)

		// 1. Refuse gs:// links locally, pointing to files register.
		if strings.HasPrefix(lower, "gs://") {
			return nil, 0, false, usageError(
				ref+": gs:// links are not directly supported by decide",
				fmt.Sprintf("Register the object with \"gemini-api files register --uris '[%q]'\" and pass the returned files/<id>", arg),
			)
		}

		// 2. Refuse YouTube URLs locally (reuses case-insensitive, Hostname-aware helper in media.go).
		if isYouTubeURL(arg) {
			return nil, 0, false, usageError(
				ref+": YouTube links are not supported by decide",
				`Download the media locally or upload it with "gemini-api files upload <path>" and pass files/<id>`,
			)
		}

		// 3. Recognize full Files API URLs before general https:// / http:// handling.
		if fileRef, ok := extractFullFilesURI(cmd, arg); ok {
			name, id, valid := normalizeFileID(fileRef)
			if !valid {
				return nil, 0, false, usageError(ref + ": invalid Files API reference; expected files/<id>")
			}
			if err := checkDecideURIMIME(mimeOverride.mimeType, ref); err != nil {
				return nil, 0, false, err
			}
			if err := ensureL16SampleRate(mimeOverride, ref); err != nil {
				return nil, 0, false, err
			}
			hasNonBlank = true
			parsed = append(parsed, decideParsedInput{
				kind:     decideInputRemoteFile,
				ref:      ref,
				arg:      arg,
				mime:     mimeOverride,
				fileName: name,
				fileID:   id,
			})
			continue
		}

		// 4. Refuse plain http:// links locally.
		if strings.HasPrefix(lower, "http://") {
			return nil, 0, false, usageError(
				ref+": plain http:// links are not supported; only https:// links are accepted",
				`Use an https:// URL, download the file locally, or upload it with "gemini-api files upload <path>"`,
			)
		}

		// 5. Handle https:// web links for image, audio, video, and PDF.
		if strings.HasPrefix(lower, "https://") {
			u, err := url.Parse(arg)
			if err != nil || u.Hostname() == "" {
				return nil, 0, false, usageError(ref + ": invalid https:// URL")
			}
			pm := mimeOverride
			if pm.mimeType == "" {
				ext := strings.ToLower(path.Ext(u.Path))
				if ext == "" {
					return nil, 0, false, usageError(
						ref+": cannot determine MIME type from URL path (no file extension)",
						"Pass --mime-type explicitly (for example --mime-type application/pdf)",
					)
				}
				detected := canonicalRemoteMIME(detectMIME("file"+ext, ""))
				if detected == "" {
					return nil, 0, false, usageError(
						fmt.Sprintf("%s: cannot determine MIME type for URL extension %q", ref, ext),
						"Pass --mime-type explicitly (for example --mime-type application/pdf)",
					)
				}
				pm = parsedDecideMIME{mimeType: detected}
			}
			if err := checkDecideURIMIME(pm.mimeType, ref); err != nil {
				return nil, 0, false, err
			}
			if err := ensureL16SampleRate(pm, ref); err != nil {
				return nil, 0, false, err
			}
			hasNonBlank = true
			parsed = append(parsed, decideParsedInput{
				kind: decideInputWebURL,
				ref:  ref,
				arg:  arg,
				mime: pm,
			})
			continue
		}

		// 6. Existing local path wins even if spelled like files/<name>.
		info, statErr := os.Stat(arg)
		if statErr == nil {
			cost, pm, err := checkDecideLocalFile(arg, info, mimeOverride, ref)
			if err != nil {
				return nil, 0, false, err
			}
			item := decideParsedInput{
				kind:       decideInputLocal,
				ref:        ref,
				arg:        arg,
				mime:       pm,
				inlineCost: cost,
			}
			if class, _ := decideContentClassOf(pm.mimeType); class == contentText {
				raw, err := readFileBounded(arg, maxInlineBytes, ref)
				if err != nil {
					return nil, 0, false, err
				}
				if !utf8.Valid(raw) {
					return nil, 0, false, usageError(
						fmt.Sprintf("%s: detected as %s but the content is not UTF-8 text", ref, pm.mimeType),
						"Pass --mime-type with the file's real media type",
					)
				}
				text := strings.TrimPrefix(string(raw), "\uFEFF")
				if strings.TrimSpace(text) != "" {
					hasNonBlank = true
				}
				withNL := ensureTrailingNewline(text)
				cost = int64(len(withNL))
				if cost > maxInlineBytes {
					return nil, 0, false, usageError(fmt.Sprintf("%s: file grew past the inline limit while the command ran", ref))
				}
				item.inlineCost = cost
				item.hasCachedText = true
				item.cachedText = withNL
				item.cachedRawSize = int64(len(raw))
			} else {
				f, err := os.Open(arg)
				if err != nil {
					return nil, 0, false, usageError(fmt.Sprintf("%s: cannot read file: %v", ref, err))
				}
				if err := f.Close(); err != nil {
					return nil, 0, false, usageError(fmt.Sprintf("%s: cannot read file: %v", ref, err))
				}
				hasNonBlank = true
			}
			inlineBytes += item.inlineCost
			if inlineBytes > maxInlineBytes {
				return nil, 0, false, usageError(
					fmt.Sprintf("%s: cumulative inline inputs (base64 included) exceed this CLI's %d MB request budget", ref, maxInlineRequestBytes>>20),
					fmt.Sprintf("Run \"gemini-api files upload %s\" and pass the returned files/<id> instead", arg),
				)
			}
			parsed = append(parsed, item)
			continue
		}
		if errors.Is(statErr, fs.ErrPermission) {
			return nil, 0, false, usageError(fmt.Sprintf("%s: cannot access file: %v", ref, statErr))
		}

		// 7. Short Files API reference: files/<id>.
		if !strings.HasPrefix(arg, "files/") {
			return nil, 0, false, usageError(ref + ": file not found; for an uploaded file pass files/<id>")
		}
		name, id, valid := normalizeFileID(arg)
		if !valid {
			return nil, 0, false, usageError(ref + ": invalid Files API reference; expected files/<id>")
		}
		if err := checkDecideURIMIME(mimeOverride.mimeType, ref); err != nil {
			return nil, 0, false, err
		}
		if err := ensureL16SampleRate(mimeOverride, ref); err != nil {
			return nil, 0, false, err
		}
		hasNonBlank = true
		parsed = append(parsed, decideParsedInput{
			kind:     decideInputRemoteFile,
			ref:      ref,
			arg:      arg,
			mime:     mimeOverride,
			fileName: name,
			fileID:   id,
		})
	}
	return parsed, inlineBytes, hasNonBlank, nil
}

func checkDecideLocalFile(pathStr string, info os.FileInfo, mimeOverride parsedDecideMIME, ref string) (int64, parsedDecideMIME, error) {
	if !info.Mode().IsRegular() {
		return 0, parsedDecideMIME{}, usageError(ref + ": not a regular file")
	}
	if info.Size() == 0 {
		return 0, parsedDecideMIME{}, usageError(ref + ": file is empty")
	}
	pm := mimeOverride
	if pm.mimeType == "" {
		detected := canonicalRemoteMIME(detectMIME(pathStr, ""))
		if detected == "" {
			return 0, parsedDecideMIME{}, usageError(ref+": cannot determine the MIME type",
				"Pass --mime-type explicitly (for example --mime-type image/png)")
		}
		pm = parsedDecideMIME{mimeType: detected}
	}
	class, sendable := decideContentClassOf(pm.mimeType)
	if !sendable {
		return 0, parsedDecideMIME{}, usageError(fmt.Sprintf("%s: MIME type %s is not accepted by Decisions", ref, pm.mimeType),
			"Supported local inputs: images, audio, video, PDF, and text files (including CSV, JSON, and code); convert the file or pass --mime-type if detection is wrong")
	}
	if err := ensureL16SampleRate(pm, ref); err != nil {
		return 0, parsedDecideMIME{}, err
	}
	cost := inlineCost(info.Size(), class)
	if class == contentText {
		if info.Size() > maxInlineBytes {
			return 0, parsedDecideMIME{}, usageError(fmt.Sprintf("%s: text file is %d bytes; this CLI sends text inline, up to %d MB per request", ref, info.Size(), maxInlineBytes>>20))
		}
		// Reserve 1 extra byte in case ensureTrailingNewline appends '\n'.
		if cost+1 > maxInlineBytes {
			return 0, parsedDecideMIME{}, usageError(fmt.Sprintf("%s: text file is %d bytes; this CLI sends text inline, up to %d MB per request", ref, info.Size(), maxInlineBytes>>20))
		}
		cost++
	} else if cost > maxInlineBytes {
		return 0, parsedDecideMIME{}, usageError(
			fmt.Sprintf("%s: file is %d bytes (%d as base64); this CLI keeps inline requests under %d MB", ref, info.Size(), cost, maxInlineRequestBytes>>20),
			fmt.Sprintf("Run \"gemini-api files upload %s\" and pass the returned files/<id> instead", pathStr),
		)
	}
	return cost, pm, nil
}

func (item decideParsedInput) buildBlock(cmd *cobra.Command, s *sdk.GeminiAPI) (map[string]any, int64, int64, error) {
	switch item.kind {
	case decideInputWebURL:
		return decideMediaBlockMap(item.mime, item.arg, false), 0, 0, nil
	case decideInputRemoteFile:
		blk, err := resolveDecideRemoteFile(cmd, s, item.fileName, item.fileID, item.mime, item.ref, false)
		return blk, 0, 0, err
	default:
		return buildDecideLocalBlock(cmd, item)
	}
}

func buildDecideLocalBlock(cmd *cobra.Command, item decideParsedInput) (map[string]any, int64, int64, error) {
	class, _ := decideContentClassOf(item.mime.mimeType)
	if class == contentText && item.hasCachedText {
		cost := int64(len(item.cachedText))
		if isDryRun(cmd) {
			realJSON, _ := json.Marshal(item.cachedText)
			placeholder, delta := dryRunBytesPlaceholder(item.cachedRawSize, int64(len(realJSON)))
			return map[string]any{"type": "text", "text": placeholder}, cost, delta, nil
		}
		return map[string]any{"type": "text", "text": item.cachedText}, cost, 0, nil
	}

	if isDryRun(cmd) {
		info, err := os.Stat(item.arg)
		if err != nil {
			return nil, 0, 0, usageError(fmt.Sprintf("%s: cannot read file: %v", item.ref, err))
		}
		size := info.Size()
		cost := inlineCost(size, class)
		if cost > maxInlineBytes {
			return nil, 0, 0, usageError(fmt.Sprintf("%s: file grew past the inline limit while the command ran", item.ref))
		}
		placeholder, delta := dryRunBytesPlaceholder(size, 2+encodedBase64Len(size))
		return decideMediaBlockMap(item.mime, placeholder, true), cost, delta, nil
	}

	raw, err := readFileBounded(item.arg, maxInlineBytes, item.ref)
	if err != nil {
		return nil, 0, 0, err
	}
	cost := inlineCost(int64(len(raw)), class)
	if cost > maxInlineBytes {
		return nil, 0, 0, usageError(fmt.Sprintf("%s: file grew past the inline limit while the command ran", item.ref))
	}
	encoded := base64.StdEncoding.EncodeToString(raw)
	return decideMediaBlockMap(item.mime, encoded, true), cost, 0, nil
}

// resolveDecideRemoteFile looks up a Files API resource for Decisions, reusing
// media.go's fetchRemoteFile and checkRemoteFileActive helpers. Under --dry-run
// no lookup request is sent or previewed: a placeholder block with the expanded
// Files API URI is built locally.
func resolveDecideRemoteFile(cmd *cobra.Command, s *sdk.GeminiAPI, name, id string, mimeOverride parsedDecideMIME, ref string, hasBodySampleRate bool) (map[string]any, error) {
	fileURI := expandedFilesURI(cmd, name)
	pm := mimeOverride
	if err := checkDecideURIMIME(pm.mimeType, ref); err != nil {
		return nil, err
	}
	if !hasBodySampleRate {
		if err := ensureL16SampleRate(pm, ref); err != nil {
			return nil, err
		}
	}
	if isDryRun(cmd) {
		return decideMediaBlockMap(pm, fileURI, false), nil
	}
	res, err := fetchRemoteFile(cmd, s, id, ref, false)
	if err != nil {
		return nil, err
	}
	if err := checkRemoteFileActive(res.File, name, ref); err != nil {
		return nil, err
	}
	if res.File.URI != nil && *res.File.URI != "" {
		fileURI = *res.File.URI
	}
	if pm.mimeType == "" && res.File.MimeType != nil && strings.TrimSpace(*res.File.MimeType) != "" {
		parsed, err := parseDecideMIME(*res.File.MimeType, ref)
		if err != nil {
			return nil, err
		}
		pm = parsed
	}
	if err := checkDecideURIMIME(pm.mimeType, ref); err != nil {
		return nil, err
	}
	if !hasBodySampleRate {
		if err := ensureL16SampleRate(pm, ref); err != nil {
			return nil, err
		}
	}
	return decideMediaBlockMap(pm, fileURI, false), nil
}

// prevalidateDecideBodyInput checks body["input"] shape, unknown keys, audio/l16
// params, and embedded file/link refs locally before any keychain access or
// network calls.
func prevalidateDecideBodyInput(cmd *cobra.Command, bodyMap map[string]any, hasCLIInput bool) (bool, error) {
	raw, exists := bodyMap["input"]
	if !exists || raw == nil {
		if !hasCLIInput {
			return false, usageError("missing input: pass -i <file|files/id|https-url>, --stdin, or set \"input\" in --body")
		}
		return false, nil
	}
	switch v := raw.(type) {
	case string:
		if !hasCLIInput && strings.TrimSpace(v) == "" {
			return false, usageError("input cannot be empty")
		}
		return strings.TrimSpace(v) != "", nil
	case map[string]any:
		return prevalidateDecideBodyBlock(cmd, "input", v)
	case []any:
		if len(v) == 0 && !hasCLIInput {
			return false, usageError("missing input: \"input\" in request body is empty")
		}
		hasNonBlank := false
		for i, item := range v {
			m, ok := item.(map[string]any)
			if !ok || m == nil {
				return false, usageError("elements of \"input\" in request body must be content block objects")
			}
			nonBlank, err := prevalidateDecideBodyBlock(cmd, fmt.Sprintf("input[%d]", i), m)
			if err != nil {
				return false, err
			}
			if nonBlank {
				hasNonBlank = true
			}
		}
		return hasNonBlank, nil
	default:
		return false, usageError("\"input\" in request body must be a string, a content block object, or a list of content blocks")
	}
}

func prevalidateDecideBodyBlock(cmd *cobra.Command, pathStr string, obj map[string]any) (bool, error) {
	if rawType, exists := obj["type"]; exists && rawType != nil {
		if _, ok := rawType.(string); !ok {
			return false, usageError(fmt.Sprintf("%s: \"type\" must be a string", pathStr), decideSchemaHint)
		}
	}
	typ := objectType(obj)
	if typ != "" && !isContentBlockType(typ) {
		return false, usageError(fmt.Sprintf("%s: unsupported input block type %q; Decisions expects flat content blocks (text, image, audio, video, document)", pathStr, typ), decideSchemaHint)
	}

	var rawURI string
	if v, exists := obj["uri"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			return false, usageError(fmt.Sprintf("%s: \"uri\" must be a string", pathStr), decideSchemaHint)
		}
		rawURI = s
	}
	trimmedURI := strings.TrimSpace(rawURI)
	if trimmedURI != "" {
		registerURLSecrets(trimmedURI)
		if typ == "text" {
			return false, usageError(
				decideURIRef(rawURI)+": text blocks cannot carry a uri",
				"Pass text inline in the block's \"text\" field, as a local file (-i <path>), or with --stdin",
			)
		}
	}
	if err := validateDecideContentBlockKeys(pathStr, typ, obj); err != nil {
		return false, err
	}

	var rawData string
	if v, exists := obj["data"]; exists && v != nil {
		s, ok := v.(string)
		if !ok {
			return false, usageError(fmt.Sprintf("%s: \"data\" must be a string", pathStr), decideSchemaHint)
		}
		rawData = s
	}
	trimmedData := strings.TrimSpace(rawData)

	isFilesRef := false
	if trimmedURI != "" {
		ref := decideURIRef(rawURI)
		if typ == "text" {
			return false, usageError(
				ref+": text blocks cannot carry a uri",
				"Pass text inline in the block's \"text\" field, as a local file (-i <path>), or with --stdin",
			)
		}
		lower := strings.ToLower(trimmedURI)
		if strings.HasPrefix(lower, "gs://") {
			return false, usageError(
				ref+": gs:// links are not directly supported by decide",
				fmt.Sprintf("Register the object with \"gemini-api files register --uris '[%q]'\" and pass the returned files/<id>", trimmedURI),
			)
		}
		if isYouTubeURL(trimmedURI) {
			return false, usageError(
				ref+": YouTube links are not supported by decide",
				`Download the media locally or upload it with "gemini-api files upload <path>" and pass files/<id>`,
			)
		}
		_, _, _, matched, err := parseFilesAPIRef(cmd, trimmedURI)
		if err != nil {
			return false, err
		}
		if matched {
			isFilesRef = true
		} else if strings.HasPrefix(lower, "http://") {
			return false, usageError(
				ref+": plain http:// links are not supported; only https:// links are accepted",
				`Use an https:// URL, download the file locally, or upload it with "gemini-api files upload <path>"`,
			)
		} else if strings.HasPrefix(lower, "https://") {
			if u, err := url.Parse(trimmedURI); err != nil || u.Hostname() == "" {
				return false, usageError(ref + ": invalid https:// URL")
			}
		}
	}

	if typ == "" && !isFilesRef {
		return false, usageError(fmt.Sprintf("%s: input block is missing required \"type\" (text, image, audio, video, or document)", pathStr), decideSchemaHint)
	}

	if typ == "text" {
		rawText, exists := obj["text"]
		if !exists || rawText == nil {
			return false, usageError(fmt.Sprintf("%s: text input block must carry a string \"text\" field", pathStr), decideSchemaHint)
		}
		t, ok := rawText.(string)
		if !ok {
			return false, usageError(fmt.Sprintf("%s: text input block \"text\" must be a string", pathStr), decideSchemaHint)
		}
		return strings.TrimSpace(t) != "", nil
	}

	// Media block (image, audio, video, document, or untyped files/<id>).
	if trimmedURI == "" && trimmedData == "" {
		return false, usageError(fmt.Sprintf("%s: %s input block must set either \"data\" or \"uri\"", pathStr, typ), decideSchemaHint)
	}
	hasExplicitRate, err := validateOptionalPositiveIntField(obj, "sample_rate", pathStr)
	if err != nil {
		return false, err
	}
	if _, err := validateOptionalPositiveIntField(obj, "channels", pathStr); err != nil {
		return false, err
	}
	if rawMT, exists := obj["mime_type"]; exists && rawMT != nil {
		mtStr, ok := rawMT.(string)
		if !ok {
			return false, usageError(fmt.Sprintf("%s: \"mime_type\" must be a string", pathStr), decideSchemaHint)
		}
		ref := pathStr
		if trimmedURI != "" {
			ref = decideURIRef(rawURI)
		}
		pm, err := parseDecideMIME(mtStr, ref)
		if err != nil {
			return false, err
		}
		if trimmedURI != "" {
			if err := checkDecideURIMIME(pm.mimeType, ref); err != nil {
				return false, err
			}
		} else if _, sendable := decideContentClassOf(pm.mimeType); !sendable {
			return false, usageError(fmt.Sprintf("%s: MIME type %s is not accepted by Decisions", ref, pm.mimeType))
		}
		if typ != "" && decideBlockTypeForMIME(pm.mimeType) != typ {
			return false, usageError(fmt.Sprintf("%s: block type %q does not match mime_type %s (expected %q)", ref, typ, pm.mimeType, decideBlockTypeForMIME(pm.mimeType)))
		}
		if pm.mimeType == "audio/l16" && pm.sampleRate <= 0 && !hasExplicitRate {
			return false, usageError(
				fmt.Sprintf("%s: audio/l16 requires \"sample_rate\" (or a rate parameter in mime_type, e.g. \"audio/l16;rate=16000\")", ref),
				decideSchemaHint,
			)
		}
	}
	return true, nil
}

func validateOptionalPositiveIntField(obj map[string]any, field, pathStr string) (bool, error) {
	raw, exists := obj[field]
	if !exists || raw == nil {
		return false, nil
	}
	var n int64
	switch v := raw.(type) {
	case json.Number:
		i, err := v.Int64()
		if err != nil {
			return false, usageError(fmt.Sprintf("%s.%s must be a positive integer", pathStr, field), decideSchemaHint)
		}
		n = i
	case int:
		n = int64(v)
	case int64:
		n = v
	case float64:
		if v != float64(int64(v)) {
			return false, usageError(fmt.Sprintf("%s.%s must be a positive integer", pathStr, field), decideSchemaHint)
		}
		n = int64(v)
	default:
		return false, usageError(fmt.Sprintf("%s.%s must be a positive integer", pathStr, field), decideSchemaHint)
	}
	if n <= 0 {
		return false, usageError(fmt.Sprintf("%s.%s must be a positive integer", pathStr, field), decideSchemaHint)
	}
	return true, nil
}

func normalizeDecideBodyInput(cmd *cobra.Command, s *sdk.GeminiAPI, val any) error {
	switch v := val.(type) {
	case map[string]any:
		return normalizeDecideContentBlock(cmd, s, "input", v)
	case []any:
		for i, item := range v {
			if m, ok := item.(map[string]any); ok {
				if err := normalizeDecideContentBlock(cmd, s, fmt.Sprintf("input[%d]", i), m); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

func applyParsedAudioParams(obj map[string]any, pm parsedDecideMIME) {
	if pm.sampleRate > 0 {
		if existing, ok := obj["sample_rate"]; !ok || existing == nil {
			obj["sample_rate"] = pm.sampleRate
		}
	}
	if pm.channels > 0 {
		if existing, ok := obj["channels"]; !ok || existing == nil {
			obj["channels"] = pm.channels
		}
	}
}

func normalizeDecideContentBlock(cmd *cobra.Command, s *sdk.GeminiAPI, pathStr string, obj map[string]any) error {
	existingMime, _ := obj["mime_type"].(string)
	existingMime = strings.TrimSpace(existingMime)
	existingType := objectType(obj)
	hasBodyRate := obj["sample_rate"] != nil

	rawURI, _ := obj["uri"].(string)
	trimmedURI := strings.TrimSpace(rawURI)
	if trimmedURI == "" {
		if existingMime != "" {
			pm, err := parseDecideMIME(existingMime, pathStr)
			if err != nil {
				return err
			}
			obj["mime_type"] = pm.mimeType
			applyParsedAudioParams(obj, pm)
		}
		return nil
	}

	name, id, rewrite, matched, err := parseFilesAPIRef(cmd, trimmedURI)
	if err != nil {
		return err
	}
	ref := decideURIRef(rawURI)
	if !matched {
		if existingMime != "" {
			pm, err := parseDecideMIME(existingMime, ref)
			if err != nil {
				return err
			}
			obj["mime_type"] = pm.mimeType
			applyParsedAudioParams(obj, pm)
		}
		return nil
	}

	if existingMime == "" {
		resolved, err := resolveDecideRemoteFile(cmd, s, name, id, parsedDecideMIME{}, ref, hasBodyRate)
		if err != nil {
			return err
		}
		if mt, ok := resolved["mime_type"].(string); ok && mt != "" {
			resolvedType, _ := resolved["type"].(string)
			if existingType != "" && resolvedType != "" && existingType != resolvedType {
				return usageError(fmt.Sprintf("%s: block type %q does not match resolved MIME type %s (expected %q)", ref, existingType, mt, resolvedType))
			}
			obj["mime_type"] = mt
		}
		if sr, ok := resolved["sample_rate"].(int); ok && sr > 0 && obj["sample_rate"] == nil {
			obj["sample_rate"] = sr
		}
		if ch, ok := resolved["channels"].(int); ok && ch > 0 && obj["channels"] == nil {
			obj["channels"] = ch
		}
		if u, ok := resolved["uri"].(string); ok && u != "" {
			obj["uri"] = u
		} else if rewrite {
			obj["uri"] = expandedFilesURI(cmd, name)
		}
		if existingType == "" {
			if t, ok := resolved["type"].(string); ok && t != "" {
				obj["type"] = t
				if err := validateDecideContentBlockKeys(pathStr, t, obj); err != nil {
					return err
				}
			}
		}
		return nil
	}

	pm, err := parseDecideMIME(existingMime, ref)
	if err != nil {
		return err
	}
	if err := checkDecideURIMIME(pm.mimeType, ref); err != nil {
		return err
	}
	expectedType := decideBlockTypeForMIME(pm.mimeType)
	if existingType != "" && existingType != expectedType {
		return usageError(fmt.Sprintf("%s: block type %q does not match mime_type %s (expected %q)", ref, existingType, pm.mimeType, expectedType))
	}
	if pm.mimeType == "audio/l16" && pm.sampleRate <= 0 && !hasBodyRate {
		return usageError(
			fmt.Sprintf("%s: audio/l16 requires \"sample_rate\" (or a rate parameter in mime_type, e.g. \"audio/l16;rate=16000\")", ref),
			decideSchemaHint,
		)
	}
	obj["mime_type"] = pm.mimeType
	applyParsedAudioParams(obj, pm)
	if rewrite {
		obj["uri"] = expandedFilesURI(cmd, name)
	}
	if existingType == "" {
		obj["type"] = expectedType
		if err := validateDecideContentBlockKeys(pathStr, expectedType, obj); err != nil {
			return err
		}
	}
	return nil
}

// mergeDecideInputs merges CLI-supplied input blocks ahead of any body input
// into a single flat content block list, leaving caller-authored body blocks
// unmodified.
func mergeDecideInputs(cliBlocks []any, existing any) ([]any, error) {
	if existing == nil {
		return append([]any(nil), cliBlocks...), nil
	}
	switch v := existing.(type) {
	case string:
		out := make([]any, 0, len(cliBlocks)+1)
		out = append(out, cliBlocks...)
		if v != "" {
			out = append(out, map[string]any{"type": "text", "text": v})
		}
		return out, nil
	case map[string]any:
		out := make([]any, 0, len(cliBlocks)+1)
		out = append(out, cliBlocks...)
		out = append(out, v)
		return out, nil
	case []any:
		out := make([]any, 0, len(cliBlocks)+len(v))
		out = append(out, cliBlocks...)
		out = append(out, v...)
		return out, nil
	default:
		return nil, usageError("\"input\" in request body must be a string, a content block object, or a list of content blocks")
	}
}

func requireNonEmptyDecideInput(input any) error {
	switch v := input.(type) {
	case nil:
		return usageError("missing input: pass -i <file|files/id|https-url>, --stdin, or set \"input\" in --body")
	case string:
		if strings.TrimSpace(v) == "" {
			return usageError("input cannot be empty")
		}
		return nil
	case map[string]any:
		if objectType(v) == "text" {
			if t, _ := v["text"].(string); strings.TrimSpace(t) == "" {
				return usageError("input cannot be empty")
			}
		}
		return nil
	case []any:
		if len(v) == 0 {
			return usageError("missing input: pass -i <file|files/id|https-url>, --stdin, or set \"input\" in --body")
		}
		hasNonBlank := false
		for _, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				continue
			}
			if objectType(m) != "text" {
				hasNonBlank = true
				break
			}
			if t, _ := m["text"].(string); strings.TrimSpace(t) != "" {
				hasNonBlank = true
				break
			}
		}
		if !hasNonBlank {
			return usageError("input cannot be empty")
		}
		return nil
	default:
		return nil
	}
}
