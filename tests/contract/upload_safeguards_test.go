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
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// TestUploadSafeguards pins what --upload checks before anything is sent and
// how it spends uploads: Files API size limits and "nothing to upload" are
// usage errors raised with zero requests, a path repeated across --input flags
// is uploaded once, and a multi-input transcribe uploads each file when its
// turn runs.
func TestUploadSafeguards(t *testing.T) {
	dir := t.TempDir()
	// sized creates a sparse file of the given size; no bytes are written.
	sized := func(name string, size int64) string {
		t.Helper()
		path := filepath.Join(dir, name)
		f, err := os.Create(path)
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		if err := f.Truncate(size); err != nil {
			t.Fatal(err)
		}
		return path
	}
	small := func(name string) string {
		t.Helper()
		path := filepath.Join(dir, name)
		if err := os.WriteFile(path, []byte(name+"-bytes"), 0o644); err != nil {
			t.Fatal(err)
		}
		return path
	}

	// interactionMock answers uploads like newUploadMock and every other
	// request as a completed interaction, recording the interaction bodies.
	interactionMock := func(t *testing.T) (*uploadMock, *[]map[string]any) {
		t.Helper()
		mock := newUploadMock(t)
		var bodies []map[string]any
		mock.respond = func(w http.ResponseWriter, r uploadRequest) bool {
			if r.command != "" {
				return false
			}
			var body map[string]any
			if err := json.Unmarshal(r.body, &body); err != nil {
				t.Errorf("decode interaction request: %v", err)
			}
			bodies = append(bodies, body)
			w.Header().Set("Content-Type", "application/json")
			fmt.Fprint(w, completedInteraction("answer", ""))
			return true
		}
		return mock, &bodies
	}

	t.Run("files over the Files API limits are rejected before any request", func(t *testing.T) {
		for _, tc := range []struct {
			name, path string
			want       string
		}{
			{"pdf over 50 MB", sized("big.pdf", 50<<20+1), "the Files API accepts PDF, Office, and OpenDocument files up to 50 MB"},
			{"video over 2 GB", sized("big.mp4", 2<<30+1), "the Files API accepts files up to 2 GB"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mock := newUploadMock(t)
				result := runCLI(t, dir, nil, append(plainArgs(mock.URL), "analyze", "-i", tc.path, "--upload")...)
				if code := exitCode(t, result); code != 2 {
					t.Errorf("exit code = %d, want 2\nstderr: %s", code, result.stderr)
				}
				if !strings.Contains(result.stderr, tc.want) {
					t.Errorf("stderr = %q, want it to contain %q", result.stderr, tc.want)
				}
				if result.stdout != "" {
					t.Errorf("stdout = %q, want empty", result.stdout)
				}
				if got := len(mock.recorded()); got != 0 {
					t.Errorf("requests sent = %d, want 0", got)
				}
			})
		}
	})

	t.Run("a file at the document limit and a large CSV pass validation", func(t *testing.T) {
		for _, path := range []string{sized("edge.pdf", 50<<20), sized("rows.csv", 50<<20+1)} {
			mock := newUploadMock(t)
			result := runCLI(t, dir, nil, append(plainArgs(mock.URL), "--dry-run", "analyze", "-i", path, "--upload")...)
			if result.err != nil {
				t.Errorf("%s: dry-run failed: %v\nstderr: %s", filepath.Base(path), result.err, result.stderr)
			}
		}
	})

	t.Run("an upload with nothing to upload is a usage error", func(t *testing.T) {
		notes := small("notes.txt")
		for _, tc := range []struct {
			name string
			args []string
		}{
			{"only a files reference", []string{"analyze", "-i", "files/abc123", "--upload"}},
			{"only a YouTube URL", []string{"analyze", "-i", "https://youtu.be/dQw4w9WgXcQ", "--upload"}},
			{"only a text file", []string{"analyze", "-i", notes, "--upload"}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				mock := newUploadMock(t)
				result := runCLI(t, dir, nil, append(plainArgs(mock.URL), tc.args...)...)
				if code := exitCode(t, result); code != 2 {
					t.Errorf("exit code = %d, want 2\nstderr: %s", code, result.stderr)
				}
				if !strings.Contains(result.stderr, "--upload has nothing to upload") {
					t.Errorf("stderr = %q, want the nothing-to-upload error", result.stderr)
				}
				if got := len(mock.recorded()); got != 0 {
					t.Errorf("requests sent = %d, want 0", got)
				}
			})
		}
	})

	t.Run("a repeated path is uploaded once and reused", func(t *testing.T) {
		clip := small("clip.mp4")
		mock, bodies := interactionMock(t)
		result := runCLI(t, dir, nil, append(plainArgs(mock.URL), "analyze", "-i", clip, "-i", clip, "--upload", "Compare them")...)
		if result.err != nil {
			t.Fatalf("analyze failed: %v\nstderr: %s", result.err, result.stderr)
		}
		starts := 0
		for _, r := range mock.recorded() {
			if r.command == "start" {
				starts++
			}
		}
		if starts != 1 {
			t.Errorf("upload sessions started = %d, want 1 for a repeated path", starts)
		}
		if len(*bodies) != 1 {
			t.Fatalf("interaction requests = %d, want 1", len(*bodies))
		}
		parts := assertUserInputStepParts(t, (*bodies)[0])
		if len(parts) != 3 || parts[0]["uri"] == nil || parts[0]["uri"] != parts[1]["uri"] {
			t.Errorf("parts = %#v, want two media blocks sharing one uploaded URI and the question", parts)
		}
	})

	t.Run("transcribe uploads each file when its turn runs", func(t *testing.T) {
		first, second := small("one.mp3"), small("two.mp3")
		mock, bodies := interactionMock(t)
		result := runCLIInDir(t, dir, dir, nil, append(plainArgs(mock.URL), "transcribe", "-i", first, "-i", second, "--upload")...)
		if result.err != nil {
			t.Fatalf("transcribe failed: %v\nstderr: %s", result.err, result.stderr)
		}
		var order []string
		for _, r := range mock.recorded() {
			switch {
			case r.command == "start":
				order = append(order, "upload")
			case r.command == "":
				order = append(order, "interaction")
			}
		}
		if got, want := strings.Join(order, " "), "upload interaction upload interaction"; got != want {
			t.Errorf("request order = %q, want %q", got, want)
		}
		if len(*bodies) != 2 {
			t.Errorf("interaction requests = %d, want 2", len(*bodies))
		}
	})
}
