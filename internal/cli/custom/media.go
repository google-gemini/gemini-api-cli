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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"mime"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google-gemini/gemini-api-cli/internal/client"
	"github.com/google-gemini/gemini-api-cli/internal/flagutil"
	"github.com/google-gemini/gemini-api-cli/internal/interactive"
	"github.com/google-gemini/gemini-api-cli/internal/output"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/genai"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/interactions"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/operations"
	"github.com/google-gemini/gemini-api-cli/internal/sdk"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/sdkinternal/hooks"
	"github.com/google-gemini/gemini-api-cli/internal/usage"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
)

// maxInlineRequestBytes is the CLI's conservative budget for one interaction
// request that inlines local files; inlineRequestReserve is the share kept for
// the prompt, response schema, and JSON framing. Inputs are charged at their
// encoded size (see inlineCost). Larger inputs go through the Files API
// ("gemini-api files upload") and are referenced by files/<id>.
const (
	maxInlineRequestBytes = 20 << 20
	inlineRequestReserve  = 1 << 20
	maxInlineBytes        = maxInlineRequestBytes - inlineRequestReserve
)

// inlineCost is what a local file of the given size adds to the request body:
// text travels as is, everything else as base64 (4/3 of the raw size).
func inlineCost(size int64, class contentClass) int64 {
	if class == contentText {
		return size
	}
	return int64(base64.StdEncoding.EncodedLen(int(size)))
}

// inlineLimitNote is the help sentence analyze and transcribe share.
var inlineLimitNote = fmt.Sprintf("Local files are sent inline; this CLI keeps each request under %d MB, base64\nincluded. Pass --upload (or run \"gemini-api files upload\") for larger media.",
	maxInlineRequestBytes>>20)

// uploadReadyTimeout bounds how long --upload waits for a fresh upload to
// become ACTIVE before the interaction is sent.
const uploadReadyTimeout = 5 * time.Minute

// uploadFlagHelp is the --upload description every media command shares.
const uploadFlagHelp = "Send local media through the Files API instead of inline (waits until ready)"

// uploadRequested reports whether the command carries --upload.
func uploadRequested(cmd *cobra.Command) bool {
	if cmd.Flags().Lookup("upload") == nil {
		return false
	}
	upload, _ := flagutil.GetBoolFlag(cmd, "upload")
	return upload
}

// uploadHint names the two ways past the inline cap for one input.
func uploadHint(path string) string {
	return fmt.Sprintf("Pass --upload to send it through the Files API, or run \"gemini-api files upload %s --wait\" and pass the returned files/<id>", path)
}

const (
	processingFlagHelp = "How video, audio, and document inputs are processed (for example static or agentic)"
	resolutionFlagHelp = "Media resolution for image, video, and document inputs (for example low or high)"
)

// mediaOptions are the request-level media parameters --processing and
// --resolution, applied to every input block whose content type carries the
// field for the active API version. Values are checked against the generated
// per-modality enums, so a value the schema gains on regeneration (such as a
// future "auto" processing mode) is accepted without a change here.
type mediaOptions struct {
	processing string
	resolution string
	// apiVersion is the request's API version; document and audio media
	// fields exist only on v1beta.
	apiVersion string
}

func (o mediaOptions) empty() bool { return o.processing == "" && o.resolution == "" }

// agentic reports whether --processing names a mode other than static.
func (o mediaOptions) agentic() bool {
	return o.processing != "" && o.processing != "static"
}

// betaOnlyFields reports whether the request targets an API version that
// carries the document and audio media fields.
func (o mediaOptions) betaOnlyFields() bool {
	return !strings.EqualFold(strings.TrimSpace(o.apiVersion), "v1")
}

func mediaOptionsFromFlags(cmd *cobra.Command) mediaOptions {
	o := mediaOptions{apiVersion: resolveAPIVersion(cmd)}
	if cmd.Flags().Lookup("processing") != nil {
		v, _ := flagutil.GetStringFlag(cmd, "processing")
		o.processing = strings.ToLower(strings.TrimSpace(v))
	}
	if cmd.Flags().Lookup("resolution") != nil {
		v, _ := flagutil.GetStringFlag(cmd, "resolution")
		o.resolution = strings.ToLower(strings.TrimSpace(v))
	}
	return o
}

// schemaMediaValues reads the processing and resolution values out of the
// embedded request schema, in the order the schema lists them. They only name
// the valid values in a rejection hint; the generated enums decide what is
// valid. Both come from the same spec, so a value added there (such as
// "auto") shows up in both on regeneration.
var schemaMediaValues = sync.OnceValue(func() (v struct{ processing, resolution []string }) {
	var raw bytes.Buffer
	if err := usage.EmitBodySchema(&raw, "CreateInteraction"); err != nil {
		return v
	}
	type enumSchema struct {
		Enum  []string     `json:"enum"`
		OneOf []enumSchema `json:"oneOf"`
	}
	var schema struct {
		Defs map[string]struct {
			enumSchema
			Properties map[string]enumSchema `json:"properties"`
		} `json:"$defs"`
	}
	if err := json.Unmarshal(raw.Bytes(), &schema); err != nil {
		return v
	}
	add := func(dst *[]string, values []string) {
		for _, value := range values {
			if !slices.Contains(*dst, value) {
				*dst = append(*dst, value)
			}
		}
	}
	for _, def := range []string{"VideoContent", "DocumentContent", "AudioContent"} {
		processing := schema.Defs[def].Properties["processing"]
		add(&v.processing, processing.Enum)
		for _, variant := range processing.OneOf {
			add(&v.processing, variant.Enum)
		}
	}
	add(&v.resolution, schema.Defs["MediaResolution"].Enum)
	return v
})

// validValuesHint names the schema's values for a rejected flag, or is empty
// when the embedded schema lists none.
func validValuesHint(values []string) []string {
	if len(values) == 0 {
		return nil
	}
	return []string{"Valid values: " + strings.Join(values, ", ")}
}

// processingInSchema reports whether the class's generated processing enum
// defines the value, on any API version.
func processingInSchema(class contentClass, value string) bool {
	switch class {
	case contentVideo:
		e := interactions.ProcessingEnum(value)
		return e.IsExact()
	case contentDocument:
		e := interactions.DocumentProcessingEnum(value)
		return e.IsExact()
	case contentAudio:
		e := interactions.AudioProcessingEnum(value)
		return e.IsExact()
	}
	return false
}

// resolutionInSchema reports whether the class carries a resolution field and
// the generated enum defines the value, on any API version.
func resolutionInSchema(class contentClass, value string) bool {
	switch class {
	case contentVideo, contentImage, contentDocument:
		e := interactions.MediaResolution(value)
		return e.IsExact()
	}
	return false
}

// betaOnly reports whether the class's media fields exist only on v1beta.
// Video and image fields are on both versions; document fields and audio
// processing are v1beta-only.
func betaOnly(class contentClass) bool {
	return class == contentDocument || class == contentAudio
}

// acceptsProcessing reports whether a block of the class takes the
// --processing value on the request's API version.
func (o mediaOptions) acceptsProcessing(class contentClass) bool {
	if o.processing == "" || !processingInSchema(class, o.processing) {
		return false
	}
	return o.betaOnlyFields() || !betaOnly(class)
}

// acceptsResolution reports whether a block of the class takes the
// --resolution value on the request's API version.
func (o mediaOptions) acceptsResolution(class contentClass) bool {
	if o.resolution == "" || !resolutionInSchema(class, o.resolution) {
		return false
	}
	return o.betaOnlyFields() || !betaOnly(class)
}

// inAnySchema reports whether some media class defines the value.
func inAnySchema(value string, inSchema func(contentClass, string) bool) bool {
	for _, class := range []contentClass{contentVideo, contentImage, contentDocument, contentAudio} {
		if inSchema(class, value) {
			return true
		}
	}
	return false
}

// previewsAsVideo reports whether the dry-run placeholder for a files handle of
// unknown type should be a video block: the flags are set, a document block
// would not take them on the request's API version, and a video block would.
// That covers a mode only video defines (agentic today) and, on v1, every
// value, since the document fields exist only on v1beta.
func (o mediaOptions) previewsAsVideo() bool {
	takes := func(class contentClass) bool {
		return (o.processing == "" || o.acceptsProcessing(class)) &&
			(o.resolution == "" || o.acceptsResolution(class))
	}
	return !o.empty() && !takes(contentDocument) && takes(contentVideo)
}

// validate rejects a --processing or --resolution value no media class
// defines, naming the values the schema does define.
func (o mediaOptions) validate() error {
	if o.processing != "" {
		if !inAnySchema(o.processing, processingInSchema) {
			return usageError(fmt.Sprintf("--processing %q is not a processing mode", o.processing),
				validValuesHint(schemaMediaValues().processing)...)
		}
	}
	if o.resolution != "" {
		if !inAnySchema(o.resolution, resolutionInSchema) {
			return usageError(fmt.Sprintf("--resolution %q is not a media resolution", o.resolution),
				validValuesHint(schemaMediaValues().resolution)...)
		}
	}
	return nil
}

// blockClass is the content class of a ready block.
func blockClass(blk interactions.Content) (contentClass, bool) {
	switch {
	case blk.VideoContent != nil:
		return contentVideo, true
	case blk.DocumentContent != nil:
		return contentDocument, true
	case blk.ImageContent != nil:
		return contentImage, true
	case blk.AudioContent != nil:
		return contentAudio, true
	}
	return contentText, false
}

// applyMediaOptions sets processing and resolution on the block when its
// content type takes the value on the request's API version, and leaves every
// other block unchanged.
func applyMediaOptions(blk interactions.Content, o mediaOptions) interactions.Content {
	if o.empty() {
		return blk
	}
	class, ok := blockClass(blk)
	if !ok {
		return blk
	}
	var resolution *interactions.MediaResolution
	if o.acceptsResolution(class) {
		r := interactions.MediaResolution(o.resolution)
		resolution = &r
	}
	processing := o.acceptsProcessing(class)
	switch class {
	case contentVideo:
		if processing {
			p := interactions.CreateProcessingProcessingEnum(interactions.ProcessingEnum(o.processing))
			blk.VideoContent.Processing = &p
		}
		if resolution != nil {
			blk.VideoContent.Resolution = resolution
		}
	case contentDocument:
		if processing {
			p := interactions.CreateDocumentProcessingDocumentProcessingEnum(interactions.DocumentProcessingEnum(o.processing))
			blk.DocumentContent.Processing = &p
		}
		if resolution != nil {
			blk.DocumentContent.Resolution = resolution
		}
	case contentImage:
		if resolution != nil {
			blk.ImageContent.Resolution = resolution
		}
	case contentAudio:
		if processing {
			p := interactions.CreateAudioProcessingAudioProcessingEnum(interactions.AudioProcessingEnum(o.processing))
			blk.AudioContent.Processing = &p
		}
	}
	return blk
}

// checkMediaOptionsApply rejects --processing or --resolution when no input
// carries the field, so a flag is never silently dropped.
func checkMediaOptionsApply(sources []*mediaSource, o mediaOptions) error {
	classes := make([]contentClass, 0, len(sources))
	for _, src := range sources {
		classes = append(classes, src.class())
	}
	return checkMediaClassesApply(classes, o)
}

// checkMediaClassesApply validates the flag values, then requires at least one
// input to take each flag on the request's API version. When an input would
// take the value on v1beta only, the rejection points there.
func checkMediaClassesApply(classes []contentClass, o mediaOptions) error {
	if err := o.validate(); err != nil {
		return err
	}
	if o.processing != "" {
		if err := requireAccepted(classes, "--processing", o.processing, o.acceptsProcessing, processingInSchema,
			"video, audio, and document"); err != nil {
			return err
		}
	}
	if o.resolution != "" {
		if err := requireAccepted(classes, "--resolution", o.resolution, o.acceptsResolution, resolutionInSchema,
			"image, video, and document"); err != nil {
			return err
		}
	}
	return nil
}

func requireAccepted(classes []contentClass, flag, value string, accepts func(contentClass) bool,
	inSchema func(contentClass, string) bool, takers string) error {
	onBeta := false
	for _, class := range classes {
		if accepts(class) {
			return nil
		}
		if inSchema(class, value) {
			onBeta = true
		}
	}
	if onBeta {
		return usageError(fmt.Sprintf("%s %s is not available for these inputs on this API version", flag, value),
			"Pass --api-version v1beta")
	}
	return usageError(fmt.Sprintf("%s applies to %s inputs; none of the inputs accepts %q", flag, takers, value))
}

// mimeByExtension maps common media/document extensions to the MIME types the
// Interactions API accepts. It is consulted before the platform's mime database
// so results are stable across machines. Media entries use the spellings of the
// interactions mime_type enums (video/mov, not video/quicktime); every entry
// must classify as sendable (see contentClassOf), which the unit tests pin.
var mimeByExtension = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg", ".webp": "image/webp",
	".gif": "image/gif", ".heic": "image/heic", ".heif": "image/heif", ".bmp": "image/bmp",
	".tif": "image/tiff", ".tiff": "image/tiff",
	".mp3": "audio/mp3", ".wav": "audio/wav", ".ogg": "audio/ogg", ".m4a": "audio/m4a",
	".flac": "audio/flac", ".aac": "audio/aac", ".opus": "audio/opus", ".aiff": "audio/aiff",
	".mp4": "video/mp4", ".webm": "video/webm", ".mov": "video/mov", ".avi": "video/avi",
	".mpeg": "video/mpeg", ".mpg": "video/mpeg", ".flv": "video/x-flv",
	".wmv": "video/wmv", ".3gp": "video/3gpp",
	".pdf": "application/pdf", ".csv": "text/csv",
	".txt": "text/plain", ".md": "text/markdown",
	".html": "text/html", ".htm": "text/html", ".xml": "text/xml", ".json": "application/json",
	".js": "text/javascript", ".ts": "text/x-typescript",
	".py": "text/x-python", ".go": "text/x-go", ".css": "text/css", ".yaml": "text/yaml", ".yml": "text/yaml",
}

// uploadOnlyMIME holds extensions the Files API stores but no interactions
// content block accepts: "files upload" still detects them, while analyze and
// transcribe reject them by name instead of as an unknown type.
var uploadOnlyMIME = map[string]string{
	".amr": "audio/amr", ".wma": "audio/x-ms-wma", ".mkv": "video/x-matroska", ".rtf": "application/rtf",
}

// detectMIME returns the lower-cased MIME type for a local path: explicit
// override first, then the curated tables, then the platform database. Empty
// when unknown.
func detectMIME(path, override string) string {
	if strings.TrimSpace(override) != "" {
		return strings.ToLower(strings.TrimSpace(override))
	}
	ext := strings.ToLower(filepath.Ext(path))
	if m, ok := mimeByExtension[ext]; ok {
		return m
	}
	if m, ok := uploadOnlyMIME[ext]; ok {
		return m
	}
	if m := mime.TypeByExtension(ext); m != "" {
		// Drop parameters such as "; charset=utf-8" — the API wants the bare type.
		if i := strings.Index(m, ";"); i >= 0 {
			m = strings.TrimSpace(m[:i])
		}
		return strings.ToLower(m)
	}
	return ""
}

// contentClass is the interactions content block a MIME type travels in.
type contentClass int

const (
	contentDocument contentClass = iota
	contentImage
	contentAudio
	contentVideo
	contentText
)

// textApplicationMIME lists the application/* types that are plain text and so
// travel as a text block alongside text/*.
var textApplicationMIME = map[string]bool{
	"application/json": true, "application/xml": true, "application/yaml": true,
	"application/x-yaml": true, "application/javascript": true,
}

// contentClassOf picks the content block for a MIME type and reports whether
// the API accepts that exact type there. The image, audio, video, and document
// blocks each publish a closed mime_type enum (documents are only PDF and CSV);
// every other textual type is sent as a text block, which carries no MIME type.
// Anything else falls to the document block with sendable=false.
func contentClassOf(mimeType string) (class contentClass, sendable bool) {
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
	}
	if mt := interactions.DocumentContentMimeType(mimeType); mt.IsExact() {
		return contentDocument, true
	}
	if strings.HasPrefix(mimeType, "text/") || textApplicationMIME[mimeType] {
		return contentText, true
	}
	return contentDocument, false
}

// mediaPolicy is what one porcelain command accepts as an --input.
type mediaPolicy struct {
	allowYouTube      bool
	enforceCumulative bool
	// classes limits the accepted content classes; nil accepts every sendable one.
	classes []contentClass
	// accepts names those classes in the rejection ("audio or video"), and
	// hint points at the command that takes the rest.
	accepts string
	hint    string
	// checkAccepted applies an extra command-specific check (for example
	// rejecting video inputs when a transcribe-only model was explicitly set)
	// after the policy's base class check succeeds.
	checkAccepted func(mimeType, ref string) error
}

var (
	analyzePolicy    = mediaPolicy{allowYouTube: true, enforceCumulative: true}
	transcribePolicy = mediaPolicy{
		classes: []contentClass{contentAudio, contentVideo},
		accepts: "audio or video",
		hint:    "Use \"gemini-api analyze\" for images, documents, and text",
	}
)

// checkClass rejects a MIME type whose content class the command does not take.
func (p mediaPolicy) checkClass(mimeType, ref string) error {
	if p.classes != nil {
		class, _ := contentClassOf(mimeType)
		if !slices.Contains(p.classes, class) {
			return usageError(fmt.Sprintf("%s: only %s inputs are accepted; got %s", ref, p.accepts, mimeType), p.hint)
		}
	}
	if p.checkAccepted != nil {
		return p.checkAccepted(mimeType, ref)
	}
	return nil
}

// mediaSource is the resolved input of analyze/transcribe: a request content
// block plus a human label for progress lines and artifact names.
type mediaSource struct {
	// content is the ready block of a URI-backed source (files/<id>, YouTube).
	content interactions.Content
	// path is set instead for a local file, which block reads on demand.
	path     string
	ref      string
	label    string
	mimeType string
	// inlineBytes is what block found the local file to cost once read.
	inlineBytes int64
	opts        mediaOptions
}

// class is the content class of the block the source produces; a URI-backed
// source may carry no MIME type, so its ready block decides.
func (m *mediaSource) class() contentClass {
	switch {
	case m.content.VideoContent != nil:
		return contentVideo
	case m.content.ImageContent != nil:
		return contentImage
	case m.content.DocumentContent != nil:
		return contentDocument
	case m.content.AudioContent != nil:
		return contentAudio
	}
	class, _ := contentClassOf(m.mimeType)
	return class
}

// block returns the interaction content block. A local file is read and
// base64-encoded here rather than at resolution, so a multi-input transcribe
// holds one payload at a time instead of all of them.
func (m *mediaSource) block(cmd *cobra.Command) (interactions.Content, error) {
	if m.path == "" {
		return m.content, nil
	}
	class, _ := contentClassOf(m.mimeType)
	var data []byte
	if isDryRun(cmd) {
		// No bytes leave the machine under --dry-run; keep the preview
		// readable instead of streaming the payload to stderr.
		var raw []byte
		var size int64
		if class == contentText {
			var err error
			raw, err = os.ReadFile(m.path)
			if err != nil {
				return interactions.Content{}, usageError(fmt.Sprintf("%s: cannot read file: %v", m.ref, err))
			}
			size = int64(len(raw))
		} else {
			info, err := os.Stat(m.path)
			if err != nil {
				return interactions.Content{}, usageError(fmt.Sprintf("%s: cannot read file: %v", m.ref, err))
			}
			size = info.Size()
		}
		m.inlineBytes = inlineCost(size, class)
		if m.inlineBytes > maxInlineBytes {
			return interactions.Content{}, usageError(fmt.Sprintf("%s: file grew past the inline limit while the command ran", m.ref))
		}
		realPayloadJSONLen := 2 + int64(base64.StdEncoding.EncodedLen(int(size)))
		if class == contentText {
			realJSON, _ := json.Marshal(string(raw))
			realPayloadJSONLen = int64(len(realJSON))
		}
		data = fmt.Appendf(nil, "<bytes:%d>", size)
		previewJSON, _ := json.Marshal(string(data))
		cmd.SetContext(hooks.WithDryRunBodyDelta(cmd.Context(), realPayloadJSONLen-int64(len(previewJSON))))
	} else {
		raw, err := os.ReadFile(m.path)
		if err != nil {
			return interactions.Content{}, usageError(fmt.Sprintf("%s: cannot read file: %v", m.ref, err))
		}
		// The file may have grown since validation sized it.
		m.inlineBytes = inlineCost(int64(len(raw)), class)
		if m.inlineBytes > maxInlineBytes {
			return interactions.Content{}, usageError(fmt.Sprintf("%s: file grew past the inline limit while the command ran", m.ref))
		}
		data = raw
		if class != contentText {
			data = base64.StdEncoding.AppendEncode(nil, raw)
		}
	}
	if class == contentText {
		return textContentBlock(string(data)), nil
	}
	return applyMediaOptions(mediaContentBlock(m.mimeType, string(data), true), m.opts), nil
}

// mediaContentBlock builds an interactions Content block for a media input,
// choosing the union member by MIME class. payload is base64 bytes when inline,
// or a URI otherwise. A Files API resource of unknown type travels as a
// document block without a MIME type.
func mediaContentBlock(mimeType, payload string, inline bool) interactions.Content {
	set := func(data, uri **string) {
		if inline {
			*data = stringPtr(payload)
		} else {
			*uri = stringPtr(payload)
		}
	}
	switch class, _ := contentClassOf(mimeType); class {
	case contentImage:
		c := interactions.ImageContent{MimeType: interactions.ImageContentMimeType(mimeType).ToPointer()}
		set(&c.Data, &c.URI)
		return interactions.CreateContentImage(c)
	case contentAudio:
		c := interactions.AudioContent{MimeType: interactions.AudioContentMimeType(mimeType).ToPointer()}
		set(&c.Data, &c.URI)
		return interactions.CreateContentAudio(c)
	case contentVideo:
		c := interactions.VideoContent{MimeType: interactions.VideoContentMimeType(mimeType).ToPointer()}
		set(&c.Data, &c.URI)
		return interactions.CreateContentVideo(c)
	default:
		c := interactions.DocumentContent{}
		if mimeType != "" {
			c.MimeType = interactions.DocumentContentMimeType(mimeType).ToPointer()
		}
		set(&c.Data, &c.URI)
		return interactions.CreateContentDocument(c)
	}
}

var (
	youtubeHost = regexp.MustCompile(`^(www\.|m\.|music\.)?(youtube\.com|youtu\.be)$`)
	// fileIDShape is the Files API id contract: up to 40 lowercase
	// alphanumerics or dashes, not led or ended by a dash. It is a single path
	// segment, so "." and ".." never reach the /files/{file} path.
	fileIDShape = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,38}[a-z0-9])?$`)
)

// isYouTubeURL reports whether the argument is one of the YouTube URL forms
// the Interactions API accepts as a video content URI.
func isYouTubeURL(arg string) bool {
	if !strings.HasPrefix(arg, "http://") && !strings.HasPrefix(arg, "https://") {
		return false
	}
	u, err := url.Parse(arg)
	if err != nil {
		return false
	}
	return youtubeHost.MatchString(strings.ToLower(u.Host))
}

// normalizeFileID accepts "files/<id>" or a bare id and returns both the
// canonical resource name and the bare id. Returns ok=false for anything
// that does not look like a Files API identifier.
func normalizeFileID(arg string) (name, id string, ok bool) {
	arg = strings.TrimSpace(arg)
	id = strings.TrimPrefix(arg, "files/")
	if id == "" || !fileIDShape.MatchString(id) {
		return "", "", false
	}
	return "files/" + id, id, true
}

// inputRef is the stable label used by validation and API errors. Keeping the
// one-based position visible matters when a repeated --input fails.
func inputRef(index int, arg string) string {
	return fmt.Sprintf("--input[%d] %q", index, arg)
}

// mediaInputKind is what an analyze/transcribe --input value refers to.
type mediaInputKind int

const (
	mediaInputLocal mediaInputKind = iota
	mediaInputRemoteFile
	mediaInputYouTube
)

// classifyMediaInput decides what one --input refers to without touching the
// network. An existing path is always local, even when its spelling starts with
// files/; only an absent, explicit files/<id> value is a Files API reference,
// and bare Files API ids are deliberately not guessed.
func classifyMediaInput(cmd *cobra.Command, arg, ref string, allowYouTube bool) (mediaInputKind, error) {
	if arg == "" {
		return 0, usageError(ref + ": input cannot be empty")
	}
	if isYouTubeURL(arg) {
		if !allowYouTube {
			return 0, usageError(ref+": YouTube URLs are not supported by transcribe",
				"Download the media locally or upload it with \"gemini-api files upload <path>\"")
		}
		return mediaInputYouTube, nil
	}
	if fileRef, ok := extractFullFilesURI(cmd, arg); ok {
		if _, _, valid := normalizeFileID(fileRef); !valid {
			return 0, usageError(ref + ": invalid Files API reference; expected files/<id>")
		}
		return mediaInputRemoteFile, nil
	}
	if strings.HasPrefix(arg, "http://") || strings.HasPrefix(arg, "https://") {
		return 0, usageError(ref+": only YouTube URLs are supported as remote inputs",
			"Download the file locally, or upload it with \"gemini-api files upload <path>\" and pass files/<id>")
	}
	_, statErr := os.Stat(arg)
	if statErr == nil {
		return mediaInputLocal, nil
	}
	if errors.Is(statErr, fs.ErrPermission) {
		return 0, usageError(fmt.Sprintf("%s: cannot access file: %v", ref, statErr))
	}
	if !strings.HasPrefix(arg, "files/") {
		return 0, usageError(ref + ": file not found; for an uploaded file pass files/<id>")
	}
	if _, _, ok := normalizeFileID(arg); !ok {
		return 0, usageError(ref + ": invalid Files API reference; expected files/<id>")
	}
	return mediaInputRemoteFile, nil
}

// checkLocalFile enforces what an inline input must satisfy — a non-empty
// regular file within the inline cap whose MIME type the API and the command
// accept — and returns its inline cost and MIME type.
func checkLocalFile(path, mimeOverride, ref string, policy mediaPolicy, upload bool) (int64, string, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, "", usageError(ref + ": file not found")
		}
		return 0, "", usageError(fmt.Sprintf("%s: cannot access file: %v", ref, err))
	}
	if !info.Mode().IsRegular() {
		return 0, "", usageError(ref + ": not a regular file")
	}
	if info.Size() == 0 {
		return 0, "", usageError(ref + ": file is empty")
	}
	mimeType := detectMIME(path, mimeOverride)
	if mimeType == "" {
		return 0, "", usageError(ref+": cannot determine the MIME type",
			"Pass --mime-type explicitly (for example --mime-type audio/mp3)")
	}
	class, sendable := contentClassOf(mimeType)
	if !sendable {
		return 0, "", usageError(fmt.Sprintf("%s: MIME type %s is not accepted by the Interactions API", ref, mimeType),
			"Supported inputs: images, audio, video, PDF, CSV, and text files; convert the file, or pass --mime-type if the detection is wrong")
	}
	if err := policy.checkClass(mimeType, ref); err != nil {
		return 0, "", err
	}
	cost := inlineCost(info.Size(), class)
	if cost > maxInlineBytes && class == contentText {
		// Text travels inline only; an uploaded copy could not be referenced.
		return 0, "", usageError(fmt.Sprintf("%s: text file is %d bytes; this CLI sends text inline, up to %d MB per request", ref, info.Size(), maxInlineBytes>>20))
	}
	if upload && class != contentText {
		// The bytes go through the Files API, so the inline cap does not apply.
		return 0, mimeType, nil
	}
	if cost > maxInlineBytes {
		return 0, "", usageError(
			fmt.Sprintf("%s: file is %d bytes (%d as base64); this CLI keeps inline requests under %d MB", ref, info.Size(), cost, maxInlineRequestBytes>>20),
			uploadHint(path))
	}
	return cost, mimeType, nil
}

// probeLocalFile confirms the file is readable. A file bound for a text block
// is read in full, since only its content tells text from mislabelled binary.
func probeLocalFile(path, mimeType, ref string) error {
	if class, _ := contentClassOf(mimeType); class == contentText {
		data, err := os.ReadFile(path)
		if err != nil {
			return usageError(fmt.Sprintf("%s: cannot read file: %v", ref, err))
		}
		if !utf8.Valid(data) {
			return usageError(fmt.Sprintf("%s: detected as %s but the content is not UTF-8 text", ref, mimeType),
				"Pass --mime-type with the file's real media type")
		}
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return usageError(fmt.Sprintf("%s: cannot read file: %v", ref, err))
	}
	return f.Close()
}

// prevalidateMediaInputs validates every local input before any response-
// dependent Files API lookup can run. This preserves all-or-nothing probing:
// a bad later path cannot occur after an earlier remote request was previewed
// or sent. Probing each file also catches permissions and mislabelled text.
func prevalidateMediaInputs(cmd *cobra.Command, inputs []string, mimeOverride string, policy mediaPolicy) error {
	var inlineBytes int64
	upload := uploadRequested(cmd)
	if len(inputs) == 0 && upload {
		return usageError("--upload requires --input")
	}
	var classes []contentClass
	hasUnknownRemote := false
	for i, raw := range inputs {
		arg := strings.TrimSpace(raw)
		ref := inputRef(i+1, arg)
		kind, err := classifyMediaInput(cmd, arg, ref, policy.allowYouTube)
		if err != nil {
			return err
		}
		switch kind {
		case mediaInputYouTube:
			classes = append(classes, contentVideo)
			continue
		case mediaInputRemoteFile:
			if mt := strings.ToLower(strings.TrimSpace(mimeOverride)); mt != "" {
				if err := checkRemoteMIME(mt, ref, policy); err != nil {
					return err
				}
				class, _ := contentClassOf(mt)
				classes = append(classes, class)
			} else {
				hasUnknownRemote = true
			}
			continue
		}
		cost, mimeType, err := checkLocalFile(arg, mimeOverride, ref, policy, upload)
		if err != nil {
			return err
		}
		if err := probeLocalFile(arg, mimeType, ref); err != nil {
			return err
		}
		class, _ := contentClassOf(mimeType)
		classes = append(classes, class)
		inlineBytes += cost
		if policy.enforceCumulative && inlineBytes > maxInlineBytes {
			return usageError(
				fmt.Sprintf("%s: cumulative inline inputs (base64 included) exceed this CLI's %d MB request budget", ref, maxInlineRequestBytes>>20),
				uploadHint(arg))
		}
	}
	if opts := mediaOptionsFromFlags(cmd); !opts.empty() {
		if err := opts.validate(); err != nil {
			return err
		}
		if !hasUnknownRemote {
			if err := checkMediaClassesApply(classes, opts); err != nil {
				return err
			}
		}
	}
	return nil
}

// resolveMediaSources is the shared front half of analyze/transcribe: it
// validates every --input, builds the client, and resolves each input in order.
func resolveMediaSources(cmd *cobra.Command, inputs []string, policy mediaPolicy) (*sdk.GeminiAPI, []*mediaSource, error) {
	mimeOverride, _ := flagutil.GetStringFlag(cmd, "mime-type")
	if len(inputs) > 1 && strings.TrimSpace(mimeOverride) != "" {
		return nil, nil, usageError("--mime-type can only be used with exactly one --input")
	}
	if err := prevalidateMediaInputs(cmd, inputs, mimeOverride, policy); err != nil {
		return nil, nil, err
	}
	s, err := client.NewClient(cmd)
	if err != nil {
		return nil, nil, err
	}
	sources := make([]*mediaSource, 0, len(inputs))
	for i, input := range inputs {
		src, err := resolveMediaSource(cmd, s, input, mimeOverride, i+1, policy)
		if err != nil {
			return nil, nil, err
		}
		sources = append(sources, src)
	}
	opts := mediaOptionsFromFlags(cmd)
	if !opts.empty() {
		if err := checkMediaOptionsApply(sources, opts); err != nil {
			return nil, nil, err
		}
		for _, src := range sources {
			src.opts = opts
			if src.path == "" {
				src.content = applyMediaOptions(src.content, opts)
			}
		}
	}
	return s, sources, nil
}

// resolveMediaSource turns one analyze/transcribe --input into a request
// part. Existing regular local files win, explicit files/<id> references are
// resolved through files.get, and analyze may additionally allow YouTube
// URLs.
func resolveMediaSource(cmd *cobra.Command, s *sdk.GeminiAPI, arg, mimeOverride string, index int, policy mediaPolicy) (*mediaSource, error) {
	arg = strings.TrimSpace(arg)
	ref := inputRef(index, arg)
	kind, err := classifyMediaInput(cmd, arg, ref, policy.allowYouTube)
	if err != nil {
		return nil, err
	}
	switch kind {
	case mediaInputYouTube:
		return &mediaSource{
			content: interactions.CreateContentVideo(interactions.VideoContent{URI: stringPtr(arg)}),
			label:   arg,
		}, nil
	case mediaInputRemoteFile:
		fileArg := arg
		if fileRef, ok := extractFullFilesURI(cmd, arg); ok {
			fileArg = fileRef
		}
		name, id, _ := normalizeFileID(fileArg)
		return resolveRemoteFile(cmd, s, name, id, mimeOverride, ref, policy)
	}
	upload := uploadRequested(cmd)
	_, mimeType, err := checkLocalFile(arg, mimeOverride, ref, policy, upload)
	if err != nil {
		return nil, err
	}
	abs, _ := filepath.Abs(arg)
	if class, _ := contentClassOf(mimeType); upload && class != contentText {
		return uploadLocalMedia(cmd, arg, abs, mimeType, ref)
	}
	return &mediaSource{path: arg, ref: ref, label: abs, mimeType: mimeType}, nil
}

// uploadLocalMedia sends a local media file through the Files API and returns
// a URI-backed source, waiting for the upload to become ACTIVE. Under
// --dry-run the upload exchange is previewed and a placeholder URI stands in,
// as for an explicit files/<id> input.
func uploadLocalMedia(cmd *cobra.Command, path, label, mimeType, ref string) (*mediaSource, error) {
	source, err := os.Open(path)
	if err != nil {
		return nil, usageError(fmt.Sprintf("%s: cannot read file: %v", ref, err))
	}
	defer source.Close()
	info, err := source.Stat()
	if err != nil {
		return nil, usageError(fmt.Sprintf("%s: cannot access file: %v", ref, err))
	}
	file, err := uploadSource(cmd, source, path, info.Size(), mimeType, filepath.Base(path))
	if err != nil {
		return nil, err
	}
	if isDryRun(cmd) {
		progress(cmd, "[DRY-RUN] %s: the file's URI comes from the upload response; the previewed block is a placeholder.", ref)
		return &mediaSource{content: mediaContentBlock(mimeType, expandedFilesURI(cmd, "files/<uploaded>"), false), label: label, mimeType: mimeType}, nil
	}
	name := *file.Name
	if file.State == nil || *file.State != genai.FileStateActive {
		waited, err := waitActive(cmd, name, uploadReadyTimeout)
		if err != nil {
			return nil, err
		}
		if waited != nil {
			file = waited
		}
	}
	fileURI := expandedFilesURI(cmd, name)
	if file.URI != nil && *file.URI != "" {
		fileURI = *file.URI
	}
	return &mediaSource{content: mediaContentBlock(mimeType, fileURI, false), label: label, mimeType: mimeType}, nil
}

// resolveRemoteFile looks a Files API resource up so the request part carries
// its URI and MIME type. Under --dry-run the lookup is previewed and a
// placeholder URI is used so the main request can still be previewed.
func resolveRemoteFile(cmd *cobra.Command, s *sdk.GeminiAPI, name, id, mimeOverride, ref string, policy mediaPolicy) (*mediaSource, error) {
	fileURI := expandedFilesURI(cmd, name)
	mimeType := strings.ToLower(strings.TrimSpace(mimeOverride))
	if err := checkRemoteMIME(mimeType, ref, policy); err != nil {
		return nil, err // a bad override fails before the lookup is sent
	}
	// The lookup honors --header and is previewed like every other call; its
	// synthetic dry-run response carries no metadata, so the placeholder URI
	// stands in.
	opts, err := callOpts(cmd)
	if err != nil {
		return nil, err
	}
	res, err := s.Files.FilesGet(cmd.Context(), operations.FilesGetRequest{File: id}, opts...)
	if err != nil {
		progress(cmd, "%s: request failed", ref)
		return nil, output.Error(cmd, err)
	}
	if isDryRun(cmd) {
		progress(cmd, "[DRY-RUN] %s: the file's URI and MIME type come from the files.get response; the previewed block is a placeholder.", ref)
	} else {
		if res.File == nil {
			return nil, runtimeError(fmt.Sprintf("%s: the Files API returned no metadata", ref))
		}
		if res.File.URI != nil && *res.File.URI != "" {
			fileURI = *res.File.URI
		}
		if mimeType == "" && res.File.MimeType != nil {
			mimeType = canonicalRemoteMIME(*res.File.MimeType)
		}
		state := genai.FileState("")
		if res.File.State != nil {
			state = *res.File.State
		}
		switch state {
		case genai.FileStateActive:
		case genai.FileStateProcessing:
			return nil, runtimeError(fmt.Sprintf("%s: %s is still processing", ref, name),
				fmt.Sprintf("Wait for it to become ACTIVE: gemini-api files get %s", name))
		case genai.FileStateFailed:
			return nil, runtimeError(fmt.Sprintf("%s: %s failed processing on the server", ref, name))
		default:
			if state == "" {
				state = "unset"
			}
			return nil, runtimeError(fmt.Sprintf("%s: %s is not ACTIVE (state: %s)", ref, name, state),
				fmt.Sprintf("Check it: gemini-api files get %s", name))
		}
		if mimeType == "" && policy.classes != nil {
			return nil, runtimeError(fmt.Sprintf("%s: the Files API reports no MIME type for %s, so it cannot be confirmed as %s", ref, name, policy.accepts),
				"Pass --mime-type explicitly (for example --mime-type audio/mp3)")
		}
	}
	if err := checkRemoteMIME(mimeType, ref, policy); err != nil {
		return nil, err
	}
	if mimeType == "" && isDryRun(cmd) && mediaOptionsFromFlags(cmd).previewsAsVideo() {
		// The dry-run lookup reports no MIME type. When the default document
		// placeholder would not take the flags but a video would, the real
		// file may still be one that does, so the preview shows a video block
		// carrying the fields rather than rejecting an unknown type.
		video := interactions.CreateContentVideo(interactions.VideoContent{URI: stringPtr(fileURI)})
		return &mediaSource{content: video, label: name}, nil
	}
	return &mediaSource{content: mediaContentBlock(mimeType, fileURI, false), label: name, mimeType: mimeType}, nil
}

// checkRemoteMIME rejects a known MIME type no URI-backed block accepts, or the
// command does not take. A text block cannot reference a URI, so only the typed
// media and document blocks can carry a Files API resource; an unknown ("")
// type is left to the caller.
func checkRemoteMIME(mimeType, ref string, policy mediaPolicy) error {
	if mimeType == "" {
		return nil
	}
	if class, sendable := contentClassOf(mimeType); !sendable || class == contentText {
		return usageError(fmt.Sprintf("%s: MIME type %s cannot be referenced by URI in the Interactions API", ref, mimeType),
			"Supported uploaded inputs: images, audio, video, PDF, and CSV; pass text files as local paths, or --mime-type if the stored type is wrong")
	}
	return policy.checkClass(mimeType, ref)
}

// remoteMIMEAliases maps the canonical spellings the Files API may report to
// the ones the interactions mime_type enums publish.
var remoteMIMEAliases = map[string]string{"video/quicktime": "video/mov"}

// canonicalRemoteMIME lower-cases a Files API MIME type, drops its parameters,
// and folds known aliases onto the interactions spelling.
func canonicalRemoteMIME(mimeType string) string {
	mimeType, _, _ = strings.Cut(strings.ToLower(mimeType), ";")
	mimeType = strings.TrimSpace(mimeType)
	if alias, ok := remoteMIMEAliases[mimeType]; ok {
		return alias
	}
	return mimeType
}

var (
	fullFilesURIPattern = regexp.MustCompile(`^https://generativelanguage\.googleapis\.com/(?:[^/]+/)?(files/[^/?#]+)$`)
	relFilesURIPattern  = regexp.MustCompile(`^(?:[^/]+/)?(files/[^/?#]+)$`)
)

func extractFullFilesURI(cmd *cobra.Command, raw string) (string, bool) {
	if m := fullFilesURIPattern.FindStringSubmatch(raw); len(m) == 2 {
		return m[1], true
	}
	if cmd != nil {
		if srv, ok := flagutil.GetStringFlag(cmd, "server-url"); ok {
			base := strings.TrimRight(strings.TrimSpace(srv), "/")
			if base != "" && strings.HasPrefix(raw, base+"/") {
				rel := strings.TrimPrefix(raw, base+"/")
				if m := relFilesURIPattern.FindStringSubmatch(rel); len(m) == 2 {
					return m[1], true
				}
			}
		}
	}
	return "", false
}

// intentInputs selects the porcelain inputs attachIntentInputs adds to a
// generated intent command on top of its declared flags.
type intentInputs struct {
	media bool // -i/--input and --mime-type: media content blocks
	// upload adds --upload, sending local media through the Files API.
	upload bool
	// mediaOptions adds --processing and --resolution for media inputs.
	mediaOptions bool
	stdin        bool // --stdin: a text content block read from stdin
	// file is -f/--file, a text content block read from a file; only for
	// commands without media inputs, where -i already takes text files.
	file bool
	// continuationResume allows omitting the positional prompt/input when
	// manually resuming a stored continuation checkpoint via continuation_token,
	// while still enforcing input for all other invocations.
	continuationResume bool
}

// attachInteractionInputs wires -i/--input, --mime-type, --stdin, -f/--file,
// --model validation, and automatic files/<id> URI resolution onto generate,
// image, video, music, and agent run.
func attachInteractionInputs(root *cobra.Command) error {
	intentSpecs := []struct {
		name       string
		argName    string
		promptDesc string
		inputs     intentInputs
	}{
		{"generate", "prompt", "Prompt to send to the model", intentInputs{media: true, upload: true, mediaOptions: true, stdin: true, continuationResume: true}},
		{"image", "prompt", "Description of the image to generate", intentInputs{media: true, stdin: true}},
		{"video", "prompt", "Scene description for the video to generate", intentInputs{media: true, stdin: true}},
		{"music", "prompt", "Music prompt", intentInputs{stdin: true, file: true}},
	}
	for _, spec := range intentSpecs {
		cmd := findChild(root, spec.name)
		if cmd == nil {
			return fmt.Errorf("expected intent command %q to attach inputs to, but it is not registered", spec.name)
		}
		if err := attachIntentInputs(cmd, spec.argName, spec.promptDesc, spec.inputs); err != nil {
			return fmt.Errorf("%s: %w", spec.name, err)
		}
	}
	// The media flags cost help lines; compact the generated description to stay within the 40-line budget.
	generateCmd := findChild(root, "generate")
	if generateCmd != nil && generateCmd.Long != "" {
		const (
			generatedGenerateLong = "Send a prompt to a Gemini model and stream text deltas to stdout. Uses the\nschema's default model (" + defaultTextModel + ") unless --model or --body names one\n(--stream=false returns one complete interaction; --output-format json shows\nthe raw NDJSON event stream). Full request control: \"gemini-api agent run\".\n\nArguments:\n  <prompt>  Prompt to send to the model"
			compactGenerateLong   = "Send a prompt to a Gemini model and stream text deltas to stdout. Uses the\ndefault model (" + defaultTextModel + ") unless --model or --body names one\n(--stream=false for one interaction; --output-format json for NDJSON).\nArguments: <prompt>  Prompt to send to the model"
		)
		if !strings.Contains(generateCmd.Long, generatedGenerateLong) {
			return fmt.Errorf("generate: generated Long help text changed; update compactGenerateLong in attachInteractionInputs")
		}
		generateCmd.Long = strings.Replace(generateCmd.Long, generatedGenerateLong, compactGenerateLong, 1)
	}

	agentGroup := findChild(root, "agent")
	if agentGroup == nil {
		return fmt.Errorf("expected the generated agent group to mount porcelain under")
	}
	agentRunCmd := findChild(agentGroup, "run")
	// agent run keeps piped stdin as the request body: it is the full-control
	// surface, so it takes media inputs but no --stdin/--file text.
	hadGeneratedLong := agentRunCmd != nil && agentRunCmd.Long != ""
	if err := attachIntentInputs(agentRunCmd, "input", "Prompt or task to send", intentInputs{media: true, upload: true, mediaOptions: true, continuationResume: true}); err != nil {
		return fmt.Errorf("agent run: %w", err)
	}
	if hadGeneratedLong {
		const (
			generatedAgentRunLong = "Run one interaction with a Gemini model (--model, the default) or a\nmanaged agent (--agent); the two flag sets are mutually exclusive.\nStreams text as it arrives; --stream=false returns one complete\ninteraction. --body takes the exact request JSON (\"model\"/\"agent\" picks the variant).\n\nArguments:\n  <input>  Prompt or task to send\n\nRequest variants: Agent (--agent), Model (--model; default).\nVariant-specific flags cannot be combined."
			compactAgentRunLong   = "Run one interaction with a Gemini model (--model, default) or a managed agent (--agent); streams text as it arrives (--stream=false or --background for one interaction unless --stream is passed; --body takes exact request JSON).\nArguments: <input>  Prompt or task to send · Request variants: Agent (--agent), Model (--model; default). Variant-specific flags cannot be combined."
		)
		if !strings.Contains(agentRunCmd.Long, generatedAgentRunLong) {
			return fmt.Errorf("agent run: generated Long help text changed; update compactAgentRunLong in attachInteractionInputs")
		}
		agentRunCmd.Long = strings.Replace(agentRunCmd.Long, generatedAgentRunLong, compactAgentRunLong, 1)
	}
	agentRunCmd.Example = strings.Replace(agentRunCmd.Example, "\n  gemini-api agent run \"Write a detailed research report on solar batteries\" --background", "", 1)
	return nil
}

// attachIntentInputs wraps a generated intent command: it holds an explicit
// --model to the model id shape, and adds the porcelain inputs that in selects.
// Media and --stdin/--file text become content blocks ahead of the positional
// prompt; a --stdin/--file text with no other input is the prompt itself.
// --stdin claims stdin, so piped stdin is then never read as a JSON body.
func attachIntentInputs(cmd *cobra.Command, argName, promptDesc string, in intentInputs) error {
	if cmd == nil {
		return fmt.Errorf("command is not registered")
	}
	if cmd.Flags().Lookup("body") == nil {
		return fmt.Errorf("flag --body is missing on %q", cmd.Name())
	}
	original := cmd.RunE
	if original == nil {
		return fmt.Errorf("command %q has no RunE", cmd.Name())
	}
	satisfiedBy := []string{"body"}
	if cmd.Flags().Lookup("body-param") != nil {
		satisfiedBy = append(satisfiedBy, "body-param")
	}
	if in.media {
		if cmd.Flags().Lookup("input") == nil {
			cmd.Flags().StringArrayP("input", "i", nil, "Local path, files/<id>, or YouTube URL to include as input (repeatable)")
		}
		if cmd.Flags().Lookup("mime-type") == nil {
			cmd.Flags().String("mime-type", "", "Override the detected MIME type (one --input only)")
		}
		flagutil.MarkRequestInput(cmd, "input", "mime-type")
		satisfiedBy = append(satisfiedBy, "input")
		if in.upload && cmd.Flags().Lookup("upload") == nil {
			cmd.Flags().Bool("upload", false, uploadFlagHelp)
			flagutil.MarkRequestInput(cmd, "upload")
		}
		if in.mediaOptions && cmd.Flags().Lookup("processing") == nil {
			cmd.Flags().String("processing", "", processingFlagHelp)
			cmd.Flags().String("resolution", "", resolutionFlagHelp)
			flagutil.MarkRequestInput(cmd, "processing", "resolution")
		}
	}
	fileFlag := ""
	if in.file {
		fileFlag = "file"
		if cmd.Flags().Lookup("file") == nil {
			cmd.Flags().StringP("file", "f", "", "Read prompt text from a file (sent before the positional "+argName+", if any)")
		}
		flagutil.MarkRequestInput(cmd, "file")
		satisfiedBy = append(satisfiedBy, "file")
	}
	if in.stdin {
		if cmd.Flags().Lookup("stdin") == nil {
			cmd.Flags().Bool("stdin", false, "Read prompt text from stdin to EOF instead of a JSON body (sent before the positional "+argName+", if any)")
		}
		flagutil.MarkRequestInput(cmd, "stdin")
		satisfiedBy = append(satisfiedBy, "stdin")
	}
	if in.continuationResume && cmd.Flags().Lookup("continuation-token") != nil {
		satisfiedBy = append(satisfiedBy, "continuation-token")
	}
	declareInteractive(cmd, interactive.CommandSpec{Args: []interactive.ArgSpec{
		{
			Name:        argName,
			Summary:     promptDesc,
			Required:    true,
			Variadic:    true,
			BodyKey:     "input",
			SatisfiedBy: satisfiedBy,
		},
	}})
	usage.MarkDynamic(cmd)

	cmd.RunE = func(c *cobra.Command, args []string) error {
		if usageRequested(c) {
			return original(c, args)
		}
		if schema, _ := c.Flags().GetBool("schema"); schema {
			return original(c, args)
		}
		if flagutil.IsAsyncResume(c) {
			return original(c, args)
		}
		if c.Flags().Lookup("raw-response") != nil && c.Flags().Lookup("out") != nil {
			if flagutil.FlagChanged(c, "raw-response") && flagutil.FlagChanged(c, "out") {
				return original(c, args)
			}
		}
		if c.Flags().Lookup("body-param") != nil && flagutil.FlagChanged(c, "body") && flagutil.FlagChanged(c, "body-param") {
			return original(c, args)
		}
		if err := normalizeModelFlag(c); err != nil {
			return err
		}

		var inputs []string
		if in.media {
			var err error
			inputs, err = c.Flags().GetStringArray("input")
			if err != nil {
				return output.CLIError(c, err)
			}
			mimeOverride, _ := flagutil.GetStringFlag(c, "mime-type")
			if len(inputs) == 0 && strings.TrimSpace(mimeOverride) != "" {
				return usageError("--mime-type requires --input")
			}
			if len(inputs) == 0 {
				if in.upload && uploadRequested(c) {
					return usageError("--upload requires --input")
				}
				if in.mediaOptions {
					opts := mediaOptionsFromFlags(c)
					if opts.processing != "" {
						return usageError("--processing requires --input")
					}
					if opts.resolution != "" {
						return usageError("--resolution requires --input")
					}
				}
			}
		}

		text := ""
		stdinClaimed := false
		if in.stdin || in.file {
			stdinClaimed, _ = flagutil.GetBoolFlag(c, "stdin")
			for _, surface := range []string{"body", "body-param"} {
				if stdinClaimed && c.Flags().Lookup(surface) != nil && flagutil.FlagChanged(c, surface) {
					if v, _ := c.Flags().GetString(surface); strings.TrimSpace(v) == "@-" {
						return usageError("--stdin and --" + surface + " @- both read stdin; pass the body from a file (@path) or inline instead")
					}
				}
			}
			var err error
			if text, err = flagTextInput(c, fileFlag, "stdin"); err != nil {
				return err
			}
		}

		for _, surface := range []string{"body", "body-param"} {
			if c.Flags().Lookup(surface) != nil && flagutil.FlagChanged(c, surface) {
				if err := flagutil.ResolveBodyFlag(c, surface); err != nil {
					return output.CLIError(c, err)
				}
			}
		}
		stdinAttached := false
		if !stdinClaimed && !flagutil.FlagChanged(c, "body") && (c.Flags().Lookup("body-param") == nil || !flagutil.FlagChanged(c, "body-param")) {
			attached, err := flagutil.AttachStdinBody(c, "body")
			if err != nil {
				return output.CLIError(c, err)
			}
			stdinAttached = attached
		}

		suppliedBodyFlag := ""
		switch {
		case flagutil.FlagChanged(c, "body"):
			suppliedBodyFlag = "body"
		case c.Flags().Lookup("body-param") != nil && flagutil.FlagChanged(c, "body-param"):
			suppliedBodyFlag = "body-param"
		}

		if text != "" && len(args) == 0 && len(inputs) == 0 && suppliedBodyFlag == "" && !stdinAttached {
			args = []string{text}
			text = ""
		}
		if len(inputs) == 0 && text == "" && suppliedBodyFlag == "" && !stdinAttached {
			if in.continuationResume {
				if err := validateContinuationInput(c, args, argName, false, nil, "", false); err != nil {
					return err
				}
			}
			return original(c, args)
		}

		var bodyMap map[string]any
		if suppliedBodyFlag != "" || stdinAttached {
			var rawBody []byte
			bodySource := "--" + suppliedBodyFlag
			if suppliedBodyFlag != "" {
				s, _ := c.Flags().GetString(suppliedBodyFlag)
				rawBody = []byte(s)
			} else {
				rawBody, _ = io.ReadAll(c.InOrStdin())
				c.SetIn(bytes.NewReader(rawBody))
				bodySource = "stdin"
			}
			if len(bytes.TrimSpace(rawBody)) == 0 {
				if in.continuationResume {
					if err := validateContinuationInput(c, args, argName, len(inputs) > 0 || text != "", map[string]any{}, suppliedBodyFlag, stdinAttached); err != nil {
						return err
					}
				}
				return original(c, args)
			}
			if err := decodeBodyJSON(rawBody, &bodyMap); err != nil || bodyMap == nil {
				if err != nil && stdinAttached && in.stdin {
					return usageError(fmt.Sprintf("failed to parse stdin as JSON: %v", err),
						"Piped stdin is read as the JSON request body; add --stdin to send it as prompt text instead")
				}
				return original(c, args)
			}
			if c.Name() != "run" {
				if _, hasAgent := bodyMap["agent"]; hasAgent {
					return original(c, args)
				}
			}
			if _, hasInput := bodyMap["input"]; hasInput && len(args) > 0 {
				if len(inputs) == 0 && text == "" {
					return original(c, args)
				}
				return usageError(fmt.Sprintf("cannot combine positional <%s> with \"input\" in %s", argName, bodySource))
			}
		}
		if in.continuationResume {
			if err := validateContinuationInput(c, args, argName, len(inputs) > 0 || text != "", bodyMap, suppliedBodyFlag, stdinAttached); err != nil {
				return err
			}
		}

		var s *sdk.GeminiAPI
		var mediaBlocks []any
		if len(inputs) > 0 {
			var sources []*mediaSource
			var err error
			s, sources, err = resolveMediaSources(c, inputs, analyzePolicy)
			if err != nil {
				return err
			}
			mediaBlocks = make([]any, 0, len(sources)+1)
			for _, src := range sources {
				blk, err := src.block(c)
				if err != nil {
					return err
				}
				bMap, err := contentToMap(blk)
				if err != nil {
					return err
				}
				mediaBlocks = append(mediaBlocks, bMap)
			}
		}
		if text != "" {
			mediaBlocks = append(mediaBlocks, map[string]any{"type": "text", "text": text})
		}

		if bodyMap != nil {
			if err := normalizeBodyFileURIs(c, &s, bodyMap); err != nil {
				return err
			}
		}

		if len(mediaBlocks) > 0 {
			if bodyMap == nil {
				bodyMap = make(map[string]any)
				suppliedBodyFlag = "body"
			}
			if len(args) > 0 {
				mediaBlocks = append(mediaBlocks, map[string]any{
					"type": "text",
					"text": strings.Join(args, " "),
				})
				args = nil
			}
			mergedInput, err := mergeMediaBlocksIntoInput(mediaBlocks, bodyMap["input"])
			if err != nil {
				return err
			}
			bodyMap["input"] = mergedInput
		}

		if bodyMap != nil {
			encoded, err := json.Marshal(bodyMap)
			if err != nil {
				return output.CLIError(c, err)
			}
			if suppliedBodyFlag != "" {
				if err := c.Flags().Set(suppliedBodyFlag, string(encoded)); err != nil {
					return output.CLIError(c, err)
				}
			} else if stdinAttached {
				c.SetIn(bytes.NewReader(encoded))
			}
		}
		return original(c, args)
	}
	return nil
}

// validateContinuationInput enforces a prompt/input on commands whose generated
// spec leaves $.input optional so manual stored-mode continuation resumes can
// follow resumeHint ("--continuation-token ... --previous-interaction-id ...,
// leaving $.input out of the request body"). Omitting input is allowed only
// when a non-empty continuation_token is provided in stored model mode (not
// --store=false, --agent, or --background).
func validateContinuationInput(c *cobra.Command, args []string, argName string, hasMediaOrText bool, bodyMap map[string]any, suppliedBodyFlag string, stdinAttached bool) error {
	if len(args) > 0 || hasMediaOrText || (bodyMap != nil && bodyMap["input"] != nil) {
		return nil
	}
	if shouldDeferAgentRunDispatchError(c, bodyMap) {
		return nil
	}

	hasToken := false
	if c.Flags().Lookup("continuation-token") != nil && flagutil.FlagChanged(c, "continuation-token") {
		if v, ok := flagutil.GetStringFlag(c, "continuation-token"); ok && strings.TrimSpace(v) != "" {
			hasToken = true
		}
	}
	if bodyMap != nil {
		if s, ok := bodyMap["continuation_token"].(string); ok && strings.TrimSpace(s) != "" {
			hasToken = true
		}
	}

	storeFlagChanged := c.Flags().Lookup("store") != nil && flagutil.FlagChanged(c, "store")
	_, bodyHasStore := bodyMap["store"]
	if hasToken && storeFlagChanged && bodyHasStore {
		// Let the generated command report the duplicate --store / body key error.
		return nil
	}

	stateless := false
	if storeFlagChanged {
		if v, err := c.Flags().GetBool("store"); err == nil && !v {
			stateless = true
		}
	}
	if bodyMap != nil {
		if b, ok := bodyMap["store"].(bool); ok && !b {
			stateless = true
		}
	}

	agentSet := (c.Flags().Lookup("agent") != nil && flagutil.FlagChanged(c, "agent")) ||
		(bodyMap != nil && bodyMap["agent"] != nil)
	backgroundTrue := false
	if c.Flags().Lookup("background") != nil && flagutil.FlagChanged(c, "background") {
		if v, err := c.Flags().GetBool("background"); err == nil && v {
			backgroundTrue = true
		}
	}
	if bodyMap != nil {
		if b, ok := bodyMap["background"].(bool); ok && b {
			backgroundTrue = true
		}
	}

	if hasToken && !stateless && !agentSet && !backgroundTrue {
		return nil
	}

	if suppliedBodyFlag == "" && !stdinAttached && !hasRequestInputFlagChanged(c) {
		return output.UsageHelpError(c, fmt.Errorf("missing required argument <%s> (or pass a full request with --body)", argName))
	}
	if hasToken && stateless {
		return flagutil.WithCLIValidation(fmt.Errorf("stateless continuation (store=false) requires <%s> (or \"input\" in --body)", argName))
	}
	if suppliedBodyFlag != "" || stdinAttached {
		source := "stdin"
		if suppliedBodyFlag != "" {
			source = "--" + suppliedBodyFlag
		}
		return flagutil.WithCLIValidation(fmt.Errorf("the request body from %s has no \"input\": pass the <%s> argument, set \"input\" in the body, or pass --continuation-token to resume", source, argName))
	}
	return flagutil.WithCLIValidation(fmt.Errorf("missing required argument <%s> (or pass --continuation-token to resume, or a full request with --body)", argName))
}

func hasRequestInputFlagChanged(c *cobra.Command) bool {
	changed := false
	c.LocalFlags().VisitAll(func(f *pflag.Flag) {
		if f.Changed && len(f.Annotations[flagutil.AnnotationRequestInput]) > 0 {
			changed = true
		}
	})
	return changed
}

// shouldDeferAgentRunDispatchError returns true when agent run has a route
// selection conflict or missing --agent selector so flagutil.Select reports
// the specific route error rather than a generic missing-input error.
func shouldDeferAgentRunDispatchError(c *cobra.Command, bodyMap map[string]any) bool {
	if c.Name() != "run" {
		return false
	}
	hasModel := (c.Flags().Lookup("model") != nil && flagutil.FlagChanged(c, "model")) ||
		(bodyMap != nil && bodyMap["model"] != nil)
	hasAgent := (c.Flags().Lookup("agent") != nil && flagutil.FlagChanged(c, "agent")) ||
		(bodyMap != nil && bodyMap["agent"] != nil)
	if hasModel && hasAgent {
		return true
	}
	if bodyMap != nil && bodyMap["agent_config"] != nil && !hasAgent {
		return true
	}
	return false
}

func decodeBodyJSON(raw []byte, dst *map[string]any) error {
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		if err == nil {
			return errors.New("invalid character after top-level value")
		}
		return err
	}
	return nil
}

func contentToMap(blk interactions.Content) (map[string]any, error) {
	raw, err := json.Marshal(blk)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := decodeBodyJSON(raw, &m); err != nil {
		return nil, err
	}
	return m, nil
}

func wrapUserInputStep(content []any) []any {
	return []any{
		map[string]any{
			"type":    string(interactions.StepTypeUserInput),
			"content": content,
		},
	}
}

func objectType(m map[string]any) string {
	if m == nil {
		return ""
	}
	s, _ := m["type"].(string)
	return strings.TrimSpace(s)
}

func isContentBlockType(typ string) bool {
	switch interactions.ContentType(typ) {
	case interactions.ContentTypeText,
		interactions.ContentTypeImage,
		interactions.ContentTypeAudio,
		interactions.ContentTypeDocument,
		interactions.ContentTypeVideo:
		return true
	default:
		return false
	}
}

func isStepType(typ string) bool {
	return typ != "" && !isContentBlockType(typ)
}

func mergeMediaIntoUserInputStep(mediaBlocks []any, step map[string]any) (map[string]any, error) {
	cloned := maps.Clone(step)
	if cloned == nil {
		cloned = make(map[string]any, 2)
	}
	cloned["type"] = string(interactions.StepTypeUserInput)

	rawContent, exists := step["content"]
	if !exists || rawContent == nil {
		cloned["content"] = append([]any(nil), mediaBlocks...)
		return cloned, nil
	}
	switch c := rawContent.(type) {
	case string:
		out := make([]any, 0, len(mediaBlocks)+1)
		out = append(out, mediaBlocks...)
		if c != "" {
			out = append(out, map[string]any{"type": "text", "text": c})
		}
		cloned["content"] = out
		return cloned, nil
	case map[string]any:
		if !isContentBlockType(objectType(c)) {
			return nil, usageError("cannot combine --input with non-content object in \"user_input\" step content")
		}
		out := make([]any, 0, len(mediaBlocks)+1)
		out = append(out, mediaBlocks...)
		out = append(out, c)
		cloned["content"] = out
		return cloned, nil
	case []any:
		for _, item := range c {
			m, ok := item.(map[string]any)
			if !ok || !isContentBlockType(objectType(m)) {
				return nil, usageError("cannot combine --input with non-content element in \"user_input\" step content")
			}
		}
		out := make([]any, 0, len(mediaBlocks)+len(c))
		out = append(out, mediaBlocks...)
		out = append(out, c...)
		cloned["content"] = out
		return cloned, nil
	default:
		return nil, usageError("cannot combine --input with non-content \"content\" in \"user_input\" step")
	}
}

func mergeMediaBlocksIntoInput(mediaBlocks []any, existing any) (any, error) {
	if existing == nil {
		return wrapUserInputStep(append([]any(nil), mediaBlocks...)), nil
	}
	switch v := existing.(type) {
	case string:
		out := make([]any, 0, len(mediaBlocks)+1)
		out = append(out, mediaBlocks...)
		if v != "" {
			out = append(out, map[string]any{"type": "text", "text": v})
		}
		return wrapUserInputStep(out), nil
	case map[string]any:
		typ := objectType(v)
		switch {
		case isContentBlockType(typ):
			out := make([]any, 0, len(mediaBlocks)+1)
			out = append(out, mediaBlocks...)
			out = append(out, v)
			return wrapUserInputStep(out), nil
		case typ == string(interactions.StepTypeUserInput):
			mergedStep, err := mergeMediaIntoUserInputStep(mediaBlocks, v)
			if err != nil {
				return nil, err
			}
			return []any{mergedStep}, nil
		case typ == string(interactions.StepTypeFunctionResult):
			return []any{
				v,
				map[string]any{
					"type":    string(interactions.StepTypeUserInput),
					"content": append([]any(nil), mediaBlocks...),
				},
			}, nil
		case isStepType(typ):
			return nil, usageError(fmt.Sprintf("cannot combine --input with %q step in request body; expected a \"user_input\" step or content blocks", typ))
		default:
			return nil, usageError("cannot combine --input with unrecognized input object in request body; expected a content block or \"user_input\" step")
		}
	case []any:
		if len(v) == 0 {
			return wrapUserInputStep(append([]any(nil), mediaBlocks...)), nil
		}
		var (
			hasContent        bool
			hasStep           bool
			allFunctionResult = true
			userInputCount    int
			lastUserInputIdx  = -1
		)
		for i, item := range v {
			m, ok := item.(map[string]any)
			if !ok {
				return nil, usageError("cannot combine --input with non-object element in request body \"input\" array")
			}
			typ := objectType(m)
			switch {
			case isContentBlockType(typ):
				hasContent = true
				allFunctionResult = false
			case isStepType(typ):
				hasStep = true
				if typ != string(interactions.StepTypeFunctionResult) {
					allFunctionResult = false
				}
				if typ == string(interactions.StepTypeUserInput) {
					userInputCount++
					lastUserInputIdx = i
				}
			default:
				return nil, usageError("cannot combine --input with unrecognized element in request body \"input\" array")
			}
		}
		if hasContent && hasStep {
			return nil, usageError("cannot combine --input with a request body that mixes step objects and bare content blocks in \"input\"")
		}
		if hasContent {
			out := make([]any, 0, len(mediaBlocks)+len(v))
			out = append(out, mediaBlocks...)
			out = append(out, v...)
			return wrapUserInputStep(out), nil
		}
		if userInputCount == 0 {
			if allFunctionResult {
				outSteps := make([]any, 0, len(v)+1)
				outSteps = append(outSteps, v...)
				outSteps = append(outSteps, map[string]any{
					"type":    string(interactions.StepTypeUserInput),
					"content": append([]any(nil), mediaBlocks...),
				})
				return outSteps, nil
			}
			return nil, usageError("cannot combine --input with request body steps that do not contain a \"user_input\" step")
		}
		if lastUserInputIdx != len(v)-1 {
			return nil, usageError("cannot combine --input with a request body where \"user_input\" is not the final step; place the media block in the target step in --body")
		}
		if len(v) >= 2 && objectType(v[len(v)-2].(map[string]any)) == string(interactions.StepTypeUserInput) {
			return nil, usageError("cannot combine --input with a request body containing multiple consecutive \"user_input\" steps; place the media block in the target step in --body")
		}
		mergedStep, err := mergeMediaIntoUserInputStep(mediaBlocks, v[lastUserInputIdx].(map[string]any))
		if err != nil {
			return nil, err
		}
		outSteps := make([]any, len(v))
		copy(outSteps, v)
		outSteps[lastUserInputIdx] = mergedStep
		return outSteps, nil
	default:
		return nil, usageError("cannot combine --input with non-content input in request body")
	}
}

func normalizeBodyFileURIs(cmd *cobra.Command, s **sdk.GeminiAPI, bodyMap map[string]any) error {
	if input, ok := bodyMap["input"]; ok {
		if err := normalizeInputValueFileURIs(cmd, s, input); err != nil {
			return err
		}
	}
	if steps, ok := bodyMap["steps"]; ok {
		if err := normalizeInputValueFileURIs(cmd, s, steps); err != nil {
			return err
		}
	}
	for _, key := range []string{"create_model_interaction", "create_agent_interaction"} {
		if sub, ok := bodyMap[key].(map[string]any); ok {
			if err := normalizeBodyFileURIs(cmd, s, sub); err != nil {
				return err
			}
		}
	}
	return nil
}

func normalizeInputValueFileURIs(cmd *cobra.Command, s **sdk.GeminiAPI, val any) error {
	switch v := val.(type) {
	case []any:
		for _, item := range v {
			if err := normalizeInputValueFileURIs(cmd, s, item); err != nil {
				return err
			}
		}
	case map[string]any:
		if content, ok := v["content"]; ok {
			if err := normalizeInputValueFileURIs(cmd, s, content); err != nil {
				return err
			}
		}
		if _, hasURI := v["uri"]; hasURI {
			if err := normalizeContentObjectURI(cmd, s, v); err != nil {
				return err
			}
		}
	}
	return nil
}

// expandedFilesURI returns the canonical Files API URI for name. The model
// backend only resolves generativelanguage.googleapis.com file URIs, so the
// host never follows --server-url; the version follows --api-version, as the
// uri in a files.get response does.
func expandedFilesURI(cmd *cobra.Command, name string) string {
	base := "https://generativelanguage.googleapis.com"
	ver := resolveAPIVersion(cmd)
	ver = strings.Trim(strings.TrimSpace(ver), "/")
	if ver == "" {
		ver = defaultAPIVersion
	}
	return base + "/" + ver + "/" + name
}

func normalizeContentObjectURI(cmd *cobra.Command, s **sdk.GeminiAPI, obj map[string]any) error {
	rawURI, ok := obj["uri"].(string)
	if !ok || strings.TrimSpace(rawURI) == "" {
		return nil
	}
	trimmed := strings.TrimSpace(rawURI)

	var (
		name    string
		id      string
		valid   bool
		rewrite bool
	)
	if strings.HasPrefix(trimmed, "files/") || strings.HasPrefix(trimmed, "/files/") {
		rewrite = true
		name, id, valid = normalizeFileID(strings.TrimPrefix(trimmed, "/"))
		if !valid {
			return usageError(fmt.Sprintf("invalid Files API reference %q; expected files/<id>", rawURI))
		}
	} else if fileRef, matched := extractFullFilesURI(cmd, trimmed); matched {
		rewrite = !fullFilesURIPattern.MatchString(trimmed)
		name, id, valid = normalizeFileID(fileRef)
		if !valid {
			return usageError(fmt.Sprintf("invalid Files API reference %q; expected files/<id>", rawURI))
		}
	} else {
		return nil
	}

	ref := fmt.Sprintf("uri %q", rawURI)
	existingMime, _ := obj["mime_type"].(string)
	existingMime = strings.TrimSpace(existingMime)
	existingType, _ := obj["type"].(string)
	existingType = strings.TrimSpace(existingType)

	if existingMime == "" {
		if *s == nil {
			var err error
			*s, err = client.NewClient(cmd)
			if err != nil {
				return err
			}
		}
		src, err := resolveRemoteFile(cmd, *s, name, id, existingMime, ref, analyzePolicy)
		if err != nil {
			return err
		}
		resolvedMap, err := contentToMap(src.content)
		if err != nil {
			return err
		}
		if u, ok := resolvedMap["uri"].(string); ok && u != "" {
			obj["uri"] = u
		} else if rewrite {
			obj["uri"] = expandedFilesURI(cmd, name)
		}
		if mt, ok := resolvedMap["mime_type"].(string); ok && mt != "" {
			obj["mime_type"] = mt
		}
		if existingType == "" {
			if t, ok := resolvedMap["type"].(string); ok && t != "" {
				obj["type"] = t
			}
		}
		return nil
	}

	canonMime := canonicalRemoteMIME(existingMime)
	if err := checkRemoteMIME(canonMime, ref, analyzePolicy); err != nil {
		return err
	}
	obj["mime_type"] = canonMime
	if rewrite {
		obj["uri"] = expandedFilesURI(cmd, name)
	}
	if existingType == "" {
		blk := mediaContentBlock(canonMime, expandedFilesURI(cmd, name), false)
		obj["type"] = string(blk.Type)
	}
	return nil
}
