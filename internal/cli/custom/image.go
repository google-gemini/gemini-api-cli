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
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/google-gemini/gemini-api-cli/internal/client"
	"github.com/google-gemini/gemini-api-cli/internal/config"
	"github.com/google-gemini/gemini-api-cli/internal/flagutil"
	"github.com/google-gemini/gemini-api-cli/internal/interactive"
	"github.com/google-gemini/gemini-api-cli/internal/output"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/interactions"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/operations"
	"github.com/google-gemini/gemini-api-cli/internal/sdk"
	"github.com/google-gemini/gemini-api-cli/internal/usage"
	"github.com/spf13/cobra"
)

const (
	defaultImageModel           = "gemini-nano-banana-3"
	defaultImageArtifactPattern = "gemini-image-{timestamp}-{rand}.{ext}"
	maxImageArtifactDownload    = int64(1 << 30)
	// Hidden sentinel flag toggled when --task=upscale is parsed so interactive
	// mode skips prompting for <prompt> on upscale while still prompting on
	// --task=svg_layering and standard generation.
	upscaleNoPromptFlag = "upscale-no-prompt"
)

var (
	// pngMagic is the 8-byte PNG signature required for lossless mask inputs.
	pngMagic = []byte{0x89, 'P', 'N', 'G', '\r', '\n', 0x1a, '\n'}

	// customPixelSizePattern matches "<width>x<height>" exact pixel dimensions,
	// routed into generation_config.image_config.image_size.
	customPixelSizePattern = regexp.MustCompile(`^([0-9]+)[xX]([0-9]+)$`)

	imageOnlyPolicy = mediaPolicy{
		enforceCumulative: true,
		classes:           []contentClass{contentImage},
		accepts:           "image",
		hint:              "Pass PNG, JPEG, WebP, GIF, BMP, TIFF, or HEIC/HEIF image files (or uploaded files/<id>)",
	}

	imagePresetMerge = flagutil.PresetMerge{
		Command: "image",
		Variant: "ModelInteraction",
		Preset:  `{"model":"` + defaultImageModel + `","response_format":{"type":"image"},"stream":false}`,
		Foreign: []string{"agent"},
		Nested: map[string]flagutil.PresetMergePoint{
			"/response_format": {Key: "type", Values: []string{`"image"`}},
		},
		Escape: "gemini-api agent run",
	}

	imageRunCmdMeta = []flagutil.FlagMeta{
		{
			FlagName:  "body-param",
			Shorthand: "b",
			FieldPath: "Body",
			Kind:      flagutil.FlagKindUnion,
			Union: &flagutil.UnionMeta{
				Discriminated: false,
				VariantKeys:   []string{"agent", "model"},
				DefaultJSON:   `{"model":"` + defaultImageModel + `"}`,
			},
		},
	}

	// Known image extensions recognized when choosing multi-output stems;
	// mirrors generated artifact.go so non-media dots (e.g. "scene.v1") stay
	// part of the stem.
	knownImageExtensions = map[string]string{
		"png": "png", "jpg": "jpg", "jpeg": "jpg", "gif": "gif", "webp": "webp",
		"bmp": "bmp", "tif": "tif", "tiff": "tif", "heic": "heic", "heif": "heif",
		"avif": "avif", "svg": "svg", "ico": "ico",
	}

	imageMimeExtensionOverrides = map[string]string{
		"image/jpeg":           "jpg",
		"image/jpg":            "jpg",
		"image/icon":           "ico",
		"image/microsoft.icon": "ico",
		"image/ms-bmp":         "bmp",
	}

	// Request headers that describe the POST body or response negotiation
	// rather than caller credentials when downloading URI-delivered images.
	nonForwardedDownloadHeaders = map[string]bool{
		"Accept":           true,
		"Accept-Encoding":  true,
		"Content-Encoding": true,
		"Content-Length":   true,
		"Content-Type":     true,
		"Idempotency-Key":  true,
		"Referer":          true,
	}
)

// imageTaskValue stores --task and synchronizes the hidden upscaleNoPromptFlag
// during Cobra flag parsing (before interactive.Intercept runs) so interactive
// mode skips the required <prompt> prompt only when --task is upscale.
type imageTaskValue struct {
	val string
	cmd *cobra.Command
}

func (v *imageTaskValue) String() string { return v.val }
func (v *imageTaskValue) Type() string   { return "string" }
func (v *imageTaskValue) Set(s string) error {
	v.val = s
	if v.cmd != nil {
		if f := v.cmd.Flags().Lookup(upscaleNoPromptFlag); f != nil {
			isUpscale := strings.EqualFold(strings.TrimSpace(s), string(interactions.ImageConfigTaskUpscale))
			if isUpscale {
				_ = v.cmd.Flags().Set(upscaleNoPromptFlag, "true")
			} else {
				_ = f.Value.Set("false")
				f.Changed = false
			}
		}
	}
	return nil
}

// attachImagePorcelain extends the generated "image" command with Nano Banana 3
// capabilities beyond the declarative intent layer:
//   - -i/--input, --mime-type, --input-resolution, and --stdin inputs
//   - --image-size exact "<width>x<height>" pixel routing alongside 1K..8K tiers
//   - --task (upscale without a text prompt, and single-turn svg_layering)
//   - --mask (lossless PNG masked editing with base_image/mask annotations)
//   - --thinking-level (generation_config.thinking_level)
//   - --search (Google Search grounding: web, image, or web,image)
//   - streamed multi-image artifact writing (via output.ContinuationResult when
//     continuing) plus grounding citation / companion text reporting.
func attachImagePorcelain(cmd *cobra.Command) error {
	if cmd == nil {
		return errors.New("command is not registered")
	}
	if cmd.Flags().Lookup("body") == nil {
		return fmt.Errorf("flag --body is missing on %q", cmd.Name())
	}
	original := cmd.RunE
	if original == nil {
		return fmt.Errorf("command %q has no RunE", cmd.Name())
	}

	if cmd.Flags().Lookup("input") == nil {
		cmd.Flags().StringArrayP("input", "i", nil, "Local path, files/<id>, or YouTube URL to include as input (repeatable)")
	}
	if cmd.Flags().Lookup("mime-type") == nil {
		cmd.Flags().String("mime-type", "", "Override the detected MIME type (one --input only)")
	}
	if cmd.Flags().Lookup("input-resolution") == nil {
		cmd.Flags().String("input-resolution", "", "Input image/video detail: low, medium, high, or ultra_high")
	}
	if cmd.Flags().Lookup("stdin") == nil {
		cmd.Flags().Bool("stdin", false, "Read prompt text from stdin to EOF instead of a JSON body (sent before the positional prompt, if any)")
	}
	if cmd.Flags().Lookup("mask") == nil {
		cmd.Flags().String("mask", "", "Lossless PNG mask (local path or files/<id>; white = edit, black = preserve) for masked editing")
	}
	if cmd.Flags().Lookup(upscaleNoPromptFlag) == nil {
		cmd.Flags().Bool(upscaleNoPromptFlag, false, "")
		_ = cmd.Flags().MarkHidden(upscaleNoPromptFlag)
	}
	if cmd.Flags().Lookup("task") == nil {
		cmd.Flags().Var(&imageTaskValue{cmd: cmd}, "task", "Specialized image task: upscale (no prompt) or svg_layering (layered SVG + preview)")
	}
	if cmd.Flags().Lookup("thinking-level") == nil {
		cmd.Flags().String("thinking-level", "", "Thinking effort level (e.g. minimal, medium, high)")
	}
	if cmd.Flags().Lookup("search") == nil {
		cmd.Flags().String("search", "", "Ground with Google Search: web, image, or web,image")
	}
	if szFlag := cmd.Flags().Lookup("image-size"); szFlag != nil {
		szFlag.Usage = "Output size: 1K, 2K, 4K, 8K (512 on 3.1-flash-image), or WxH pixels (e.g. 1800x1350)"
	}

	flagutil.MarkRequestInput(cmd,
		"input", "mime-type", "input-resolution", "stdin",
		"mask", "task", "thinking-level", "search",
	)
	if cmd.Long != "" {
		const (
			generatedArgs = "\n\nArguments:\n  <prompt>  Image prompt (omit for --task upscale)"
			compactArgs   = "\nArguments: <prompt>  Image prompt (omit for --task upscale)"
		)
		if !strings.Contains(cmd.Long, generatedArgs) {
			return errors.New("generated Long help text changed; update compactArgs in attachImagePorcelain")
		}
		cmd.Long = strings.Replace(cmd.Long, generatedArgs, compactArgs, 1)
	}
	declareInteractive(cmd, interactive.CommandSpec{Args: []interactive.ArgSpec{
		{
			Name:        "prompt",
			Summary:     "Description of the image to generate",
			Required:    true,
			Variadic:    true,
			BodyKey:     "input",
			SatisfiedBy: []string{"body", "input", "stdin", upscaleNoPromptFlag},
		},
	}})
	usage.MarkDynamic(cmd)

	cmd.RunE = func(c *cobra.Command, args []string) error {
		return runImagePorcelain(c, args, original)
	}
	return nil
}

func runImagePorcelain(c *cobra.Command, args []string, original func(*cobra.Command, []string) error) error {
	if usageRequested(c) {
		return original(c, args)
	}
	if schema, _ := c.Flags().GetBool("schema"); schema {
		return original(c, args)
	}
	if flagutil.FlagChanged(c, "raw-response") && flagutil.FlagChanged(c, "out") {
		return original(c, args)
	}
	if err := normalizeModelFlag(c); err != nil {
		return err
	}
	customPixelSize, err := normalizeAndValidateImageFlags(c)
	if err != nil {
		return err
	}

	inputs, err := c.Flags().GetStringArray("input")
	if err != nil {
		return output.CLIError(c, err)
	}
	mimeOverride, _ := flagutil.GetStringFlag(c, "mime-type")
	if len(inputs) == 0 && strings.TrimSpace(mimeOverride) != "" {
		return usageError("--mime-type requires --input")
	}
	if len(inputs) > 1 && strings.TrimSpace(mimeOverride) != "" {
		return usageError("--mime-type can only be used with exactly one --input")
	}
	inputResolution := ""
	if flagutil.FlagChanged(c, "input-resolution") {
		inputResolution, _ = flagutil.GetStringFlag(c, "input-resolution")
		if len(inputs) == 0 {
			return usageError("--input-resolution requires --input")
		}
	}

	maskPath := ""
	if flagutil.FlagChanged(c, "mask") {
		rawMask, _ := flagutil.GetStringFlag(c, "mask")
		maskPath = strings.TrimSpace(rawMask)
		if maskPath == "" {
			return usageError("--mask cannot be empty")
		}
	}

	stdinClaimed, _ := flagutil.GetBoolFlag(c, "stdin")
	if stdinClaimed && flagutil.FlagChanged(c, "body") {
		if v, _ := c.Flags().GetString("body"); strings.TrimSpace(v) == "@-" {
			return usageError("--stdin and --body @- both read stdin; pass the body from a file (@path) or inline instead")
		}
	}
	stdinText, err := flagTextInput(c, "", "stdin")
	if err != nil {
		return err
	}

	if flagutil.FlagChanged(c, "body") {
		if err := flagutil.ResolveBodyFlag(c, "body"); err != nil {
			return output.CLIError(c, err)
		}
	}
	stdinAttached := false
	if !stdinClaimed && !flagutil.FlagChanged(c, "body") {
		attached, attachErr := flagutil.AttachStdinBody(c, "body")
		if attachErr != nil {
			return output.CLIError(c, attachErr)
		}
		stdinAttached = attached
	}

	bodySupplied := flagutil.FlagChanged(c, "body") || stdinAttached
	bodySource := "--body"
	var bodyMap map[string]any
	if bodySupplied {
		var rawBody []byte
		if flagutil.FlagChanged(c, "body") {
			s, _ := c.Flags().GetString("body")
			rawBody = []byte(s)
		} else {
			rawBody, _ = io.ReadAll(c.InOrStdin())
			c.SetIn(bytes.NewReader(rawBody))
			bodySource = "stdin"
		}
		if len(bytes.TrimSpace(rawBody)) == 0 {
			return usageError(fmt.Sprintf("request body from %s cannot be empty; pass a JSON object or omit %s", bodySource, bodySource))
		}
		if err := decodeBodyJSON(rawBody, &bodyMap); err != nil {
			if stdinAttached {
				return usageError(fmt.Sprintf("failed to parse stdin as JSON: %v", err),
					"Piped stdin is read as the JSON request body; add --stdin to send it as prompt text instead")
			}
			return usageError(fmt.Sprintf("failed to parse %s as a JSON object: %v", bodySource, err))
		}
		if bodyMap == nil {
			return usageError(fmt.Sprintf("request body from %s must be a JSON object, not null", bodySource))
		}
		if _, hasAgent := bodyMap["agent"]; hasAgent {
			return original(c, args)
		}
		if _, hasInput := bodyMap["input"]; hasInput && len(args) > 0 {
			return usageError(fmt.Sprintf("cannot combine positional <prompt> with \"input\" in %s", bodySource))
		}
	}

	// Fold standalone --stdin text into the positional prompt when no media,
	// mask, or JSON body was provided so `echo prompt | gemini-api image --stdin`
	// sends a flat string "input" just like a positional prompt.
	if stdinText != "" && len(args) == 0 && len(inputs) == 0 && maskPath == "" && !bodySupplied {
		args = []string{stdinText}
		stdinText = ""
	}

	if err := validateCustomImageBodyCollisions(c, bodyMap, bodySource, maskPath, customPixelSize); err != nil {
		return err
	}

	params := effectiveImageParams(c, bodyMap, customPixelSize)
	if err := validateImageLocalInputs(c, args, inputs, stdinText, maskPath, bodyMap, bodySupplied, bodySource, params); err != nil {
		return err
	}

	isUpscale := params.task == string(interactions.ImageConfigTaskUpscale)
	if err := prevalidateImageLocalFiles(c, inputs, mimeOverride, isUpscale, maskPath); err != nil {
		return err
	}

	var (
		s           *sdk.GeminiAPI
		mediaBlocks []any
		maskBlock   map[string]any
	)
	ensureClient := func() (*sdk.GeminiAPI, error) {
		if s == nil {
			var clientErr error
			s, clientErr = client.NewClient(c)
			if clientErr != nil {
				return nil, clientErr
			}
		}
		return s, nil
	}

	if len(inputs) > 0 {
		if _, err := ensureClient(); err != nil {
			return err
		}
		appliedResolution := false
		mediaBlocks = make([]any, 0, len(inputs)+2)
		for i, input := range inputs {
			policy := analyzePolicy
			if isUpscale || (maskPath != "" && i == 0) {
				policy = imageOnlyPolicy
			}
			src, srcErr := resolveMediaSource(c, s, input, mimeOverride, i+1, policy)
			if srcErr != nil {
				return srcErr
			}
			blk, blkErr := src.block(c)
			if blkErr != nil {
				return blkErr
			}
			bMap, mapErr := contentToMap(blk)
			if mapErr != nil {
				return mapErr
			}
			if isDryRun(c) && src.path == "" && src.mimeType == "" && objectType(bMap) == string(interactions.ContentTypeDocument) && (policy.classes != nil || inputResolution != "") {
				bMap["type"] = string(interactions.ContentTypeImage)
				bMap["mime_type"] = string(interactions.ImageContentMimeTypeImagePng)
				progress(c, "[DRY-RUN] %s: previewing as image/png placeholder; the live run uses the file's stored MIME type.", inputRef(i+1, strings.TrimSpace(input)))
			}
			if inputResolution != "" {
				switch objectType(bMap) {
				case string(interactions.ContentTypeImage), string(interactions.ContentTypeVideo):
					bMap["resolution"] = inputResolution
					appliedResolution = true
				}
			}
			mediaBlocks = append(mediaBlocks, bMap)
		}
		if inputResolution != "" && !appliedResolution {
			return usageError("--input-resolution applies to image or video inputs; none of the provided --input sources is an image or video")
		}
	}

	if maskPath != "" {
		if _, err := ensureClient(); err != nil {
			return err
		}
		maskBlock, err = resolveMaskBlock(c, s, maskPath)
		if err != nil {
			return err
		}
	}

	if bodyMap != nil {
		if err := normalizeBodyFileURIs(c, &s, bodyMap); err != nil {
			return err
		}
	}

	if maskBlock != nil {
		if len(mediaBlocks) > 0 {
			first, _ := mediaBlocks[0].(map[string]any)
			if objectType(first) != string(interactions.ContentTypeImage) {
				return usageError(fmt.Sprintf("--mask requires --input[1] to be the base image; got %q content", objectType(first)),
					"Pass the image to edit as the first --input and the lossless PNG mask via --mask")
			}
			if !bodyInputHasImageRef(bodyMap["input"], string(interactions.ImageReferenceTypeBaseImage)) &&
				!contentHasImageRef(first, string(interactions.ImageReferenceTypeBaseImage)) {
				annotateImageRef(first, interactions.ImageReferenceTypeBaseImage)
			}
			mediaBlocks = append(mediaBlocks, maskBlock)
		} else if bodyMap != nil && bodyInputHasImage(bodyMap["input"]) {
			updated, mergeErr := insertMaskIntoBodyInput(bodyMap["input"], maskBlock)
			if mergeErr != nil {
				return mergeErr
			}
			bodyMap["input"] = updated
		} else {
			// Multi-turn mask edit against --previous-interaction-id or a prior model_output step.
			mediaBlocks = append(mediaBlocks, maskBlock)
		}
	}

	if stdinText != "" {
		mediaBlocks = append(mediaBlocks, map[string]any{"type": "text", "text": stdinText})
	}

	// Custom WxH pixel sizes travel in generation_config.image_config.image_size,
	// so clear the response_format.image_size flag before merging.
	if customPixelSize != "" {
		if f := c.Flags().Lookup("image-size"); f != nil {
			_ = f.Value.Set("")
			f.Changed = false
		}
	}

	needCustomBody := len(mediaBlocks) > 0 ||
		customPixelSize != "" ||
		flagutil.FlagChanged(c, "task") ||
		flagutil.FlagChanged(c, "thinking-level") ||
		params.webSearch ||
		params.imageSearch

	if needCustomBody && bodyMap == nil {
		bodyMap = make(map[string]any)
	}

	if len(mediaBlocks) > 0 {
		if len(args) > 0 {
			mediaBlocks = append(mediaBlocks, map[string]any{
				"type": "text",
				"text": strings.Join(args, " "),
			})
			args = nil
		}
		mergedInput, mergeErr := mergeImageBlocksIntoInput(mediaBlocks, bodyMap["input"])
		if mergeErr != nil {
			return mergeErr
		}
		bodyMap["input"] = mergedInput
	}

	if isUpscale && bodyMap != nil && bodyMap["input"] != nil {
		imgCount, nonImageType := inspectUpscaleBodyInput(bodyMap["input"], isDryRun(c))
		if nonImageType != "" {
			return usageError(fmt.Sprintf("--task upscale accepts only image inputs; got %q content", nonImageType))
		}
		if imgCount == 0 && params.prevID == "" && !bodyHasPriorModelImage(bodyMap["input"]) {
			return usageError("--task upscale requires --input image(s) or --previous-interaction-id")
		}
	}

	if bodyMap != nil {
		applyCustomImageFlagsToBody(c, bodyMap, params, customPixelSize)
		encoded, marshalErr := json.Marshal(bodyMap)
		if marshalErr != nil {
			return output.CLIError(c, marshalErr)
		}
		if flagutil.FlagChanged(c, "body") || !stdinAttached {
			if err := c.Flags().Set("body", string(encoded)); err != nil {
				return output.CLIError(c, err)
			}
		} else {
			c.SetIn(bytes.NewReader(encoded))
		}
	}

	// Delegate dry-run, --raw-response, explicit streaming requests, and bare
	// unit-test commands without an artifact annotation to the wrapped RunE.
	if c.Annotations["speakeasy_artifact"] == "" || isDryRun(c) || output.WantsRawResponse(c) || params.streamTrue {
		return original(c, args)
	}

	return executeImageWithArtifacts(c, args, stdinAttached, s, params)
}

type resolvedImageParams struct {
	task           string
	background     string
	mimeType       string
	imageSize      string
	aspectRatio    string
	prevID         string
	contToken      string
	webSearch      bool
	imageSearch    bool
	backgroundTrue bool
	streamTrue     bool
	storeFalse     bool
}

// normalizeAndValidateImageFlags normalizes flag casing/format and validates
// local flag syntax. When --image-size is an exact "<width>x<height>" value, it
// returns the canonical "WxH" string to place in generation_config.image_config.image_size.
func normalizeAndValidateImageFlags(c *cobra.Command) (customPixelSize string, err error) {
	if flagutil.FlagChanged(c, "out") {
		out, _ := flagutil.GetStringFlag(c, "out")
		if strings.ContainsRune(out, 0) {
			return "", usageError("invalid --out path: contains NUL byte")
		}
	}
	if flagutil.FlagChanged(c, "background") {
		raw, _ := flagutil.GetStringFlag(c, "background")
		norm := strings.ToLower(strings.TrimSpace(raw))
		bg := interactions.ImageBackground(norm)
		if !bg.IsExact() {
			return "", usageError(fmt.Sprintf("invalid --background %q; expected auto, transparent, or opaque", raw))
		}
		if norm != raw {
			if err := c.Flags().Set("background", norm); err != nil {
				return "", err
			}
		}
	}
	if flagutil.FlagChanged(c, "task") {
		raw, _ := flagutil.GetStringFlag(c, "task")
		norm := strings.ToLower(strings.TrimSpace(raw))
		task := interactions.ImageConfigTask(norm)
		if !task.IsExact() {
			if norm == "svg-layering" {
				return "", usageError(fmt.Sprintf("invalid --task %q; expected upscale or svg_layering", raw),
					"Use an underscore: --task svg_layering")
			}
			return "", usageError(fmt.Sprintf("invalid --task %q; expected upscale or svg_layering", raw))
		}
		if norm != raw {
			if err := c.Flags().Set("task", norm); err != nil {
				return "", err
			}
		}
	}
	if flagutil.FlagChanged(c, "thinking-level") {
		raw, _ := flagutil.GetStringFlag(c, "thinking-level")
		norm := strings.ToLower(strings.TrimSpace(raw))
		if norm == "" {
			return "", usageError("--thinking-level cannot be empty")
		}
		lvl := interactions.ThinkingLevel(norm)
		if !lvl.IsExact() {
			return "", usageError(fmt.Sprintf("invalid --thinking-level %q; expected minimal, low, medium, high, or xhigh", raw))
		}
		if norm != raw {
			if err := c.Flags().Set("thinking-level", norm); err != nil {
				return "", err
			}
		}
	}
	if flagutil.FlagChanged(c, "input-resolution") {
		raw, _ := flagutil.GetStringFlag(c, "input-resolution")
		norm := strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "-", "_")
		res := interactions.MediaResolution(norm)
		if !res.IsExact() {
			return "", usageError(fmt.Sprintf("invalid --input-resolution %q; expected low, medium, high, or ultra_high", raw))
		}
		if norm != raw {
			if err := c.Flags().Set("input-resolution", norm); err != nil {
				return "", err
			}
		}
	}
	if flagutil.FlagChanged(c, "image-size") {
		raw, _ := flagutil.GetStringFlag(c, "image-size")
		trimmed := strings.TrimSpace(raw)
		if strings.EqualFold(trimmed, "auto") {
			return "", usageError(fmt.Sprintf("invalid --image-size %q: \"auto\" is not a valid image_size value", raw),
				"Omit --image-size to let the model choose the output size automatically")
		}
		if m := customPixelSizePattern.FindStringSubmatch(trimmed); len(m) == 3 {
			w, wErr := strconv.ParseInt(m[1], 10, 32)
			h, hErr := strconv.ParseInt(m[2], 10, 32)
			if wErr != nil || hErr != nil || w <= 0 || h <= 0 {
				return "", usageError(fmt.Sprintf("invalid --image-size %q; width and height must be positive integers (e.g. 1800x1350)", raw))
			}
			customPixelSize = fmt.Sprintf("%dx%d", w, h)
		} else {
			norm := trimmed
			switch strings.ToUpper(trimmed) {
			case "1K", "2K", "4K", "8K":
				norm = strings.ToUpper(trimmed)
			}
			if norm == "" {
				return "", usageError("--image-size cannot be empty")
			}
			if norm != raw {
				if err := c.Flags().Set("image-size", norm); err != nil {
					return "", err
				}
			}
		}
	}
	if flagutil.FlagChanged(c, "output-mime-type") {
		raw, _ := flagutil.GetStringFlag(c, "output-mime-type")
		norm := strings.ToLower(strings.TrimSpace(raw))
		if norm == "" {
			return "", usageError("--output-mime-type cannot be empty")
		}
		if norm != raw {
			if err := c.Flags().Set("output-mime-type", norm); err != nil {
				return "", err
			}
		}
	}
	if flagutil.FlagChanged(c, "search") {
		raw, _ := flagutil.GetStringFlag(c, "search")
		if _, _, err := parseImageSearchFlag(raw); err != nil {
			return "", err
		}
	}
	return customPixelSize, nil
}

func parseImageSearchFlag(raw string) (web, image bool, err error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return false, false, usageError("invalid --search \"\"; expected web, image, or web,image")
	}
	for _, part := range strings.Split(trimmed, ",") {
		switch strings.TrimSpace(part) {
		case "web", "web_search":
			web = true
		case "image", "image_search":
			image = true
		default:
			return false, false, usageError(fmt.Sprintf("invalid --search %q; expected web, image, or web,image", raw))
		}
	}
	return web, image, nil
}

func validateCustomImageBodyCollisions(c *cobra.Command, bodyMap map[string]any, bodySource, maskPath, customPixelSize string) error {
	if bodyMap == nil {
		return nil
	}
	taskChanged := flagutil.FlagChanged(c, "task")
	thinkingChanged := flagutil.FlagChanged(c, "thinking-level")
	imageSizeChanged := flagutil.FlagChanged(c, "image-size") || customPixelSize != ""
	if taskChanged || thinkingChanged || imageSizeChanged {
		if rawGC, exists := bodyMap["generation_config"]; exists {
			gc, ok := rawGC.(map[string]any)
			if !ok || gc == nil {
				if taskChanged || thinkingChanged || customPixelSize != "" {
					flagName := "--image-size"
					if taskChanged {
						flagName = "--task"
					} else if thinkingChanged {
						flagName = "--thinking-level"
					}
					return usageError(fmt.Sprintf("cannot combine %s with non-object \"generation_config\" in %s", flagName, bodySource))
				}
			} else {
				if thinkingChanged {
					if _, dup := gc["thinking_level"]; dup {
						return usageError(fmt.Sprintf("cannot specify both --thinking-level and \"generation_config.thinking_level\" in %s", bodySource))
					}
				}
				if rawIC, icExists := gc["image_config"]; icExists {
					ic, icOK := rawIC.(map[string]any)
					if !icOK || ic == nil {
						if taskChanged || customPixelSize != "" {
							flagName := "--task"
							if !taskChanged {
								flagName = "--image-size"
							}
							return usageError(fmt.Sprintf("cannot combine %s with non-object \"generation_config.image_config\" in %s", flagName, bodySource))
						}
					} else {
						if taskChanged {
							if _, dup := ic["task"]; dup {
								return usageError(fmt.Sprintf("cannot specify both --task and \"generation_config.image_config.task\" in %s", bodySource))
							}
						}
						if imageSizeChanged {
							if _, dup := ic["image_size"]; dup {
								return usageError(fmt.Sprintf("cannot specify both --image-size and \"generation_config.image_config.image_size\" in %s", bodySource))
							}
						}
					}
				}
			}
		}
	}
	if customPixelSize != "" {
		if rf := imageResponseFormatMap(bodyMap); rf != nil {
			if _, dup := rf["image_size"]; dup {
				return usageError(fmt.Sprintf("cannot specify both --image-size and \"response_format.image_size\" in %s", bodySource))
			}
		}
	}
	if flagutil.FlagChanged(c, "search") {
		if rawTools, exists := bodyMap["tools"]; exists {
			tools, ok := rawTools.([]any)
			if !ok {
				return usageError(fmt.Sprintf("cannot combine --search with non-array \"tools\" in %s", bodySource))
			}
			for _, item := range tools {
				if m, isMap := item.(map[string]any); isMap && objectType(m) == "google_search" {
					return usageError(fmt.Sprintf("cannot combine --search with an existing \"google_search\" tool in %s", bodySource))
				}
			}
		}
	}
	if maskPath != "" && bodyInputHasImageRef(bodyMap["input"], string(interactions.ImageReferenceTypeMask)) {
		return usageError(fmt.Sprintf("cannot specify both --mask and a \"mask\" image_metadata annotation in %s", bodySource))
	}
	return nil
}

// imageResponseFormatMap extracts the image ResponseFormat object from bodyMap,
// whether response_format is a singleton object or a multi-modality array.
func imageResponseFormatMap(bodyMap map[string]any) map[string]any {
	if bodyMap == nil {
		return nil
	}
	switch rf := bodyMap["response_format"].(type) {
	case map[string]any:
		if t := objectType(rf); t == "" || t == "image" {
			return rf
		}
	case []any:
		for _, entry := range rf {
			if m, ok := entry.(map[string]any); ok && objectType(m) == "image" {
				return m
			}
		}
	}
	return nil
}

func effectiveImageParams(c *cobra.Command, bodyMap map[string]any, customPixelSize string) resolvedImageParams {
	var p resolvedImageParams
	if flagutil.FlagChanged(c, "task") {
		p.task, _ = flagutil.GetStringFlag(c, "task")
	} else if s := nestedString(bodyMap, "generation_config", "image_config", "task"); s != "" {
		p.task = strings.ToLower(strings.TrimSpace(s))
	}

	imgRF := imageResponseFormatMap(bodyMap)
	if flagutil.FlagChanged(c, "background") {
		p.background, _ = flagutil.GetStringFlag(c, "background")
	} else if s := nestedString(imgRF, "background"); s != "" {
		p.background = strings.ToLower(strings.TrimSpace(s))
	}
	if flagutil.FlagChanged(c, "output-mime-type") {
		p.mimeType, _ = flagutil.GetStringFlag(c, "output-mime-type")
	} else if s := nestedString(imgRF, "mime_type"); s != "" {
		p.mimeType = strings.ToLower(strings.TrimSpace(s))
	}
	switch {
	case customPixelSize != "":
		p.imageSize = customPixelSize
	case nestedString(bodyMap, "generation_config", "image_config", "image_size") != "":
		p.imageSize = strings.TrimSpace(nestedString(bodyMap, "generation_config", "image_config", "image_size"))
	case flagutil.FlagChanged(c, "image-size"):
		p.imageSize, _ = flagutil.GetStringFlag(c, "image-size")
	case nestedString(imgRF, "image_size") != "":
		p.imageSize = strings.TrimSpace(nestedString(imgRF, "image_size"))
	}
	if flagutil.FlagChanged(c, "aspect-ratio") {
		p.aspectRatio, _ = flagutil.GetStringFlag(c, "aspect-ratio")
	} else if s := nestedString(imgRF, "aspect_ratio"); s != "" {
		p.aspectRatio = strings.TrimSpace(s)
	} else if s := nestedString(bodyMap, "generation_config", "image_config", "aspect_ratio"); s != "" {
		p.aspectRatio = strings.TrimSpace(s)
	}
	if flagutil.FlagChanged(c, "previous-interaction-id") {
		v, _ := flagutil.GetStringFlag(c, "previous-interaction-id")
		p.prevID = strings.TrimSpace(v)
	} else if s := nestedString(bodyMap, "previous_interaction_id"); s != "" {
		p.prevID = strings.TrimSpace(s)
	}
	p.contToken = strings.TrimSpace(nestedString(bodyMap, "continuation_token"))
	if flagutil.FlagChanged(c, "search") {
		rawSearch, _ := flagutil.GetStringFlag(c, "search")
		p.webSearch, p.imageSearch, _ = parseImageSearchFlag(rawSearch)
	}
	if bodyMap != nil {
		if b, ok := bodyMap["background"].(bool); ok && b {
			p.backgroundTrue = true
		}
		if b, ok := bodyMap["stream"].(bool); ok && b {
			p.streamTrue = true
		}
		if b, ok := bodyMap["store"].(bool); ok && !b {
			p.storeFalse = true
		}
	}
	return p
}

// validateImageLocalInputs checks client-side input shape invariants while
// leaving API-version and per-model/task capability policy to the server so
// older CLI binaries automatically work as server capabilities expand.
func validateImageLocalInputs(
	c *cobra.Command,
	args, inputs []string,
	stdinText, maskPath string,
	bodyMap map[string]any,
	bodySupplied bool,
	bodySource string,
	p resolvedImageParams,
) error {
	if p.background == string(interactions.ImageBackgroundTransparent) &&
		p.mimeType == string(interactions.ImageResponseFormatMimeTypeImageJpeg) {
		return usageError(
			"transparent background requires PNG output and cannot be combined with image/jpeg",
			"Omit --output-mime-type or pass --output-mime-type image/png")
	}
	if customPixelSizePattern.MatchString(p.imageSize) && p.aspectRatio != "" {
		return usageError("aspect_ratio cannot be combined with exact \"<width>x<height>\" image_size dimensions",
			"Omit --aspect-ratio; the width and height already set the aspect ratio")
	}

	var bodyInput any
	if bodyMap != nil {
		bodyInput = bodyMap["input"]
	}

	if p.task == string(interactions.ImageConfigTaskUpscale) {
		if len(args) > 0 || stdinText != "" || bodyInputHasNonBlankText(bodyInput) {
			return usageError(
				"--task upscale does not accept a text prompt; pass only image input(s) via --input or --previous-interaction-id",
				"Example: gemini-api image --task upscale -i photo.jpg --image-size 4K")
		}
		if maskPath != "" {
			return usageError("--mask cannot be combined with --task upscale")
		}
		if len(inputs) == 0 && p.prevID == "" && !bodyInputPresent(bodyInput) {
			return usageError(
				"--task upscale requires --input image(s) or --previous-interaction-id",
				"Example: gemini-api image --task upscale -i photo.jpg --image-size 4K")
		}
		return nil
	}

	if maskPath != "" {
		if len(inputs) == 0 && p.prevID == "" && !bodyInputHasImage(bodyInput) && !bodyHasPriorModelImage(bodyInput) {
			return usageError(
				"--mask requires a base image via --input (or --previous-interaction-id to mask the previous turn's image)",
				"Example: gemini-api image \"replace the sofa with a bookcase\" -i room.jpg --mask mask.png")
		}
		if !hasNonBlankArgs(args) && stdinText == "" && !bodyInputHasNonBlankText(bodyInput) {
			return usageError(
				"--mask requires a prompt describing the edit to apply to the masked region",
				"Example: gemini-api image \"replace the sofa with a bookcase\" -i room.jpg --mask mask.png")
		}
	}

	// Stored-mode manual continuation resumes (continuation_token in --body) may
	// omit "input" per the continuation contract.
	if p.contToken != "" && !p.storeFalse && !p.backgroundTrue {
		return nil
	}

	if len(args) == 0 && len(inputs) == 0 && stdinText == "" && maskPath == "" && (bodyMap == nil || bodyMap["input"] == nil) {
		if !bodySupplied && !hasRequestInputFlagChanged(c) {
			return output.UsageHelpError(c, errors.New("missing required argument <prompt> (or pass a full request with --body)"))
		}
		if p.contToken != "" && p.storeFalse {
			return flagutil.WithCLIValidation(errors.New("stateless continuation (store=false) requires <prompt> (or \"input\" in --body)"))
		}
		if bodySupplied {
			return flagutil.WithCLIValidation(fmt.Errorf("the request body from %s has no \"input\": pass the <prompt> argument or set \"input\" in the body", bodySource))
		}
		return flagutil.WithCLIValidation(errors.New("missing required argument <prompt> (or pass a full request with --body)"))
	}
	return nil
}

func hasNonBlankArgs(args []string) bool {
	for _, a := range args {
		if strings.TrimSpace(a) != "" {
			return true
		}
	}
	return false
}

// mergeImageBlocksIntoInput extends mergeMediaBlocksIntoInput to support
// stateless multi-turn step arrays whose final step is model_output (such as
// `[user_input, model_output(image)]` paired with `--mask` and `--stdin`) by
// appending a new trailing user_input step.
func mergeImageBlocksIntoInput(mediaBlocks []any, existing any) (any, error) {
	if steps, ok := existing.([]any); ok && len(steps) > 0 {
		if last, isMap := steps[len(steps)-1].(map[string]any); isMap && objectType(last) == string(interactions.StepTypeModelOutput) {
			for _, item := range steps {
				m, itemMap := item.(map[string]any)
				if !itemMap || !isStepType(objectType(m)) {
					return mergeMediaBlocksIntoInput(mediaBlocks, existing)
				}
			}
			outSteps := make([]any, 0, len(steps)+1)
			outSteps = append(outSteps, steps...)
			outSteps = append(outSteps, map[string]any{
				"type":    string(interactions.StepTypeUserInput),
				"content": append([]any(nil), mediaBlocks...),
			})
			return outSteps, nil
		}
	}
	return mergeMediaBlocksIntoInput(mediaBlocks, existing)
}

func prevalidateImageLocalFiles(cmd *cobra.Command, inputs []string, mimeOverride string, upscaleOnly bool, maskPath string) error {
	var inlineBytes int64
	for i, raw := range inputs {
		arg := strings.TrimSpace(raw)
		ref := inputRef(i+1, arg)
		mustBeImage := upscaleOnly || (maskPath != "" && i == 0)
		policy := analyzePolicy
		if mustBeImage {
			policy = imageOnlyPolicy
		}
		kind, err := classifyMediaInput(cmd, arg, ref, policy.allowYouTube)
		if err != nil {
			if isYouTubeURL(arg) {
				if upscaleOnly {
					return usageError(ref + ": YouTube URLs are not supported with --task upscale; pass local image files or files/<id>")
				}
				return usageError(ref + ": YouTube URLs cannot be used as the base image for --mask; pass a local image file or files/<id>")
			}
			return err
		}
		if kind != mediaInputLocal {
			continue
		}
		cost, mimeType, err := checkLocalFile(arg, mimeOverride, ref, policy)
		if err != nil {
			return err
		}
		if err := probeLocalFile(arg, mimeType, ref); err != nil {
			return err
		}
		inlineBytes += cost
		if policy.enforceCumulative && inlineBytes > maxInlineBytes {
			return usageError(
				fmt.Sprintf("%s: cumulative inline inputs (base64 included) exceed this CLI's %d MB request budget", ref, maxInlineRequestBytes>>20),
				fmt.Sprintf("Run \"gemini-api files upload %s\" and pass the returned files/<id> instead", arg))
		}
	}
	if maskPath == "" {
		return nil
	}
	maskRef := fmt.Sprintf("--mask %q", maskPath)
	kind, err := classifyMaskInput(cmd, maskPath, maskRef)
	if err != nil {
		return err
	}
	if kind != mediaInputLocal {
		return nil
	}
	cost, err := checkLocalPNGMask(maskPath, maskRef)
	if err != nil {
		return err
	}
	if inlineBytes+cost > maxInlineBytes {
		return usageError(
			fmt.Sprintf("%s: cumulative inline inputs (base64 included) exceed this CLI's %d MB request budget", maskRef, maxInlineRequestBytes>>20),
			fmt.Sprintf("Run \"gemini-api files upload %s\" and pass the returned files/<id> instead", maskPath))
	}
	return nil
}

func classifyMaskInput(cmd *cobra.Command, arg, ref string) (mediaInputKind, error) {
	if isYouTubeURL(arg) {
		return 0, usageError(ref+": YouTube URLs are not supported for --mask",
			"Pass a local lossless PNG file or upload one with \"gemini-api files upload <mask.png>\"")
	}
	return classifyMediaInput(cmd, arg, ref, false)
}

// checkLocalPNGMask validates a local --mask path by file state, inline byte
// cap, optional extension, and the 8-byte PNG signature so both .png files and
// extensionless temp files (e.g. mktemp) work cleanly.
func checkLocalPNGMask(path, ref string) (int64, error) {
	info, err := os.Stat(path)
	if err != nil {
		if os.IsNotExist(err) {
			return 0, usageError(ref + ": file not found")
		}
		return 0, usageError(fmt.Sprintf("%s: cannot access file: %v", ref, err))
	}
	if !info.Mode().IsRegular() {
		return 0, usageError(ref + ": not a regular file")
	}
	if info.Size() == 0 {
		return 0, usageError(ref + ": file is empty")
	}
	if detected := detectMIME(path, ""); detected != "" && detected != "image/png" {
		return 0, usageError(
			fmt.Sprintf("%s: mask image must be encoded as lossless PNG (image/png); got %s", ref, detected),
			"Convert the mask to an RGB PNG where white pixels mark the area to edit and black pixels are preserved")
	}
	f, err := os.Open(path)
	if err != nil {
		return 0, usageError(fmt.Sprintf("%s: cannot read file: %v", ref, err))
	}
	defer f.Close()
	var header [8]byte
	n, readErr := io.ReadFull(f, header[:])
	if readErr != nil || n < len(pngMagic) || !bytes.Equal(header[:], pngMagic) {
		return 0, usageError(
			fmt.Sprintf("%s: mask image must be encoded as lossless PNG (file does not have a valid PNG header)", ref),
			"Export a lossless PNG mask where white pixels mark the area to edit and black pixels are preserved")
	}
	cost := inlineCost(info.Size(), contentImage)
	if cost > maxInlineBytes {
		return 0, usageError(
			fmt.Sprintf("%s: file is %d bytes (%d as base64); this CLI keeps inline requests under %d MB", ref, info.Size(), cost, maxInlineRequestBytes>>20),
			fmt.Sprintf("Run \"gemini-api files upload %s\" and pass the returned files/<id> instead", path))
	}
	return cost, nil
}

func resolveMaskBlock(cmd *cobra.Command, s *sdk.GeminiAPI, maskPath string) (map[string]any, error) {
	ref := fmt.Sprintf("--mask %q", maskPath)
	kind, err := classifyMaskInput(cmd, maskPath, ref)
	if err != nil {
		return nil, err
	}
	var src *mediaSource
	switch kind {
	case mediaInputRemoteFile:
		fileArg := maskPath
		if fileRef, ok := extractFullFilesURI(cmd, maskPath); ok {
			fileArg = fileRef
		}
		name, id, _ := normalizeFileID(fileArg)
		src, err = resolveRemoteFile(cmd, s, name, id, "", ref, imageOnlyPolicy)
		if err != nil {
			return nil, err
		}
		if !isDryRun(cmd) && src.mimeType != "image/png" {
			return nil, usageError(
				fmt.Sprintf("%s: mask image must be encoded as lossless PNG (image/png); got %s", ref, src.mimeType),
				"Upload a lossless PNG mask with \"gemini-api files upload <mask.png>\"")
		}
	default:
		if _, err := checkLocalPNGMask(maskPath, ref); err != nil {
			return nil, err
		}
		abs, _ := filepath.Abs(maskPath)
		src = &mediaSource{path: maskPath, ref: ref, label: abs, mimeType: "image/png"}
	}
	blk, err := src.block(cmd)
	if err != nil {
		return nil, err
	}
	bMap, err := contentToMap(blk)
	if err != nil {
		return nil, err
	}
	if isDryRun(cmd) && kind == mediaInputRemoteFile {
		bMap["type"] = string(interactions.ContentTypeImage)
		bMap["mime_type"] = string(interactions.ImageContentMimeTypeImagePng)
		progress(cmd, "[DRY-RUN] %s: previewing as image/png mask; the live run verifies the uploaded file is lossless image/png.", ref)
	}
	annotateImageRef(bMap, interactions.ImageReferenceTypeMask)
	return bMap, nil
}

func annotateImageRef(block map[string]any, refType interactions.ImageReferenceType) {
	entry := map[string]any{
		"type":           "image_metadata",
		"reference_type": string(refType),
	}
	if existing, ok := block["annotations"].([]any); ok && len(existing) > 0 {
		out := make([]any, 0, len(existing)+1)
		replaced := false
		for _, a := range existing {
			if m, isMap := a.(map[string]any); isMap && objectType(m) == "image_metadata" {
				if !replaced {
					updated := maps.Clone(m)
					updated["type"] = "image_metadata"
					updated["reference_type"] = string(refType)
					out = append(out, updated)
					replaced = true
				}
				continue
			}
			out = append(out, a)
		}
		if !replaced {
			out = append(out, entry)
		}
		block["annotations"] = out
		return
	}
	block["annotations"] = []any{entry}
}

func contentHasImageRef(block map[string]any, refType string) bool {
	if objectType(block) != string(interactions.ContentTypeImage) {
		return false
	}
	anns, ok := block["annotations"].([]any)
	if !ok {
		return false
	}
	for _, a := range anns {
		m, isMap := a.(map[string]any)
		if !isMap || objectType(m) != "image_metadata" {
			continue
		}
		if rt, _ := m["reference_type"].(string); strings.EqualFold(strings.TrimSpace(rt), refType) {
			return true
		}
	}
	return false
}

// insertMaskIntoBodyInput attaches maskBlock to the final user_input content in
// an existing --body "input", marking the first image in that turn as
// base_image when no base_image annotation is present yet.
func insertMaskIntoBodyInput(existing any, maskBlock map[string]any) (any, error) {
	injectIntoSlice := func(items []any) []any {
		hasBase := false
		for _, item := range items {
			if m, ok := item.(map[string]any); ok && contentHasImageRef(m, string(interactions.ImageReferenceTypeBaseImage)) {
				hasBase = true
				break
			}
		}
		out := make([]any, 0, len(items)+1)
		annotatedBase := hasBase
		insertAt := len(items)
		lastImageIdx := -1
		for i, item := range items {
			m, ok := item.(map[string]any)
			if ok && objectType(m) == string(interactions.ContentTypeImage) {
				cloned := maps.Clone(m)
				if !annotatedBase {
					annotateImageRef(cloned, interactions.ImageReferenceTypeBaseImage)
					annotatedBase = true
				}
				out = append(out, cloned)
				lastImageIdx = i
				continue
			}
			out = append(out, item)
		}
		if lastImageIdx >= 0 {
			insertAt = lastImageIdx + 1
		}
		out = append(out, nil)
		copy(out[insertAt+1:], out[insertAt:])
		out[insertAt] = maskBlock
		return out
	}

	switch v := existing.(type) {
	case map[string]any:
		typ := objectType(v)
		switch {
		case typ == string(interactions.ContentTypeImage):
			return wrapUserInputStep(injectIntoSlice([]any{v})), nil
		case typ == string(interactions.StepTypeUserInput):
			cloned := maps.Clone(v)
			switch c := v["content"].(type) {
			case map[string]any:
				cloned["content"] = injectIntoSlice([]any{c})
			case []any:
				cloned["content"] = injectIntoSlice(c)
			default:
				return nil, usageError("cannot combine --mask with non-image \"user_input\" step content in request body")
			}
			return []any{cloned}, nil
		}
	case []any:
		if len(v) == 0 {
			break
		}
		first, ok := v[0].(map[string]any)
		if !ok {
			break
		}
		if isContentBlockType(objectType(first)) {
			return wrapUserInputStep(injectIntoSlice(v)), nil
		}
		last, ok := v[len(v)-1].(map[string]any)
		if !ok || objectType(last) != string(interactions.StepTypeUserInput) {
			return nil, usageError("cannot combine --mask with a request body where \"user_input\" is not the final step")
		}
		clonedStep := maps.Clone(last)
		switch c := last["content"].(type) {
		case map[string]any:
			clonedStep["content"] = injectIntoSlice([]any{c})
		case []any:
			clonedStep["content"] = injectIntoSlice(c)
		default:
			return nil, usageError("cannot combine --mask with non-image \"user_input\" step content in request body")
		}
		outSteps := make([]any, len(v))
		copy(outSteps, v)
		outSteps[len(v)-1] = clonedStep
		return outSteps, nil
	}
	return nil, usageError("cannot combine --mask with the \"input\" shape in request body")
}

func applyCustomImageFlagsToBody(c *cobra.Command, bodyMap map[string]any, p resolvedImageParams, customPixelSize string) {
	if customPixelSize != "" {
		flagutil.SetBodyPath(bodyMap, []string{"generation_config", "image_config", "image_size"}, customPixelSize)
	}
	if flagutil.FlagChanged(c, "task") {
		flagutil.SetBodyPath(bodyMap, []string{"generation_config", "image_config", "task"}, p.task)
	}
	if flagutil.FlagChanged(c, "thinking-level") {
		v, _ := flagutil.GetStringFlag(c, "thinking-level")
		flagutil.SetBodyPath(bodyMap, []string{"generation_config", "thinking_level"}, v)
	}
	if p.webSearch || p.imageSearch {
		tool := map[string]any{"type": "google_search"}
		switch {
		case p.webSearch && p.imageSearch:
			tool["search_types"] = []any{"web_search", "image_search"}
		case p.imageSearch:
			tool["search_types"] = []any{"image_search"}
		}
		var tools []any
		if existing, ok := bodyMap["tools"].([]any); ok {
			tools = append(tools, existing...)
		}
		tools = append(tools, tool)
		bodyMap["tools"] = tools
	}
}

func nestedString(m map[string]any, path ...string) string {
	cur := any(m)
	for _, key := range path {
		obj, ok := cur.(map[string]any)
		if !ok || obj == nil {
			return ""
		}
		cur = obj[key]
	}
	s, _ := cur.(string)
	return s
}

func bodyInputPresent(val any) bool {
	switch v := val.(type) {
	case nil:
		return false
	case string:
		return strings.TrimSpace(v) != ""
	case []any:
		return len(v) > 0
	case map[string]any:
		return len(v) > 0
	default:
		return true
	}
}

// walkTrailingUserContent visits each content value inside val's trailing
// user_input step (ignoring earlier steps in a multi-turn step array).
func walkTrailingUserContent(val any, fn func(any) bool) bool {
	switch v := val.(type) {
	case nil:
		return false
	case string:
		return fn(v)
	case map[string]any:
		typ := objectType(v)
		if isContentBlockType(typ) {
			return fn(v)
		}
		if typ == string(interactions.StepTypeUserInput) {
			return walkTrailingUserContent(v["content"], fn)
		}
	case []any:
		if len(v) == 0 {
			return false
		}
		firstMap, _ := v[0].(map[string]any)
		if firstMap != nil && !isContentBlockType(objectType(firstMap)) {
			if lm, ok := v[len(v)-1].(map[string]any); ok && objectType(lm) == string(interactions.StepTypeUserInput) {
				return walkTrailingUserContent(lm["content"], fn)
			}
			return false
		}
		for _, item := range v {
			if walkTrailingUserContent(item, fn) {
				return true
			}
		}
	}
	return false
}

// bodyHasPriorModelImage reports whether a stateless multi-turn step array
// carries a model_output step with at least one image block (valid as an
// implicit source for --task upscale and --mask).
func bodyHasPriorModelImage(val any) bool {
	steps, ok := val.([]any)
	if !ok || len(steps) == 0 {
		return false
	}
	for _, item := range steps {
		m, isMap := item.(map[string]any)
		if !isMap || objectType(m) != string(interactions.StepTypeModelOutput) {
			continue
		}
		switch content := m["content"].(type) {
		case map[string]any:
			if objectType(content) == string(interactions.ContentTypeImage) {
				return true
			}
		case []any:
			for _, cb := range content {
				if cm, isCB := cb.(map[string]any); isCB && objectType(cm) == string(interactions.ContentTypeImage) {
					return true
				}
			}
		}
	}
	return false
}

func bodyInputHasNonBlankText(val any) bool {
	return walkTrailingUserContent(val, func(item any) bool {
		switch t := item.(type) {
		case string:
			return strings.TrimSpace(t) != ""
		case map[string]any:
			if objectType(t) == string(interactions.ContentTypeText) {
				txt, _ := t["text"].(string)
				return strings.TrimSpace(txt) != ""
			}
		}
		return false
	})
}

func bodyInputHasImage(val any) bool {
	return walkTrailingUserContent(val, func(item any) bool {
		m, ok := item.(map[string]any)
		return ok && objectType(m) == string(interactions.ContentTypeImage)
	})
}

func bodyInputHasImageRef(val any, refType string) bool {
	return walkTrailingUserContent(val, func(item any) bool {
		m, ok := item.(map[string]any)
		return ok && contentHasImageRef(m, refType)
	})
}

func isDryRunUntypedFilePlaceholder(block map[string]any) bool {
	if objectType(block) != string(interactions.ContentTypeDocument) {
		return false
	}
	if mt, _ := block["mime_type"].(string); strings.TrimSpace(mt) != "" {
		return false
	}
	uri, _ := block["uri"].(string)
	return fullFilesURIPattern.MatchString(strings.TrimSpace(uri))
}

func inspectUpscaleBodyInput(val any, dryRun bool) (imageCount int, nonImageType string) {
	walkTrailingUserContent(val, func(item any) bool {
		switch t := item.(type) {
		case string:
			if strings.TrimSpace(t) != "" {
				nonImageType = "text"
				return true
			}
		case map[string]any:
			typ := objectType(t)
			if typ == string(interactions.ContentTypeImage) {
				imageCount++
				return false
			}
			if dryRun && isDryRunUntypedFilePlaceholder(t) {
				imageCount++
				return false
			}
			if typ == string(interactions.ContentTypeText) {
				if txt, _ := t["text"].(string); strings.TrimSpace(txt) == "" {
					return false
				}
			}
			if typ == "" {
				typ = "unknown"
			}
			nonImageType = typ
			return true
		}
		return false
	})
	return imageCount, nonImageType
}

// wrapUpscale8KError attaches a two-step recovery hint when an 8K direct upscale
// fails with an HTTP 400 validation error (the API returns a generic
// invalid_request message for sub-2K inputs).
func wrapUpscale8KError(cmd *cobra.Command, err error, p resolvedImageParams) error {
	if err == nil || p.task != string(interactions.ImageConfigTaskUpscale) || !strings.EqualFold(p.imageSize, "8K") {
		return err
	}
	cls := output.Classify(cmd, err)
	if cls.StatusCode == http.StatusBadRequest && cls.Type == output.ErrorTypeValidation {
		hints := []string{"If the source image is below 2K, run --task upscale --image-size 2K first, then --task upscale --image-size 8K on that output"}
		var hinted interface{ CLIHints() []string }
		if errors.As(err, &hinted) {
			hints = append(hints, hinted.CLIHints()...)
		}
		return porcelainError{error: err, hints: hints}
	}
	return err
}

// executeImageWithArtifacts merges the image intent's flags and preset, drives
// the request (delegating multi-hop continuation to output.ContinuationResult
// so every continuation diagnostic, limit error, and resume field matches the
// CLI-wide contract), and writes all returned model_output images to disk.
func executeImageWithArtifacts(cmd *cobra.Command, args []string, stdinAttached bool, existingClient *sdk.GeminiAPI, params resolvedImageParams) error {
	if hint := flagutil.SpacedBoolValueHint(cmd, args); hint != "" && !client.IsJSONDryRun(cmd) && !output.IsMachineMode(cmd) {
		fmt.Fprintln(cmd.ErrOrStderr(), hint)
	}

	suppliedBodyFlag := ""
	if flagutil.FlagChanged(cmd, "body") {
		suppliedBodyFlag = "body"
	}
	bodySupplied := suppliedBodyFlag != "" || stdinAttached

	nestedRFFlags := []struct{ flag, key string }{
		{"aspect-ratio", "aspect_ratio"},
		{"background", "background"},
		{"image-size", "image_size"},
		{"output-mime-type", "mime_type"},
	}

	if bodySupplied {
		if len(args) > 0 {
			if err := flagutil.MergeInputIntoBody(cmd, suppliedBodyFlag, "input", "the <prompt> argument", strings.Join(args, " ")); err != nil {
				return flagutil.WithCLIValidation(err)
			}
		}
		for _, nested := range nestedRFFlags {
			if flagutil.FlagChanged(cmd, nested.flag) {
				v, _ := flagutil.GetStringFlag(cmd, nested.flag)
				if err := imagePresetMerge.MergeNestedInput(cmd, suppliedBodyFlag, []string{"response_format", nested.key}, "--"+nested.flag, v); err != nil {
					return flagutil.WithCLIValidation(err)
				}
			}
		}
		if flagutil.FlagChanged(cmd, "model") {
			v, _ := flagutil.GetStringFlag(cmd, "model")
			if err := flagutil.MergeInputIntoBody(cmd, suppliedBodyFlag, "model", "--model", v); err != nil {
				return flagutil.WithCLIValidation(err)
			}
		}
		if flagutil.FlagChanged(cmd, "previous-interaction-id") {
			v, _ := flagutil.GetStringFlag(cmd, "previous-interaction-id")
			if err := flagutil.MergeInputIntoBody(cmd, suppliedBodyFlag, "previous_interaction_id", "--previous-interaction-id", v); err != nil {
				return flagutil.WithCLIValidation(err)
			}
		}
		if suppliedBodyFlag != "" {
			raw, _ := flagutil.GetStringFlag(cmd, suppliedBodyFlag)
			merged, err := flagutil.MergePresetBody(raw, imagePresetMerge)
			if err != nil {
				return err
			}
			if err := cmd.Flags().Set(suppliedBodyFlag, merged); err != nil {
				return err
			}
		} else {
			if err := flagutil.MergePresetStdinBody(cmd, imagePresetMerge); err != nil {
				return err
			}
		}
	} else {
		body := map[string]any{}
		if err := json.Unmarshal([]byte(imagePresetMerge.Preset), &body); err != nil {
			return err
		}
		if len(args) > 0 {
			body["input"] = strings.Join(args, " ")
		}
		for _, nested := range nestedRFFlags {
			if flagutil.FlagChanged(cmd, nested.flag) {
				v, _ := flagutil.GetStringFlag(cmd, nested.flag)
				flagutil.SetBodyPath(body, []string{"response_format", nested.key}, v)
			}
		}
		if flagutil.FlagChanged(cmd, "model") {
			v, _ := flagutil.GetStringFlag(cmd, "model")
			body["model"] = v
		}
		if flagutil.FlagChanged(cmd, "previous-interaction-id") {
			v, _ := flagutil.GetStringFlag(cmd, "previous-interaction-id")
			body["previous_interaction_id"] = v
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			return err
		}
		if err := cmd.Flags().Set("body", string(encoded)); err != nil {
			return err
		}
	}

	if flagutil.FlagChanged(cmd, "max-continuations") {
		if limit, _ := flagutil.GetIntFlag(cmd, "max-continuations"); limit < 1 {
			return flagutil.WithCLIValidation(fmt.Errorf("--max-continuations must be at least 1, got %d", limit))
		}
	}

	req, err := flagutil.BuildRequest[operations.CreateInteractionRequest](cmd, imageRunCmdMeta, "Body", "body")
	if err != nil {
		return flagutil.WithCLIValidation(err)
	}
	s := existingClient
	if s == nil {
		s, err = client.NewClient(cmd)
		if err != nil {
			return err
		}
	}
	sdkOpts, err := output.PrepareCallOpts(cmd)
	if err != nil {
		return err
	}
	sdkOpts = append(sdkOpts, operations.WithSkipDeserialization())

	sendOnce := func() (*operations.CreateInteractionResponse, error) {
		stopProgress := output.StartRequestProgress(cmd)
		defer stopProgress()
		res, callErr := s.Agent.Run(cmd.Context(), *req, sdkOpts...)
		if callErr != nil {
			return nil, wrapUpscale8KError(cmd, callErr, params)
		}
		return res, nil
	}

	res, err := sendOnce()
	if err != nil {
		return output.Error(cmd, err)
	}
	if res == nil || res.HTTPMeta.Response == nil || res.HTTPMeta.Response.Body == nil {
		return output.Result(cmd, res)
	}
	if ct := res.HTTPMeta.Response.Header.Get("Content-Type"); !strings.Contains(strings.ToLower(ct), "application/json") {
		return output.StreamResult(cmd, res, "InteractionSSEStreamEvent")
	}

	rawBody, readErr := io.ReadAll(res.HTTPMeta.Response.Body)
	_ = res.HTTPMeta.Response.Body.Close()
	if readErr != nil {
		return output.Error(cmd, readErr)
	}
	res.HTTPMeta.Response.Body = io.NopCloser(bytes.NewReader(rawBody))

	var parsed map[string]any
	if err := decodeBodyJSON(rawBody, &parsed); err != nil || parsed == nil {
		return output.Result(cmd, res)
	}

	status, _ := parsed["status"].(string)
	if status == "requires_continuation" && output.ContinuationActive(cmd) {
		return executeImageContinuation(cmd, &req, res, rawBody, parsed, sendOnce)
	}

	return finalizeImageResponse(cmd, res, parsed)
}

// executeImageContinuation runs the generated output.ContinuationResult loop so
// --max-continuations (CLI_CONTINUATION_LIMIT), missing continuation tokens
// (CLI_PROTOCOL), stalled tokens, --auto-continue=false resume hints, hop-2+
// errors, non-JSON hops, and failed terminal statuses all behave identically to
// the rest of the CLI, then writes every model_output image across merged hops.
func executeImageContinuation(
	cmd *cobra.Command,
	reqPtr **operations.CreateInteractionRequest,
	firstRes *operations.CreateInteractionResponse,
	firstRaw []byte,
	firstParsed map[string]any,
	sendOnce func() (*operations.CreateInteractionResponse, error),
) error {
	hopPayloads := []map[string]any{firstParsed}
	lastRes := firstRes
	first := true

	hop := func() (any, error) {
		if first {
			first = false
			firstRes.HTTPMeta.Response.Body = io.NopCloser(bytes.NewReader(firstRaw))
			return firstRes, nil
		}
		nextRes, err := sendOnce()
		if err != nil {
			return nil, err
		}
		if nextRes == nil || nextRes.HTTPMeta.Response == nil || nextRes.HTTPMeta.Response.Body == nil {
			return nil, output.WithCLIReason(errors.New("empty response on continuation hop"), output.ReasonCLIProtocol)
		}
		ct := nextRes.HTTPMeta.Response.Header.Get("Content-Type")
		if !strings.Contains(strings.ToLower(ct), "application/json") {
			_ = nextRes.HTTPMeta.Response.Body.Close()
			return nil, output.WithCLIReason(fmt.Errorf("unexpected content type %q on continuation hop; expected application/json", ct), output.ReasonCLIProtocol)
		}
		raw, readErr := io.ReadAll(nextRes.HTTPMeta.Response.Body)
		_ = nextRes.HTTPMeta.Response.Body.Close()
		if readErr != nil {
			return nil, readErr
		}
		var payload map[string]any
		if decErr := decodeBodyJSON(raw, &payload); decErr != nil || payload == nil {
			return nil, output.WithCLIReason(fmt.Errorf("invalid JSON response on continuation hop: %v", decErr), output.ReasonCLIProtocol)
		}
		nextRes.HTTPMeta.Response.Body = io.NopCloser(bytes.NewReader(raw))
		hopPayloads = append(hopPayloads, payload)
		lastRes = nextRes
		return nextRes, nil
	}

	// Suppress intermediate JSON/jq rendering onto stdout while ContinuationResult
	// drives hopping, outcome checking, error wrapping, and stderr diagnostics.
	origOut := cmd.OutOrStdout()
	origErr := cmd.ErrOrStderr()
	var contStderr bytes.Buffer
	savedArtifact, hadArtifact := cmd.Annotations["speakeasy_artifact"]
	delete(cmd.Annotations, "speakeasy_artifact")

	jqFlag := cmd.Flags().Lookup("jq")
	savedJQ, savedJQChanged := "", false
	ofFlag := cmd.Flags().Lookup("output-format")
	savedOF, forcedOF := "", false
	if jqFlag != nil && jqFlag.Changed {
		savedJQ = jqFlag.Value.String()
		savedJQChanged = true
		_ = jqFlag.Value.Set("")
		jqFlag.Changed = false
		// Preserve structured JSON error formatting when --jq alone selected it.
		if ofFlag != nil && !ofFlag.Changed && config.GetString("output-format") == "" && !output.IsAgentMode() {
			savedOF = ofFlag.Value.String()
			_ = ofFlag.Value.Set("json")
			ofFlag.Changed = true
			forcedOF = true
		}
	}

	restoreCmd := func() {
		cmd.SetOut(origOut)
		cmd.SetErr(origErr)
		if hadArtifact {
			cmd.Annotations["speakeasy_artifact"] = savedArtifact
		}
		if ofFlag != nil && forcedOF {
			_ = ofFlag.Value.Set(savedOF)
			ofFlag.Changed = false
		}
		if jqFlag != nil && savedJQChanged {
			_ = jqFlag.Value.Set(savedJQ)
			jqFlag.Changed = true
		}
	}

	cmd.SetOut(io.Discard)
	cmd.SetErr(&contStderr)
	contErr := output.ContinuationResult(cmd, reqPtr, hop)
	restoreCmd()

	if contErr != nil {
		if contStderr.Len() > 0 {
			_, _ = io.Copy(origErr, &contStderr)
		}
		return contErr
	}

	merged := mergeHopSteps(hopPayloads)
	mergedBytes, mErr := json.Marshal(merged)
	if mErr != nil {
		return output.Error(cmd, mErr)
	}
	lastRes.HTTPMeta.Response.Body = io.NopCloser(bytes.NewReader(mergedBytes))

	if err := finalizeImageResponse(cmd, lastRes, merged); err != nil {
		// Emit any trailing continuation diagnostics (e.g. resume hint when
		// --auto-continue=false returned no image yet) after the primary error.
		if contStderr.Len() > 0 && !output.IsMachineMode(cmd) {
			_, _ = io.Copy(origErr, &contStderr)
		}
		return err
	}
	if contStderr.Len() > 0 {
		_, _ = io.Copy(origErr, &contStderr)
	}
	return nil
}

func mergeHopSteps(hopPayloads []map[string]any) map[string]any {
	if len(hopPayloads) == 0 {
		return map[string]any{}
	}
	if len(hopPayloads) == 1 {
		return hopPayloads[0]
	}
	var mergedSteps []any
	for hopIdx, payload := range hopPayloads {
		steps, ok := payload["steps"].([]any)
		if !ok {
			continue
		}
		start := 0
		if hopIdx > 0 {
			for start < len(steps) {
				sm, isMap := steps[start].(map[string]any)
				if !isMap || objectType(sm) != string(interactions.StepTypeUserInput) {
					break
				}
				start++
			}
		}
		mergedSteps = append(mergedSteps, steps[start:]...)
	}
	merged := maps.Clone(hopPayloads[len(hopPayloads)-1])
	if mergedSteps != nil {
		merged["steps"] = mergedSteps
	}
	return merged
}

func finalizeImageResponse(cmd *cobra.Command, res *operations.CreateInteractionResponse, parsed map[string]any) error {
	status, _ := parsed["status"].(string)
	switch status {
	case "failed", "cancelled", "in_progress", "queued", "requires_action":
		return output.Result(cmd, res)
	}

	blocks, hasNonModelImage, trailingNonModelImage := collectModelOutputImages(parsed)
	switch len(blocks) {
	case 0:
		if hasNonModelImage {
			if filtered, mErr := marshalWithModelOutputStepsOnly(parsed); mErr == nil {
				res.HTTPMeta.Response.Body = io.NopCloser(bytes.NewReader(filtered))
			}
		}
		return output.Result(cmd, res)
	case 1:
		if trailingNonModelImage {
			if filtered, mErr := marshalWithModelOutputStepsOnly(parsed); mErr == nil {
				res.HTTPMeta.Response.Body = io.NopCloser(bytes.NewReader(filtered))
			}
		}
		// If the caller asked for a structured envelope and the response also
		// carries Search grounding citations (including ImageURLCitation with
		// image_url) or interleaved model text, enrich the single-image envelope
		// without changing standard image-only envelopes.
		citations := collectImageCitations(parsed)
		companionText := collectCompanionText(parsed)
		if (len(citations) > 0 || companionText != "") && wantsEnvelope(cmd) && effectiveOutputFormat(cmd) != "pretty" {
			return renderEnrichedSingleImage(cmd, res, citations, companionText)
		}
		if jq, _ := flagutil.GetStringFlag(cmd, "jq"); jq != "" && (len(citations) > 0 || companionText != "") {
			return renderEnrichedSingleImage(cmd, res, citations, companionText)
		}
		return output.Result(cmd, res)
	default:
		if err := writeMultiImageArtifacts(cmd, parsed, blocks, res.HTTPMeta.Response); err != nil {
			return output.Error(cmd, err)
		}
		return nil
	}
}

func renderEnrichedSingleImage(cmd *cobra.Command, res *operations.CreateInteractionResponse, citations []map[string]any, companionText string) error {
	origOut := cmd.OutOrStdout()
	var captured bytes.Buffer

	jqFlag := cmd.Flags().Lookup("jq")
	savedJQ, savedJQChanged := "", false
	if jqFlag != nil && jqFlag.Changed {
		savedJQ = jqFlag.Value.String()
		savedJQChanged = true
		_ = jqFlag.Value.Set("")
		jqFlag.Changed = false
	}
	ofFlag := cmd.Flags().Lookup("output-format")
	savedOF, savedOFChanged := "", false
	if ofFlag != nil {
		savedOF = ofFlag.Value.String()
		savedOFChanged = ofFlag.Changed
		_ = ofFlag.Value.Set("json")
		ofFlag.Changed = true
	}
	colorFlag := cmd.Flags().Lookup("color")
	savedColor, savedColorChanged := "", false
	if colorFlag != nil {
		savedColor = colorFlag.Value.String()
		savedColorChanged = colorFlag.Changed
		_ = colorFlag.Value.Set("never")
		colorFlag.Changed = true
	}

	restore := func() {
		cmd.SetOut(origOut)
		if jqFlag != nil && savedJQChanged {
			_ = jqFlag.Value.Set(savedJQ)
			jqFlag.Changed = true
		}
		if ofFlag != nil {
			_ = ofFlag.Value.Set(savedOF)
			ofFlag.Changed = savedOFChanged
		}
		if colorFlag != nil {
			_ = colorFlag.Value.Set(savedColor)
			colorFlag.Changed = savedColorChanged
		}
	}

	cmd.SetOut(&captured)
	err := output.Result(cmd, res)
	restore()
	if err != nil {
		return err
	}
	var envelope map[string]any
	if decErr := decodeBodyJSON(captured.Bytes(), &envelope); decErr != nil || envelope == nil {
		_, writeErr := io.Copy(origOut, &captured)
		return writeErr
	}
	if len(citations) > 0 {
		envelope["citations"] = citations
	}
	if companionText != "" {
		envelope["text"] = companionText
	}
	path, _ := envelope["path"].(string)
	return renderMultiImageEnvelope(cmd, []string{path}, envelope)
}

// collectImageCitations extracts deduplicated url_citation entries (including
// Nano Banana 3 ImageURLCitation.image_url) from model_output image and text blocks.
func collectImageCitations(parsed map[string]any) []map[string]any {
	steps, ok := parsed["steps"].([]any)
	if !ok {
		return nil
	}
	type citationKey struct{ url, imageURL, title string }
	seen := map[citationKey]bool{}
	var out []map[string]any
	for _, rawStep := range steps {
		step, isMap := rawStep.(map[string]any)
		if !isMap || objectType(step) != string(interactions.StepTypeModelOutput) {
			continue
		}
		content, isList := step["content"].([]any)
		if !isList {
			continue
		}
		for _, rawBlock := range content {
			block, isBlock := rawBlock.(map[string]any)
			if !isBlock {
				continue
			}
			bt := objectType(block)
			if bt != string(interactions.ContentTypeImage) && bt != string(interactions.ContentTypeText) {
				continue
			}
			anns, hasAnns := block["annotations"].([]any)
			if !hasAnns {
				continue
			}
			for _, rawAnn := range anns {
				ann, isAnn := rawAnn.(map[string]any)
				if !isAnn || objectType(ann) != "url_citation" {
					continue
				}
				u, _ := ann["url"].(string)
				imgU, _ := ann["image_url"].(string)
				title, _ := ann["title"].(string)
				u, imgU, title = strings.TrimSpace(u), strings.TrimSpace(imgU), strings.TrimSpace(title)
				if u == "" && imgU == "" {
					continue
				}
				key := citationKey{u, imgU, title}
				if seen[key] {
					continue
				}
				seen[key] = true
				entry := map[string]any{}
				if u != "" {
					entry["url"] = u
				}
				if imgU != "" {
					entry["image_url"] = imgU
				}
				if title != "" {
					entry["title"] = title
				}
				out = append(out, entry)
			}
		}
	}
	return out
}

func collectCompanionText(parsed map[string]any) string {
	steps, ok := parsed["steps"].([]any)
	if !ok {
		return ""
	}
	var sb strings.Builder
	prevWasText := false
	for _, rawStep := range steps {
		step, isMap := rawStep.(map[string]any)
		if !isMap || objectType(step) != string(interactions.StepTypeModelOutput) {
			continue
		}
		prevWasText = false
		content, isList := step["content"].([]any)
		if !isList {
			continue
		}
		for _, rawBlock := range content {
			block, isBlock := rawBlock.(map[string]any)
			if !isBlock || objectType(block) != string(interactions.ContentTypeText) {
				prevWasText = false
				continue
			}
			if txt, _ := block["text"].(string); txt != "" {
				if sb.Len() > 0 && !prevWasText && !strings.HasSuffix(sb.String(), "\n") && !strings.HasPrefix(txt, "\n") {
					sb.WriteByte('\n')
				}
				sb.WriteString(txt)
				prevWasText = true
			}
		}
	}
	return strings.TrimSpace(sb.String())
}

// collectModelOutputImages extracts every {"type": "image"} block from
// model_output steps in document order, and reports whether any non-model_output
// step (such as user_input or thought) also carried an image block.
func collectModelOutputImages(parsed map[string]any) (blocks []map[string]any, hasNonModelImage, trailingNonModelImage bool) {
	steps, ok := parsed["steps"].([]any)
	if !ok {
		return nil, false, false
	}
	for _, rawStep := range steps {
		step, isMap := rawStep.(map[string]any)
		if !isMap {
			continue
		}
		isModelOut := objectType(step) == string(interactions.StepTypeModelOutput)
		content, isList := step["content"].([]any)
		if !isList {
			continue
		}
		for _, rawBlock := range content {
			block, isBlockMap := rawBlock.(map[string]any)
			if !isBlockMap || objectType(block) != string(interactions.ContentTypeImage) {
				continue
			}
			if isModelOut {
				blocks = append(blocks, block)
				trailingNonModelImage = false
			} else {
				hasNonModelImage = true
				if len(blocks) > 0 {
					trailingNonModelImage = true
				}
			}
		}
	}
	return blocks, hasNonModelImage, trailingNonModelImage
}

func marshalWithModelOutputStepsOnly(parsed map[string]any) ([]byte, error) {
	cloned := maps.Clone(parsed)
	steps, _ := parsed["steps"].([]any)
	filtered := make([]any, 0, len(steps))
	for _, rawStep := range steps {
		if step, ok := rawStep.(map[string]any); ok && objectType(step) == string(interactions.StepTypeModelOutput) {
			filtered = append(filtered, step)
		}
	}
	cloned["steps"] = filtered
	return json.Marshal(cloned)
}

type stagedImageArtifact struct {
	tempPath string
	mimeType string
	ext      string
	size     int64
}

type writtenImageArtifact struct {
	absPath  string
	mimeType string
	size     int64
}

type imageTargetBackup struct {
	targetPath    string
	backupPath    string
	symlinkTarget string
	origPerm      os.FileMode
	preservePerm  bool
	isSymlink     bool
	existed       bool
}

func resolveMultiImageTargetDir(outFlag string) (targetDir string, isDirMode bool, err error) {
	if outFlag == "" {
		return ".", true, nil
	}
	info, statErr := os.Stat(outFlag)
	endsWithSep := strings.HasSuffix(outFlag, "/") || strings.HasSuffix(outFlag, string(os.PathSeparator))
	if statErr == nil && info.IsDir() {
		return outFlag, true, nil
	}
	if statErr == nil && endsWithSep {
		return "", false, fmt.Errorf("cannot create output directory %s: path is not a directory", outFlag)
	}
	if statErr != nil && endsWithSep {
		return outFlag, true, nil
	}
	dir := filepath.Dir(outFlag)
	if dir == "" {
		dir = "."
	}
	return dir, false, nil
}

// ensureDirTrackCreated creates dir (and missing parents) and records
// directories it created (deepest first) so a failed batch write removes empty
// directories it introduced.
func ensureDirTrackCreated(dir string) ([]string, error) {
	clean := filepath.Clean(dir)
	if clean == "." || clean == "" {
		return nil, nil
	}
	var missing []string
	cur := clean
	for {
		info, err := os.Stat(cur)
		if err == nil {
			if !info.IsDir() {
				return nil, fmt.Errorf("cannot create output directory %s: %s is not a directory", dir, cur)
			}
			break
		}
		if !os.IsNotExist(err) {
			return nil, fmt.Errorf("cannot create output directory %s: %w", dir, err)
		}
		missing = append(missing, cur)
		parent := filepath.Dir(cur)
		if parent == cur {
			break
		}
		cur = parent
	}
	var created []string
	for i := len(missing) - 1; i >= 0; i-- {
		if err := os.Mkdir(missing[i], 0o755); err != nil {
			if os.IsExist(err) {
				continue
			}
			for _, d := range created {
				_ = os.Remove(d)
			}
			return nil, fmt.Errorf("cannot create output directory %s: %w", dir, err)
		}
		created = append([]string{missing[i]}, created...)
	}
	return created, nil
}

func writeMultiImageArtifacts(cmd *cobra.Command, parsed map[string]any, blocks []map[string]any, apiRes *http.Response) error {
	outFlag, _ := flagutil.GetStringFlag(cmd, "out")
	if strings.ContainsRune(outFlag, 0) {
		return errors.New("invalid --out path: contains NUL byte")
	}

	for i, block := range blocks {
		if !nonEmptyStringField(block, "data") && !nonEmptyStringField(block, "uri") {
			return fmt.Errorf("image %d/%d contained no image data or URI to write", i+1, len(blocks))
		}
	}

	targetDir, isDirMode, err := resolveMultiImageTargetDir(outFlag)
	if err != nil {
		return err
	}
	createdDirs, err := ensureDirTrackCreated(targetDir)
	if err != nil {
		return err
	}

	staged := make([]stagedImageArtifact, 0, len(blocks))
	cleanupAll := func() {
		for _, st := range staged {
			if st.tempPath != "" {
				_ = os.Remove(st.tempPath)
			}
		}
		for _, d := range createdDirs {
			_ = os.Remove(d)
		}
	}

	for i, block := range blocks {
		mimeType, _ := block["mime_type"].(string)
		mimeType = strings.TrimSpace(mimeType)

		tmp, tmpErr := createStagedImageTemp(targetDir)
		if tmpErr != nil {
			cleanupAll()
			return fmt.Errorf("cannot create temporary artifact in %s: %w", targetDir, tmpErr)
		}
		tmpPath := tmp.Name()

		var (
			writtenBytes int64
			writeErr     error
		)
		switch {
		case nonEmptyStringField(block, "data"):
			b64, _ := block["data"].(string)
			writtenBytes, writeErr = decodeImageBase64ToWriter(tmp, b64)
			if writeErr != nil {
				writeErr = fmt.Errorf("image %d/%d is not valid base64: %w", i+1, len(blocks), writeErr)
			} else if writtenBytes == 0 {
				writeErr = fmt.Errorf("image %d/%d decoded to zero bytes; not writing files", i+1, len(blocks))
			}
		default:
			uri, _ := block["uri"].(string)
			var contentType string
			writtenBytes, contentType, writeErr = downloadImageArtifactToWriter(cmd, tmp, uri, apiRes)
			if writeErr == nil && writtenBytes == 0 {
				writeErr = fmt.Errorf("image %d/%d download was empty; not writing files", i+1, len(blocks))
			}
			if writeErr == nil && mimeType == "" && imageExtensionFromMIME(contentType) != "" {
				mimeType = baseMediaType(contentType)
			}
		}
		closeErr := tmp.Close()
		if writeErr == nil && closeErr != nil {
			writeErr = fmt.Errorf("cannot finalize temporary image: %w", closeErr)
		}
		if writeErr != nil {
			_ = os.Remove(tmpPath)
			cleanupAll()
			return writeErr
		}
		staged = append(staged, stagedImageArtifact{
			tempPath: tmpPath,
			mimeType: mimeType,
			ext:      imageExtensionFromMIME(mimeType),
			size:     writtenBytes,
		})
	}

	var finalPaths []string
	if isDirMode {
		finalPaths, err = commitFreshImageBatch(outFlag, imageDefaultStemTemplate(cmd), staged)
	} else {
		finalPaths, err = commitExplicitImageBatch(outFlag, staged)
	}
	if err != nil {
		cleanupAll()
		return err
	}
	for _, st := range staged {
		if st.tempPath != "" {
			_ = os.Remove(st.tempPath)
		}
	}

	written := make([]writtenImageArtifact, 0, len(finalPaths))
	for i, target := range finalPaths {
		absPath, absErr := filepath.Abs(target)
		if absErr != nil {
			absPath = target
		}
		info, statErr := os.Stat(absPath)
		if statErr != nil {
			return fmt.Errorf("verify written image %s: %w", absPath, statErr)
		}
		if info.Size() <= 0 {
			return fmt.Errorf("the written image artifact is empty: %s", absPath)
		}
		written = append(written, writtenImageArtifact{
			absPath:  absPath,
			mimeType: staged[i].mimeType,
			size:     info.Size(),
		})
	}

	allPaths := make([]string, len(written))
	artifactItems := make([]map[string]any, len(written))
	for i, w := range written {
		allPaths[i] = w.absPath
		entry := map[string]any{
			"path":       w.absPath,
			"size_bytes": w.size,
		}
		if w.mimeType != "" {
			entry["mime_type"] = w.mimeType
		}
		artifactItems[i] = entry
	}

	primary := written[0]
	envelope := map[string]any{
		"path":       primary.absPath,
		"paths":      allPaths,
		"artifacts":  artifactItems,
		"count":      len(written),
		"kind":       "image",
		"size_bytes": primary.size,
	}
	if primary.mimeType != "" {
		envelope["mime_type"] = primary.mimeType
	}
	if id, ok := parsed["id"].(string); ok && id != "" {
		envelope["response_id"] = id
	}
	if status, ok := parsed["status"].(string); ok && status != "" {
		envelope["status"] = status
	}
	if citations := collectImageCitations(parsed); len(citations) > 0 {
		envelope["citations"] = citations
	}
	if text := collectCompanionText(parsed); text != "" {
		envelope["text"] = text
	}

	if !output.IsMachineMode(cmd) {
		idNote := ""
		if id, ok := envelope["response_id"].(string); ok {
			idNote = fmt.Sprintf(" (response ID %q)", id)
		}
		fmt.Fprintf(cmd.ErrOrStderr(), "Wrote %d images%s:\n", len(written), idNote)
		for _, w := range written {
			mimeNote := ""
			if w.mimeType != "" {
				mimeNote = fmt.Sprintf(", %q", w.mimeType)
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "  Wrote image to %s (%d bytes%s)\n", w.absPath, w.size, mimeNote)
		}
	}

	return renderMultiImageEnvelope(cmd, allPaths, envelope)
}

func imageDefaultStemTemplate(cmd *cobra.Command) string {
	pattern := defaultImageArtifactPattern
	if raw := cmd.Annotations["speakeasy_artifact"]; raw != "" {
		var cfg struct {
			DefaultPath string `json:"defaultPath"`
		}
		if json.Unmarshal([]byte(raw), &cfg) == nil && cfg.DefaultPath != "" {
			pattern = cfg.DefaultPath
		}
	}
	pattern = strings.TrimSuffix(pattern, ".{ext}")
	pattern = strings.ReplaceAll(pattern, "{timestamp}", time.Now().Format("20060102-150405"))
	pattern = strings.ReplaceAll(pattern, "{rand}", randomImageSuffix())
	return filepath.FromSlash(pattern)
}

func buildMultiImageBatchPaths(stem, fallbackExt string, items []stagedImageArtifact) []string {
	extFor := func(i int, fb string) string {
		if items[i].ext != "" {
			return items[i].ext
		}
		if fb != "" {
			return fb
		}
		return "jpg"
	}
	if len(items) == 2 && items[0].ext == "svg" && items[1].ext != "svg" {
		return []string{
			stem + ".svg",
			stem + "-preview." + extFor(1, "png"),
		}
	}
	width := 1
	if len(items) >= 100 {
		width = 3
	} else if len(items) >= 10 {
		width = 2
	}
	out := make([]string, len(items))
	for i := range items {
		out[i] = fmt.Sprintf("%s-%0*d.%s", stem, width, i+1, extFor(i, fallbackExt))
	}
	return out
}

func commitFreshImageBatch(dir, stemTemplate string, staged []stagedImageArtifact) ([]string, error) {
	baseStem := filepath.Join(dir, stemTemplate)
	for attempt := 0; attempt < 1000; attempt++ {
		stem := baseStem
		if attempt > 0 {
			stem = fmt.Sprintf("%s-%d", baseStem, attempt+1)
		}
		candidates := buildMultiImageBatchPaths(stem, "", staged)
		occupied := false
		for _, p := range candidates {
			if _, lstatErr := os.Lstat(p); lstatErr == nil {
				occupied = true
				break
			}
		}
		if occupied {
			continue
		}
		var committed []string
		raced := false
		for i, target := range candidates {
			if err := linkOrCopyExclusive(staged[i].tempPath, target); err != nil {
				for _, done := range committed {
					_ = os.Remove(done)
				}
				if os.IsExist(err) {
					raced = true
					break
				}
				return nil, fmt.Errorf("cannot create %s: %w", target, err)
			}
			committed = append(committed, target)
		}
		if !raced {
			return candidates, nil
		}
	}
	return nil, fmt.Errorf("could not find collision-free filenames near %s", baseStem)
}

func linkOrCopyExclusive(src, dst string) error {
	linkErr := os.Link(src, dst)
	if linkErr == nil || os.IsExist(linkErr) {
		return linkErr
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.OpenFile(dst, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(dst)
		return err
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(dst)
		return err
	}
	return nil
}

// commitExplicitImageBatch commits staged files onto "<stem>-1.<ext>.." (or
// "<stem>.svg" + "<stem>-preview.<ext>"), backing up pre-existing regular files
// and symlinks first and restoring them if a later rename in the batch fails.
func commitExplicitImageBatch(outFlag string, staged []stagedImageArtifact) ([]string, error) {
	base := filepath.Base(outFlag)
	rawExt := filepath.Ext(base)
	cleanExt := strings.TrimPrefix(strings.ToLower(rawExt), ".")
	stem := outFlag
	if strings.HasSuffix(base, ".") && len(base) > 1 {
		stem = strings.TrimSuffix(outFlag, ".")
	}
	fallbackExt := ""
	if rawExt != "" && len(rawExt) < len(base) {
		if canonical, known := knownImageExtensions[cleanExt]; known {
			stem = strings.TrimSuffix(outFlag, rawExt)
			fallbackExt = canonical
		}
	}
	paths := buildMultiImageBatchPaths(stem, fallbackExt, staged)

	backups := make([]imageTargetBackup, len(paths))
	cleanupBackups := func() {
		for _, b := range backups {
			if b.backupPath != "" {
				_ = os.Remove(b.backupPath)
			}
		}
	}

	for i, target := range paths {
		info, lstatErr := os.Lstat(target)
		if lstatErr != nil {
			if os.IsNotExist(lstatErr) {
				backups[i] = imageTargetBackup{targetPath: target}
				continue
			}
			cleanupBackups()
			return nil, fmt.Errorf("cannot inspect %s: %w", target, lstatErr)
		}
		if info.IsDir() {
			cleanupBackups()
			return nil, fmt.Errorf("cannot write %s: destination is a directory", target)
		}
		if info.Mode()&os.ModeSymlink != 0 {
			linkTarget, linkErr := os.Readlink(target)
			if linkErr != nil {
				cleanupBackups()
				return nil, fmt.Errorf("cannot inspect symlink %s: %w", target, linkErr)
			}
			backups[i] = imageTargetBackup{
				targetPath:    target,
				symlinkTarget: linkTarget,
				isSymlink:     true,
				existed:       true,
			}
			continue
		}
		if !info.Mode().IsRegular() {
			cleanupBackups()
			return nil, fmt.Errorf("cannot write %s: destination is not a regular file", target)
		}
		bakPath, bakErr := backupRegularTarget(target, info)
		if bakErr != nil {
			cleanupBackups()
			return nil, fmt.Errorf("cannot prepare atomic overwrite of %s: %w", target, bakErr)
		}
		backups[i] = imageTargetBackup{
			targetPath:   target,
			backupPath:   bakPath,
			origPerm:     info.Mode().Perm(),
			preservePerm: true,
			existed:      true,
		}
	}

	// Preserve existing regular-file permissions before touching any destination
	// path so new outputs keep the caller's umask while overwrites do not widen
	// restrictive modes such as 0600.
	for i := range paths {
		if backups[i].preservePerm {
			if chmodErr := chmodStagedRegularFile(staged[i].tempPath, backups[i].origPerm); chmodErr != nil {
				cleanupBackups()
				return nil, fmt.Errorf("cannot preserve permissions on %s: %w", paths[i], chmodErr)
			}
		}
	}

	for i := range paths {
		if err := os.Rename(staged[i].tempPath, paths[i]); err != nil {
			for j := i - 1; j >= 0; j-- {
				switch {
				case backups[j].existed && backups[j].isSymlink:
					_ = os.Remove(backups[j].targetPath)
					_ = os.Symlink(backups[j].symlinkTarget, backups[j].targetPath)
				case backups[j].existed && backups[j].backupPath != "":
					_ = os.Rename(backups[j].backupPath, backups[j].targetPath)
					backups[j].backupPath = ""
				default:
					_ = os.Remove(backups[j].targetPath)
				}
			}
			cleanupBackups()
			return nil, fmt.Errorf("cannot write %s: %w", paths[i], err)
		}
		staged[i].tempPath = ""
	}
	cleanupBackups()
	return paths, nil
}

// createStagedImageTemp creates an exclusive temporary artifact file in dir
// with base mode 0o644 so the OS applies the process umask atomically at open
// time without an explicit Chmod that would bypass restrictive umasks.
func createStagedImageTemp(dir string) (*os.File, error) {
	for range 64 {
		suffix, err := randomTempHex()
		if err != nil {
			return nil, err
		}
		candidate := filepath.Join(dir, ".artifact-"+suffix)
		f, err := os.OpenFile(candidate, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o644)
		if err == nil {
			return f, nil
		}
		if os.IsExist(err) {
			continue
		}
		return nil, err
	}
	return nil, fmt.Errorf("could not allocate temporary artifact in %s", dir)
}

func randomTempHex() (string, error) {
	var buf [12]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return "", err
	}
	return fmt.Sprintf("%x", buf[:]), nil
}

func chmodStagedRegularFile(path string, perm os.FileMode) error {
	if runtime.GOOS == "windows" {
		return nil
	}
	linfo, err := os.Lstat(path)
	if err != nil {
		return err
	}
	if !linfo.Mode().IsRegular() {
		return fmt.Errorf("staged artifact %s is not a regular file", path)
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	finfo, err := f.Stat()
	if err != nil {
		return err
	}
	if !os.SameFile(linfo, finfo) {
		return fmt.Errorf("staged artifact %s changed before setting permissions", path)
	}
	return f.Chmod(perm)
}

func backupRegularTarget(target string, info os.FileInfo) (string, error) {
	dir := filepath.Dir(target)
	var bakPath string
	for range 64 {
		suffix, err := randomTempHex()
		if err != nil {
			return "", err
		}
		candidate := filepath.Join(dir, ".artifact-bak-"+suffix)
		if linkErr := os.Link(target, candidate); linkErr == nil {
			return candidate, nil
		} else if os.IsExist(linkErr) {
			continue
		}
		bakPath = candidate
		break
	}
	if bakPath == "" {
		return "", fmt.Errorf("could not allocate temporary backup in %s", dir)
	}
	in, err := os.Open(target)
	if err != nil {
		return "", err
	}
	defer in.Close()
	out, err := os.OpenFile(bakPath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, info.Mode().Perm())
	if err != nil {
		return "", err
	}
	if _, err := io.Copy(out, in); err != nil {
		_ = out.Close()
		_ = os.Remove(bakPath)
		return "", err
	}
	if runtime.GOOS != "windows" {
		if err := out.Chmod(info.Mode().Perm()); err != nil {
			_ = out.Close()
			_ = os.Remove(bakPath)
			return "", err
		}
	}
	if err := out.Close(); err != nil {
		_ = os.Remove(bakPath)
		return "", err
	}
	return bakPath, nil
}

func renderMultiImageEnvelope(cmd *cobra.Command, allPaths []string, envelope map[string]any) error {
	jqExpr, _ := flagutil.GetStringFlag(cmd, "jq")
	format := effectiveOutputFormat(cmd)
	if jqExpr == "" && (format == "" || format == "pretty") {
		_, err := fmt.Fprintln(cmd.OutOrStdout(), strings.Join(allPaths, "\n"))
		return err
	}
	savedArtifact, hadArtifact := cmd.Annotations["speakeasy_artifact"]
	savedOutcome, hadOutcome := cmd.Annotations["speakeasy_outcome"]
	delete(cmd.Annotations, "speakeasy_artifact")
	delete(cmd.Annotations, "speakeasy_outcome")
	defer func() {
		if hadArtifact {
			cmd.Annotations["speakeasy_artifact"] = savedArtifact
		}
		if hadOutcome {
			cmd.Annotations["speakeasy_outcome"] = savedOutcome
		}
	}()
	return output.LocalResult(cmd, envelope)
}

func nonEmptyStringField(m map[string]any, key string) bool {
	s, ok := m[key].(string)
	return ok && s != ""
}

func decodeImageBase64ToWriter(dst *os.File, s string) (int64, error) {
	s = strings.TrimSpace(s)
	var firstErr error
	for _, enc := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding, base64.URLEncoding, base64.RawURLEncoding,
	} {
		if _, err := dst.Seek(0, io.SeekStart); err != nil {
			return 0, err
		}
		if err := dst.Truncate(0); err != nil {
			return 0, err
		}
		n, err := io.Copy(dst, base64.NewDecoder(enc, strings.NewReader(s)))
		if err == nil {
			return n, nil
		}
		if firstErr == nil {
			firstErr = err
		}
	}
	return 0, firstErr
}

func configuredImageTimeout(cmd *cobra.Command) time.Duration {
	timeoutStr := ""
	if val, changed := flagutil.GetStringFlag(cmd, "timeout"); changed && val != "" {
		timeoutStr = val
	} else {
		timeoutStr = config.GetString("timeout")
	}
	if timeoutStr == "" {
		return 0
	}
	d, err := time.ParseDuration(timeoutStr)
	if err != nil || d <= 0 {
		return 0
	}
	return d
}

// downloadImageArtifactToWriter streams a URI-delivered image directly to dst
// with the same security invariants as generated internal/output/artifact.go.
func downloadImageArtifactToWriter(cmd *cobra.Command, dst io.Writer, rawURI string, apiResponse *http.Response) (int64, string, error) {
	target, err := url.Parse(rawURI)
	if err != nil || target.Host == "" {
		return 0, "", errors.New("the image content URI is not an absolute URL")
	}
	shown := (&url.URL{Scheme: target.Scheme, Host: target.Host, Path: target.Path}).String()
	scheme := strings.ToLower(target.Scheme)
	if scheme != "https" && scheme != "http" {
		return 0, "", fmt.Errorf("the image content was delivered as a %s: URI, which this CLI cannot download; fetch it directly: %s", target.Scheme, shown)
	}

	var apiRequest *http.Request
	trustedOrigin := ""
	if apiResponse != nil && apiResponse.Request != nil && apiResponse.Request.URL != nil {
		apiRequest = apiResponse.Request
		trustedOrigin = flagutil.URLOrigin(apiRequest.URL)
	}
	apiOnLoopback := apiRequest != nil && isLoopbackDownloadHost(apiRequest.URL.Hostname())
	if err := checkImageDownloadURL(target, apiOnLoopback); err != nil {
		return 0, "", fmt.Errorf("cannot download the image from %s: %w", shown, err)
	}

	ctx := cmd.Context()
	if ctx == nil {
		ctx = context.Background()
	}
	if timeout := configuredImageTimeout(cmd); timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
	if err != nil {
		return 0, "", fmt.Errorf("cannot download the image from %s: %w", shown, err)
	}
	if trustedOrigin != "" && flagutil.URLOrigin(target) == trustedOrigin {
		for name, values := range apiRequest.Header {
			if !nonForwardedDownloadHeaders[http.CanonicalHeaderKey(name)] {
				req.Header[name] = append([]string(nil), values...)
			}
		}
	}
	req.Header.Set("Accept", "*/*")

	httpClient := &http.Client{
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if len(via) >= 10 {
				return errors.New("stopped after 10 redirects")
			}
			if err := checkImageDownloadURL(next.URL, apiOnLoopback); err != nil {
				nextShown := (&url.URL{Scheme: next.URL.Scheme, Host: next.URL.Host, Path: next.URL.Path}).String()
				return fmt.Errorf("refusing to follow a redirect to %s: %w", nextShown, err)
			}
			next.Header.Del("Referer")
			if trustedOrigin == "" || flagutil.URLOrigin(next.URL) != trustedOrigin {
				next.Header = http.Header{"Accept": []string{"*/*"}}
			}
			return nil
		},
	}
	res, err := httpClient.Do(req)
	if err != nil {
		var urlErr *url.Error
		if errors.As(err, &urlErr) {
			err = urlErr.Err
		}
		return 0, "", fmt.Errorf("cannot download the image from %s: %w", shown, err)
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode > 299 {
		return 0, "", fmt.Errorf("cannot download the image from %s: the server returned %s", shown, res.Status)
	}
	contentType := res.Header.Get("Content-Type")
	if !imageDownloadTypeMatches(contentType) {
		return 0, "", fmt.Errorf("cannot download the image from %s: the server returned %s content, not image", shown, baseMediaType(contentType))
	}
	if res.ContentLength > maxImageArtifactDownload {
		return 0, "", fmt.Errorf("cannot download the image from %s: %d bytes exceeds the %d byte limit", shown, res.ContentLength, maxImageArtifactDownload)
	}
	n, err := io.Copy(dst, io.LimitReader(res.Body, maxImageArtifactDownload+1))
	if err != nil {
		return 0, "", fmt.Errorf("cannot download the image from %s: %w", shown, err)
	}
	if n > maxImageArtifactDownload {
		return 0, "", fmt.Errorf("cannot download the image from %s: the content exceeds the %d byte limit", shown, maxImageArtifactDownload)
	}
	return n, contentType, nil
}

func baseMediaType(contentType string) string {
	return strings.ToLower(strings.TrimSpace(strings.Split(contentType, ";")[0]))
}

func imageDownloadTypeMatches(contentType string) bool {
	base := baseMediaType(contentType)
	switch base {
	case "", "application/octet-stream", "binary/octet-stream":
		return true
	}
	top, _, _ := strings.Cut(base, "/")
	return top == "image"
}

func checkImageDownloadURL(u *url.URL, apiOnLoopback bool) error {
	loopback := isLoopbackDownloadHost(u.Hostname())
	if loopback && !apiOnLoopback {
		return errors.New("a remote API cannot direct downloads to this machine")
	}
	switch strings.ToLower(u.Scheme) {
	case "https":
		return nil
	case "http":
		if loopback {
			return nil
		}
		return errors.New("only https URIs are downloaded")
	}
	return fmt.Errorf("unsupported URI scheme %q", u.Scheme)
}

func isLoopbackDownloadHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && (ip.IsLoopback() || ip.IsUnspecified())
}

func imageExtensionFromMIME(mimeType string) string {
	base := baseMediaType(mimeType)
	if base == "" {
		return ""
	}
	top, sub, ok := strings.Cut(base, "/")
	if !ok || top != "image" {
		return ""
	}
	sub, _, _ = strings.Cut(strings.TrimPrefix(strings.TrimPrefix(sub, "x-"), "vnd."), "+")
	if ext, found := imageMimeExtensionOverrides[top+"/"+sub]; found {
		return ext
	}
	var b strings.Builder
	for _, r := range sub {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func randomImageSuffix() string {
	var buf [8]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("%06d", time.Now().Nanosecond()%1000000)
	}
	v := binary.BigEndian.Uint64(buf[:])
	const alphabet = "abcdefghijklmnopqrstuvwxyz0123456789"
	out := make([]byte, 6)
	for i := range out {
		out[i] = alphabet[v%36]
		v /= 36
	}
	return string(out)
}
