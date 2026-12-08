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
	"os"
	"strings"
	"unicode/utf8"

	"github.com/google-gemini/gemini-api-cli/internal/client"
	"github.com/google-gemini/gemini-api-cli/internal/flagutil"
	"github.com/google-gemini/gemini-api-cli/internal/interactive"
	"github.com/google-gemini/gemini-api-cli/internal/output"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/decisions"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/operations"
	"github.com/google-gemini/gemini-api-cli/internal/usage"
	"github.com/spf13/cobra"
)

const (
	decideDocsURL          = "https://aistudio.google.com/docs/decisions-api"
	decideSchemaHint       = `Run "gemini-api decide --schema" to inspect the request JSON schema`
	decideDefaultMaxRetry  = 4
	decideDefaultInitialMs = 500
	decideDefaultMaxMs     = 8000
	decideDefaultExponent  = 2.0
	decideDefaultBudgetMs  = 30000
)

// attachDecide turns the claimed decide command into Decisions API porcelain.
func attachDecide(cmd *cobra.Command) {
	cmd.Use = "decide [question]"
	cmd.Short = "Ask yes/no, pick-one, and rating questions about text or media (" + defaultDecisionModel + ")"
	cmd.Long = "Evaluate yes/no (noul), pick-one (choice), or rating (score) questions against\ntext or media and return calibrated probabilities.\n\nPass local files, files/<id>, or https:// links to images, audio, video, or PDFs\nwith -i, or pipe text with --stdin. Pass a quoted question for one yes/no check\nunder questions.q, or --body for choice, score, and batch questions (--schema\nshows the request schema). Local files share this CLI's 20 MB inline budget."
	cmd.Example = "  gemini-api decide -i doorstep.jpg \"Is a package clearly visible?\"\n" +
		"  gemini-api decide -i ticket.txt --body '{\"questions\":{\"route\":{\"type\":\"choice\",\"instructions\":\"Which queue?\",\"criteria\":{\"billing\":\"Payments\",\"technical\":\"Bugs\",\"other\":\"Anything else\"}}}}'\n" +
		"  gemini-api decide -i ticket.txt --body @route.json"
	if cmd.Annotations == nil {
		cmd.Annotations = map[string]string{}
	}
	cmd.Annotations["speakeasy_operation"] = "CreateDecision"
	cmd.Annotations[flagutil.AnnotationWholeBodyFlag] = "body"
	helpMeta(cmd, "model "+defaultDecisionModel, decideDocsURL, "")

	cmd.Args = cobra.ArbitraryArgs
	cmd.Flags().StringArrayP("input", "i", nil, "Local path, files/<id>, or https:// image/audio/video/PDF link (repeatable)")
	cmd.Flags().String("mime-type", "", "Override the detected MIME type (one --input only)")
	cmd.Flags().Bool("stdin", false, "Read input text from stdin to EOF instead of a JSON body")
	cmd.Flags().String("body", "", "Request body as JSON (@path reads a file, @- reads stdin; see --schema)")
	cmd.Flags().Bool("schema", false, "Print the exact JSON Schema of the request body and exit")
	cmd.Flags().StringP("model", "m", "", "Override model (default: "+defaultDecisionModel+")")

	flagutil.MarkRequestInput(cmd, "input", "mime-type", "stdin", "model")
	annotatePromptFlag(cmd, "input", flagutil.PromptFlagSpec{
		Required:    true,
		Kind:        "string-array",
		Order:       0,
		BodySources: []string{"body", "stdin"},
	})
	annotatePromptFlag(cmd, "body", flagutil.PromptFlagSpec{Kind: "json", BodyFlag: true})
	annotatePromptFlag(cmd, "schema", flagutil.PromptFlagSpec{Kind: "bool", DocSurface: true})
	declareInteractive(cmd, interactive.CommandSpec{Args: []interactive.ArgSpec{{
		Name:        "question",
		Summary:     "Yes/no question to evaluate (stored under questions.q)",
		Required:    true,
		Variadic:    true,
		BodyKey:     "questions",
		SatisfiedBy: []string{"body"},
	}}})
	cmd.RunE = runDecide
}

func runDecide(cmd *cobra.Command, args []string) error {
	if usageRequested(cmd) {
		return emitUsageKDL(cmd, cmd.OutOrStdout())
	}
	if requested, _ := cmd.Flags().GetBool("schema"); requested {
		return usage.EmitBodySchema(cmd.OutOrStdout(), "CreateDecision")
	}

	inputs, err := cmd.Flags().GetStringArray("input")
	if err != nil {
		return output.CLIError(cmd, err)
	}
	rawMimeOverride, mimeChanged := flagutil.GetStringFlag(cmd, "mime-type")
	var mimeOverride parsedDecideMIME
	if mimeChanged {
		if len(inputs) == 0 {
			return usageError("--mime-type requires --input")
		}
		if len(inputs) > 1 {
			return usageError("--mime-type can only be used with exactly one --input")
		}
		mimeOverride, err = parseDecideMIME(rawMimeOverride, "--mime-type")
		if err != nil {
			return err
		}
	}

	stdinTextFlag, _ := flagutil.GetBoolFlag(cmd, "stdin")
	bodyChanged := flagutil.FlagChanged(cmd, "body")
	if stdinTextFlag && bodyChanged {
		if v, _ := flagutil.GetStringFlag(cmd, "body"); strings.TrimSpace(v) == "@-" {
			return usageError("--stdin and --body @- both read stdin; pass the body from a file (@path) or inline instead")
		}
	}

	bodyMap, bodySource, hasBody, err := loadDecideBody(cmd, inputs, args, stdinTextFlag, bodyChanged)
	if err != nil {
		return err
	}

	// Bare invocation with no inputs, no question, no body, and no request flags
	// gets the full command help on stderr (matching other tier-1 commands).
	if len(inputs) == 0 && !stdinTextFlag && len(args) == 0 && !hasBody &&
		!flagutil.FlagChanged(cmd, "model") && !mimeChanged {
		return output.UsageHelpError(cmd, errors.New("missing input and question (pass -i <input> \"<question>\" or --body <json>)"))
	}

	// Validate top-level keys, questions, model, timeout, retry flags, -i inputs,
	// and body input completely before blocking on --stdin, touching the keychain,
	// or issuing any Files API lookup.
	if bodyMap == nil {
		bodyMap = map[string]any{}
	}
	if err := validateDecideTopLevelKeys(bodyMap); err != nil {
		return err
	}

	hasPositional := len(args) > 0
	positionalQuestion := strings.TrimSpace(strings.Join(args, " "))
	if hasPositional && positionalQuestion == "" {
		return usageError("question cannot be empty")
	}
	rawBodyQuestions, hasBodyQuestionsKey := bodyMap["questions"]
	hasBodyQuestions := hasBodyQuestionsKey && rawBodyQuestions != nil
	if hasPositional && hasBodyQuestions {
		return usageError(fmt.Sprintf("cannot combine a positional question with \"questions\" in %s", bodySource))
	}
	if hasPositional {
		bodyMap["questions"] = map[string]any{
			"q": map[string]any{
				"type":         "noul",
				"instructions": positionalQuestion,
			},
		}
	} else if err := validateBodyQuestions(rawBodyQuestions, hasBodyQuestionsKey); err != nil {
		return err
	}

	if err := resolveDecideModel(cmd, bodyMap, bodySource); err != nil {
		return err
	}
	requestTimeout, err := resolveDecideTimeout(cmd)
	if err != nil {
		return err
	}
	retryPolicy, err := resolveDecideRetryPolicy(cmd)
	if err != nil {
		return err
	}

	parsedInputs, inlineBytes, hasNonBlankCLIInput, err := prevalidateDecideInputs(cmd, inputs, mimeOverride)
	if err != nil {
		return err
	}
	hasNonBlankBodyInput, err := prevalidateDecideBodyInput(cmd, bodyMap, len(parsedInputs) > 0 || stdinTextFlag)
	if err != nil {
		return err
	}
	if !stdinTextFlag && !hasNonBlankCLIInput && !hasNonBlankBodyInput {
		return usageError("input cannot be empty")
	}

	// Defer reading --stdin until all local checks succeed so invalid commands
	// (such as bare `gemini-api decide --stdin`) fail immediately instead of
	// waiting for EOF or buffering up to maxInlineBytes.
	var stdinText string
	if stdinTextFlag {
		stdinText, err = readDecideStdinText(cmd, inlineBytes)
		if err != nil {
			return err
		}
		inlineBytes += int64(len(stdinText))
	}

	// Build SDK client (validates --server-url, --timeout, --header, etc.).
	s, err := client.NewClient(cmd)
	if err != nil {
		return err
	}

	// Resolve -i blocks in order, then --stdin text block, then body input.
	var cliBlocks []any
	var dryRunBodyDelta int64
	if len(parsedInputs) > 0 {
		cliBlocks = make([]any, 0, len(parsedInputs)+1)
		runningInline := int64(len(stdinText))
		for _, item := range parsedInputs {
			blk, addedBytes, delta, err := item.buildBlock(cmd, s)
			if err != nil {
				return err
			}
			dryRunBodyDelta += delta
			if runningInline += addedBytes; runningInline > maxInlineBytes {
				return usageError(fmt.Sprintf("%s: inline inputs grew past this CLI's %d MB request budget while the command ran", item.ref, maxInlineRequestBytes>>20))
			}
			cliBlocks = append(cliBlocks, blk)
		}
	}
	if stdinText != "" {
		cliBlocks = append(cliBlocks, map[string]any{"type": "text", "text": stdinText})
	}

	if existingInput, ok := bodyMap["input"]; ok && existingInput != nil {
		if err := normalizeDecideBodyInput(cmd, s, existingInput); err != nil {
			return err
		}
	}

	if len(cliBlocks) > 0 {
		merged, err := mergeDecideInputs(cliBlocks, bodyMap["input"])
		if err != nil {
			return err
		}
		bodyMap["input"] = merged
	}
	if err := requireNonEmptyDecideInput(bodyMap["input"]); err != nil {
		return err
	}

	// Marshal merged JSON into the typed SDK request so wire serialization and
	// dry-run previews match the OpenAPI schema exactly, and enforce the 20 MB
	// inline request budget across the entire request body (including --body).
	encoded, err := json.Marshal(bodyMap)
	if err != nil {
		return output.CLIError(cmd, err)
	}
	if totalSize := int64(len(encoded)) + dryRunBodyDelta; totalSize > maxInlineRequestBytes {
		return decideRequestTooLargeError(totalSize)
	}

	if isDryRun(cmd) {
		// Scrub userinfo and sensitive query tokens in dry-run previews after
		// checking the real wire byte budget; live requests keep raw URIs.
		scrubDecideBodyURIs(bodyMap["input"])
		encoded, err = json.Marshal(bodyMap)
		if err != nil {
			return output.CLIError(cmd, err)
		}
	}

	var reqBody decisions.CreateDecisionRequest
	if err := json.Unmarshal(encoded, &reqBody); err != nil {
		return usageError(fmt.Sprintf("invalid request body: %s", sanitizeDecodeError(err)), decideSchemaHint)
	}

	req := operations.CreateDecisionRequest{Body: reqBody}
	opts, err := output.PrepareCallOpts(cmd)
	if err != nil {
		return err
	}
	rawJSON := output.WantsRawJSON(cmd)
	if isDryRun(cmd) || rawJSON {
		opts = append(opts, operations.WithSkipDeserialization())
	}

	if isDryRun(cmd) {
		res, err := s.Decisions.Create(cmd.Context(), req, opts...)
		if res != nil && res.HTTPMeta.Response != nil && res.HTTPMeta.Response.Body != nil {
			_ = res.HTTPMeta.Response.Body.Close()
		}
		if err != nil {
			return output.Error(cmd, err)
		}
		return nil
	}

	callCtx := cmd.Context()
	if requestTimeout > 0 {
		var cancel context.CancelFunc
		callCtx, cancel = context.WithTimeout(callCtx, requestTimeout)
		defer cancel()
	}

	stopProgress := output.StartRequestProgress(cmd)
	defer stopProgress()
	res, err := callDecideWithRetry(callCtx, s, req, opts, retryPolicy, rawJSON)
	stopProgress()
	if err != nil {
		return output.Error(cmd, classifyDecideAPIError(cmd, err))
	}
	return output.Result(cmd, res)
}

func loadDecideBody(cmd *cobra.Command, inputs, args []string, stdinTextFlag, bodyChanged bool) (map[string]any, string, bool, error) {
	if bodyChanged {
		rawFlagVal, _ := flagutil.GetStringFlag(cmd, "body")
		trimmed := strings.TrimSpace(rawFlagVal)
		var rawBytes []byte
		switch {
		case trimmed == "@-":
			data, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxInlineRequestBytes+1))
			if err != nil {
				return nil, "", false, usageError(fmt.Sprintf("cannot read --body from stdin: %v", err))
			}
			if int64(len(data)) > maxInlineRequestBytes {
				return nil, "", false, decideRequestTooLargeError(int64(len(data)))
			}
			rawBytes = data
		case strings.HasPrefix(trimmed, "@"):
			filePath := strings.TrimPrefix(trimmed, "@")
			if info, err := os.Stat(filePath); err == nil && info.Mode().IsRegular() && info.Size() > maxInlineRequestBytes {
				return nil, "", false, decideRequestTooLargeError(info.Size())
			}
			if err := flagutil.ResolveBodyFlag(cmd, "body"); err != nil {
				return nil, "", false, output.CLIError(cmd, err)
			}
			rawStr, _ := flagutil.GetStringFlag(cmd, "body")
			if int64(len(rawStr)) > maxInlineRequestBytes {
				return nil, "", false, decideRequestTooLargeError(int64(len(rawStr)))
			}
			rawBytes = []byte(rawStr)
		default:
			if int64(len(rawFlagVal)) > maxInlineRequestBytes {
				return nil, "", false, decideRequestTooLargeError(int64(len(rawFlagVal)))
			}
			if err := flagutil.ResolveBodyFlag(cmd, "body"); err != nil {
				return nil, "", false, output.CLIError(cmd, err)
			}
			rawStr, _ := flagutil.GetStringFlag(cmd, "body")
			rawBytes = []byte(rawStr)
		}
		var bodyMap map[string]any
		if err := decodeDecideBodyJSON(rawBytes, "--body", &bodyMap); err != nil {
			return nil, "", false, err
		}
		return bodyMap, "--body", true, nil
	}

	if !stdinTextFlag && !(len(inputs) > 0 && len(args) > 0) {
		// Loop safety: only read piped stdin as a JSON body when neither --body
		// nor --stdin was given, and the command line does not already carry
		// both -i and a positional question.
		data, err := flagutil.ReadStdinBody(cmd, "body")
		if err != nil {
			return nil, "", false, output.CLIError(cmd, err)
		}
		if int64(len(data)) > maxInlineRequestBytes {
			return nil, "", false, decideRequestTooLargeError(int64(len(data)))
		}
		if len(bytes.TrimSpace(data)) > 0 {
			var bodyMap map[string]any
			if err := decodeDecideBodyJSON(data, "stdin", &bodyMap); err != nil {
				return nil, "", false, err
			}
			return bodyMap, "stdin", true, nil
		}
	}
	return nil, "", false, nil
}

func readDecideStdinText(cmd *cobra.Command, existingInlineBytes int64) (string, error) {
	// Bound memory read to maxInlineBytes+1 so oversized pipes fail fast.
	raw, err := io.ReadAll(io.LimitReader(cmd.InOrStdin(), maxInlineBytes+1))
	if err != nil {
		return "", usageError(fmt.Sprintf("cannot read stdin: %v", err))
	}
	if int64(len(raw)) > maxInlineBytes {
		return "", usageError(fmt.Sprintf("stdin text exceeds this CLI's %d MB inline text limit", maxInlineBytes>>20))
	}
	if !utf8.Valid(raw) {
		return "", usageError("stdin is not valid UTF-8 text")
	}
	text := strings.TrimPrefix(string(raw), "\uFEFF")
	if strings.TrimSpace(text) == "" {
		return "", usageError("stdin is empty")
	}
	stdinText := ensureTrailingNewline(text)
	if int64(len(stdinText)) > maxInlineBytes {
		return "", usageError(fmt.Sprintf("stdin text is %d bytes; this CLI sends text inline, up to %d MB per request", len(stdinText), maxInlineBytes>>20))
	}
	if existingInlineBytes+int64(len(stdinText)) > maxInlineBytes {
		return "", usageError(
			fmt.Sprintf("cumulative inline inputs (including --stdin) exceed this CLI's %d MB request budget", maxInlineRequestBytes>>20),
			`Upload large media with "gemini-api files upload <path>" and pass the returned files/<id>`,
		)
	}
	return stdinText, nil
}

func decideRequestTooLargeError(size int64) error {
	return usageError(
		fmt.Sprintf("request body is %d bytes, which exceeds this CLI's %d MB request budget; this CLI keeps inline requests under %d MB", size, maxInlineRequestBytes>>20, maxInlineRequestBytes>>20),
		`Upload large media with "gemini-api files upload <path>" and pass the returned files/<id>`,
	)
}
