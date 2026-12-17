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
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
)

const (
	// Valid 1x1 PNG payloads with distinct bytes for verifying ordering.
	testPNG1B64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mNgYAAAAAMAAVCiT19+AAAAAElFTkSuQmCC"
	testPNG2B64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAQAAAC1HAwCAAAAC0lEQVR42mP8/x8AAwMCAO+ip1sAAAAASUVORK5CYII="
	testJPEGB64 = "/9j/4AAQSkZJRgABAQEASABIAAD/2wBDAP//////////////////////////////////////////////////////////////////////////////////////wgALCAABAAEBAREA/8QAFBABAAAAAAAAAAAAAAAAAAAAAP/aAAgBAQABPxA="
)

func writeTinyPNG(t *testing.T, dir, name string, b64 string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(b64)
	if err != nil {
		t.Fatalf("decode png: %v", err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

func writeTinyJPEG(t *testing.T, dir, name string) string {
	t.Helper()
	raw, err := base64.StdEncoding.DecodeString(testJPEGB64)
	if err != nil {
		t.Fatalf("decode jpeg: %v", err)
	}
	p := filepath.Join(dir, name)
	if err := os.WriteFile(p, raw, 0o600); err != nil {
		t.Fatalf("write %s: %v", p, err)
	}
	return p
}

// TestImageNanoBanana3DefaultAndCatalog verifies that gemini-nano-banana-3 is
// the default model for "gemini-api image" and appears in "gemini-api models"
// marked as "(default: image)" while gemini-nano-banana-2.1 stays selectable.
func TestImageNanoBanana3DefaultAndCatalog(t *testing.T) {
	cat := runCLI(t, t.TempDir(), nil, "--no-interactive", "--color", "never", "models")
	if cat.err != nil {
		t.Fatalf("models catalog failed: %v\nstderr: %s", cat.err, cat.stderr)
	}
	if !strings.Contains(cat.stdout, "gemini-nano-banana-3 (default: image)") {
		t.Errorf("models catalog missing default image marker:\n%s", cat.stdout)
	}
	if !strings.Contains(cat.stdout, "gemini-nano-banana-2.1") {
		t.Errorf("models catalog dropped gemini-nano-banana-2.1:\n%s", cat.stdout)
	}
}

// TestImageNanoBanana3RequestShaping covers --background, --image-size 8K (and
// lowercase normalization), --output-mime-type image/png, extended aspect
// ratios, --thinking-level, and --search (web, image, web,image).
func TestImageNanoBanana3RequestShaping(t *testing.T) {
	var captured []byte
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		captured, _ = io.ReadAll(r.Body)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"int-nb3","status":"completed","model":"gemini-nano-banana-3","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
	}))
	defer server.Close()

	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outPath := filepath.Join(dir, "sticker.png")
	args := append(plainArgs(server.URL),
		"image", "glass banana sticker",
		"--background", "TRANSPARENT",
		"--image-size", "8k",
		"--output-mime-type", "IMAGE/PNG",
		"--aspect-ratio", "1:8",
		"--thinking-level", "HIGH",
		"--search", "web,image",
		"--out", outPath,
	)
	res := runCLIInDir(t, t.TempDir(), dir, nil, args...)
	if res.err != nil {
		t.Fatalf("image failed: %v\nstderr: %s", res.err, res.stderr)
	}
	if strings.TrimSpace(res.stdout) != outPath {
		t.Errorf("stdout = %q, want %q", res.stdout, outPath)
	}

	var sent map[string]any
	if err := json.Unmarshal(captured, &sent); err != nil {
		t.Fatalf("decode request: %v", err)
	}
	if sent["model"] != "gemini-nano-banana-3" {
		t.Errorf("model = %v, want gemini-nano-banana-3", sent["model"])
	}
	rf, _ := sent["response_format"].(map[string]any)
	if rf["type"] != "image" || rf["background"] != "transparent" || rf["image_size"] != "8K" || rf["mime_type"] != "image/png" || rf["aspect_ratio"] != "1:8" {
		t.Errorf("response_format = %#v", rf)
	}
	gc, _ := sent["generation_config"].(map[string]any)
	if gc["thinking_level"] != "high" {
		t.Errorf("generation_config = %#v, want thinking_level=high", gc)
	}
	tools, _ := sent["tools"].([]any)
	if len(tools) != 1 {
		t.Fatalf("tools = %#v, want 1 google_search entry", tools)
	}
	gs, _ := tools[0].(map[string]any)
	if gs["type"] != "google_search" {
		t.Errorf("tool type = %v, want google_search", gs["type"])
	}
	st, _ := gs["search_types"].([]any)
	if len(st) != 2 || st[0] != "web_search" || st[1] != "image_search" {
		t.Errorf("search_types = %#v, want [web_search image_search]", st)
	}

	// --search image sets search_types: ["image_search"] and appends cleanly
	// alongside non-search tools in --body; --search web omits search_types.
	args2 := append(plainArgs(server.URL),
		"image", "Poinsett Bridge watercolor",
		"--search", "image",
		"--body", `{"tools":[{"type":"code_execution"}]}`,
		"--out", outPath,
	)
	res2 := runCLIInDir(t, t.TempDir(), dir, nil, args2...)
	if res2.err != nil {
		t.Fatalf("image --image-search failed: %v\nstderr: %s", res2.err, res2.stderr)
	}
	var sent2 map[string]any
	if err := json.Unmarshal(captured, &sent2); err != nil {
		t.Fatalf("decode request 2: %v", err)
	}
	tools2, _ := sent2["tools"].([]any)
	if len(tools2) != 2 {
		t.Fatalf("tools2 = %#v, want 2 tools", tools2)
	}
	gs2, _ := tools2[1].(map[string]any)
	st2, _ := gs2["search_types"].([]any)
	if len(st2) != 1 || st2[0] != "image_search" {
		t.Errorf("image-search alone search_types = %#v, want [image_search]", st2)
	}

	// --search web alone sends {"type":"google_search"} without search_types.
	args3 := append(plainArgs(server.URL), "image", "today weather chart", "--search", "web", "--out", outPath)
	res3 := runCLIInDir(t, t.TempDir(), dir, nil, args3...)
	if res3.err != nil {
		t.Fatalf("image --search web failed: %v\nstderr: %s", res3.err, res3.stderr)
	}
	var sent3 map[string]any
	_ = json.Unmarshal(captured, &sent3)
	gs3, _ := sent3["tools"].([]any)[0].(map[string]any)
	if gs3["type"] != "google_search" || gs3["search_types"] != nil {
		t.Errorf("--search web tool = %#v, want bare google_search without search_types", gs3)
	}

	// Custom "<width>x<height>" in generation_config.image_config.image_size passes through.
	args4 := append(plainArgs(server.URL), "image", "banner", "--body", `{"generation_config":{"image_config":{"image_size":"1280x720"}}}`, "--out", outPath)
	res4 := runCLIInDir(t, t.TempDir(), dir, nil, args4...)
	if res4.err != nil {
		t.Fatalf("custom WxH image_size failed: %v\nstderr: %s", res4.err, res4.stderr)
	}
	var sent4 map[string]any
	_ = json.Unmarshal(captured, &sent4)
	if sent4["generation_config"].(map[string]any)["image_config"].(map[string]any)["image_size"] != "1280x720" {
		t.Errorf("custom WxH body = %#v", sent4["generation_config"])
	}
}

// TestImageTaskUpscale covers single-image upscale, multi-image batch upscale,
// and stateful --previous-interaction-id upscale (all omitting text prompt).
func TestImageTaskUpscale(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	inA := writeTinyJPEG(t, dir, "a.jpg")
	inB := writeTinyPNG(t, dir, "b.png", testPNG1B64)

	t.Run("single-image", func(t *testing.T) {
		var captured []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			captured, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"int-up-1","status":"completed","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
		}))
		defer server.Close()

		outPath := filepath.Join(dir, "a-4k.png")
		args := append(plainArgs(server.URL), "image", "--task", "upscale", "-i", inA, "--image-size", "4K", "--output-mime-type", "image/png", "--out", outPath)
		res := runCLIInDir(t, t.TempDir(), dir, nil, args...)
		if res.err != nil {
			t.Fatalf("upscale single failed: %v\nstderr: %s", res.err, res.stderr)
		}
		if strings.TrimSpace(res.stdout) != outPath {
			t.Errorf("stdout = %q, want %q", res.stdout, outPath)
		}
		var sent map[string]any
		_ = json.Unmarshal(captured, &sent)
		gc, _ := sent["generation_config"].(map[string]any)
		ic, _ := gc["image_config"].(map[string]any)
		if ic["task"] != "upscale" {
			t.Fatalf("image_config = %#v, want task=upscale", ic)
		}
		steps, _ := sent["input"].([]any)
		if len(steps) != 1 {
			t.Fatalf("input steps = %#v, want 1 user_input step", sent["input"])
		}
		content, _ := steps[0].(map[string]any)["content"].([]any)
		if len(content) != 1 || content[0].(map[string]any)["type"] != "image" {
			t.Fatalf("upscale content = %#v, want 1 image block and no text", content)
		}
	})

	t.Run("multi-image-batch", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"int-up-2","status":"completed","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/jpeg","data":%q},{"type":"image","mime_type":"image/png","data":%q}]}]}`, testJPEGB64, testPNG2B64)
		}))
		defer server.Close()

		batchDir := filepath.Join(dir, "upscaled") + string(os.PathSeparator)
		args := append(plainArgs(server.URL), "image", "--task", "upscale", "-i", inA, "-i", inB, "--image-size", "2K", "--out", batchDir)
		res := runCLIInDir(t, t.TempDir(), dir, nil, args...)
		if res.err != nil {
			t.Fatalf("upscale batch failed: %v\nstderr: %s", res.err, res.stderr)
		}
		lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
		if len(lines) != 2 {
			t.Fatalf("stdout lines = %q, want 2 paths", res.stdout)
		}
		if !strings.HasSuffix(lines[0], "-1.jpg") || !strings.HasSuffix(lines[1], "-2.png") {
			t.Errorf("paths = %v, want *-1.jpg and *-2.png preserving order and MIME", lines)
		}
		for _, p := range lines {
			if info, err := os.Stat(p); err != nil || info.Size() == 0 {
				t.Errorf("missing or empty %s: err=%v", p, err)
			}
		}
	})

	t.Run("previous-interaction-id-no-input", func(t *testing.T) {
		var captured []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			captured, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"int-up-3","status":"completed","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
		}))
		defer server.Close()

		outPath := filepath.Join(dir, "prev-8k.png")
		args := append(plainArgs(server.URL), "image", "--task", "upscale", "--previous-interaction-id", "v1_prev", "--image-size", "8K", "--out", outPath)
		res := runCLIInDir(t, t.TempDir(), dir, nil, args...)
		if res.err != nil {
			t.Fatalf("multi-turn upscale failed: %v\nstderr: %s", res.err, res.stderr)
		}
		var sent map[string]any
		_ = json.Unmarshal(captured, &sent)
		if _, hasInput := sent["input"]; hasInput {
			t.Errorf("multi-turn upscale must omit input, got %#v", sent["input"])
		}
		if sent["previous_interaction_id"] != "v1_prev" {
			t.Errorf("previous_interaction_id = %v, want v1_prev", sent["previous_interaction_id"])
		}
		gc, _ := sent["generation_config"].(map[string]any)
		ic, _ := gc["image_config"].(map[string]any)
		if ic["task"] != "upscale" {
			t.Errorf("image_config = %#v, want task=upscale", ic)
		}
	})
}

// TestImageMultiLayerAndSVGLayering verifies that raster layer decomposition
// (3-6 layers in z-order) and editable SVG layering (image/svg+xml + flattened
// image/png preview) save every artifact with accurate extensions and envelopes,
// while skipping echoed user_input and interim thought images.
func TestImageMultiLayerAndSVGLayering(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("layer-decomposition-with-thought-and-user-echo", func(t *testing.T) {
		layer0 := base64.StdEncoding.EncodeToString([]byte("layer-0-opaque-bg"))
		layer1 := base64.StdEncoding.EncodeToString([]byte("layer-1-midground-rgba"))
		layer2 := base64.StdEncoding.EncodeToString([]byte("layer-2-foreground-rgba"))
		thoughtImg := base64.StdEncoding.EncodeToString([]byte("interim-thought"))
		userImg := base64.StdEncoding.EncodeToString([]byte("echoed-user"))

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"int-layers","status":"completed","steps":[`+
				`{"type":"user_input","content":[{"type":"image","mime_type":"image/png","data":%q}]},`+
				`{"type":"thought","content":[{"type":"image","mime_type":"image/png","data":%q}]},`+
				`{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]},`+
				`{"type":"processing_call","id":"p1"},`+
				`{"type":"processing_result","call_id":"p1"},`+
				`{"type":"model_output","content":[{"type":"text","text":"Layers:"},{"type":"image","mime_type":"image/png","data":%q},{"type":"image","mime_type":"image/png","data":%q}]}]}`,
				userImg, thoughtImg, layer0, layer1, layer2)
		}))
		defer server.Close()

		stemOut := filepath.Join(dir, "layers", "poster.png")
		args := append(plainArgs(server.URL), "image", "decompose into 3 layers", "--output-mime-type", "image/png", "--out", stemOut)
		res := runCLIInDir(t, t.TempDir(), dir, nil, args...)
		if res.err != nil {
			t.Fatalf("layer decomposition failed: %v\nstderr: %s", res.err, res.stderr)
		}
		lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
		wantPaths := []string{
			filepath.Join(dir, "layers", "poster-1.png"),
			filepath.Join(dir, "layers", "poster-2.png"),
			filepath.Join(dir, "layers", "poster-3.png"),
		}
		wantContents := []string{"layer-0-opaque-bg", "layer-1-midground-rgba", "layer-2-foreground-rgba"}
		if len(lines) != 3 {
			t.Fatalf("stdout = %q, want 3 lines", res.stdout)
		}
		for i := range wantPaths {
			if lines[i] != wantPaths[i] {
				t.Errorf("line[%d] = %q, want %q", i, lines[i], wantPaths[i])
			}
			got, readErr := os.ReadFile(wantPaths[i])
			if readErr != nil || string(got) != wantContents[i] {
				t.Errorf("file[%d] = %q (err=%v), want %q", i, string(got), readErr, wantContents[i])
			}
		}

		// Structured JSON envelope reports primary path + paths + artifacts + count,
		// and keeps stderr silent.
		jsonArgs := append(plainArgs(server.URL), "image", "decompose into 3 layers", "--out", stemOut, "-o", "json")
		jsonRes := runCLIInDir(t, t.TempDir(), dir, nil, jsonArgs...)
		if jsonRes.err != nil {
			t.Fatalf("layer decomposition -o json failed: %v\nstderr: %s", jsonRes.err, jsonRes.stderr)
		}
		if jsonRes.stderr != "" {
			t.Errorf("machine-mode stderr must be empty, got %q", jsonRes.stderr)
		}
		var env struct {
			Path       string   `json:"path"`
			Paths      []string `json:"paths"`
			Count      int      `json:"count"`
			Kind       string   `json:"kind"`
			MimeType   string   `json:"mime_type"`
			ResponseID string   `json:"response_id"`
			Status     string   `json:"status"`
			Artifacts  []struct {
				Path      string `json:"path"`
				MimeType  string `json:"mime_type"`
				SizeBytes int    `json:"size_bytes"`
			} `json:"artifacts"`
		}
		if err := json.Unmarshal([]byte(jsonRes.stdout), &env); err != nil {
			t.Fatalf("decode envelope: %v\n%s", err, jsonRes.stdout)
		}
		if env.Path != wantPaths[0] || env.Count != 3 || len(env.Paths) != 3 || len(env.Artifacts) != 3 || env.Kind != "image" || env.ResponseID != "int-layers" || env.Status != "completed" {
			t.Errorf("envelope = %+v", env)
		}
	})

	t.Run("svg-layering-saves-svg-and-preview-png", func(t *testing.T) {
		const svgPayload = `<svg xmlns="http://www.w3.org/2000/svg" viewBox="0 0 100 100"><g id="bg"><rect width="100" height="100" fill="#fff"/></g></svg>`
		svgB64 := base64.StdEncoding.EncodeToString([]byte(svgPayload))
		var captured []byte
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			captured, _ = io.ReadAll(r.Body)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"int-svg","status":"completed","steps":[{"type":"model_output","content":[`+
				`{"type":"image","mime_type":"image/svg+xml","data":%q},`+
				`{"type":"image","mime_type":"image/png","data":%q}]}]}`, svgB64, testPNG1B64)
		}))
		defer server.Close()

		svgOut := filepath.Join(dir, "svg", "kyoto.svg")
		wantPreview := filepath.Join(dir, "svg", "kyoto-preview.png")
		args := append(plainArgs(server.URL), "image", "Kyoto travel poster", "--task", "svg_layering", "--aspect-ratio", "3:4", "--thinking-level", "high", "--out", svgOut)
		res := runCLIInDir(t, t.TempDir(), dir, nil, args...)
		if res.err != nil {
			t.Fatalf("svg_layering failed: %v\nstderr: %s", res.err, res.stderr)
		}
		var sent map[string]any
		_ = json.Unmarshal(captured, &sent)
		gc, _ := sent["generation_config"].(map[string]any)
		ic, _ := gc["image_config"].(map[string]any)
		if ic["task"] != "svg_layering" || gc["thinking_level"] != "high" {
			t.Errorf("generation_config = %#v", gc)
		}

		lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
		if len(lines) != 2 || lines[0] != svgOut || lines[1] != wantPreview {
			t.Fatalf("stdout lines = %v, want [%s %s]", lines, svgOut, wantPreview)
		}
		gotSVG, err := os.ReadFile(svgOut)
		if err != nil || string(gotSVG) != svgPayload {
			t.Errorf("svg file = %q (err=%v), want exact SVG payload", string(gotSVG), err)
		}
		gotPNG, err := os.ReadFile(wantPreview)
		if err != nil || len(gotPNG) != 69 {
			t.Errorf("preview png len=%d err=%v, want 69-byte PNG", len(gotPNG), err)
		}

		// --jq .path returns the primary SVG path, not the flat preview.
		jqArgs := append(plainArgs(server.URL), "image", "Kyoto travel poster", "--task", "svg_layering", "--out", filepath.Join(dir, "svg", "card.png"), "--jq", ".path")
		jqRes := runCLIInDir(t, t.TempDir(), dir, nil, jqArgs...)
		if jqRes.err != nil {
			t.Fatalf("svg_layering --jq failed: %v\nstderr: %s", jqRes.err, jqRes.stderr)
		}
		if got := strings.TrimSpace(jqRes.stdout); got != filepath.Join(dir, "svg", "card.svg") {
			t.Errorf("--jq .path = %q, want primary .svg path", got)
		}
	})

	t.Run("ignores-non-model-output-images-when-no-output-image", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"int-noimg","status":"completed","steps":[`+
				`{"type":"thought","content":[{"type":"image","mime_type":"image/png","data":%q}]},`+
				`{"type":"model_output","content":[{"type":"text","text":"Sorry"}]}]}`, testPNG1B64)
		}))
		defer server.Close()

		emptyDir := t.TempDir()
		args := append(baseArgs(server.URL), "image", "a lighthouse")
		res := runCLIInDir(t, t.TempDir(), emptyDir, nil, args...)
		if code := exitCode(t, res); code != 1 {
			t.Fatalf("exit code = %d, want 1\nstderr: %s", code, res.stderr)
		}
		if !strings.Contains(res.stderr, "no image content to write") {
			t.Errorf("stderr = %q, want missing image error", res.stderr)
		}
		if entries, _ := os.ReadDir(emptyDir); len(entries) != 0 {
			t.Errorf("wrote files on thought-only image response: %v", entries)
		}
	})
}

// TestImageMaskedEditing verifies base_image + mask annotations across single
// input, input + style reference, multi-turn --previous-interaction-id, and
// remote files/<id> masks.
func TestImageMaskedEditing(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	baseJPG := writeTinyJPEG(t, dir, "room.jpg")
	refPNG := writeTinyPNG(t, dir, "fabric.png", testPNG1B64)
	maskPNG := writeTinyPNG(t, dir, "mask.png", testPNG2B64)

	var captured []byte
	var remoteMaskMIME atomic.Value
	remoteMaskMIME.Store("image/png")

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if r.Method == http.MethodGet && r.URL.Path == "/v1beta/files/mask123" {
			mime := remoteMaskMIME.Load().(string)
			fmt.Fprintf(w, `{"name":"files/mask123","uri":"https://generativelanguage.googleapis.com/v1beta/files/mask123","mimeType":%q,"state":"ACTIVE"}`, mime)
			return
		}
		captured, _ = io.ReadAll(r.Body)
		fmt.Fprintf(w, `{"id":"int-mask","status":"completed","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
	}))
	defer server.Close()

	refTypeOf := func(block map[string]any) string {
		anns, _ := block["annotations"].([]any)
		if len(anns) == 0 {
			return ""
		}
		m, _ := anns[0].(map[string]any)
		if m["type"] != "image_metadata" {
			return "bad:" + fmt.Sprint(m["type"])
		}
		s, _ := m["reference_type"].(string)
		return s
	}

	// 1. Base image + unannotated reference image + PNG mask + prompt.
	outPath := filepath.Join(dir, "edited.png")
	args := append(baseArgs(server.URL),
		"image", "replace the sofa using this fabric",
		"-i", baseJPG,
		"-i", refPNG,
		"--mask", maskPNG,
		"--image-size", "2K",
		"--out", outPath,
	)
	res := runCLIInDir(t, t.TempDir(), dir, nil, args...)
	if res.err != nil {
		t.Fatalf("masked edit failed: %v\nstderr: %s", res.err, res.stderr)
	}
	var sent map[string]any
	_ = json.Unmarshal(captured, &sent)
	steps, _ := sent["input"].([]any)
	content, _ := steps[0].(map[string]any)["content"].([]any)
	if len(content) != 4 {
		t.Fatalf("content len = %d, want 4 (base, ref, mask, text): %#v", len(content), content)
	}
	if got := refTypeOf(content[0].(map[string]any)); got != "base_image" {
		t.Errorf("content[0] ref_type = %q, want base_image", got)
	}
	if got := refTypeOf(content[1].(map[string]any)); got != "" {
		t.Errorf("content[1] ref_type = %q, want unannotated reference image", got)
	}
	if got := refTypeOf(content[2].(map[string]any)); got != "mask" {
		t.Errorf("content[2] ref_type = %q, want mask", got)
	}
	if content[3].(map[string]any)["type"] != "text" {
		t.Errorf("content[3] = %#v, want text prompt", content[3])
	}

	// 2. Multi-turn mask-only edit with --previous-interaction-id and remote files/<id> mask.
	args2 := append(baseArgs(server.URL),
		"image", "add gold rivets",
		"--previous-interaction-id", "v1_prev",
		"--mask", "files/mask123",
		"--out", outPath,
	)
	res2 := runCLIInDir(t, t.TempDir(), dir, nil, args2...)
	if res2.err != nil {
		t.Fatalf("multi-turn remote masked edit failed: %v\nstderr: %s", res2.err, res2.stderr)
	}
	var sent2 map[string]any
	_ = json.Unmarshal(captured, &sent2)
	content2 := sent2["input"].([]any)[0].(map[string]any)["content"].([]any)
	if len(content2) != 2 || refTypeOf(content2[0].(map[string]any)) != "mask" {
		t.Errorf("multi-turn mask content = %#v, want [mask, text]", content2)
	}

	// 3. Remote non-PNG mask fails with exit code 2.
	remoteMaskMIME.Store("image/jpeg")
	res3 := runCLIInDir(t, t.TempDir(), dir, nil, args2...)
	if code := exitCode(t, res3); code != 2 || !strings.Contains(res3.stderr, "lossless PNG") {
		t.Errorf("remote JPEG mask exit=%d stderr=%q, want exit 2 mentioning lossless PNG", code, res3.stderr)
	}
}

// TestImageNanoBanana3ValidationGuards checks that invalid flag combinations
// fail locally with exit code 2 before issuing any API call.
func TestImageNanoBanana3ValidationGuards(t *testing.T) {
	dir := t.TempDir()
	basePNG := writeTinyPNG(t, dir, "base.png", testPNG1B64)
	maskPNG := writeTinyPNG(t, dir, "mask.png", testPNG2B64)
	maskJPG := writeTinyJPEG(t, dir, "mask.jpg")
	fakePNG := writeTinyJPEG(t, dir, "misnamed.png")
	noteTXT := filepath.Join(dir, "note.txt")
	_ = os.WriteFile(noteTXT, []byte("hello"), 0o600)

	var hits atomic.Int32
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprintf(w, `{"id":"int-ok","status":"completed","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
	}))
	defer server.Close()

	cases := []struct {
		name string
		args []string
		want string
	}{
		{"bad-background", []string{"image", "cat", "--background", "blur"}, "invalid --background"},
		{"transparent-with-jpeg", []string{"image", "cat", "--background", "transparent", "--output-mime-type", "image/jpeg"}, "transparent background requires PNG"},
		{"bad-task-hyphen", []string{"image", "cat", "--task", "svg-layering"}, "svg_layering"},
		{"auto-image-size", []string{"image", "cat", "--image-size", "auto"}, "Omit --image-size"},
		{"zero-wxh-image-size", []string{"image", "cat", "--image-size", "0x512"}, "positive integers"},
		{"wxh-flag-with-aspect-ratio", []string{"image", "cat", "--image-size", "1800x1350", "--aspect-ratio", "16:9"}, "\"<width>x<height>\""},
		{"custom-wxh-body-with-aspect-ratio", []string{"image", "cat", "--aspect-ratio", "16:9", "--body", `{"generation_config":{"image_config":{"image_size":"1280x720"}}}`}, "\"<width>x<height>\""},
		{"bad-thinking-level", []string{"image", "cat", "--thinking-level", "turbo"}, "invalid --thinking-level"},
		{"bad-input-resolution", []string{"image", "cat", "-i", basePNG, "--input-resolution", "super"}, "expected low, medium, high, or ultra_high"},
		{"input-resolution-without-input", []string{"image", "cat", "--input-resolution", "ultra_high"}, "--input-resolution requires --input"},
		{"input-resolution-text-only-input", []string{"image", "cat", "-i", noteTXT, "--input-resolution", "high"}, "none of the provided --input sources is an image or video"},
		{"bare-resolution-rejected", []string{"image", "cat", "-i", basePNG, "--resolution", "high"}, "unknown flag: --resolution"},
		{"upscale-with-prompt", []string{"image", "sharpen", "--task", "upscale", "-i", basePNG}, "does not accept a text prompt"},
		{"upscale-no-source", []string{"image", "--task", "upscale", "--image-size", "4K"}, "requires --input image(s) or --previous-interaction-id"},
		{"upscale-with-mask", []string{"image", "--task", "upscale", "-i", basePNG, "--mask", maskPNG}, "--mask cannot be combined with --task upscale"},
		{"upscale-with-text-file", []string{"image", "--task", "upscale", "-i", noteTXT}, "only image inputs are accepted"},
		{"bad-search", []string{"image", "cat", "--search", "news"}, "expected web, image, or web,image"},
		{"svg-layering-no-prompt", []string{"image", "--task", "svg_layering"}, "missing required argument <prompt>"},
		{"empty-body", []string{"image", "--body", ""}, "cannot be empty"},
		{"whitespace-body", []string{"image", "--body", "   ", "--task", "upscale", "-i", basePNG}, "cannot be empty"},
		{"empty-object-body", []string{"image", "--body", "{}"}, "has no \"input\""},
		{"mask-whitespace-prompt", []string{"image", "   ", "-i", basePNG, "--mask", maskPNG}, "requires a prompt"},
		{"mask-first-input-non-image-before-remote", []string{"image", "edit", "-i", noteTXT, "--mask", "files/mask123"}, "only image inputs are accepted"},
		{"mask-no-base", []string{"image", "edit", "--mask", maskPNG}, "requires a base image"},
		{"mask-no-prompt", []string{"image", "-i", basePNG, "--mask", maskPNG}, "requires a prompt"},
		{"mask-jpeg-ext", []string{"image", "edit", "-i", basePNG, "--mask", maskJPG}, "lossless PNG"},
		{"mask-jpeg-bytes-in-png", []string{"image", "edit", "-i", basePNG, "--mask", fakePNG}, "valid PNG header"},
		{"dup-task-in-body", []string{"image", "--task", "upscale", "-i", basePNG, "--body", `{"generation_config":{"image_config":{"task":"upscale"}}}`}, "cannot specify both --task"},
		{"dup-thinking-in-body", []string{"image", "cat", "--thinking-level", "high", "--body", `{"generation_config":{"thinking_level":"medium"}}`}, "cannot specify both --thinking-level"},
		{"dup-search-in-body", []string{"image", "cat", "--search", "web", "--body", `{"tools":[{"type":"google_search"}]}`}, "existing \"google_search\" tool"},
		{"dup-tier-size-vs-image-config", []string{"image", "cat", "--image-size", "2K", "--body", `{"generation_config":{"image_config":{"image_size":"1800x1350"}}}`}, "cannot specify both --image-size and \"generation_config.image_config.image_size\""},
		{"dup-wxh-size-vs-image-config", []string{"image", "cat", "--image-size", "1800x1350", "--body", `{"generation_config":{"image_config":{"image_size":"1280x720"}}}`}, "cannot specify both --image-size and \"generation_config.image_config.image_size\""},
		{"dup-wxh-size-vs-response-format", []string{"image", "cat", "--image-size", "1800x1350", "--body", `{"response_format":{"type":"image","image_size":"2K"}}`}, "cannot specify both --image-size and \"response_format.image_size\""},
		{"dup-wxh-size-vs-array-response-format", []string{"image", "cat", "--image-size", "1800x1350", "--body", `{"response_format":[{"type":"text"},{"type":"image","image_size":"2K"}]}`}, "cannot specify both --image-size and \"response_format.image_size\""},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			args := []string{"--server-url", server.URL, "--api-version", "v1beta", "--no-interactive", "--no-retries", "--color", "never", "--api-key", "test"}
			args = append(args, tc.args...)
			res := runCLI(t, t.TempDir(), nil, args...)
			if code := exitCode(t, res); code != 2 {
				t.Fatalf("exit code = %d, want 2\nstdout: %s\nstderr: %s", code, res.stdout, res.stderr)
			}
			if !strings.Contains(res.stderr, tc.want) {
				t.Errorf("stderr = %q, want substring %q", res.stderr, tc.want)
			}
		})
	}
	if hits.Load() != 0 {
		t.Errorf("server received %d requests across local validation cases, want 0", hits.Load())
	}

	// API-version and per-model/task capability policy is intentionally left to
	// the server so existing CLI builds work as models and v1 gain features.
	okDir := t.TempDir()
	for _, passArgs := range [][]string{
		append(baseArgs(server.URL), "image", "icon", "-m", "gemini-3.1-flash-image", "--image-size", "512"),
		append(baseArgs(server.URL), "image", "icon", "-m", "gemini-3-pro-image", "--thinking-level", "low"),
		append(baseArgs(server.URL), "image", "badge", "--task", "svg_layering", "--thinking-level", "minimal", "--body", `{"tools":[{"type":"function","name":"noop","description":"noop"}]}`),
		append(baseArgs(server.URL), "image", "edit", "-i", basePNG, "--mask", maskPNG, "--image-size", "4K"),
		{"--server-url", server.URL, "--api-version", "v1", "--no-interactive", "--no-retries", "--color", "never", "--api-key", "test", "image", "cat", "--background", "transparent", "--image-size", "8K", "-o", "json"},
	} {
		if okRes := runCLIInDir(t, t.TempDir(), okDir, nil, passArgs...); okRes.err != nil {
			t.Fatalf("forward-compat pass-through %v failed: %v\nstderr: %s", passArgs, okRes.err, okRes.stderr)
		}
	}
}

// TestImageMultiArtifactEdgeCases exercises URI-delivered multi-image downloads
// (auth header forwarding, cross-origin stripping, failure rollback), atomic
// overwrite rollback preserving pre-existing files, two-hop continuation merging
// across multiple layers, trailing thought-image filtering, 10-image zero-padded
// numbering, dotfile --out stems, yaml/toon/agent-mode/--jq "" formatting,
// extensionless PNG masks, --stdin/piped JSON, stateless multi-turn histories,
// and --dry-run untyped files/<id> previews.
func TestImageMultiArtifactEdgeCases(t *testing.T) {
	t.Run("uri-multi-download-auth-and-rollback", func(t *testing.T) {
		var crossOriginSawKey atomic.Bool
		otherOrigin := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Header.Get("X-Goog-Api-Key") != "" {
				crossOriginSawKey.Store(true)
			}
			if r.URL.Path == "/bad" {
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte("<html>login</html>"))
				return
			}
			w.Header().Set("Content-Type", "image/png")
			raw, _ := base64.StdEncoding.DecodeString(testPNG2B64)
			_, _ = w.Write(raw)
		}))
		defer otherOrigin.Close()

		var sameOriginSawKey atomic.Bool
		var failSecond atomic.Bool
		var apiSrv *httptest.Server
		apiSrv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/same.png":
				if r.Header.Get("X-Goog-Api-Key") == "secret-key" {
					sameOriginSawKey.Store(true)
				}
				w.Header().Set("Content-Type", "image/png")
				raw, _ := base64.StdEncoding.DecodeString(testPNG1B64)
				_, _ = w.Write(raw)
			case "/redir":
				target := otherOrigin.URL + "/ok.png"
				if failSecond.Load() {
					target = otherOrigin.URL + "/bad"
				}
				http.Redirect(w, r, target, http.StatusFound)
			default:
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"id":"int-uri","status":"completed","steps":[{"type":"model_output","content":[`+
					`{"type":"image","uri":"%s/same.png"},`+
					`{"type":"image","uri":"%s/redir"}]}]}`, apiSrv.URL, apiSrv.URL)
			}
		}))
		defer apiSrv.Close()

		dir, _ := filepath.EvalSymlinks(t.TempDir())
		args := []string{"--server-url", apiSrv.URL, "--api-version", "v1beta", "--no-interactive", "--no-retries", "--color", "never", "--api-key", "secret-key", "image", "two cutouts"}
		res := runCLIInDir(t, t.TempDir(), dir, nil, args...)
		if res.err != nil {
			t.Fatalf("multi-URI download failed: %v\nstderr: %s", res.err, res.stderr)
		}
		if !sameOriginSawKey.Load() {
			t.Error("same-origin URI download did not forward X-Goog-Api-Key")
		}
		if crossOriginSawKey.Load() {
			t.Error("cross-origin redirect leaked X-Goog-Api-Key")
		}
		if lines := strings.Split(strings.TrimSpace(res.stdout), "\n"); len(lines) != 2 {
			t.Errorf("stdout lines = %v, want 2", lines)
		}

		// When image 2 fails Content-Type verification, zero files or newly
		// created subdirectories are left behind.
		failSecond.Store(true)
		failDir := filepath.Join(t.TempDir(), "should-not-remain") + string(os.PathSeparator)
		failArgs := append(append([]string{}, args...), "--out", failDir)
		failRes := runCLIInDir(t, t.TempDir(), t.TempDir(), nil, failArgs...)
		if code := exitCode(t, failRes); code != 1 || !strings.Contains(failRes.stderr, "text/html") {
			t.Fatalf("expected exit 1 on text/html URI, got %d stderr=%q", code, failRes.stderr)
		}
		if _, statErr := os.Stat(strings.TrimSuffix(failDir, string(os.PathSeparator))); !os.IsNotExist(statErr) {
			t.Errorf("failed batch left created directory behind: statErr=%v", statErr)
		}
	})

	t.Run("overwrite-rollback-preserves-existing-file", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"int-rb","status":"completed","steps":[{"type":"model_output","content":[`+
				`{"type":"image","mime_type":"image/png","data":%q},`+
				`{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64, testPNG2B64)
		}))
		defer server.Close()

		dir := t.TempDir()
		existing1 := filepath.Join(dir, "layer-1.png")
		blockingDir2 := filepath.Join(dir, "layer-2.png")
		if err := os.WriteFile(existing1, []byte("original-layer-1"), 0o644); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(blockingDir2, 0o755); err != nil {
			t.Fatal(err)
		}

		res := runCLIInDir(t, t.TempDir(), dir, nil, append(plainArgs(server.URL), "image", "split", "--out", filepath.Join(dir, "layer.png"))...)
		if code := exitCode(t, res); code != 1 {
			t.Fatalf("exit = %d, want 1\nstderr: %s", code, res.stderr)
		}
		got, err := os.ReadFile(existing1)
		if err != nil || string(got) != "original-layer-1" {
			t.Errorf("existing layer-1.png corrupted: got %q err=%v", string(got), err)
		}
	})

	t.Run("continuation-merges-multi-image-hops-and-filters-thoughts", func(t *testing.T) {
		var hop atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hop.Add(1)
			w.Header().Set("Content-Type", "application/json")
			if n == 1 {
				fmt.Fprintf(w, `{"id":"hop-1","status":"requires_continuation","continuation_token":"ct-1","steps":[`+
					`{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
				return
			}
			fmt.Fprintf(w, `{"id":"hop-2","status":"completed","steps":[`+
				`{"type":"user_input","content":[{"type":"image","mime_type":"image/png","data":%q}]},`+
				`{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]},`+
				`{"type":"thought","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`,
				testJPEGB64, testPNG2B64, testJPEGB64)
		}))
		defer server.Close()

		dir, _ := filepath.EvalSymlinks(t.TempDir())
		res := runCLIInDir(t, t.TempDir(), dir, nil, append(plainArgs(server.URL), "image", "decompose", "--out", filepath.Join(dir, "hop.png"))...)
		if res.err != nil {
			t.Fatalf("continued multi-image failed: %v\nstderr: %s", res.err, res.stderr)
		}
		lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
		if len(lines) != 2 || hop.Load() != 2 {
			t.Fatalf("hops=%d lines=%v, want 2 hops and 2 files", hop.Load(), lines)
		}
		if b1, _ := os.ReadFile(lines[0]); len(b1) != 69 {
			t.Errorf("hop 1 image len=%d, want 69", len(b1))
		}
		if b2, _ := os.ReadFile(lines[1]); len(b2) != 68 {
			t.Errorf("hop 2 image len=%d, want 68", len(b2))
		}
		if !strings.Contains(res.stderr, "Continued across 2 responses.") {
			t.Errorf("pretty stderr = %q, want continuation summary", res.stderr)
		}
	})

	t.Run("ten-images-zero-padded-dotfile-and-formats", func(t *testing.T) {
		var parts []string
		for i := 0; i < 10; i++ {
			parts = append(parts, fmt.Sprintf(`{"type":"image","mime_type":"image/png","data":%q}`, testPNG1B64))
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"int-10","status":"completed","steps":[{"type":"model_output","content":[%s]}]}`, strings.Join(parts, ","))
		}))
		defer server.Close()

		dir, _ := filepath.EvalSymlinks(t.TempDir())
		// --out .png keeps ".png" as stem rather than empty "-01.png"; --jq "" prints bare paths.
		res := runCLIInDir(t, t.TempDir(), dir, nil, append(plainArgs(server.URL), "image", "ten icons", "--out", filepath.Join(dir, ".png"), "--jq", "")...)
		if res.err != nil {
			t.Fatalf("ten-image run failed: %v\nstderr: %s", res.err, res.stderr)
		}
		lines := strings.Split(strings.TrimSpace(res.stdout), "\n")
		if len(lines) != 10 || filepath.Base(lines[0]) != ".png-01.png" || filepath.Base(lines[9]) != ".png-10.png" {
			t.Fatalf("got %d lines: first=%q last=%q", len(lines), lines[0], lines[len(lines)-1])
		}

		for _, fmtFlag := range [][]string{{"-o", "yaml"}, {"-o", "toon"}, {"--agent-mode"}} {
			args := append(append(plainArgs(server.URL), "image", "ten icons", "--out", dir), fmtFlag...)
			fRes := runCLIInDir(t, t.TempDir(), dir, nil, args...)
			if fRes.err != nil {
				t.Fatalf("format %v failed: %v\nstderr: %s", fmtFlag, fRes.err, fRes.stderr)
			}
			if !strings.Contains(fRes.stdout, "count") || fRes.stderr != "" {
				t.Errorf("format %v stdout=%q stderr=%q", fmtFlag, fRes.stdout, fRes.stderr)
			}
		}
	})

	t.Run("extensionless-mask-stdin-piped-body-stateless-and-dryrun", func(t *testing.T) {
		dir, _ := filepath.EvalSymlinks(t.TempDir())
		extlessMask := writeTinyPNG(t, dir, "tmp-mask-no-ext", testPNG2B64)

		var lastBody map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &lastBody)
			w.Header().Set("Content-Type", "application/json")
			// Include a trailing thought image after a single model_output image.
			fmt.Fprintf(w, `{"id":"int-st","status":"completed","steps":[`+
				`{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]},`+
				`{"type":"thought","content":[{"type":"image","mime_type":"image/jpeg","data":%q}]}]}`,
				testPNG1B64, testJPEGB64)
		}))
		defer server.Close()

		// 1. Piped JSON body carrying base image + text, combined with extensionless --mask.
		pipedBody := fmt.Sprintf(`{"input":[{"type":"image","mime_type":"image/png","data":%q},{"type":"text","text":"swap center"}]}`, testPNG1B64)
		outPath := filepath.Join(dir, "masked.png")
		res1 := runCLIWithStdin(t, t.TempDir(), nil, pipedBody,
			append(plainArgs(server.URL), "image", "--mask", extlessMask, "--out", outPath)...)
		if res1.err != nil {
			t.Fatalf("piped body + extensionless mask failed: %v\nstderr: %s", res1.err, res1.stderr)
		}
		// Must save the 69-byte model_output PNG, not the trailing thought JPEG.
		if data, err := os.ReadFile(outPath); err != nil || len(data) != 69 {
			t.Errorf("written len=%d err=%v, want 69-byte model_output PNG", len(data), err)
		}
		content1 := lastBody["input"].([]any)[0].(map[string]any)["content"].([]any)
		if len(content1) != 3 {
			t.Fatalf("merged content len=%d, want 3: %#v", len(content1), content1)
		}

		// 2. Stateless multi-turn upscale ([user_input, model_output(image)]) via --body.
		statelessHistory := fmt.Sprintf(`{"input":[{"type":"user_input","content":[{"type":"text","text":"draw"}]},{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
		res2 := runCLI(t, t.TempDir(), nil, append(plainArgs(server.URL), "image", "--task", "upscale", "--image-size", "4K", "--body", statelessHistory, "--out", outPath)...)
		if res2.err != nil {
			t.Fatalf("stateless multi-turn upscale failed: %v\nstderr: %s", res2.err, res2.stderr)
		}

		// 3. --stdin prompt combined with --task svg_layering.
		res3 := runCLIWithStdin(t, t.TempDir(), nil, "minimal badge logo",
			append(plainArgs(server.URL), "image", "--stdin", "--task", "svg_layering", "--out", outPath)...)
		if res3.err != nil {
			t.Fatalf("--stdin + --task svg_layering failed: %v\nstderr: %s", res3.err, res3.stderr)
		}

		// 4. --dry-run with untyped files/<id> in --task upscale and --mask.
		dryUp := runCLI(t, t.TempDir(), nil, append(plainArgs(server.URL), "image", "--dry-run", "--task", "upscale", "--body", `{"input":[{"type":"document","uri":"files/abc123"}]}`)...)
		if dryUp.err != nil {
			t.Fatalf("dry-run upscale files/<id> in --body failed: %v\nstderr: %s", dryUp.err, dryUp.stderr)
		}
		dryMask := runCLI(t, t.TempDir(), nil, append(plainArgs(server.URL), "image", "--dry-run", "replace roof", "-i", "files/base123", "--mask", "files/mask123")...)
		if dryMask.err != nil {
			t.Fatalf("dry-run mask files/<id> failed: %v\nstderr: %s", dryMask.err, dryMask.stderr)
		}

		// 5. In-process NUL-byte --out rejection (OS execve rejects NUL in argv,
		// while in-process callers and interactive prompts can supply it).
		clearAgentModeEnvironment(t)
		_, nulStderr, nulErr := executeInteractive(t, &scriptedPrompter{t: t},
			"--no-interactive", "--api-key", "k", "--server-url", server.URL, "--api-version", "v1beta", "--color", "never",
			"image", "cat", "--out", "bad\x00name.png")
		if nulErr == nil || !strings.Contains(nulStderr, "contains NUL byte") {
			t.Errorf("NUL --out err=%v stderr=%q, want validation error mentioning NUL byte", nulErr, nulStderr)
		}

		// 6. Interactive --task svg_layering still prompts for <prompt>.
		svgOut := filepath.Join(dir, "interactive.svg")
		prompter := &scriptedPrompter{t: t, answers: map[string][]string{"arg:prompt": {"minimal badge"}, "flag:out": {svgOut}}}
		iStdout, iStderr, iErr := executeInteractive(t, prompter,
			"--interactive", "--api-key", "k", "--server-url", server.URL, "--api-version", "v1beta", "--no-retries", "--color", "never",
			"image", "--task", "svg_layering")
		if iErr != nil {
			t.Fatalf("interactive svg_layering failed: %v\nstderr: %s", iErr, iStderr)
		}
		if strings.TrimSpace(iStdout) != svgOut {
			t.Errorf("interactive svg_layering stdout = %q, want %q", iStdout, svgOut)
		}
	})
}

// TestAgentRunPreservesNanoBanana3BodyFields verifies that raw "agent run --body"
// requests preserve generation_config.image_config.task, response_format
// background/8K/image/png, and ImageContent.annotations on the wire without
// dropping nested keys.
func TestAgentRunPreservesNanoBanana3BodyFields(t *testing.T) {
	body := `{
		"model": "gemini-nano-banana-3",
		"stream": false,
		"input": [{
			"type": "user_input",
			"content": [
				{"type": "image", "mime_type": "image/png", "data": "` + testPNG1B64 + `", "annotations": [{"type": "image_metadata", "reference_type": "base_image"}]},
				{"type": "image", "mime_type": "image/png", "data": "` + testPNG2B64 + `", "annotations": [{"type": "image_metadata", "reference_type": "mask"}]},
				{"type": "text", "text": "replace with tree"}
			]
		}],
		"generation_config": {"image_config": {"task": "svg_layering"}, "thinking_level": "high"},
		"response_format": {"type": "image", "background": "transparent", "mime_type": "image/png", "image_size": "8K"}
	}`
	res := runCLI(t, t.TempDir(), nil, "--no-interactive", "--color", "never", "--api-key", "test", "agent", "run", "--dry-run", "-o", "json", "--body", body)
	if res.err != nil {
		t.Fatalf("agent run --dry-run failed: %v\nstderr: %s", res.err, res.stderr)
	}
	var preview struct {
		Request struct {
			Body map[string]any `json:"body"`
		} `json:"request"`
	}
	if err := json.Unmarshal([]byte(res.stdout), &preview); err != nil {
		t.Fatalf("decode dry-run json: %v\n%s", err, res.stdout)
	}
	gc, _ := preview.Request.Body["generation_config"].(map[string]any)
	ic, _ := gc["image_config"].(map[string]any)
	if ic["task"] != "svg_layering" {
		t.Errorf("agent run dropped image_config.task: %#v", preview.Request.Body)
	}
	rf, _ := preview.Request.Body["response_format"].(map[string]any)
	if rf["background"] != "transparent" || rf["mime_type"] != "image/png" || rf["image_size"] != "8K" {
		t.Errorf("agent run response_format = %#v", rf)
	}
	content := preview.Request.Body["input"].([]any)[0].(map[string]any)["content"].([]any)
	for idx, wantRef := range []string{"base_image", "mask"} {
		anns, _ := content[idx].(map[string]any)["annotations"].([]any)
		if len(anns) != 1 || anns[0].(map[string]any)["reference_type"] != wantRef {
			t.Errorf("agent run dropped content[%d].annotations (want %s): %#v", idx, wantRef, content[idx])
		}
	}
}

// TestImageExactPixelSizeAndInputResolution covers --image-size WxH routing to
// generation_config.image_config.image_size, --input-resolution on image and
// video inputs (leaving masks and text untouched), and the 2-step 8K upscale hint.
func TestImageExactPixelSizeAndInputResolution(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	inPNG := writeTinyPNG(t, dir, "chart.png", testPNG1B64)
	maskPNG := writeTinyPNG(t, dir, "mask.png", testPNG2B64)
	inMP4 := filepath.Join(dir, "clip.mp4")
	if err := os.WriteFile(inMP4, []byte("fake-mp4-bytes"), 0o600); err != nil {
		t.Fatal(err)
	}
	noteTXT := filepath.Join(dir, "spec.txt")
	if err := os.WriteFile(noteTXT, []byte("brand colors"), 0o600); err != nil {
		t.Fatal(err)
	}

	var captured map[string]any
	var reject8K atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		b, _ := io.ReadAll(r.Body)
		captured = nil
		_ = json.Unmarshal(b, &captured)
		w.Header().Set("Content-Type", "application/json")
		if reject8K.Load() {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"invalid_request","message":"Request contains an invalid argument."}}`))
			return
		}
		fmt.Fprintf(w, `{"id":"int-wxh","status":"completed","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
	}))
	defer server.Close()

	// 1. Exact WxH --image-size canonicalizes X->x, writes generation_config.image_config.image_size,
	//    and omits response_format.image_size; --input-resolution attaches to image + video inputs only.
	outPath := filepath.Join(dir, "slide.png")
	args := append(plainArgs(server.URL),
		"image", "redesign chart",
		"--image-size", "1800X1350",
		"--background", "transparent",
		"-i", inPNG,
		"-i", inMP4,
		"-i", noteTXT,
		"--mask", maskPNG,
		"--input-resolution", "ultra-high",
		"--out", outPath,
	)
	res := runCLIInDir(t, t.TempDir(), dir, nil, args...)
	if res.err != nil {
		t.Fatalf("WxH + resolution failed: %v\nstderr: %s", res.err, res.stderr)
	}
	rf, _ := captured["response_format"].(map[string]any)
	if _, hasRFSize := rf["image_size"]; hasRFSize {
		t.Errorf("response_format must omit image_size for WxH, got %#v", rf)
	}
	if rf["background"] != "transparent" {
		t.Errorf("response_format.background = %v, want transparent", rf["background"])
	}
	gc, _ := captured["generation_config"].(map[string]any)
	ic, _ := gc["image_config"].(map[string]any)
	if ic["image_size"] != "1800x1350" {
		t.Errorf("generation_config.image_config = %#v, want image_size=1800x1350", ic)
	}
	content := captured["input"].([]any)[0].(map[string]any)["content"].([]any)
	if len(content) != 5 {
		t.Fatalf("content len = %d, want 5 (png, mp4, txt, mask, prompt): %#v", len(content), content)
	}
	if content[0].(map[string]any)["resolution"] != "ultra_high" {
		t.Errorf("image input resolution = %v, want ultra_high", content[0])
	}
	if content[1].(map[string]any)["type"] != "video" || content[1].(map[string]any)["resolution"] != "ultra_high" {
		t.Errorf("video input = %#v, want type=video resolution=ultra_high", content[1])
	}
	if _, hasRes := content[2].(map[string]any)["resolution"]; hasRes {
		t.Errorf("text input unexpectedly got resolution: %#v", content[2])
	}
	if _, hasRes := content[3].(map[string]any)["resolution"]; hasRes {
		t.Errorf("mask block unexpectedly got resolution: %#v", content[3])
	}

	// 2. --dry-run with remote files/<id> + --input-resolution previews resolution cleanly,
	//    while YouTube URLs stay type:"video" instead of becoming image/png placeholders.
	dry := runCLI(t, t.TempDir(), nil, append(baseArgs(server.URL), "image", "--dry-run", "transcribe label", "-i", "files/scan123", "--input-resolution", "ultra_high")...)
	if dry.err != nil || !strings.Contains(dry.stdout, `"ultra_high"`) {
		t.Fatalf("dry-run input-resolution failed: err=%v stdout=%s stderr=%s", dry.err, dry.stdout, dry.stderr)
	}
	dryYT := runCLI(t, t.TempDir(), nil, append(baseArgs(server.URL), "image", "--dry-run", "storyboard frame", "-i", "https://www.youtube.com/watch?v=dQw4w9WgXcQ", "--input-resolution", "high")...)
	if dryYT.err != nil {
		t.Fatalf("dry-run YouTube + input-resolution failed: %v\nstderr: %s", dryYT.err, dryYT.stderr)
	}
	var ytPreview struct {
		Request struct {
			Body map[string]any `json:"body"`
		} `json:"request"`
	}
	if err := json.Unmarshal([]byte(dryYT.stdout), &ytPreview); err != nil {
		t.Fatalf("decode dry-run YouTube preview: %v\n%s", err, dryYT.stdout)
	}
	ytContent := ytPreview.Request.Body["input"].([]any)[0].(map[string]any)["content"].([]any)
	ytBlock, _ := ytContent[0].(map[string]any)
	if ytBlock["type"] != "video" || ytBlock["resolution"] != "high" || ytBlock["mime_type"] != nil {
		t.Errorf("dry-run YouTube block rewritten: got %#v, want type=video resolution=high without mime_type", ytBlock)
	}

	// 3. Sub-2K -> 8K upscale rejection includes the 2-step 2K -> 8K recovery hint.
	reject8K.Store(true)
	upRes := runCLIInDir(t, t.TempDir(), dir, nil, append(plainArgs(server.URL), "image", "--task", "upscale", "-i", inPNG, "--image-size", "8K", "--out", outPath)...)
	if upRes.err == nil || !strings.Contains(upRes.stderr, "--task upscale --image-size 2K") {
		t.Errorf("8K upscale error missing 2-step hint: err=%v stderr=%s", upRes.err, upRes.stderr)
	}
}

// TestImageGroundingCitationsAndCompanionText verifies that grounded image
// responses (including NB3 ImageURLCitation.image_url) and companion model text
// appear on -o json / --jq envelopes for both single- and multi-image replies
// without polluting plain single-image envelopes or pretty-mode stdout.
func TestImageGroundingCitationsAndCompanionText(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}

	t.Run("single-image-grounded-and-plain", func(t *testing.T) {
		var grounded atomic.Bool
		grounded.Store(true)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			if !grounded.Load() {
				fmt.Fprintf(w, `{"id":"int-plain","status":"completed","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
				return
			}
			fmt.Fprintf(w, `{"id":"int-ground","status":"completed","steps":[`+
				`{"type":"thought","content":[{"type":"text","text":"internal reasoning"}]},`+
				`{"type":"model_output","content":[`+
				`{"type":"text","text":"Poinsett Bridge in South Carolina.","annotations":[`+
				`{"type":"url_citation","url":"https://example.org/bridge","title":"Poinsett Bridge"},`+
				`{"type":"url_citation","url":"https://example.org/bridge","title":"Poinsett Bridge"}]},`+
				`{"type":"image","mime_type":"image/png","data":%q,"annotations":[`+
				`{"type":"url_citation","url":"https://example.org/gallery","image_url":"https://img.example.org/poinsett.jpg","title":"Historic Photo"}]}]}]}`,
				testPNG1B64)
		}))
		defer server.Close()

		// Pretty mode still prints only the artifact path.
		outPath := filepath.Join(dir, "bridge.png")
		pretty := runCLIInDir(t, t.TempDir(), dir, nil, append(plainArgs(server.URL), "image", "Poinsett Bridge", "--search", "web,image", "--out", outPath)...)
		if pretty.err != nil || strings.TrimSpace(pretty.stdout) != outPath {
			t.Fatalf("pretty grounded failed: err=%v stdout=%q stderr=%q", pretty.err, pretty.stdout, pretty.stderr)
		}

		// -o json includes deduplicated citations (with image_url) and companion text (no thought text).
		js := runCLIInDir(t, t.TempDir(), dir, nil, append(baseArgs(server.URL), "image", "Poinsett Bridge", "--search", "web,image", "--out", outPath)...)
		if js.err != nil {
			t.Fatalf("json grounded failed: %v\nstderr: %s", js.err, js.stderr)
		}
		var env map[string]any
		if err := json.Unmarshal([]byte(js.stdout), &env); err != nil {
			t.Fatalf("decode grounded envelope: %v\n%s", err, js.stdout)
		}
		if env["path"] != outPath || env["kind"] != "image" || env["response_id"] != "int-ground" || env["status"] != "completed" {
			t.Errorf("envelope core fields = %#v", env)
		}
		if env["text"] != "Poinsett Bridge in South Carolina." {
			t.Errorf("envelope text = %#v", env["text"])
		}
		cits, _ := env["citations"].([]any)
		if len(cits) != 2 {
			t.Fatalf("citations = %#v, want 2 deduplicated entries", env["citations"])
		}
		c1, _ := cits[1].(map[string]any)
		if c1["image_url"] != "https://img.example.org/poinsett.jpg" || c1["url"] != "https://example.org/gallery" || c1["title"] != "Historic Photo" {
			t.Errorf("citations[1] = %#v", c1)
		}

		// Uniform path extractor (.paths // [.path])[] works for single-image replies too.
		jqPaths := runCLIInDir(t, t.TempDir(), dir, nil, append(plainArgs(server.URL), "image", "Poinsett Bridge", "--out", outPath, "--jq", "(.paths // [.path])[]")...)
		if jqPaths.err != nil || strings.TrimSpace(jqPaths.stdout) != outPath {
			t.Errorf("single-image --jq '(.paths // [.path])[]' = %q err=%v stderr=%q", jqPaths.stdout, jqPaths.err, jqPaths.stderr)
		}

		// Plain ungrounded single-image envelope keeps exact core keys without citations/text.
		grounded.Store(false)
		plainJS := runCLIInDir(t, t.TempDir(), dir, nil, append(baseArgs(server.URL), "image", "plain", "--out", outPath)...)
		if plainJS.err != nil {
			t.Fatalf("plain json failed: %v\nstderr: %s", plainJS.err, plainJS.stderr)
		}
		var plainEnv map[string]any
		_ = json.Unmarshal([]byte(plainJS.stdout), &plainEnv)
		if _, hasCits := plainEnv["citations"]; hasCits {
			t.Errorf("plain single-image envelope unexpectedly included citations: %#v", plainEnv)
		}
		if _, hasText := plainEnv["text"]; hasText {
			t.Errorf("plain single-image envelope unexpectedly included text: %#v", plainEnv)
		}
	})

	t.Run("multi-image-grounded-and-jq-paths", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"int-mground","status":"completed","steps":[{"type":"model_output","content":[`+
				`{"type":"text","text":"Step 1"},`+
				`{"type":"image","mime_type":"image/png","data":%q,"annotations":[{"type":"url_citation","url":"https://example.org/recipe","image_url":"https://img.example.org/step1.jpg"}]},`+
				`{"type":"text","text":"Step 2"},`+
				`{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64, testPNG2B64)
		}))
		defer server.Close()

		stem := filepath.Join(dir, "recipe.png")
		js := runCLIInDir(t, t.TempDir(), dir, nil, append(baseArgs(server.URL), "image", "step by step", "--out", stem)...)
		if js.err != nil {
			t.Fatalf("multi grounded json failed: %v\nstderr: %s", js.err, js.stderr)
		}
		var env map[string]any
		_ = json.Unmarshal([]byte(js.stdout), &env)
		if env["text"] != "Step 1\nStep 2" {
			t.Errorf("multi text = %q, want %q", env["text"], "Step 1\nStep 2")
		}
		cits, _ := env["citations"].([]any)
		if len(cits) != 1 || cits[0].(map[string]any)["image_url"] != "https://img.example.org/step1.jpg" {
			t.Errorf("multi citations = %#v", env["citations"])
		}

		jqPaths := runCLIInDir(t, t.TempDir(), dir, nil, append(plainArgs(server.URL), "image", "step by step", "--out", stem, "--jq", "(.paths // [.path])[]")...)
		if jqPaths.err != nil {
			t.Fatalf("multi --jq failed: %v\nstderr: %s", jqPaths.err, jqPaths.stderr)
		}
		lines := strings.Split(strings.TrimSpace(jqPaths.stdout), "\n")
		if len(lines) != 2 || lines[0] != filepath.Join(dir, "recipe-1.png") || lines[1] != filepath.Join(dir, "recipe-2.png") {
			t.Errorf("multi --jq paths = %v", lines)
		}
	})
}

// TestImageReviewRegressions locks in fixes for interactive --task upscale,
// full continuation contract parity, stateless multi-turn --mask appending,
// and symlink preservation on atomic multi-file overwrite rollback.
func TestImageReviewRegressions(t *testing.T) {
	t.Run("interactive-upscale-skips-prompt-while-others-prompt", func(t *testing.T) {
		clearAgentModeEnvironment(t)
		dir, _ := filepath.EvalSymlinks(t.TempDir())
		var captured map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			captured = nil
			_ = json.Unmarshal(b, &captured)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"int-iup","status":"completed","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
		}))
		defer server.Close()

		// 1. --interactive image --task upscale --previous-interaction-id skips arg:prompt.
		t.Chdir(dir)
		upOut := filepath.Join(dir, "upscaled.png")
		upPrompter := &scriptedPrompter{t: t}
		stdout, stderr, err := executeInteractive(t, upPrompter,
			"--interactive", "--api-key", "k", "--server-url", server.URL, "--api-version", "v1beta", "--no-retries", "--color", "never",
			"image", "--task", "UPSCALE", "--previous-interaction-id", "v1_prev", "--image-size", "4K", "--out", upOut)
		if err != nil {
			t.Fatalf("interactive upscale failed: %v\nstderr: %s", err, stderr)
		}
		if strings.TrimSpace(stdout) != upOut {
			t.Errorf("stdout = %q, want %q", stdout, upOut)
		}
		if len(upPrompter.calls) != 0 {
			t.Errorf("interactive upscale issued unexpected prompts: calls=%v", upPrompter.calls)
		}
		// Even without --out, interactive upscale writes to cwd without prompting for arg:prompt.
		upAutoPrompter := &scriptedPrompter{t: t}
		autoStdout, autoStderr, autoErr := executeInteractive(t, upAutoPrompter,
			"--interactive", "--api-key", "k", "--server-url", server.URL, "--api-version", "v1beta", "--no-retries", "--color", "never",
			"image", "--task", "upscale", "--previous-interaction-id", "v1_prev")
		if autoErr != nil || !strings.HasPrefix(strings.TrimSpace(autoStdout), dir) || len(upAutoPrompter.calls) != 0 {
			t.Fatalf("interactive upscale (default out) err=%v stdout=%q stderr=%q calls=%v", autoErr, autoStdout, autoStderr, upAutoPrompter.calls)
		}
		if _, hasInput := captured["input"]; hasInput {
			t.Errorf("interactive upscale sent unexpected input: %#v", captured["input"])
		}
		if captured["previous_interaction_id"] != "v1_prev" {
			t.Errorf("previous_interaction_id = %v, want v1_prev", captured["previous_interaction_id"])
		}

		// 2. --interactive image (and --task svg_layering) still prompts for arg:prompt.
		genOut := filepath.Join(dir, "gen.png")
		genPrompter := &scriptedPrompter{t: t, answers: map[string][]string{"arg:prompt": {"paper crane"}, "flag:out": {genOut}}}
		if _, gStderr, gErr := executeInteractive(t, genPrompter,
			"--interactive", "--api-key", "k", "--server-url", server.URL, "--api-version", "v1beta", "--no-retries", "--color", "never",
			"image", "--previous-interaction-id", "v1_prev"); gErr != nil {
			t.Fatalf("interactive edit failed: %v\nstderr: %s", gErr, gStderr)
		}
		sawPrompt := false
		for _, call := range genPrompter.calls {
			for _, id := range call {
				if id == "arg:prompt" {
					sawPrompt = true
				}
			}
		}
		if !sawPrompt {
			t.Errorf("standard interactive image with --previous-interaction-id skipped arg:prompt: %v", genPrompter.calls)
		}

		// 3. Hidden upscale sentinel never leaks into --help or --usage.
		usageRes := runCLI(t, t.TempDir(), nil, "--no-interactive", "image", "--usage", "-o", "json")
		if usageRes.err != nil || strings.Contains(usageRes.stdout, "upscale-no-prompt") {
			t.Errorf("hidden flag leaked into --usage: err=%v stdout=%s", usageRes.err, usageRes.stdout)
		}
	})

	t.Run("continuation-contract-parity", func(t *testing.T) {
		var mode atomic.Value
		var hop atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			n := hop.Add(1)
			switch mode.Load().(string) {
			case "limit":
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"id":"int-lim","status":"requires_continuation","continuation_token":"tok-%d","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, n, testPNG1B64)
			case "missing-token":
				w.Header().Set("Content-Type", "application/json")
				fmt.Fprintf(w, `{"id":"int-miss","status":"requires_continuation","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
			case "stalled":
				w.Header().Set("Content-Type", "application/json")
				img := testPNG1B64
				if n > 1 {
					img = testPNG2B64
				}
				fmt.Fprintf(w, `{"id":"int-stall","status":"requires_continuation","continuation_token":"same-tok","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, img)
			case "hop2-500":
				w.Header().Set("Content-Type", "application/json")
				if n == 1 {
					fmt.Fprintf(w, `{"id":"int-500","status":"requires_continuation","continuation_token":"tok-resume","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
					return
				}
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(`{"error":{"code":500,"message":"backend boom","status":"INTERNAL"}}`))
			case "hop2-html":
				if n == 1 {
					w.Header().Set("Content-Type", "application/json")
					fmt.Fprintf(w, `{"id":"int-html","status":"requires_continuation","continuation_token":"tok-html","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
					return
				}
				w.Header().Set("Content-Type", "text/html")
				_, _ = w.Write([]byte("<html>gateway</html>"))
			case "hop2-bad-json":
				w.Header().Set("Content-Type", "application/json")
				if n == 1 {
					fmt.Fprintf(w, `{"id":"int-bad","status":"requires_continuation","continuation_token":"tok-bad","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
					return
				}
				_, _ = w.Write([]byte("{truncated"))
			}
		}))
		defer server.Close()

		// 1. --max-continuations cap: exit 1, CLI_CONTINUATION_LIMIT, hops + continuation, zero files.
		mode.Store("limit")
		hop.Store(0)
		limDir := t.TempDir()
		limRes := runCLIInDir(t, t.TempDir(), limDir, nil, append(baseArgs(server.URL), "image", "layers", "--max-continuations", "1")...)
		if code := exitCode(t, limRes); code != 1 {
			t.Fatalf("limit exit = %d, want 1\nstderr: %s", code, limRes.stderr)
		}
		var limErr struct {
			ErrorReason  string         `json:"error_reason"`
			Hops         int            `json:"hops"`
			Continuation map[string]any `json:"continuation"`
			Hints        []string       `json:"hints"`
		}
		if err := json.Unmarshal([]byte(limRes.stderr), &limErr); err != nil {
			t.Fatalf("decode limit error: %v\n%s", err, limRes.stderr)
		}
		if limErr.ErrorReason != "CLI_CONTINUATION_LIMIT" || limErr.Hops != 1 || limErr.Continuation["$.continuation_token"] != "tok-1" || limErr.Continuation["$.previous_interaction_id"] != "int-lim" || len(limErr.Hints) == 0 {
			t.Errorf("limit error = %+v", limErr)
		}
		if entries, _ := os.ReadDir(limDir); len(entries) != 0 {
			t.Errorf("limit error wrote unexpected files: %v", entries)
		}

		// 2. Missing continuation_token: exit 1, CLI_PROTOCOL, zero files.
		mode.Store("missing-token")
		hop.Store(0)
		missDir := t.TempDir()
		missRes := runCLIInDir(t, t.TempDir(), missDir, nil, append(baseArgs(server.URL), "image", "layers")...)
		if code := exitCode(t, missRes); code != 1 || !strings.Contains(missRes.stderr, "CLI_PROTOCOL") {
			t.Errorf("missing token exit=%d stderr=%s, want exit 1 with CLI_PROTOCOL", code, missRes.stderr)
		}
		if entries, _ := os.ReadDir(missDir); len(entries) != 0 {
			t.Errorf("missing-token wrote unexpected files: %v", entries)
		}

		// 3. Stalled token: stops after hop 2, emits warning on stderr, writes merged artifacts.
		mode.Store("stalled")
		hop.Store(0)
		stallDir, _ := filepath.EvalSymlinks(t.TempDir())
		stallRes := runCLIInDir(t, t.TempDir(), stallDir, nil, append(plainArgs(server.URL), "image", "layers")...)
		if stallRes.err != nil {
			t.Fatalf("stalled continuation failed: %v\nstderr: %s", stallRes.err, stallRes.stderr)
		}
		if hop.Load() != 2 || !strings.Contains(stallRes.stderr, "Stopped continuing") {
			t.Errorf("stalled hops=%d stderr=%q, want 2 hops and Stopped continuing warning", hop.Load(), stallRes.stderr)
		}
		if lines := strings.Split(strings.TrimSpace(stallRes.stdout), "\n"); len(lines) != 2 {
			t.Errorf("stalled stdout = %q, want 2 merged files", stallRes.stdout)
		}

		// 4. --auto-continue=false: stops at hop 1, prints resume hint on stderr in pretty mode.
		mode.Store("limit")
		hop.Store(0)
		noAutoDir, _ := filepath.EvalSymlinks(t.TempDir())
		noAutoRes := runCLIInDir(t, t.TempDir(), noAutoDir, nil, append(plainArgs(server.URL), "image", "layers", "--auto-continue=false")...)
		if noAutoRes.err != nil {
			t.Fatalf("--auto-continue=false failed: %v\nstderr: %s", noAutoRes.err, noAutoRes.stderr)
		}
		if hop.Load() != 1 || !strings.Contains(noAutoRes.stderr, "To continue,") || !strings.Contains(noAutoRes.stderr, "tok-1") {
			t.Errorf("--auto-continue=false hops=%d stderr=%q, want 1 hop and resume hint with tok-1", hop.Load(), noAutoRes.stderr)
		}

		// 5. Hop-2 HTTP 500: exit 1 with hops + continuation resume context, zero files.
		mode.Store("hop2-500")
		hop.Store(0)
		errDir := t.TempDir()
		errRes := runCLIInDir(t, t.TempDir(), errDir, nil, append(baseArgs(server.URL), "image", "layers")...)
		if exitCode(t, errRes) == 0 || !strings.Contains(errRes.stderr, `"hops"`) || !strings.Contains(errRes.stderr, "tok-resume") {
			t.Errorf("hop2-500 stderr=%s, want non-zero with hops and tok-resume", errRes.stderr)
		}
		if entries, _ := os.ReadDir(errDir); len(entries) != 0 {
			t.Errorf("hop2-500 wrote unexpected files: %v", entries)
		}

		// 6. Hop-2 non-JSON text/html and malformed JSON: exit 1 with hops + resume token, zero files.
		mode.Store("hop2-html")
		hop.Store(0)
		htmlDir := t.TempDir()
		htmlRes := runCLIInDir(t, t.TempDir(), htmlDir, nil, append(baseArgs(server.URL), "image", "layers")...)
		if code := exitCode(t, htmlRes); code != 1 || !strings.Contains(htmlRes.stderr, "text/html") || !strings.Contains(htmlRes.stderr, `"hops": 1`) || !strings.Contains(htmlRes.stderr, "tok-html") {
			t.Errorf("hop2-html exit=%d stderr=%s, want exit 1 with text/html, hops=1, and tok-html", code, htmlRes.stderr)
		}
		if entries, _ := os.ReadDir(htmlDir); len(entries) != 0 {
			t.Errorf("hop2-html wrote unexpected files: %v", entries)
		}
		mode.Store("hop2-bad-json")
		hop.Store(0)
		badDir := t.TempDir()
		badRes := runCLIInDir(t, t.TempDir(), badDir, nil, append(baseArgs(server.URL), "image", "layers")...)
		if code := exitCode(t, badRes); code != 1 || !strings.Contains(badRes.stderr, "CLI_PROTOCOL") || !strings.Contains(badRes.stderr, "tok-bad") {
			t.Errorf("hop2-bad-json exit=%d stderr=%s, want exit 1 with CLI_PROTOCOL and tok-bad", code, badRes.stderr)
		}
		if entries, _ := os.ReadDir(badDir); len(entries) != 0 {
			t.Errorf("hop2-bad-json wrote unexpected files: %v", entries)
		}

		// 7. Combining --jq with explicit -o preserves the caller's output format after continuation.
		mode.Store("stalled")
		hop.Store(0)
		fmtDir, _ := filepath.EvalSymlinks(t.TempDir())
		fmtRes := runCLIInDir(t, t.TempDir(), fmtDir, nil, append(plainArgs(server.URL), "image", "layers", "-o", "yaml", "--jq", "")...)
		if fmtRes.err != nil {
			t.Fatalf("continuation with -o yaml --jq '' failed: %v\nstderr: %s", fmtRes.err, fmtRes.stderr)
		}
		if !strings.Contains(fmtRes.stdout, "count: 2") || !strings.Contains(fmtRes.stdout, "kind: image") {
			t.Errorf("continuation wiped -o yaml when --jq was set: stdout=%q", fmtRes.stdout)
		}
		hop.Store(0)
		jqJSONDir, _ := filepath.EvalSymlinks(t.TempDir())
		jqJSONRes := runCLIInDir(t, t.TempDir(), jqJSONDir, nil, append(plainArgs(server.URL), "image", "layers", "-o", "json", "--jq", ".kind")...)
		if jqJSONRes.err != nil || strings.TrimSpace(jqJSONRes.stdout) != "image" {
			t.Errorf("continuation with -o json --jq .kind: err=%v stdout=%q stderr=%q, want \"image\"", jqJSONRes.err, jqJSONRes.stdout, jqJSONRes.stderr)
		}
	})

	t.Run("stateless-multiturn-mask-appends-user-step", func(t *testing.T) {
		dir, _ := filepath.EvalSymlinks(t.TempDir())
		maskPNG := writeTinyPNG(t, dir, "mask.png", testPNG2B64)
		var captured map[string]any
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			b, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(b, &captured)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"int-sm","status":"completed","steps":[{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
		}))
		defer server.Close()

		history := fmt.Sprintf(`{"store":false,"input":[{"type":"user_input","content":[{"type":"text","text":"draw house"}]},{"type":"model_output","content":[{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64)
		outPath := filepath.Join(dir, "roof.png")
		res := runCLIWithStdin(t, t.TempDir(), nil, "add skylight",
			append(plainArgs(server.URL), "image", "--stdin", "--mask", maskPNG, "--body", history, "--out", outPath)...)
		if res.err != nil {
			t.Fatalf("stateless multi-turn --mask failed: %v\nstderr: %s", res.err, res.stderr)
		}
		steps, _ := captured["input"].([]any)
		if len(steps) != 3 {
			t.Fatalf("steps len = %d, want 3 (user_input, model_output, user_input): %#v", len(steps), steps)
		}
		if steps[1].(map[string]any)["type"] != "model_output" {
			t.Errorf("steps[1] mutated: %#v", steps[1])
		}
		last, _ := steps[2].(map[string]any)
		if last["type"] != "user_input" {
			t.Fatalf("steps[2].type = %v, want user_input", last["type"])
		}
		content, _ := last["content"].([]any)
		if len(content) != 2 || content[0].(map[string]any)["type"] != "image" || content[1].(map[string]any)["text"] != "add skylight" {
			t.Errorf("steps[2].content = %#v, want [mask image, text]", content)
		}
	})

	t.Run("overwrite-rollback-restores-symlink", func(t *testing.T) {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"int-sym","status":"completed","steps":[{"type":"model_output","content":[`+
				`{"type":"image","mime_type":"image/png","data":%q},`+
				`{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64, testPNG2B64)
		}))
		defer server.Close()

		dir := t.TempDir()
		origTarget := filepath.Join(dir, "orig.png")
		if err := os.WriteFile(origTarget, []byte("symlinked-original"), 0o644); err != nil {
			t.Fatal(err)
		}
		link1 := filepath.Join(dir, "layer-1.png")
		if err := os.Symlink("orig.png", link1); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(dir, "layer-2.png"), 0o755); err != nil {
			t.Fatal(err)
		}

		res := runCLIInDir(t, t.TempDir(), dir, nil, append(plainArgs(server.URL), "image", "split", "--out", filepath.Join(dir, "layer.png"))...)
		if code := exitCode(t, res); code != 1 {
			t.Fatalf("exit = %d, want 1\nstderr: %s", code, res.stderr)
		}
		info, err := os.Lstat(link1)
		if err != nil || info.Mode()&os.ModeSymlink == 0 {
			t.Fatalf("layer-1.png not restored as symlink: info=%v err=%v", info, err)
		}
		if dest, err := os.Readlink(link1); err != nil || dest != "orig.png" {
			t.Errorf("symlink target = %q err=%v, want orig.png", dest, err)
		}
		if got, err := os.ReadFile(origTarget); err != nil || string(got) != "symlinked-original" {
			t.Errorf("orig.png = %q err=%v, want symlinked-original", string(got), err)
		}
	})

	t.Run("multi-image-respects-umask-and-preserves-existing-file-mode", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("POSIX umask and permission bits do not apply on Windows")
		}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprintf(w, `{"id":"int-perm","status":"completed","steps":[{"type":"model_output","content":[`+
				`{"type":"image","mime_type":"image/png","data":%q},`+
				`{"type":"image","mime_type":"image/png","data":%q}]}]}`, testPNG1B64, testPNG2B64)
		}))
		defer server.Close()

		runWithUmask := func(umask, workDir string, cliArgs ...string) string {
			t.Helper()
			script := fmt.Sprintf(`umask %s && exec "$0" "$@"`, umask)
			cmdArgs := append([]string{"-c", script, cliBinary}, cliArgs...)
			cmd := exec.Command("sh", cmdArgs...)
			cmd.Dir = workDir
			cmd.Env = isolatedEnv(t.TempDir(), nil)
			var stdout, stderr strings.Builder
			cmd.Stdout = &stdout
			cmd.Stderr = &stderr
			if err := cmd.Run(); err != nil {
				t.Fatalf("umask %s run failed: %v\nstderr: %s", umask, err, stderr.String())
			}
			return stdout.String()
		}

		// 1. Restrictive umask 0077: both default directory outputs (commitFreshImageBatch)
		//    and explicit new stems (commitExplicitImageBatch) stay owner-only 0600.
		freshDir, _ := filepath.EvalSymlinks(t.TempDir())
		freshOut := runWithUmask("0077", freshDir, append(plainArgs(server.URL), "image", "split")...)
		freshPaths := strings.Split(strings.TrimSpace(freshOut), "\n")
		if len(freshPaths) != 2 {
			t.Fatalf("fresh paths = %v, want 2", freshPaths)
		}
		for _, p := range freshPaths {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Errorf("umask 0077 fresh %s mode = %04o, want 0600", filepath.Base(p), got)
			}
		}

		explicitPrivateDir, _ := filepath.EvalSymlinks(t.TempDir())
		privOut := runWithUmask("0077", explicitPrivateDir,
			append(plainArgs(server.URL), "image", "split", "--out", filepath.Join(explicitPrivateDir, "cut.png"))...)
		for _, p := range strings.Split(strings.TrimSpace(privOut), "\n") {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			if got := info.Mode().Perm(); got != 0o600 {
				t.Errorf("umask 0077 explicit %s mode = %04o, want 0600", filepath.Base(p), got)
			}
		}

		// 2. Standard umask 0022: overwriting an existing 0600 file preserves 0600,
		//    while a newly created sibling in the same batch gets 0644 (0644 &^ 0022).
		mixDir, _ := filepath.EvalSymlinks(t.TempDir())
		existing1 := filepath.Join(mixDir, "layer-1.png")
		new2 := filepath.Join(mixDir, "layer-2.png")
		if err := os.WriteFile(existing1, []byte("private-prior"), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(existing1, 0o600); err != nil {
			t.Fatal(err)
		}
		runWithUmask("0022", mixDir,
			append(plainArgs(server.URL), "image", "split", "--out", filepath.Join(mixDir, "layer.png"))...)
		info1, err := os.Stat(existing1)
		if err != nil {
			t.Fatalf("stat layer-1.png: %v", err)
		}
		if got := info1.Mode().Perm(); got != 0o600 {
			t.Errorf("overwritten 0600 layer-1.png mode = %04o, want 0600", got)
		}
		if data1, _ := os.ReadFile(existing1); len(data1) != 69 {
			t.Errorf("overwritten layer-1.png len = %d, want 69", len(data1))
		}
		info2, err := os.Stat(new2)
		if err != nil {
			t.Fatalf("stat layer-2.png: %v", err)
		}
		if got := info2.Mode().Perm(); got != 0o644 {
			t.Errorf("umask 0022 new layer-2.png mode = %04o, want 0644", got)
		}

		// 3. Standard umask 0027: fresh files get 0640.
		grpDir, _ := filepath.EvalSymlinks(t.TempDir())
		grpOut := runWithUmask("0027", grpDir, append(plainArgs(server.URL), "image", "split")...)
		for _, p := range strings.Split(strings.TrimSpace(grpOut), "\n") {
			info, err := os.Stat(p)
			if err != nil {
				t.Fatalf("stat %s: %v", p, err)
			}
			if got := info.Mode().Perm(); got != 0o640 {
				t.Errorf("umask 0027 fresh %s mode = %04o, want 0640", filepath.Base(p), got)
			}
		}
	})
}
