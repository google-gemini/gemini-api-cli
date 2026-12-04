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
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
)

// TestMediaOptionValidation pins how --processing and --resolution are
// validated and scoped: values come from the generated enums, each value is
// attached only to the inputs whose content type takes it on the request's API
// version, and a flag no input can take is a usage error raised before any
// request is sent.
func TestMediaOptionValidation(t *testing.T) {
	newServer := func(t *testing.T) (*httptest.Server, *map[string]any, *atomic.Int32) {
		t.Helper()
		var body map[string]any
		var hits atomic.Int32
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			hits.Add(1)
			raw, _ := io.ReadAll(r.Body)
			if err := json.Unmarshal(raw, &body); err != nil {
				t.Errorf("decode interaction request: %v", err)
			}
			if body["stream"] == true {
				w.Header().Set("Content-Type", "text/event-stream")
				fmt.Fprint(w, "data: {\"event_type\":\"interaction.completed\",\"interaction\":{\"id\":\"int_1\",\"status\":\"completed\",\"steps\":[{\"type\":\"model_output\",\"content\":[{\"type\":\"text\",\"text\":\"streamed answer\"}]}]}}\n\ndata: [DONE]\n\n")
				return
			}
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, completedInteraction("unary answer", ""))
		}))
		t.Cleanup(server.Close)
		return server, &body, &hits
	}

	dir := t.TempDir()
	write := func(name string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(name+"-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}
	video, pdf, audio, image := write("clip.mp4"), write("spec.pdf"), write("talk.mp3"), write("photo.png")

	// partsByType indexes the request's user-input content blocks by type.
	partsByType := func(t *testing.T, body map[string]any) map[string]map[string]any {
		t.Helper()
		byType := map[string]map[string]any{}
		for _, part := range assertUserInputStepParts(t, body) {
			if typ, _ := part["type"].(string); typ != "" {
				byType[typ] = part
			}
		}
		return byType
	}

	t.Run("unknown values are usage errors that name the valid ones", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args []string
			want []string
		}{
			{"processing", []string{"analyze", "-i", video, "--processing", "turbo"},
				[]string{`--processing "turbo" is not a processing mode`, "Valid values: static, agentic"}},
			{"resolution", []string{"analyze", "-i", video, "--resolution", "4k"},
				[]string{`--resolution "4k" is not a media resolution`, "Valid values: low, medium, high, ultra_high"}},
			{"generate", []string{"generate", "-i", video, "--resolution", "4k", "Describe it"},
				[]string{`--resolution "4k" is not a media resolution`}},
			{"remote files handle", []string{"analyze", "-i", "files/abc123", "--processing", "turbo"},
				[]string{`--processing "turbo" is not a processing mode`, "Valid values: static, agentic"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server, _, hits := newServer(t)
				result := runCLI(t, dir, nil, append(plainArgs(server.URL), tc.args...)...)
				if code := exitCode(t, result); code != 2 {
					t.Errorf("exit code = %d, want 2\nstderr: %s", code, result.stderr)
				}
				for _, want := range tc.want {
					if !strings.Contains(result.stderr, want) {
						t.Errorf("stderr = %q, want it to contain %q", result.stderr, want)
					}
				}
				if result.stdout != "" {
					t.Errorf("stdout = %q, want empty", result.stdout)
				}
				if got := hits.Load(); got != 0 {
					t.Errorf("requests sent = %d, want 0", got)
				}
			})
		}
	})

	t.Run("values are matched case-insensitively", func(t *testing.T) {
		server, body, _ := newServer(t)
		result := runCLI(t, dir, nil, append(plainArgs(server.URL), "analyze", "-i", video, "--processing", "AGENTIC", "--resolution", "High")...)
		if result.err != nil {
			t.Fatalf("analyze failed: %v\nstderr: %s", result.err, result.stderr)
		}
		got := partsByType(t, *body)["video"]
		if got["processing"] != "agentic" || got["resolution"] != "high" {
			t.Errorf("video block = %#v, want processing agentic and resolution high", got)
		}
	})

	t.Run("a value is attached only to the inputs that take it", func(t *testing.T) {
		server, body, _ := newServer(t)
		result := runCLI(t, dir, nil, append(plainArgs(server.URL), "analyze", "-i", pdf, "-i", video, "-i", audio, "--processing", "agentic")...)
		if result.err != nil {
			t.Fatalf("analyze failed: %v\nstderr: %s", result.err, result.stderr)
		}
		parts := partsByType(t, *body)
		if parts["video"]["processing"] != "agentic" {
			t.Errorf("video block = %#v, want processing agentic", parts["video"])
		}
		for _, typ := range []string{"document", "audio"} {
			if _, set := parts[typ]["processing"]; set {
				t.Errorf("%s block = %#v, want no processing: agentic is a video mode", typ, parts[typ])
			}
		}
	})

	t.Run("static applies to video, audio, and documents on v1beta", func(t *testing.T) {
		server, body, _ := newServer(t)
		result := runCLI(t, dir, nil, append(plainArgs(server.URL), "analyze", "-i", pdf, "-i", video, "-i", audio, "--processing", "static")...)
		if result.err != nil {
			t.Fatalf("analyze failed: %v\nstderr: %s", result.err, result.stderr)
		}
		parts := partsByType(t, *body)
		for _, typ := range []string{"video", "document", "audio"} {
			if parts[typ]["processing"] != "static" {
				t.Errorf("%s block = %#v, want processing static", typ, parts[typ])
			}
		}
	})

	t.Run("v1 skips the document and audio fields in a mixed call", func(t *testing.T) {
		server, body, _ := newServer(t)
		args := append(plainArgs(server.URL), "--api-version", "v1", "analyze", "-i", pdf, "-i", video, "-i", audio, "-i", image,
			"--resolution", "high", "--processing", "static")
		result := runCLI(t, dir, nil, args...)
		if result.err != nil {
			t.Fatalf("analyze failed: %v\nstderr: %s", result.err, result.stderr)
		}
		parts := partsByType(t, *body)
		if parts["video"]["resolution"] != "high" || parts["video"]["processing"] != "static" {
			t.Errorf("video block = %#v, want resolution high and processing static", parts["video"])
		}
		if parts["image"]["resolution"] != "high" {
			t.Errorf("image block = %#v, want resolution high", parts["image"])
		}
		for _, typ := range []string{"document", "audio"} {
			for _, field := range []string{"resolution", "processing"} {
				if _, set := parts[typ][field]; set {
					t.Errorf("%s block = %#v, want no %s on v1", typ, parts[typ], field)
				}
			}
		}
	})

	t.Run("v1 with only v1beta-only inputs points at v1beta", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{"document resolution", []string{"analyze", "-i", pdf, "--resolution", "high"}, "--resolution high is not available"},
			{"document processing", []string{"analyze", "-i", pdf, "--processing", "static"}, "--processing static is not available"},
			{"audio processing", []string{"analyze", "-i", audio, "--processing", "static"}, "--processing static is not available"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server, _, hits := newServer(t)
				args := append(append(plainArgs(server.URL), "--api-version", "v1"), tc.args...)
				result := runCLI(t, dir, nil, args...)
				if code := exitCode(t, result); code != 2 {
					t.Errorf("exit code = %d, want 2\nstderr: %s", code, result.stderr)
				}
				for _, want := range []string{tc.want, "--api-version v1beta"} {
					if !strings.Contains(result.stderr, want) {
						t.Errorf("stderr = %q, want it to contain %q", result.stderr, want)
					}
				}
				if got := hits.Load(); got != 0 {
					t.Errorf("requests sent = %d, want 0", got)
				}
			})
		}
	})

	t.Run("document resolution is sent on v1beta", func(t *testing.T) {
		server, body, _ := newServer(t)
		result := runCLI(t, dir, nil, append(plainArgs(server.URL), "analyze", "-i", pdf, "--resolution", "high")...)
		if result.err != nil {
			t.Fatalf("analyze failed: %v\nstderr: %s", result.err, result.stderr)
		}
		if got := partsByType(t, *body)["document"]; got["resolution"] != "high" {
			t.Errorf("document block = %#v, want resolution high", got)
		}
	})

	t.Run("a mode no input takes is rejected", func(t *testing.T) {
		server, _, hits := newServer(t)
		result := runCLI(t, dir, nil, append(plainArgs(server.URL), "analyze", "-i", pdf, "--processing", "agentic")...)
		if code := exitCode(t, result); code != 2 {
			t.Errorf("exit code = %d, want 2\nstderr: %s", code, result.stderr)
		}
		if !strings.Contains(result.stderr, "--processing applies to video, audio, and document inputs") ||
			!strings.Contains(result.stderr, `"agentic"`) {
			t.Errorf("stderr = %q, want the modality hint naming the value", result.stderr)
		}
		if got := hits.Load(); got != 0 {
			t.Errorf("requests sent = %d, want 0", got)
		}
	})

	t.Run("dry-run previews a video block for an untyped files handle and a video-only mode", func(t *testing.T) {
		server, _, hits := newServer(t)
		result := runCLI(t, dir, nil, append(plainArgs(server.URL), "analyze", "-i", "files/abc123", "--processing", "agentic", "--dry-run")...)
		if result.err != nil {
			t.Fatalf("dry-run failed: %v\nstderr: %s", result.err, result.stderr)
		}
		preview := result.stdout + result.stderr
		for _, want := range []string{`"type": "video"`, `"processing": "agentic"`, `"stream": true`} {
			if !strings.Contains(preview, want) {
				t.Errorf("preview missing %s\n%s", want, preview)
			}
		}
		if strings.Contains(preview, `"type": "document"`) {
			t.Errorf("preview shows a document block for a video-only mode\n%s", preview)
		}
		if got := hits.Load(); got != 0 {
			t.Errorf("requests sent = %d, want 0", got)
		}
	})

	t.Run("dry-run on v1 previews a video block for an untyped files handle", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			args []string
			want string
		}{
			{"processing", []string{"--processing", "static"}, `"processing": "static"`},
			{"resolution", []string{"--resolution", "high"}, `"resolution": "high"`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				server, _, hits := newServer(t)
				args := append(plainArgs(server.URL), "--api-version", "v1", "analyze", "-i", "files/abc123", "--dry-run")
				result := runCLI(t, dir, nil, append(args, tc.args...)...)
				if result.err != nil {
					t.Fatalf("dry-run failed: %v\nstderr: %s", result.err, result.stderr)
				}
				preview := result.stdout + result.stderr
				for _, want := range []string{`"type": "video"`, tc.want} {
					if !strings.Contains(preview, want) {
						t.Errorf("preview missing %s\n%s", want, preview)
					}
				}
				if got := hits.Load(); got != 0 {
					t.Errorf("requests sent = %d, want 0", got)
				}
			})
		}
	})

	t.Run("dry-run on v1 still rejects an explicit document type", func(t *testing.T) {
		server, _, _ := newServer(t)
		result := runCLI(t, dir, nil, append(plainArgs(server.URL), "--api-version", "v1", "analyze", "-i", "files/abc123", "--mime-type", "application/pdf", "--processing", "static", "--dry-run")...)
		if code := exitCode(t, result); code != 2 {
			t.Errorf("exit code = %d, want 2\nstderr: %s", code, result.stderr)
		}
		if !strings.Contains(result.stderr, "--api-version v1beta") {
			t.Errorf("stderr does not point at v1beta\n%s", result.stderr)
		}
	})

	t.Run("dry-run still rejects a video-only mode on an explicit document type", func(t *testing.T) {
		server, _, _ := newServer(t)
		result := runCLI(t, dir, nil, append(plainArgs(server.URL), "analyze", "-i", "files/abc123", "--mime-type", "application/pdf", "--processing", "agentic", "--dry-run")...)
		if code := exitCode(t, result); code != 2 {
			t.Errorf("exit code = %d, want 2\nstderr: %s", code, result.stderr)
		}
	})
}
