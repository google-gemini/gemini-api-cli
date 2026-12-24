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
	"encoding/binary"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/google-gemini/gemini-api-cli/internal/clierrors"
	"github.com/google-gemini/gemini-api-cli/internal/flagutil"
	"github.com/google-gemini/gemini-api-cli/internal/output"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/environments"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/models/interactions"
	"github.com/google-gemini/gemini-api-cli/internal/sdk"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/sdkinternal/config"
	"github.com/google-gemini/gemini-api-cli/internal/sdk/sdkinternal/hooks"
	"github.com/spf13/cobra"
)

func TestParseTimestamp(t *testing.T) {
	valid := map[string]int64{
		"7":            7000,
		"7.25":         7250,
		"01:02":        62000,
		"01:02.5":      62500,
		"01:02,500":    62500,
		"1:00:00":      3600000,
		"01:02:03.004": 3723004,
		" 00:05 ":      5000,
		"125.5":        125500,
		"90:15":        5415000,
		"01:02:03,250": 3723250,
		"0.100s":       100,
		"12.345s":      12345,
		"90s":          90000,
	}
	for in, want := range valid {
		got, err := parseTimestamp(in)
		if err != nil || got != want {
			t.Errorf("parseTimestamp(%q) = %d, %v; want %d", in, got, err, want)
		}
	}
	for _, in := range []string{"", "soon", "1:2:3:4", "-1", "00:-5", "1::2",
		"00:99", "00:60", "1.5:00", "00:00:61", "0:75:00", "1e3", "Inf", "0x10", "00: 05", "5.", "s", "00:05s", "5ss"} {
		if got, err := parseTimestamp(in); err == nil {
			t.Errorf("parseTimestamp(%q) = %d, want an error", in, got)
		}
	}
}

func TestFormatTimestamp(t *testing.T) {
	for ms, want := range map[int64]string{
		0:       "00:00",
		1000:    "00:01",
		3500:    "00:03.5",
		61250:   "01:01.25",
		3723004: "01:02:03.004",
		-5:      "00:00",
	} {
		if got := formatTimestamp(ms); got != want {
			t.Errorf("formatTimestamp(%d) = %q, want %q", ms, got, want)
		}
		if ms >= 0 {
			if back, err := parseTimestamp(formatTimestamp(ms)); err != nil || back != ms {
				t.Errorf("parseTimestamp(formatTimestamp(%d)) = %d, %v; want a round trip", ms, back, err)
			}
		}
	}
}

func TestSpeakerLabels(t *testing.T) {
	// Speakers are numbered by first appearance whatever the raw scheme: the
	// live API's zero-based "spk:0", the documented "spk_1", or anything else.
	labels := speakerLabels{}
	for _, tc := range []struct{ raw, want string }{
		{"spk:1", "Speaker 1"}, {"spk:0", "Speaker 2"}, {"spk:1", "Speaker 1"},
		{"spk_7", "Speaker 3"}, {"", "Speaker"}, {"spk:0", "Speaker 2"},
	} {
		if got := labels.label(tc.raw); got != tc.want {
			t.Errorf("label(%q) = %q, want %q", tc.raw, got, tc.want)
		}
	}
}

func TestSegmentsFromWords(t *testing.T) {
	str := func(s string) *string { return &s }
	idx := func(i int) *int { return &i }
	word := func(text, speaker, start, end string, si, ei int) *interactions.WordInfo {
		w := &interactions.WordInfo{Text: str(text), Speaker: str(speaker), StartOffset: str(start), EndOffset: str(end)}
		if si >= 0 {
			w.StartIndex, w.EndIndex = idx(si), idx(ei)
		}
		return w
	}
	all := segmentOptions{speakers: true, timestamps: true}
	tests := []struct {
		name  string
		block wordBlock
		opts  segmentOptions
		want  []transcriptSegment
	}{
		{
			name: "segment text keeps the response punctuation",
			block: wordBlock{text: "Hello, world. Hi!", words: []*interactions.WordInfo{
				word("Hello", "spk:0", "0s", "0.5s", 0, 5),
				word("world", "spk:0", "0.6s", "1s", 7, 12),
				word("Hi", "spk:1", "1.2s", "1.4s", 14, 16),
			}},
			opts: all,
			want: []transcriptSegment{
				{Speaker: "Speaker 1", StartTime: "00:00", EndTime: "00:01", Content: "Hello, world."},
				{Speaker: "Speaker 2", StartTime: "00:01.2", EndTime: "00:01.4", Content: "Hi!"},
			},
		},
		{
			name: "languages without spaces are not split apart",
			block: wordBlock{text: "こんにちは世界。", words: []*interactions.WordInfo{
				word("こんにちは", "spk:0", "0s", "1s", 0, 15),
				word("世界", "spk:0", "1s", "2s", 15, 21),
			}},
			opts: all,
			want: []transcriptSegment{{Speaker: "Speaker 1", StartTime: "00:00", EndTime: "00:02", Content: "こんにちは世界。"}},
		},
		{
			name: "missing indices fall back to joining words",
			block: wordBlock{text: "Hello world", words: []*interactions.WordInfo{
				word("Hello", "spk:0", "0s", "0.5s", -1, -1),
				word("world", "spk:0", "0.6s", "1s", -1, -1),
			}},
			opts: all,
			want: []transcriptSegment{{Speaker: "Speaker 1", StartTime: "00:00", EndTime: "00:01", Content: "Hello world"}},
		},
		{
			name: "out-of-range indices fall back to joining words",
			block: wordBlock{text: "Hi", words: []*interactions.WordInfo{
				word("Hi", "spk:0", "0s", "0.5s", 0, 99),
			}},
			opts: all,
			want: []transcriptSegment{{Speaker: "Speaker 1", StartTime: "00:00", EndTime: "00:00.5", Content: "Hi"}},
		},
		{
			name: "a long pause splits one speaker's turn",
			block: wordBlock{text: "one two", words: []*interactions.WordInfo{
				word("one", "spk:0", "0s", "1s", 0, 3),
				word("two", "spk:0", "3s", "4s", 4, 7),
			}},
			opts: all,
			want: []transcriptSegment{
				{Speaker: "Speaker 1", StartTime: "00:00", EndTime: "00:01", Content: "one"},
				{Speaker: "Speaker 1", StartTime: "00:03", EndTime: "00:04", Content: "two"},
			},
		},
		{
			name: "without speakers every sentence is a segment",
			block: wordBlock{text: "A. B.", words: []*interactions.WordInfo{
				word("A", "spk:0", "0s", "0.1s", 0, 1),
				word("B", "spk:0", "0.2s", "0.3s", 3, 4),
			}},
			opts: segmentOptions{timestamps: true},
			want: []transcriptSegment{
				{StartTime: "00:00", EndTime: "00:00.1", Content: "A."},
				{StartTime: "00:00.2", EndTime: "00:00.3", Content: "B."},
			},
		},
		{
			name: "captions are capped in duration",
			block: wordBlock{text: "a b c", words: []*interactions.WordInfo{
				word("a", "spk:0", "0s", "1s", 0, 1),
				word("b", "spk:0", "1s", "6s", 2, 3),
				word("c", "spk:0", "6s", "8s", 4, 5),
			}},
			opts: segmentOptions{speakers: true, timestamps: true, captions: true},
			want: []transcriptSegment{
				{Speaker: "Speaker 1", StartTime: "00:00", EndTime: "00:06", Content: "a b"},
				{Speaker: "Speaker 1", StartTime: "00:06", EndTime: "00:08", Content: "c"},
			},
		},
		{
			name: "caption width counts the speaker prefix",
			block: wordBlock{text: strings.Repeat("a", 40) + " " + strings.Repeat("b", 40), words: []*interactions.WordInfo{
				word(strings.Repeat("a", 40), "spk:0", "0s", "1s", 0, 40),
				word(strings.Repeat("b", 40), "spk:0", "1s", "2s", 41, 81),
			}},
			opts: segmentOptions{speakers: true, timestamps: true, captions: true},
			want: []transcriptSegment{
				{Speaker: "Speaker 1", StartTime: "00:00", EndTime: "00:01", Content: strings.Repeat("a", 40)},
				{Speaker: "Speaker 1", StartTime: "00:01", EndTime: "00:02", Content: strings.Repeat("b", 40)},
			},
		},
		{
			name: "a sentence's last word is not stranded in its own cue",
			block: wordBlock{text: strings.Repeat("x", 70) + " morning.", words: []*interactions.WordInfo{
				word(strings.Repeat("x", 70), "spk:0", "0s", "6s", 0, 70),
				word("morning", "spk:0", "6s", "7.5s", 71, 78),
			}},
			opts: segmentOptions{speakers: true, timestamps: true, captions: true},
			want: []transcriptSegment{
				{Speaker: "Speaker 1", StartTime: "00:00", EndTime: "00:07.5", Content: strings.Repeat("x", 70) + " morning."},
			},
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := segmentsFromWords([]wordBlock{tt.block}, tt.opts)
			if err != nil {
				t.Fatalf("segmentsFromWords: %v", err)
			}
			if !reflect.DeepEqual(got, tt.want) {
				t.Errorf("segmentsFromWords =\n%+v\nwant\n%+v", got, tt.want)
			}
		})
	}
}

// captionWords builds word_info annotations for text, one word per
// space-separated token (trailing punctuation stays in the text only, as the
// live API returns it), stepMs apart with no pauses.
func captionWords(text, speaker string, stepMs int) []*interactions.WordInfo {
	var words []*interactions.WordInfo
	offset := 0
	for i, token := range strings.Fields(text) {
		start := strings.Index(text[offset:], token) + offset
		bare := strings.TrimRight(token, ".,!?")
		w := &interactions.WordInfo{
			Text:        &bare,
			Speaker:     &speaker,
			StartOffset: stringPtr(fmt.Sprintf("%.3fs", float64(i*stepMs)/1000)),
			EndOffset:   stringPtr(fmt.Sprintf("%.3fs", float64(i*stepMs+stepMs-50)/1000)),
			StartIndex:  &start,
		}
		end := start + len(bare)
		w.EndIndex = &end
		words = append(words, w)
		offset = start + len(token)
	}
	return words
}

// TestCaptionCuesStayWithinWidth pins the caption width rules: cues split at
// sentence ends (so a sentence-final word can't drag a cue that already
// crossed a sentence boundary past the cap), and the sentence-final overflow
// is bounded.
func TestCaptionCuesStayWithinWidth(t *testing.T) {
	opts := segmentOptions{speakers: true, timestamps: true, captions: true}
	cueWidth := func(seg transcriptSegment) int { return len(seg.Speaker) + len(": ") + len(seg.Content) }

	// From a live clip: this used to render as one 89-byte cue.
	text := "budget is tight this quarter. We may need to delay the migration by two weeks."
	got, err := segmentsFromWords([]wordBlock{{text: text, words: captionWords(text, "spk:1", 300)}}, opts)
	if err != nil {
		t.Fatal(err)
	}
	var contents []string
	for _, seg := range got {
		contents = append(contents, seg.Content)
		if w := cueWidth(seg); w > captionMaxBytes {
			t.Errorf("cue %q is %d bytes, want <= %d", seg.Content, w, captionMaxBytes)
		}
	}
	if want := []string{"budget is tight this quarter.", "We may need to delay the migration by two weeks."}; !reflect.DeepEqual(contents, want) {
		t.Errorf("cues = %q, want %q", contents, want)
	}

	// A sentence-final word may overflow by at most captionSentenceSlackBytes.
	long := strings.Repeat("x", 70) + " verylongsentencefinalword."
	got, err = segmentsFromWords([]wordBlock{{text: long, words: captionWords(long, "spk:0", 300)}}, opts)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 || got[1].Content != "verylongsentencefinalword." {
		t.Errorf("segments = %+v, want the oversized final word in its own cue", got)
	}
	for _, seg := range got {
		if w := cueWidth(seg); w > captionMaxBytes+captionSentenceSlackBytes {
			t.Errorf("cue %q is %d bytes, want <= %d", seg.Content, w, captionMaxBytes+captionSentenceSlackBytes)
		}
	}
}

func TestRenderSRT(t *testing.T) {
	segments := []transcriptSegment{
		{Speaker: "Speaker 1", StartTime: "00:00", EndTime: "00:02", Content: " Hello. "},
		// Crosstalk overlaps the previous segment; a zero-length caption is legal.
		{Speaker: "Speaker 2", StartTime: "00:01", EndTime: "00:01", Content: "Hi."},
	}
	got, err := renderSRT(segments, true)
	want := "1\n00:00:00,000 --> 00:00:02,000\nSpeaker 1: Hello.\n\n" +
		"2\n00:00:01,000 --> 00:00:01,000\nSpeaker 2: Hi.\n\n"
	if err != nil || got != want {
		t.Errorf("renderSRT = %q, %v; want %q", got, err, want)
	}

	got, err = renderSRT(segments[:1], false)
	if want := "1\n00:00:00,000 --> 00:00:02,000\nHello.\n\n"; err != nil || got != want {
		t.Errorf("renderSRT without speakers = %q, %v; want %q", got, err, want)
	}

	for wantErr, bad := range map[string][]transcriptSegment{
		"bad start_time":                {{StartTime: "soon", EndTime: "00:01", Content: "x"}},
		"bad end_time":                  {{StartTime: "00:01", EndTime: "00:99", Content: "x"}},
		"is before start_time":          {{StartTime: "00:05", EndTime: "00:04", Content: "x"}},
		"before the previous segment's": {{StartTime: "00:05", EndTime: "00:06", Content: "x"}, {StartTime: "00:04", EndTime: "00:07", Content: "y"}},
	} {
		if got, err := renderSRT(bad, false); err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("renderSRT(%+v) = %q, %v; want an error containing %q", bad, got, err, wantErr)
		}
	}
}

func TestNormalizeFileID(t *testing.T) {
	maxID := strings.Repeat("a", 40)
	for in, wantID := range map[string]string{"files/abc-1": "abc-1", "a": "a", "  files/abc  ": "abc", maxID: maxID} {
		name, id, ok := normalizeFileID(in)
		if !ok || id != wantID || name != "files/"+wantID {
			t.Errorf("normalizeFileID(%q) = %q, %q, %t; want files/%s", in, name, id, ok, wantID)
		}
	}
	for _, in := range []string{"", "files/", "files/a/b", "a/../b", "files/a b", "files/a?b",
		"files/ABC", "abc_2", "abc.x", "-abc", "abc-", maxID + "a"} {
		if name, id, ok := normalizeFileID(in); ok {
			t.Errorf("normalizeFileID(%q) = %q, %q; want rejection", in, name, id)
		}
	}
}

func TestDetectMIME(t *testing.T) {
	tests := []struct{ path, override, want string }{
		{"clip.MP3", "", "audio/mp3"},
		{"clip.mov", "", "video/mov"},
		{"doc.pdf", "", "application/pdf"},
		{"clip.mp3", " audio/wav ", "audio/wav"},
		{"clip.mp3", "Audio/WAV", "audio/wav"},
		{"scan.TIFF", "", "image/tiff"},
		{"clip.mkv", "", "video/x-matroska"},
		// Office and OpenDocument types resolve from the built-in table, not the host's mime database.
		{"memo.doc", "", "application/msword"},
		{"memo.DOCX", "", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{"memo.dotx", "", "application/vnd.openxmlformats-officedocument.wordprocessingml.template"},
		{"memo.odt", "", "application/vnd.oasis.opendocument.text"},
		{"deck.ppt", "", "application/vnd.ms-powerpoint"},
		{"deck.pptx", "", "application/vnd.openxmlformats-officedocument.presentationml.presentation"},
		{"deck.odp", "", "application/vnd.oasis.opendocument.presentation"},
		{"sheet.xls", "", "application/vnd.ms-excel"},
		{"sheet.xlsx", "", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
		{"sheet.ods", "", "application/vnd.oasis.opendocument.spreadsheet"},
		{"noext", "", ""},
	}
	for _, tt := range tests {
		if got := detectMIME(tt.path, tt.override); got != tt.want {
			t.Errorf("detectMIME(%q, %q) = %q, want %q", tt.path, tt.override, got, tt.want)
		}
	}
}

func TestContentClassOf(t *testing.T) {
	tests := []struct {
		mime         string
		wantClass    contentClass
		wantSendable bool
	}{
		{"image/png", contentImage, true},
		{"image/svg+xml", contentImage, false},
		{"audio/mp3", contentAudio, true},
		{"audio/amr", contentAudio, false},
		{"video/mov", contentVideo, true},
		{"video/quicktime", contentVideo, false},
		{"video/x-matroska", contentVideo, false},
		{"application/pdf", contentDocument, true},
		// CSV is a document by enum even though it is textual.
		{"text/csv", contentDocument, true},
		{"application/vnd.openxmlformats-officedocument.wordprocessingml.document", contentDocument, true},
		{"application/vnd.oasis.opendocument.spreadsheet", contentDocument, true},
		{"text/plain", contentText, true},
		{"text/x-go", contentText, true},
		{"application/json", contentText, true},
		{"application/rtf", contentDocument, false},
		{"application/octet-stream", contentDocument, false},
		{"", contentDocument, false},
	}
	for _, tt := range tests {
		if class, sendable := contentClassOf(tt.mime); class != tt.wantClass || sendable != tt.wantSendable {
			t.Errorf("contentClassOf(%q) = %d, %t; want %d, %t", tt.mime, class, sendable, tt.wantClass, tt.wantSendable)
		}
	}
}

// TestMIMETableIsSendable pins every curated extension to a MIME type the
// Interactions API accepts, so detection never yields a request it rejects.
func TestMIMETableIsSendable(t *testing.T) {
	for ext, mimeType := range mimeByExtension {
		if _, sendable := contentClassOf(mimeType); !sendable {
			t.Errorf("mimeByExtension[%q] = %q is outside the interactions mime_type enums", ext, mimeType)
		}
		if ext != strings.ToLower(ext) || !strings.HasPrefix(ext, ".") {
			t.Errorf("mimeByExtension key %q must be a lower-case extension", ext)
		}
	}
	// An upload-only entry that became sendable belongs in mimeByExtension.
	for ext, mimeType := range uploadOnlyMIME {
		if _, sendable := contentClassOf(mimeType); sendable {
			t.Errorf("uploadOnlyMIME[%q] = %q is sendable; move it to mimeByExtension", ext, mimeType)
		}
		if _, dup := mimeByExtension[ext]; dup {
			t.Errorf("extension %q is in both MIME tables", ext)
		}
	}
}

func TestIsYouTubeURL(t *testing.T) {
	for _, in := range []string{"https://youtu.be/x", "https://www.youtube.com/watch?v=x", "http://m.youtube.com/watch?v=x", "https://music.youtube.com/watch?v=x"} {
		if !isYouTubeURL(in) {
			t.Errorf("isYouTubeURL(%q) = false", in)
		}
	}
	for _, in := range []string{"youtu.be/x", "https://youtube.com.evil.example/x", "https://example.com/youtu.be", "ftp://youtu.be/x"} {
		if isYouTubeURL(in) {
			t.Errorf("isYouTubeURL(%q) = true", in)
		}
	}
}

func TestMediaContentBlock(t *testing.T) {
	tests := []struct {
		mime     string
		wantType interactions.ContentType
	}{
		{"image/png", interactions.ContentTypeImage},
		{"audio/mp3", interactions.ContentTypeAudio},
		{"video/mp4", interactions.ContentTypeVideo},
		{"application/pdf", interactions.ContentTypeDocument},
		{"", interactions.ContentTypeDocument},
	}
	for _, tt := range tests {
		for _, inline := range []bool{true, false} {
			block := mediaContentBlock(tt.mime, "payload", inline)
			if block.Type != tt.wantType {
				t.Errorf("mediaContentBlock(%q).Type = %q, want %q", tt.mime, block.Type, tt.wantType)
			}
			var data, uri *string
			switch {
			case block.ImageContent != nil:
				data, uri = block.ImageContent.Data, block.ImageContent.URI
			case block.AudioContent != nil:
				data, uri = block.AudioContent.Data, block.AudioContent.URI
			case block.VideoContent != nil:
				data, uri = block.VideoContent.Data, block.VideoContent.URI
			case block.DocumentContent != nil:
				data, uri = block.DocumentContent.Data, block.DocumentContent.URI
			}
			set, unset := data, uri
			if !inline {
				set, unset = uri, data
			}
			if set == nil || *set != "payload" || unset != nil {
				t.Errorf("mediaContentBlock(%q, inline=%t): data=%v uri=%v", tt.mime, inline, data, uri)
			}
		}
	}
}

func TestTranscriptSchemaRequiredKeys(t *testing.T) {
	tests := []struct {
		speakers, timestamps bool
		want                 []string
	}{
		{true, true, []string{"content", "speaker", "start_time", "end_time"}},
		{false, true, []string{"content", "start_time", "end_time"}},
		{true, false, []string{"content", "speaker"}},
		{false, false, []string{"content"}},
	}
	for _, tt := range tests {
		schema := transcriptSchema(tt.speakers, tt.timestamps)
		items := schema["properties"].(map[string]any)["segments"].(map[string]any)["items"].(map[string]any)
		if got := items["required"].([]string); !reflect.DeepEqual(got, tt.want) {
			t.Errorf("transcriptSchema(%t, %t) required = %v, want %v", tt.speakers, tt.timestamps, got, tt.want)
		}
		props := items["properties"].(map[string]any)
		if len(props) != len(tt.want) {
			t.Errorf("transcriptSchema(%t, %t) properties = %v, want exactly %v", tt.speakers, tt.timestamps, props, tt.want)
		}
	}
}

func TestParseAudioMIME(t *testing.T) {
	tests := []struct {
		mime string
		want audioFormat
	}{
		{"audio/L16;codec=pcm;rate=24000", audioFormat{baseMIME: "audio/l16", sampleRate: 24000, channels: 1, isPCM: true}},
		{" audio/pcm ; Rate = 16000 ; channels=2 ", audioFormat{baseMIME: "audio/pcm", sampleRate: 16000, channels: 2, isPCM: true}},
		{"audio/l16", audioFormat{baseMIME: "audio/l16", channels: 1, isPCM: true}},
		// Unparseable or non-positive parameters are ignored, not trusted.
		{"audio/l16;rate=fast;channels=0;codec", audioFormat{baseMIME: "audio/l16", channels: 1, isPCM: true}},
		// Compressed audio is never PCM and gets no channel default.
		{"audio/mp3", audioFormat{baseMIME: "audio/mp3"}},
		{"audio/ogg;rate=48000", audioFormat{baseMIME: "audio/ogg", sampleRate: 48000}},
		{"", audioFormat{}},
	}
	for _, tt := range tests {
		if got := parseAudioMIME(tt.mime); got != tt.want {
			t.Errorf("parseAudioMIME(%q) = %+v, want %+v", tt.mime, got, tt.want)
		}
	}
}

func TestWavHeader(t *testing.T) {
	tests := []struct {
		pcmLen, sampleRate, channels int
		wantByteRate                 uint32
		wantBlockAlign               uint16
	}{
		{1000, 24000, 1, 48000, 2},
		{4, 48000, 2, 192000, 4},
		{0, 16000, 1, 32000, 2},
	}
	for _, tt := range tests {
		h := wavHeader(tt.pcmLen, tt.sampleRate, tt.channels)
		if len(h) != 44 {
			t.Fatalf("wavHeader length = %d, want 44", len(h))
		}
		for offset, want := range map[int]string{0: "RIFF", 8: "WAVE", 12: "fmt ", 36: "data"} {
			if got := string(h[offset : offset+4]); got != want {
				t.Errorf("wavHeader[%d:] = %q, want %q", offset, got, want)
			}
		}
		u16 := func(o int) uint16 { return binary.LittleEndian.Uint16(h[o:]) }
		u32 := func(o int) uint32 { return binary.LittleEndian.Uint32(h[o:]) }
		if u32(4) != uint32(36+tt.pcmLen) || u32(40) != uint32(tt.pcmLen) {
			t.Errorf("RIFF/data sizes = %d/%d, want %d/%d", u32(4), u32(40), 36+tt.pcmLen, tt.pcmLen)
		}
		if u32(16) != 16 || u16(20) != 1 || u16(34) != 16 {
			t.Errorf("fmt size/format/bits = %d/%d/%d, want 16/1 (PCM)/16", u32(16), u16(20), u16(34))
		}
		if u16(22) != uint16(tt.channels) || u32(24) != uint32(tt.sampleRate) {
			t.Errorf("channels/rate = %d/%d, want %d/%d", u16(22), u32(24), tt.channels, tt.sampleRate)
		}
		if u32(28) != tt.wantByteRate || u16(32) != tt.wantBlockAlign {
			t.Errorf("byteRate/blockAlign = %d/%d, want %d/%d", u32(28), u16(32), tt.wantByteRate, tt.wantBlockAlign)
		}
	}
}

func TestExtensionForAudioMIME(t *testing.T) {
	for mime, want := range map[string]string{
		"audio/mp3": ".mp3", "audio/mpeg": ".mp3", "audio/aac": ".aac", "audio/ogg": ".ogg",
		"audio/vorbis": ".ogg", "audio/flac": ".flac", "audio/opus": ".opus", "audio/m4a": ".m4a",
		"audio/mp4": ".m4a", "AUDIO/MP3; rate=44100": ".mp3",
		"audio/ogg_opus": ".ogg",
		// Raw PCM is wrapped as WAV; a WAV response already is one.
		"audio/l16;rate=24000": ".wav", "audio/wav": ".wav",
	} {
		if got, ok := extensionForAudioMIME(mime); !ok || got != want {
			t.Errorf("extensionForAudioMIME(%q) = %q, %t; want %q", mime, got, ok, want)
		}
	}
	// Headerless companded audio and unknown types have no playable form.
	for _, mime := range []string{"audio/alaw", "audio/mulaw", "audio/l8", "audio/unknown", ""} {
		if got, ok := extensionForAudioMIME(mime); ok {
			t.Errorf("extensionForAudioMIME(%q) = %q, want it rejected", mime, got)
		}
	}
}

// ttsCommand is a standalone tts command with the given flags parsed.
func ttsCommand(t *testing.T, flags ...string) *cobra.Command {
	t.Helper()
	cmd := &cobra.Command{Use: "tts"}
	attachTTS(cmd)
	if err := cmd.ParseFlags(flags); err != nil {
		t.Fatalf("parsing %v: %v", flags, err)
	}
	return cmd
}

func TestArtifactPath(t *testing.T) {
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)

	for out, want := range map[string]string{
		"speech.wav":                     filepath.Join(dir, "speech.wav"),
		"speech.WAV":                     filepath.Join(dir, "speech.WAV"),
		"speech":                         filepath.Join(dir, "speech.wav"),
		"speech.mp3":                     filepath.Join(dir, "speech.wav"),
		"v1.2/speech.mp3":                filepath.Join(dir, "v1.2", "speech.wav"),
		filepath.Join(dir, "abs", "a.b"): filepath.Join(dir, "abs", "a.wav"),
	} {
		got, err := artifactPath(ttsCommand(t, "--out", out), "out", "gemini-tts", ".wav")
		if err != nil || got != want {
			t.Errorf("artifactPath(--out %q) = %q, %v; want %q", out, got, err, want)
		}
	}

	defaultName := regexp.MustCompile(`^gemini-tts-\d+-[0-9a-f]{6}\.wav$`)
	// A directory — by trailing separator or because it exists — receives the
	// default-named file instead of becoming "<dir>.wav" or "<dir>/.wav".
	if err := os.Mkdir(filepath.Join(dir, "existing"), 0o755); err != nil {
		t.Fatal(err)
	}
	for out, wantDir := range map[string]string{
		"existing":  filepath.Join(dir, "existing"),
		"existing/": filepath.Join(dir, "existing"),
		"fresh/":    filepath.Join(dir, "fresh"),
	} {
		got, err := artifactPath(ttsCommand(t, "--out", out), "out", "gemini-tts", ".wav")
		if err != nil || filepath.Dir(got) != wantDir || !defaultName.MatchString(filepath.Base(got)) {
			t.Errorf("artifactPath(--out %q) = %q, %v; want %s/gemini-tts-<ms>-<hex>.wav", out, got, err, wantDir)
		}
	}

	seen := map[string]bool{}
	for _, flags := range [][]string{nil, {"--out", "  "}, nil} {
		got, err := artifactPath(ttsCommand(t, flags...), "out", "gemini-tts", ".wav")
		if err != nil || filepath.Dir(got) != dir || !defaultName.MatchString(filepath.Base(got)) {
			t.Errorf("artifactPath(%v) = %q, %v; want %s/gemini-tts-<ms>-<hex>.wav", flags, got, err, dir)
		}
		if seen[got] {
			t.Errorf("artifactPath default %q repeated", got)
		}
		seen[got] = true
	}
}

func TestParseTranscript(t *testing.T) {
	full := `{"segments":[{"speaker":"Speaker 1","start_time":"00:00","end_time":"00:02","content":"Hello."}]}`
	want := []transcriptSegment{{Speaker: "Speaker 1", StartTime: "00:00", EndTime: "00:02", Content: "Hello."}}
	for name, raw := range map[string]string{
		"bare":            full,
		"padded":          "\n  " + full + "\n",
		"json fence":      "```json\n" + full + "\n```",
		"anonymous fence": "```\n" + full + "\n```",
	} {
		got, err := parseTranscript(raw, true, true)
		if err != nil || !reflect.DeepEqual(got, want) {
			t.Errorf("parseTranscript(%s) = %+v, %v; want %+v", name, got, err, want)
		}
	}

	// A missing speaker is labelled rather than rejected, and only when asked for.
	noSpeaker := `{"segments":[{"content":"Hi.","start_time":"0","end_time":"1"}]}`
	if got, err := parseTranscript(noSpeaker, true, true); err != nil || got[0].Speaker != "Speaker" {
		t.Errorf("parseTranscript(speakers on) = %+v, %v; want the placeholder speaker", got, err)
	}
	if got, err := parseTranscript(noSpeaker, false, true); err != nil || got[0].Speaker != "" {
		t.Errorf("parseTranscript(speakers off) = %+v, %v; want no speaker", got, err)
	}
	// Timestamps are only required when requested.
	if _, err := parseTranscript(`{"segments":[{"content":"Hi."}]}`, false, false); err != nil {
		t.Errorf("parseTranscript(timestamps off) rejected a bare segment: %v", err)
	}

	for name, tt := range map[string]struct{ raw, wantErr string }{
		"not json":       {"Speaker 1: hello", "not valid JSON"},
		"no segments":    {`{"segments":[]}`, "no segments"},
		"wrong shape":    {`{"transcript":"hello"}`, "no segments"},
		"blank content":  {`{"segments":[{"content":"  ","start_time":"0","end_time":"1"}]}`, "segment 1 has no content"},
		"missing end":    {`{"segments":[{"content":"a","start_time":"0","end_time":"1"},{"content":"b","start_time":"1"}]}`, "segment 2 is missing start_time/end_time"},
		"unclosed fence": {"```json\n" + full[:len(full)-1], "not valid JSON"},
	} {
		if got, err := parseTranscript(tt.raw, true, true); err == nil || !strings.Contains(err.Error(), tt.wantErr) {
			t.Errorf("parseTranscript(%s) = %+v, %v; want an error containing %q", name, got, err, tt.wantErr)
		}
	}
}

func TestBuildSpeechConfig(t *testing.T) {
	speech := func(speaker, voice, language string) interactions.SpeechConfig {
		c := interactions.SpeechConfig{Voice: stringPtr(voice)}
		if speaker != "" {
			c.Speaker = stringPtr(speaker)
		}
		if language != "" {
			c.Language = stringPtr(language)
		}
		return c
	}
	single := []struct {
		flags []string
		want  interactions.SpeechConfig
	}{
		{nil, speech("", defaultTTSVoice, "")},
		{[]string{"--voice", " Puck ", "--language", " en-US "}, speech("", "Puck", "en-US")},
		{[]string{"--voice", " "}, speech("", defaultTTSVoice, "")},
		{[]string{"--voice", "Puck", "--multi-speaker", "  "}, speech("", "Puck", "")},
	}
	for _, tt := range single {
		got, label, err := buildSpeechConfig(ttsCommand(t, tt.flags...))
		if err != nil || label != *tt.want.Voice || got.SpeakerConfig != nil || !reflect.DeepEqual(got.ArrayOfSpeechConfig, []interactions.SpeechConfig{tt.want}) {
			t.Errorf("buildSpeechConfig(%v) = %+v, %v; want the single voice %+v", tt.flags, got, err, tt.want)
		}
	}

	got, label, err := buildSpeechConfig(ttsCommand(t, "--multi-speaker", " Alice = Kore ,, Bob=Puck, ", "--language", "en-GB"))
	wantSpeakers := []interactions.SpeechConfig{speech("Alice", "Kore", "en-GB"), speech("Bob", "Puck", "en-GB")}
	if err != nil || label != "multi-speaker Alice = Kore ,, Bob=Puck," || got.ArrayOfSpeechConfig != nil || got.SpeakerConfig == nil || !reflect.DeepEqual(got.SpeakerConfig.Speakers, wantSpeakers) {
		t.Errorf("buildSpeechConfig(multi-speaker) = %+v, %v; want speakers %+v", got, err, wantSpeakers)
	}

	for wantErr, flags := range map[string][]string{
		"mutually exclusive":                        {"--voice", "Puck", "--multi-speaker", "A=Kore"},
		`invalid --multi-speaker entry "A"`:         {"--multi-speaker", "A"},
		`entry "A="`:                                {"--multi-speaker", "A="},
		`entry "=Kore"`:                             {"--multi-speaker", "B=Puck,=Kore"},
		"exactly two Speaker=Voice entries (got 0)": {"--multi-speaker", " , ,"},
		"exactly two Speaker=Voice entries (got 1)": {"--multi-speaker", "A=Kore"},
		"exactly two Speaker=Voice entries (got 3)": {"--multi-speaker", "A=Kore,B=Puck,C=Zephyr"},
		`speaker "A" more than once`:                {"--multi-speaker", "A=Kore,A=Puck"},
		`speaker "A B" more than once`:              {"--multi-speaker", "A  B=Kore, A B =Puck"},
	} {
		if got, _, err := buildSpeechConfig(ttsCommand(t, flags...)); err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("buildSpeechConfig(%v) = %+v, %v; want an error containing %q", flags, got, err, wantErr)
		}
	}
}

func TestSpeakerTurns(t *testing.T) {
	turn := func(speaker, text string) speakerTurn { return speakerTurn{speaker: speaker, text: text} }
	alice, bob := turn("Alice", "hi."), turn("Bob", "yo.")
	valid := []struct {
		text     string
		speakers []string
		want     []speakerTurn
	}{
		{"Alice: hi. Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{alice, bob}},
		{"  Alice: hi.\nBob:yo.\n\nAlice : bye.\n", []string{"Alice", "Bob"}, []speakerTurn{alice, bob, turn("Alice", "bye.")}},
		{"Alice: hi.\r\nBob: yo.\r\n", []string{"Alice", "Bob"}, []speakerTurn{alice, bob}},
		{"Alice: hi\nBob: yo", []string{"Alice", "Bob"}, []speakerTurn{turn("Alice", "hi"), turn("Bob", "yo")}},
		// Every rune strings.Fields splits on separates labels and name words.
		{"Alice: hi.\u00a0Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{alice, bob}},
		{"Alice: hi.\u3000Bob\u2028: yo.", []string{"Alice", "Bob"}, []speakerTurn{alice, bob}},
		{"Dr\u00a0 Who: hi.", []string{"Dr Who"}, []speakerTurn{turn("Dr Who", "hi.")}},
		// A label may follow punctuation or a line break, but not a word on the same line.
		{"Alice: \"hi.\"Bob: \"yo.\"", []string{"Alice", "Bob"}, []speakerTurn{turn("Alice", "\"hi.\""), turn("Bob", "\"yo.\"")}},
		{"Ann: hi. MaryAnn: x. 2Ann: y. Ann: yo.", []string{"Ann", "Bo"}, []speakerTurn{turn("Ann", "hi. MaryAnn: x. 2Ann: y."), turn("Ann", "yo.")}},
		{"Alice: I told Bob: wait here.\nBob: yo.", []string{"Alice", "Bob"}, []speakerTurn{turn("Alice", "I told Bob: wait here."), bob}},
		// Line-initial bullets before speaker labels are stripped cleanly on every turn.
		{"- Alice: hi.\n- Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{alice, bob}},
		{"* Alice: hi.\n• Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{alice, bob}},
		{"> Alice: hi.\n  >> Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{alice, bob}},
		{"1. Alice: hi.\n2) Bob: yo.\n10. Alice: bye.", []string{"Alice", "Bob"}, []speakerTurn{alice, bob, turn("Alice", "bye.")}},
		// A quote opening the line goes with the label; a closing one stays in the turn.
		{"\"Alice: hi.\"\n\"Bob: yo.\"", []string{"Alice", "Bob"}, []speakerTurn{turn("Alice", "hi.\""), turn("Bob", "yo.\"")}},
		{"\u201cAlice: hi.\u201d Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{turn("Alice", "hi.\u201d"), bob}},
		// Punctuation or digits after words on the same line stay in the previous turn.
		{"Alice: hi. - Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{turn("Alice", "hi. -"), bob}},
		{"Alice: I have 2. Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{turn("Alice", "I have 2."), bob}},
		{"Alice: 42. Bob: That is correct.", []string{"Alice", "Bob"}, []speakerTurn{turn("Alice", "42."), turn("Bob", "That is correct.")}},
		// A combining mark is part of the word: neither "\u0936\u094d\u0930\u0940\u0930\u093e\u092e:" nor "\u0930\u093e\u092e\u0940:" holds a label for "\u0930\u093e\u092e".
		{"Alice: \u0936\u094d\u0930\u0940\u0930\u093e\u092e: \u0930\u093e\u092e\u0940: hi. \u0930\u093e\u092e: yo.", []string{"Alice", "\u0930\u093e\u092e"}, []speakerTurn{turn("Alice", "\u0936\u094d\u0930\u0940\u0930\u093e\u092e: \u0930\u093e\u092e\u0940: hi."), turn("\u0930\u093e\u092e", "yo.")}},
		// Marker scanning stops at the previous label, so names made of marker
		// runes stay labels; a punctuation-only turn after a label is kept.
		{"\U0001F600: \U0001F916: hi.", []string{"\U0001F600", "\U0001F916"}, []speakerTurn{turn("\U0001F916", "hi.")}},
		{"\U0001F600: hi.\n\U0001F916: yo.", []string{"\U0001F600", "\U0001F916"}, []speakerTurn{turn("\U0001F600", "hi."), turn("\U0001F916", "yo.")}},
		{"Alice: - Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{turn("Alice", "-"), bob}},
		{"Alice: ... Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{turn("Alice", "..."), bob}},
		{"Alice: \u2014 Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{turn("Alice", "\u2014"), bob}},
		// "Annual:" is not a label for "Ann"; an undeclared "Carol:" stays in the turn.
		{"Ann: Annual: report. Carol: yes. Bo: ok.", []string{"Ann", "Bo"}, []speakerTurn{turn("Ann", "Annual: report. Carol: yes."), turn("Bo", "ok.")}},
		// The longer name wins over a declared prefix of it.
		{"Alice: hi. Al: yo.", []string{"Al", "Alice"}, []speakerTurn{alice, turn("Al", "yo.")}},
		{"Dr  Who: hi.\nA.B: yo. AxB: no.", []string{"Dr Who", "A.B"}, []speakerTurn{turn("Dr Who", "hi."), turn("A.B", "yo. AxB: no.")}},
		// A label with nothing to say is dropped, whether or not space follows.
		{"Alice: Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{bob}},
		{"Alice:Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{bob}},
		// Per-turn style annotations in square brackets (parentheticals like "(CEO)" are not styles).
		{"Alice [whispered urgently]: hi. Bob [excited]: yo.", []string{"Alice", "Bob"}, []speakerTurn{
			{speaker: "Alice", style: "whispered urgently", text: "hi."},
			{speaker: "Bob", style: "excited", text: "yo."},
		}},
		{"Alice: hi. Bob (CEO): yo.", []string{"Alice", "Bob"}, []speakerTurn{
			{speaker: "Alice", text: "hi. Bob (CEO): yo."},
		}},
		{"- Alice [calm]: hi.\n- Bob: yo.", []string{"Alice", "Bob"}, []speakerTurn{
			{speaker: "Alice", style: "calm", text: "hi."},
			bob,
		}},
	}
	for _, tt := range valid {
		if got, err := speakerTurns(tt.text, tt.speakers); err != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("speakerTurns(%q, %q) = %+v, %v; want %+v", tt.text, tt.speakers, got, err, tt.want)
		}
	}

	for text, wantErr := range map[string]string{
		"hi. Bob: yo.":                      `text before the first speaker label: "hi."`,
		"- hi. Bob: yo.":                    `text before the first speaker label: "- hi."`,
		"(intro) Bob: yo.":                  `text before the first speaker label: "(intro)"`,
		"1.5 Bob: yo.":                      `text before the first speaker label: "1.5"`,
		strings.Repeat("é", 70) + " Bob: x": `label: "` + strings.Repeat("é", 60) + `…"`,
		"alice: hi. bob: yo.":               "the text has no speaker label",
		"Alice:  \n Bob: \n":                "every speaker turn is empty",
	} {
		if got, err := speakerTurns(text, []string{"Alice", "Bob"}); err == nil || !strings.Contains(err.Error(), wantErr) {
			t.Errorf("speakerTurns(%q) = %+v, %v; want an error containing %q", text, got, err, wantErr)
		}
	}
}

func TestTTSInput(t *testing.T) {
	speech := func(flags ...string) *interactions.SpeechConfigUnion {
		t.Helper()
		s, _, err := buildSpeechConfig(ttsCommand(t, flags...))
		if err != nil {
			t.Fatal(err)
		}
		return s
	}
	single, multi := speech(), speech("--multi-speaker", "Alice=Kore,Bob=Puck")
	const script = "Alice: hi. Bob: yo."
	plain := []interactions.Content{textContentBlock(script)}
	annotated := func(speaker, text string) interactions.Content {
		return interactions.CreateContentText(interactions.TextContent{
			Text: text,
			Annotations: []interactions.Annotation{interactions.CreateAnnotationSpeechMetadata(
				interactions.SpeechAnnotation{Speaker: stringPtr(speaker)})},
		})
	}
	turns := []interactions.Content{annotated("Alice", "hi."), annotated("Bob", "yo.")}
	for _, tt := range []struct {
		model  string
		speech *interactions.SpeechConfigUnion
		want   []interactions.Content
	}{
		{defaultTTSModel, single, plain},
		{defaultTTSModel, multi, turns},
		{"gemini-3.8-flash-lite-tts", multi, turns},
		{"gemini-3.1-flash-tts-preview", multi, plain},
		{"gemini-2.5-flash-preview-tts", multi, plain},
		{"gemini-2.5-pro-preview-tts", multi, plain},
		{"gemini-2.5-flash-tts", multi, plain},
		{"gemini-2.5-pro-tts", multi, plain},
	} {
		if got, absent, err := ttsInput(tt.model, script, "", tt.speech); err != nil || absent != nil || !reflect.DeepEqual(got, tt.want) {
			t.Errorf("ttsInput(%s, multi=%t) = %+v, %q, %v; want %+v", tt.model, tt.speech.SpeakerConfig != nil, got, absent, err, tt.want)
		}
	}

	// Absent speakers follow the parsed turns on current models and a word
	// match on legacy ones.
	for _, tt := range []struct {
		model, text string
		speech      *interactions.SpeechConfigUnion
		want        []string
	}{
		{defaultTTSModel, "Dr  Who: hi. Bob: yo.", speech("--multi-speaker", "Dr Who=Kore,Bob=Puck"), nil},
		{defaultTTSModel, "Alice: hi, Bob.", multi, []string{"Bob"}},
		{"gemini-3.1-flash-tts-preview", "Alice: hi, Bob.", multi, nil},
		{"gemini-3.1-flash-tts-preview", "Alice: hi.", multi, []string{"Bob"}},
		{"gemini-3.1-flash-tts-preview", "Alice: \u0936\u094d\u0930\u0940\u0930\u093e\u092e \u0930\u093e\u092e\u0940.", speech("--multi-speaker", "Alice=Kore,\u0930\u093e\u092e=Puck"), []string{"\u0930\u093e\u092e"}},
	} {
		if _, absent, err := ttsInput(tt.model, tt.text, "", tt.speech); err != nil || !slices.Equal(absent, tt.want) {
			t.Errorf("ttsInput(%s, %q) absent = %q, %v; want %q", tt.model, tt.text, absent, err, tt.want)
		}
	}

	// Single-speaker with --style trims whitespace and attaches SpeechAnnotation{Style}.
	gotSingleStyle, _, err := ttsInput(defaultTTSModel, "Hello there.", "  whispered urgently  ", single)
	wantSingleStyle := []interactions.Content{interactions.CreateContentText(interactions.TextContent{
		Text: "Hello there.",
		Annotations: []interactions.Annotation{interactions.CreateAnnotationSpeechMetadata(
			interactions.SpeechAnnotation{Style: stringPtr("whispered urgently")})},
	})}
	if err != nil || !reflect.DeepEqual(gotSingleStyle, wantSingleStyle) {
		t.Errorf("ttsInput(single) = %+v, %v; want %+v", gotSingleStyle, err, wantSingleStyle)
	}

	// Multi-speaker with per-turn style and fallback --style.
	gotMultiStyle, _, err := ttsInput(defaultTTSModel, "Alice [excited]: hi! Bob: yo.", "calm", multi)
	wantMultiStyle := []interactions.Content{
		interactions.CreateContentText(interactions.TextContent{
			Text: "hi!",
			Annotations: []interactions.Annotation{interactions.CreateAnnotationSpeechMetadata(
				interactions.SpeechAnnotation{Speaker: stringPtr("Alice"), Style: stringPtr("excited")})},
		}),
		interactions.CreateContentText(interactions.TextContent{
			Text: "yo.",
			Annotations: []interactions.Annotation{interactions.CreateAnnotationSpeechMetadata(
				interactions.SpeechAnnotation{Speaker: stringPtr("Bob"), Style: stringPtr("calm")})},
		}),
	}
	if err != nil || !reflect.DeepEqual(gotMultiStyle, wantMultiStyle) {
		t.Errorf("ttsInput(multi) = %+v, %v; want %+v", gotMultiStyle, err, wantMultiStyle)
	}

	// Legacy models reject --style.
	if _, _, err := ttsInput("gemini-2.5-flash-preview-tts", "Hello", "whispered", single); err == nil || !strings.Contains(err.Error(), "--style is not supported") {
		t.Errorf("ttsInput(legacy) err = %v, want unsupported --style error", err)
	}
}

func TestNormalizeVoicePositional(t *testing.T) {
	for raw, want := range map[string]string{
		"voice_abc123":          "voice_abc123",
		"voices/voice_abc123":   "voice_abc123",
		"  voices/voice_1.2-a ": "voice_1.2-a",
		"Puck":                  "Puck",
	} {
		if got, err := normalizeVoicePositional(raw); err != nil || got != want {
			t.Errorf("normalizeVoicePositional(%q) = %q, %v; want %q", raw, got, err, want)
		}
	}
	for _, bad := range []string{"", "  ", "voices/", ".", "..", "voices/..", "a/b", "voices/a/b"} {
		if got, err := normalizeVoicePositional(bad); err == nil {
			t.Errorf("normalizeVoicePositional(%q) = %q, want error", bad, got)
		}
	}
}

func TestDecodeText(t *testing.T) {
	for in, want := range map[string]string{
		"\uFEFFAlice: hi.\r\n": "Alice: hi.",
		"  hi \n":              "hi",
		"hi\uFEFF":             "hi\uFEFF",
	} {
		if got := decodeText([]byte(in)); got != want {
			t.Errorf("decodeText(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestNormalizeIdentifier(t *testing.T) {
	newWrappedCmd := func(t *testing.T, flagName, shorthand, desc string, normalize func(string) (string, error), gotVal *string, called *bool) *cobra.Command {
		t.Helper()
		cmd := &cobra.Command{
			Use:           "get [" + flagName + "]",
			Args:          flagutil.PositionalFlagArgs,
			SilenceUsage:  true,
			SilenceErrors: true,
			RunE: func(c *cobra.Command, args []string) error {
				if err := flagutil.ResolvePositionalFlag(c, args); err != nil {
					return err
				}
				*called = true
				*gotVal, _ = c.Flags().GetString(flagName)
				return nil
			},
		}
		cmd.Flags().StringP(flagName, shorthand, "", desc+" [required]")
		if err := flagutil.DeclarePositionalFlag(cmd, flagName, desc+" (or pass it as the ["+flagName+"] argument)", true); err != nil {
			t.Fatalf("DeclarePositionalFlag: %v", err)
		}
		if err := normalizeIdentifier(cmd, flagName, normalize); err != nil {
			t.Fatalf("normalizeIdentifier: %v", err)
		}
		return cmd
	}

	tests := []struct {
		name      string
		flagName  string
		shorthand string
		desc      string
		normalize func(string) (string, error)
		args      []string
		wantVal   string
		wantErr   string
	}{
		{
			name:      "files get positional prefixed",
			flagName:  "file",
			shorthand: "f",
			desc:      "File to get, as files/<id> or a bare id",
			normalize: normalizeFilePositional,
			args:      []string{"files/abc"},
			wantVal:   "abc",
		},
		{
			name:      "files get positional bare",
			flagName:  "file",
			shorthand: "f",
			desc:      "File to get, as files/<id> or a bare id",
			normalize: normalizeFilePositional,
			args:      []string{"abc"},
			wantVal:   "abc",
		},
		{
			name:      "files get flag prefixed",
			flagName:  "file",
			shorthand: "f",
			desc:      "File to get, as files/<id> or a bare id",
			normalize: normalizeFilePositional,
			args:      []string{"--file", "files/abc"},
			wantVal:   "abc",
		},
		{
			name:      "files get invalid positional",
			flagName:  "file",
			shorthand: "f",
			desc:      "File to get, as files/<id> or a bare id",
			normalize: normalizeFilePositional,
			args:      []string{"../x"},
			wantErr:   `invalid file id "../x"; expected files/<id> or a bare id`,
		},
		{
			name:      "files get invalid flag",
			flagName:  "file",
			shorthand: "f",
			desc:      "File to get, as files/<id> or a bare id",
			normalize: normalizeFilePositional,
			args:      []string{"--file", "../x"},
			wantErr:   `invalid file id "../x"; expected files/<id> or a bare id`,
		},
		{
			name:      "files get missing id",
			flagName:  "file",
			shorthand: "f",
			desc:      "File to get, as files/<id> or a bare id",
			normalize: normalizeFilePositional,
			args:      nil,
			wantErr:   "missing required flag: --file (or pass it as the [file] argument)",
		},
		{
			name:      "files get id passed twice",
			flagName:  "file",
			shorthand: "f",
			desc:      "File to get, as files/<id> or a bare id",
			normalize: normalizeFilePositional,
			args:      []string{"abc", "--file", "def"},
			wantErr:   "pass file once: as the [file] argument or via --file, not both",
		},
		{
			name:      "files get flag-like positional after --",
			flagName:  "file",
			shorthand: "f",
			desc:      "File to get, as files/<id> or a bare id",
			normalize: normalizeFilePositional,
			args:      []string{"--", "--dry-run"},
			wantErr:   `argument "--dry-run" looks like a flag; pass a value starting with "-" as --file=--dry-run`,
		},
		{
			name:      "models get positional prefixed",
			flagName:  "model",
			shorthand: "m",
			desc:      "Model id, e.g. gemini-3.8-flash",
			normalize: normalizeModelPositional,
			args:      []string{"models/gemini-3.8-flash"},
			wantVal:   "gemini-3.8-flash",
		},
		{
			name:      "models get flag bare",
			flagName:  "model",
			shorthand: "m",
			desc:      "Model id, e.g. gemini-3.8-flash",
			normalize: normalizeModelPositional,
			args:      []string{"--model", "gemini-3.8-flash"},
			wantVal:   "gemini-3.8-flash",
		},
		{
			name:      "models get invalid flag",
			flagName:  "model",
			shorthand: "m",
			desc:      "Model id, e.g. gemini-3.8-flash",
			normalize: normalizeModelPositional,
			args:      []string{"--model", "../files/x"},
			wantErr:   `invalid model id "../files/x"`,
		},
		{
			name:      "models get missing id",
			flagName:  "model",
			shorthand: "m",
			desc:      "Model id, e.g. gemini-3.8-flash",
			normalize: normalizeModelPositional,
			args:      nil,
			wantErr:   "missing required flag: --model (or pass it as the [model] argument)",
		},
		{
			name:      "voices get positional prefixed",
			flagName:  "id",
			shorthand: "i",
			desc:      "Voice to inspect, as voices/<id> or a bare id",
			normalize: normalizeVoicePositional,
			args:      []string{"voices/voice_abc123"},
			wantVal:   "voice_abc123",
		},
		{
			name:      "voices get invalid flag",
			flagName:  "id",
			shorthand: "i",
			desc:      "Voice to inspect, as voices/<id> or a bare id",
			normalize: normalizeVoicePositional,
			args:      []string{"--id", "../secret"},
			wantErr:   `invalid voice id "../secret"`,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotVal string
			var called bool
			cmd := newWrappedCmd(t, tt.flagName, tt.shorthand, tt.desc, tt.normalize, &gotVal, &called)
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Execute(%v) error = %v, want substring %q", tt.args, err, tt.wantErr)
				}
				if called {
					t.Errorf("Execute(%v) invoked original RunE on validation failure", tt.args)
				}
				return
			}
			if err != nil {
				t.Fatalf("Execute(%v) unexpected error: %v", tt.args, err)
			}
			if !called || gotVal != tt.wantVal {
				t.Errorf("Execute(%v) called=%t, gotVal=%q; want true, %q", tt.args, called, gotVal, tt.wantVal)
			}
		})
	}
}

func TestNormalizeEnvironmentFilesList(t *testing.T) {
	tests := []struct {
		name     string
		args     []string
		wantEnv  string
		wantPath string
		wantErr  string
	}{
		{
			name:     "bare environment and relative path",
			args:     []string{"--environment", "env_abc123", "--path", "src"},
			wantEnv:  "env_abc123",
			wantPath: "src",
		},
		{
			name:     "prefixed environment and leading slash path",
			args:     []string{"--environment", "environments/env_abc123", "--path", "/var/mail"},
			wantEnv:  "env_abc123",
			wantPath: "var/mail",
		},
		{
			name:     "slash-only path maps to root sentinel",
			args:     []string{"--environment", "env_abc123", "--path", "/"},
			wantEnv:  "env_abc123",
			wantPath: environmentRootSentinel,
		},
		{
			name:     "dot path maps to root sentinel",
			args:     []string{"--environment", "env_abc123", "--path", "."},
			wantEnv:  "env_abc123",
			wantPath: environmentRootSentinel,
		},
		{
			name:     "dot-slash relative path stripped",
			args:     []string{"--environment", "env_abc123", "--path", "./src"},
			wantEnv:  "env_abc123",
			wantPath: "src",
		},
		{
			name:    "invalid environment with slash rejected",
			args:    []string{"--environment", "environments/a/b", "--path", "src"},
			wantErr: `invalid environment id "environments/a/b"`,
		},
		{
			name:     "missing environment deferred to generated validation",
			args:     []string{"--path", "src"},
			wantPath: "src",
		},
		{
			name:     "missing path maps to root sentinel",
			args:     []string{"--environment", "env_abc123"},
			wantEnv:  "env_abc123",
			wantPath: environmentRootSentinel,
		},
		{
			name:     "blank environment deferred to generated validation",
			args:     []string{"--environment", " ", "--path", "src"},
			wantEnv:  " ",
			wantPath: "src",
		},
		{
			name:     "blank path maps to root sentinel",
			args:     []string{"--environment", "env_abc123", "--path", ""},
			wantEnv:  "env_abc123",
			wantPath: environmentRootSentinel,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var gotEnv, gotPath string
			var called bool
			cmd := &cobra.Command{
				Use:  "list",
				Args: cobra.NoArgs,
				RunE: func(c *cobra.Command, _ []string) error {
					called = true
					gotEnv, _ = c.Flags().GetString("environment")
					gotPath, _ = c.Flags().GetString("path")
					return nil
				},
			}
			cmd.SilenceErrors = true
			cmd.SilenceUsage = true
			flagutil.RegisterFlags(cmd, []flagutil.FlagMeta{
				{FlagName: "environment", Shorthand: "e", FieldPath: "Environment", Kind: flagutil.FlagKindString, Required: true, Description: "[required]"},
				{FlagName: "path", Shorthand: "p", FieldPath: "Path", Kind: flagutil.FlagKindString, Required: true, Description: "[required]"},
			})
			if err := normalizeEnvironmentFilesList(cmd); err != nil {
				t.Fatalf("normalizeEnvironmentFilesList: %v", err)
			}
			cmd.SetArgs(tt.args)
			err := cmd.Execute()
			if tt.wantErr != "" {
				if err == nil || !strings.Contains(err.Error(), tt.wantErr) {
					t.Fatalf("Execute(%v) error = %v, want substring %q", tt.args, err, tt.wantErr)
				}
				if called {
					t.Errorf("Execute(%v) invoked original RunE on validation failure", tt.args)
				}
				return
			}
			if err != nil {
				t.Fatalf("Execute(%v) unexpected error: %v", tt.args, err)
			}
			if !called || gotEnv != tt.wantEnv || gotPath != tt.wantPath {
				t.Errorf("Execute(%v) called=%t, gotEnv=%q, gotPath=%q; want true, %q, %q", tt.args, called, gotEnv, gotPath, tt.wantEnv, tt.wantPath)
			}
		})
	}
}

func newTestEnvironmentFilesRoot(serverURL string) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
	root := &cobra.Command{Use: "gemini-api", SilenceErrors: true, SilenceUsage: true}
	root.PersistentFlags().StringP("output-format", "o", "pretty", "")
	root.PersistentFlags().String("color", "never", "")
	root.PersistentFlags().StringP("jq", "q", "", "")
	root.PersistentFlags().Bool("raw-output", true, "")
	root.PersistentFlags().String("server-url", serverURL, "")
	root.PersistentFlags().StringArrayP("header", "H", nil, "")
	root.PersistentFlags().Bool("include-headers", false, "")
	root.PersistentFlags().String("timeout", "", "")
	root.PersistentFlags().Bool("interactive", false, "")
	root.PersistentFlags().Bool("no-interactive", true, "")
	root.PersistentFlags().Bool("usage", false, "")
	root.PersistentFlags().Bool("dry-run", false, "")
	root.PersistentFlags().BoolP("debug", "d", false, "")
	root.PersistentFlags().Bool("agent-mode", false, "")
	root.PersistentFlags().String("api-key", "test-api-key", "")
	root.PersistentFlags().String("access-token", "", "")
	root.PersistentFlags().String("api-version", "v1beta", "")
	root.PersistentFlags().String("api-revision", "", "")
	root.PersistentFlags().String("user-project", "", "")

	envs := &cobra.Command{Use: "environments"}
	envFiles := &cobra.Command{Use: "files"}
	envFiles.AddCommand(newEnvironmentFilesUploadCmd())
	envFiles.AddCommand(newEnvironmentFilesDownloadCmd())
	envs.AddCommand(envFiles)
	root.AddCommand(envs)

	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	return root, &stdout, &stderr
}

func TestEnvironmentFilesUploadProtocol(t *testing.T) {
	dir := t.TempDir()
	localFile := filepath.Join(dir, "bundle.tar.gz")
	payload := []byte("synthetic archive bytes for upload test")
	if err := os.WriteFile(localFile, payload, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var (
		startMethod   string
		startPath     string
		startQuery    string
		startHeaders  http.Header
		chunkMethod   string
		chunkHeaders  http.Header
		uploadedBytes []byte
	)

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/upload/v1beta/environments/env_abc123/files/app/bundle.tar.gz":
			startMethod = r.Method
			startPath = r.URL.Path
			startQuery = r.URL.RawQuery
			startHeaders = r.Header.Clone()
			w.Header().Set("X-Goog-Upload-Url", srv.URL+"/upload-session?upload_id=session_xyz")
			w.Header().Set("X-Goog-Upload-Status", "active")
			w.WriteHeader(http.StatusOK)
		case "/upload-session":
			chunkMethod = r.Method
			chunkHeaders = r.Header.Clone()
			body, _ := io.ReadAll(r.Body)
			uploadedBytes = append(uploadedBytes, body...)
			w.Header().Set("X-Goog-Upload-Status", "final")
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"files":[{"name":"environments/env_abc123/files/app/bundle.tar.gz","path":"app/bundle.tar.gz","size_bytes":"39","mime_type":"application/gzip"}]}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.String())
			http.Error(w, "unexpected path", http.StatusNotFound)
		}
	}))
	defer srv.Close()

	root, stdout, _ := newTestEnvironmentFilesRoot(srv.URL)
	root.SetArgs([]string{
		"environments", "files", "upload",
		"environments/env_abc123",
		localFile,
		"--path", "/app/bundle.tar.gz",
		"--overwrite",
		"--extract",
	})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute upload failed: %v", err)
	}

	if startMethod != http.MethodPut {
		t.Errorf("start method = %q, want PUT", startMethod)
	}
	if startPath != "/upload/v1beta/environments/env_abc123/files/app/bundle.tar.gz" {
		t.Errorf("start path = %q", startPath)
	}
	if startQuery != "extract=true&overwrite=true" {
		t.Errorf("start query = %q, want extract=true&overwrite=true", startQuery)
	}
	if got := startHeaders.Get("X-Goog-Upload-Protocol"); got != "resumable" {
		t.Errorf("X-Goog-Upload-Protocol = %q, want resumable", got)
	}
	if got := startHeaders.Get("X-Goog-Upload-Command"); got != "start" {
		t.Errorf("X-Goog-Upload-Command = %q, want start", got)
	}
	if got := startHeaders.Get("X-Goog-Upload-Header-Content-Length"); got != "39" {
		t.Errorf("X-Goog-Upload-Header-Content-Length = %q, want 39", got)
	}
	if got := startHeaders.Get("X-Goog-Upload-Header-Content-Type"); got != "application/gzip" {
		t.Errorf("X-Goog-Upload-Header-Content-Type = %q, want application/gzip", got)
	}
	if chunkMethod != http.MethodPost {
		t.Errorf("chunk method = %q, want POST", chunkMethod)
	}
	if got := chunkHeaders.Get("Content-Type"); got != "application/octet-stream" {
		t.Errorf("chunk Content-Type = %q, want application/octet-stream", got)
	}
	if got := chunkHeaders.Get("X-Goog-Upload-Command"); got != "upload, finalize" {
		t.Errorf("chunk X-Goog-Upload-Command = %q, want 'upload, finalize'", got)
	}
	if got := chunkHeaders.Get("X-Goog-Upload-Offset"); got != "0" {
		t.Errorf("chunk X-Goog-Upload-Offset = %q, want 0", got)
	}
	if !bytes.Equal(uploadedBytes, payload) {
		t.Errorf("uploaded bytes = %q, want %q", uploadedBytes, payload)
	}
	if got := stdout.String(); got != "app/bundle.tar.gz\n" {
		t.Errorf("stdout = %q, want %q", got, "app/bundle.tar.gz\n")
	}
}

func TestEnvironmentFilesUploadDefaultsAndDryRun(t *testing.T) {
	dir := t.TempDir()
	localFile := filepath.Join(dir, "hello.txt")
	if err := os.WriteFile(localFile, []byte("hello world\n"), 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}

	var requests int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests++
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()

	// --dry-run must preview the start request and the chunk, and never send network bytes.
	root, stdout, _ := newTestEnvironmentFilesRoot(srv.URL)
	root.SetArgs([]string{
		"environments", "files", "upload",
		"env_abc123",
		localFile,
		"--mime-type", "text/custom",
		"--dry-run",
		"-o", "json",
	})
	output.PreparseRenderingFlags(root, []string{"-o", "json"})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute dry-run failed: %v", err)
	}
	if requests != 0 {
		t.Errorf("dry-run made %d server requests, want 0", requests)
	}
	dec := json.NewDecoder(stdout)
	var previews []map[string]any
	for dec.More() {
		var preview map[string]any
		if err := dec.Decode(&preview); err != nil {
			t.Fatalf("decode dry-run json: %v", err)
		}
		previews = append(previews, preview)
	}
	if len(previews) != 2 {
		t.Fatalf("dry-run previews = %d, want start + one chunk", len(previews))
	}
	for i, wantSuffix := range []string{
		"/upload/v1beta/environments/env_abc123/files/hello.txt",
		"/upload/v1beta/environments/env_abc123/files/hello.txt/dry-run-session",
	} {
		if previews[i]["dry_run"] != true {
			t.Errorf("preview %d dry_run = %v, want true", i, previews[i]["dry_run"])
		}
		reqObj, _ := previews[i]["request"].(map[string]any)
		if gotURL, _ := reqObj["url"].(string); !strings.HasSuffix(gotURL, wantSuffix) {
			t.Errorf("preview %d url = %q, want suffix %s", i, gotURL, wantSuffix)
		}
	}
	if chunk, _ := previews[1]["request"].(map[string]any); chunk["method"] != http.MethodPost {
		t.Errorf("chunk preview method = %v, want POST", chunk["method"])
	}
}

func TestEnvironmentFilesDownload(t *testing.T) {
	binaryContent := []byte{0x00, 0x89, 0x50, 0x4e, 0x47, 0x0d, 0x0a, 0x1a, 0x0a, 0xff}
	var gotQuery string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1beta/environments/env_abc123/files/src/logo.png" {
			http.Error(w, "not found", http.StatusNotFound)
			return
		}
		gotQuery = r.URL.RawQuery
		w.Header().Set("Content-Type", "application/octet-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(binaryContent)
	}))
	defer srv.Close()

	// 1. Default output path (./<basename>) in working directory resolves to an absolute path.
	workDir := t.TempDir()
	if resolved, err := filepath.EvalSymlinks(workDir); err == nil {
		workDir = resolved
	}
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(workDir); err != nil {
		t.Fatalf("Chdir: %v", err)
	}
	defer func() { _ = os.Chdir(origWD) }()

	root, stdout, _ := newTestEnvironmentFilesRoot(srv.URL)
	output.PreparseRenderingFlags(root, nil)
	root.SetArgs([]string{"environments", "files", "download", "env_abc123", "src/logo.png"})
	if err := root.Execute(); err != nil {
		t.Fatalf("Execute download default failed: %v", err)
	}
	if gotQuery != "alt=media" {
		t.Errorf("query = %q, want alt=media", gotQuery)
	}
	wantDefaultOut := filepath.Join(workDir, "logo.png")
	if got := stdout.String(); got != wantDefaultOut+"\n" {
		t.Errorf("stdout = %q, want %q", got, wantDefaultOut+"\n")
	}
	diskBytes, err := os.ReadFile(wantDefaultOut)
	if err != nil {
		t.Fatalf("ReadFile default: %v", err)
	}
	if !bytes.Equal(diskBytes, binaryContent) {
		t.Errorf("downloaded bytes mismatch: got %v, want %v", diskBytes, binaryContent)
	}

	// 2. --out <existing-directory> writes <dir>/<basename> and reports the absolute path.
	outDir := filepath.Join(t.TempDir(), "downloads")
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	if resolved, err := filepath.EvalSymlinks(outDir); err == nil {
		outDir = resolved
	}
	root2, stdout2, _ := newTestEnvironmentFilesRoot(srv.URL)
	root2.SetArgs([]string{"environments", "files", "download", "environments/env_abc123", "/src/logo.png", "--out", outDir})
	if err := root2.Execute(); err != nil {
		t.Fatalf("Execute download to dir failed: %v", err)
	}
	wantDirOut := filepath.Join(outDir, "logo.png")
	if got := strings.TrimSpace(stdout2.String()); got != wantDirOut {
		t.Errorf("stdout = %q, want %q", got, wantDirOut)
	}
	dirDiskBytes, err := os.ReadFile(wantDirOut)
	if err != nil || !bytes.Equal(dirDiskBytes, binaryContent) {
		t.Errorf("ReadFile(%q) = %v, %v", wantDirOut, dirDiskBytes, err)
	}

	// 3. --out ./, relative filename, and absolute filename report matching absolute paths in human and JSON modes.
	for _, tc := range []struct {
		name    string
		outArg  string
		wantAbs string
	}{
		{
			name:    "dot-slash directory",
			outArg:  "./",
			wantAbs: filepath.Join(workDir, "logo.png"),
		},
		{
			name:    "relative filename",
			outArg:  filepath.Join("rel", "nested-logo.png"),
			wantAbs: filepath.Join(workDir, "rel", "nested-logo.png"),
		},
		{
			name:    "absolute filename",
			outArg:  filepath.Join(outDir, "explicit-logo.png"),
			wantAbs: filepath.Join(outDir, "explicit-logo.png"),
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			humanRoot, humanOut, _ := newTestEnvironmentFilesRoot(srv.URL)
			args := []string{"environments", "files", "download", "env_abc123", "src/logo.png", "--out", tc.outArg}
			output.PreparseRenderingFlags(humanRoot, args)
			humanRoot.SetArgs(args)
			if err := humanRoot.Execute(); err != nil {
				t.Fatalf("human Execute failed: %v", err)
			}
			gotHuman := strings.TrimSpace(humanOut.String())
			if gotHuman != tc.wantAbs {
				t.Errorf("human stdout = %q, want %q", gotHuman, tc.wantAbs)
			}

			jsonRoot, jsonOut, _ := newTestEnvironmentFilesRoot(srv.URL)
			jsonArgs := []string{"environments", "files", "download", "env_abc123", "src/logo.png", "--out", tc.outArg, "-o", "json"}
			output.PreparseRenderingFlags(jsonRoot, jsonArgs)
			defer output.PreparseRenderingFlags(jsonRoot, nil)
			jsonRoot.SetArgs(jsonArgs)
			if err := jsonRoot.Execute(); err != nil {
				t.Fatalf("json Execute failed: %v", err)
			}
			var payload map[string]any
			if err := json.Unmarshal(jsonOut.Bytes(), &payload); err != nil {
				t.Fatalf("unmarshal json output: %v\nraw: %s", err, jsonOut.String())
			}
			if gotJSONPath, _ := payload["output_path"].(string); gotJSONPath != tc.wantAbs || gotJSONPath != gotHuman {
				t.Errorf("json output_path = %q, human = %q, want %q", gotJSONPath, gotHuman, tc.wantAbs)
			}
			gotBytes, err := os.ReadFile(tc.wantAbs)
			if err != nil || !bytes.Equal(gotBytes, binaryContent) {
				t.Errorf("ReadFile(%q) = %v, %v", tc.wantAbs, gotBytes, err)
			}
		})
	}
}

func TestEnvironmentFilesValidationAndDirectoryErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1beta/environments/env_abc123/files/src":
			// Server returning a directory listing JSON or 400 directory error.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"files":[{"name":"environments/env_abc123/files/src/main.py","path":"src/main.py","is_directory":false}]}`))
		case "/v1beta/environments/env_abc123/files/dir400":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":400,"message":"path \"dir400\" is a directory","status":"FAILED_PRECONDITION"}}`))
		case "/v1beta/environments/env_abc123/files/missing.txt":
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":{"code":404,"message":"file not found","status":"NOT_FOUND"}}`))
		default:
			t.Errorf("unexpected server call for invalid input: %s %s", r.Method, r.URL.String())
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()

	validationCases := []struct {
		name    string
		args    []string
		wantSub string
	}{
		{
			name:    "upload missing all args",
			args:    []string{"environments", "files", "upload"},
			wantSub: "missing environment",
		},
		{
			name:    "upload missing local file",
			args:    []string{"environments", "files", "upload", "env_abc123"},
			wantSub: "missing local file path",
		},
		{
			name:    "upload invalid environment id",
			args:    []string{"environments", "files", "upload", "environments/a/b", "nonexistent.txt"},
			wantSub: `invalid environment id "environments/a/b"`,
		},
		{
			name:    "download missing all args",
			args:    []string{"environments", "files", "download"},
			wantSub: "missing environment",
		},
		{
			name:    "download missing path",
			args:    []string{"environments", "files", "download", "env_abc123"},
			wantSub: "missing file path",
		},
		{
			name:    "download trailing slash directory rejected locally",
			args:    []string{"environments", "files", "download", "env_abc123", "src/"},
			wantSub: "list --environment env_abc123 --path src --recursive",
		},
		{
			name:    "download server directory listing rejected with list --recursive hint",
			args:    []string{"environments", "files", "download", "env_abc123", "src"},
			wantSub: "list --environment env_abc123 --path src --recursive",
		},
		{
			name:    "download server 400 directory error rejected with list --recursive hint",
			args:    []string{"environments", "files", "download", "env_abc123", "dir400"},
			wantSub: "list --environment env_abc123 --path dir400 --recursive",
		},
		{
			name:    "upload positional and --environment collision",
			args:    []string{"environments", "files", "upload", "env_demo", "sample.txt", "-e", "env_demo"},
			wantSub: "pass environment once: as the <environment> argument or via --environment, not both",
		},
		{
			name:    "upload positional and --file collision",
			args:    []string{"environments", "files", "upload", "env_demo", "sample.txt", "-f", "sample.txt"},
			wantSub: "pass file once: as the <local-file> argument or via --file, not both",
		},
		{
			name:    "upload single positional and both flags with file collision",
			args:    []string{"environments", "files", "upload", "sample.txt", "-e", "env_demo", "-f", "sample.txt"},
			wantSub: "pass file once: as the <local-file> argument or via --file, not both",
		},
		{
			name:    "upload single positional and both flags with environment collision",
			args:    []string{"environments", "files", "upload", "env_demo", "-e", "env_demo", "-f", "sample.txt"},
			wantSub: "pass environment once: as the <environment> argument or via --environment, not both",
		},
		{
			name:    "upload single distinct positional and both flags reports environment collision",
			args:    []string{"environments", "files", "upload", "env_other", "-e", "env_demo", "-f", "sample.txt"},
			wantSub: "pass environment once: as the <environment> argument or via --environment, not both",
		},
		{
			name:    "upload single positional matching both identical flags reports environment collision",
			args:    []string{"environments", "files", "upload", "same", "-e", "same", "-f", "same"},
			wantSub: "pass environment once: as the <environment> argument or via --environment, not both",
		},
		{
			name:    "upload two positionals matching second flag with both flags reports environment collision",
			args:    []string{"environments", "files", "upload", "sample.txt", "sample.txt", "-e", "env_demo", "-f", "sample.txt"},
			wantSub: "pass environment once: as the <environment> argument or via --environment, not both",
		},
		{
			name:    "upload genuine excess arguments",
			args:    []string{"environments", "files", "upload", "env_demo", "sample.txt", "extra.txt"},
			wantSub: "accepts 2 arguments (<environment> <local-file>), received 3",
		},
		{
			name:    "download positional and --environment collision",
			args:    []string{"environments", "files", "download", "env_demo", "remote.txt", "-e", "env_demo"},
			wantSub: "pass environment once: as the <environment> argument or via --environment, not both",
		},
		{
			name:    "download positional and --path collision",
			args:    []string{"environments", "files", "download", "env_demo", "remote.txt", "-p", "remote.txt"},
			wantSub: "pass path once: as the <path> argument or via --path, not both",
		},
		{
			name:    "download single positional and both flags with path collision",
			args:    []string{"environments", "files", "download", "remote.txt", "-e", "env_demo", "-p", "remote.txt"},
			wantSub: "pass path once: as the <path> argument or via --path, not both",
		},
		{
			name:    "download single positional and both flags with environment collision",
			args:    []string{"environments", "files", "download", "env_demo", "-e", "env_demo", "-p", "remote.txt"},
			wantSub: "pass environment once: as the <environment> argument or via --environment, not both",
		},
		{
			name:    "download genuine excess arguments",
			args:    []string{"environments", "files", "download", "env_demo", "remote.txt", "extra.txt"},
			wantSub: "accepts 2 arguments (<environment> <path>), received 3",
		},
	}

	for _, tc := range validationCases {
		t.Run(tc.name, func(t *testing.T) {
			root, _, _ := newTestEnvironmentFilesRoot(srv.URL)
			root.SetArgs(tc.args)
			rawErr := root.Execute()
			if rawErr == nil {
				t.Fatalf("expected error for %v, got nil", tc.args)
			}
			err := output.CLIError(root, rawErr)
			if !strings.Contains(err.Error(), tc.wantSub) {
				t.Errorf("error = %q, want substring %q", err.Error(), tc.wantSub)
			}
			if got := clierrors.ExitCode(err); got != clierrors.ExitUsage {
				t.Errorf("ExitCode = %d, want %d (ExitUsage)", got, clierrors.ExitUsage)
			}
		})
	}

	// Verify 404 missing file is distinguished from a directory error (returns ExitRuntime / exit 1).
	t.Run("download missing file 404", func(t *testing.T) {
		root, _, _ := newTestEnvironmentFilesRoot(srv.URL)
		root.SetArgs([]string{"environments", "files", "download", "env_abc123", "missing.txt"})
		rawErr := root.Execute()
		err := output.CLIError(root, rawErr)
		if got := clierrors.ExitCode(err); got != clierrors.ExitRuntime {
			t.Errorf("404 ExitCode = %d, want %d (ExitRuntime)", got, clierrors.ExitRuntime)
		}
	})
}

func TestAttachInteractionInputsAndNormalizeFilesURIs(t *testing.T) {
	dir := t.TempDir()
	localImg := filepath.Join(dir, "photo.png")
	imgBytes := []byte{0x89, 0x50, 0x4e, 0x47}
	if err := os.WriteFile(localImg, imgBytes, 0o644); err != nil {
		t.Fatalf("WriteFile: %v", err)
	}
	wantB64 := base64.StdEncoding.EncodeToString(imgBytes)

	var filesGetCalls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1beta/files/abc123" {
			filesGetCalls++
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"name":"files/abc123","uri":"` + "https://generativelanguage.googleapis.com/v1beta/files/abc123" + `","mimeType":"image/jpeg","state":"ACTIVE"}`))
			return
		}
		http.Error(w, "not found", http.StatusNotFound)
	}))
	defer srv.Close()

	newTestTree := func(gotBody *string, gotArgs *[]string) *cobra.Command {
		root, _, _ := newTestEnvironmentFilesRoot(srv.URL)
		makeIntent := func(name string) *cobra.Command {
			cmd := &cobra.Command{
				Use:  name + " <prompt>",
				Args: cobra.ArbitraryArgs,
				RunE: func(c *cobra.Command, args []string) error {
					*gotArgs = append([]string(nil), args...)
					if flagutil.FlagChanged(c, "body") {
						*gotBody, _ = c.Flags().GetString("body")
					} else if flagutil.FlagChanged(c, "body-param") {
						*gotBody, _ = c.Flags().GetString("body-param")
					}
					return nil
				},
			}
			cmd.Flags().String("body", "", "")
			cmd.Flags().StringP("body-param", "b", "", "")
			cmd.Flags().String("out", "", "")
			cmd.Flags().Bool("raw-response", false, "")
			cmd.Flags().Bool("schema", false, "")
			return cmd
		}
		root.AddCommand(makeIntent("generate"), makeIntent("image"), makeIntent("video"), makeIntent("music"))

		agentGroup := &cobra.Command{Use: "agent"}
		runCmd := &cobra.Command{
			Use:  "run [input]",
			Args: cobra.ArbitraryArgs,
			RunE: func(c *cobra.Command, args []string) error {
				*gotArgs = append([]string(nil), args...)
				if flagutil.FlagChanged(c, "body") {
					*gotBody, _ = c.Flags().GetString("body")
				}
				return nil
			},
		}
		runCmd.Flags().String("body", "", "")
		runCmd.Flags().Bool("schema", false, "")
		agentGroup.AddCommand(runCmd)
		root.AddCommand(agentGroup)

		if err := attachInteractionInputs(root); err != nil {
			t.Fatalf("attachInteractionInputs: %v", err)
		}
		return root
	}

	unwrapSingleUserInputContent := func(t *testing.T, parsed map[string]any) []any {
		t.Helper()
		steps, ok := parsed["input"].([]any)
		if !ok || len(steps) != 1 {
			t.Fatalf("input = %#v, want a single-element user_input step array", parsed["input"])
		}
		step, ok := steps[0].(map[string]any)
		if !ok || step["type"] != "user_input" {
			t.Fatalf("input[0] = %#v, want user_input step", steps[0])
		}
		content, ok := step["content"].([]any)
		if !ok {
			t.Fatalf("input[0].content = %#v, want content array", step["content"])
		}
		return content
	}

	t.Run("image -i local file with prompt encodes inline base64 and appends text block", func(t *testing.T) {
		var gotBody string
		var gotArgs []string
		root := newTestTree(&gotBody, &gotArgs)
		root.SetArgs([]string{"image", "remove the background", "-i", localImg})
		if err := root.Execute(); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if len(gotArgs) != 0 {
			t.Errorf("gotArgs = %v, want empty (folded into body)", gotArgs)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(gotBody), &parsed); err != nil {
			t.Fatalf("Unmarshal body %q: %v", gotBody, err)
		}
		inputs := unwrapSingleUserInputContent(t, parsed)
		if len(inputs) != 2 {
			t.Fatalf("content len = %d, want 2: %v", len(inputs), inputs)
		}
		imgPart, _ := inputs[0].(map[string]any)
		if imgPart["type"] != "image" || imgPart["mime_type"] != "image/png" || imgPart["data"] != wantB64 {
			t.Errorf("imgPart = %+v, want image/png with base64 data", imgPart)
		}
		txtPart, _ := inputs[1].(map[string]any)
		if txtPart["type"] != "text" || txtPart["text"] != "remove the background" {
			t.Errorf("txtPart = %+v, want text prompt", txtPart)
		}
	})

	t.Run("video -b with short files/<id> resolves URI and mime_type via FilesGet", func(t *testing.T) {
		filesGetCalls = 0
		var gotBody string
		var gotArgs []string
		root := newTestTree(&gotBody, &gotArgs)
		root.SetArgs([]string{"video", "-b", `{"input":[{"type":"image","uri":"files/abc123"},{"type":"text","text":"animate this"}]}`})
		if err := root.Execute(); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if filesGetCalls != 1 {
			t.Errorf("filesGetCalls = %d, want 1", filesGetCalls)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(gotBody), &parsed); err != nil {
			t.Fatalf("Unmarshal body %q: %v", gotBody, err)
		}
		inputs, _ := parsed["input"].([]any)
		imgPart, _ := inputs[0].(map[string]any)
		if imgPart["uri"] != "https://generativelanguage.googleapis.com/v1beta/files/abc123" {
			t.Errorf("uri = %v, want full v1beta files URI", imgPart["uri"])
		}
		if imgPart["mime_type"] != "image/jpeg" {
			t.Errorf("mime_type = %v, want image/jpeg", imgPart["mime_type"])
		}
	})

	t.Run("video -b with full Files API URI missing mime_type populates mime_type via FilesGet", func(t *testing.T) {
		filesGetCalls = 0
		var gotBody string
		var gotArgs []string
		root := newTestTree(&gotBody, &gotArgs)
		root.SetArgs([]string{"video", "-b", `{"input":[{"type":"image","uri":"https://generativelanguage.googleapis.com/v1beta/files/abc123"},{"type":"text","text":"animate this"}]}`})
		if err := root.Execute(); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if filesGetCalls != 1 {
			t.Errorf("filesGetCalls = %d, want 1", filesGetCalls)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(gotBody), &parsed); err != nil {
			t.Fatalf("Unmarshal body %q: %v", gotBody, err)
		}
		inputs, _ := parsed["input"].([]any)
		imgPart, _ := inputs[0].(map[string]any)
		if imgPart["mime_type"] != "image/jpeg" {
			t.Errorf("mime_type = %v, want image/jpeg", imgPart["mime_type"])
		}
	})

	t.Run("generate -b with short files/<id> missing mime_type under --dry-run previews FilesGet and sets document placeholder without live call", func(t *testing.T) {
		filesGetCalls = 0
		var gotBody string
		var gotArgs []string
		root := newTestTree(&gotBody, &gotArgs)
		root.SetArgs([]string{"generate", "--dry-run", "-b", `{"input":[{"uri":"files/abc123"},{"type":"text","text":"Hi"}]}`})
		if err := root.Execute(); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if filesGetCalls != 0 {
			t.Errorf("filesGetCalls = %d, want 0 under --dry-run", filesGetCalls)
		}
		stderr := root.ErrOrStderr().(*bytes.Buffer).String()
		if !strings.Contains(stderr, "GET "+srv.URL+"/v1beta/files/abc123") {
			t.Errorf("stderr missing dry-run GET preview; got:\n%s", stderr)
		}
		if !strings.Contains(stderr, `[DRY-RUN] uri "files/abc123": the file's URI and MIME type come from the files.get response; the previewed block is a placeholder.`) {
			t.Errorf("stderr missing placeholder note; got:\n%s", stderr)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(gotBody), &parsed); err != nil {
			t.Fatalf("Unmarshal body %q: %v", gotBody, err)
		}
		inputs, _ := parsed["input"].([]any)
		docPart, _ := inputs[0].(map[string]any)
		if docPart["type"] != "document" || docPart["uri"] != "https://generativelanguage.googleapis.com/v1beta/files/abc123" {
			t.Errorf("docPart = %+v, want placeholder type=document and full v1beta files URI", docPart)
		}
		if _, hasMime := docPart["mime_type"]; hasMime {
			t.Errorf("docPart unexpectedly has mime_type in placeholder: %+v", docPart)
		}
	})

	t.Run("generate -b with short files/<id> and supplied type missing mime_type under --dry-run previews FilesGet and preserves caller type", func(t *testing.T) {
		filesGetCalls = 0
		var gotBody string
		var gotArgs []string
		root := newTestTree(&gotBody, &gotArgs)
		root.SetArgs([]string{"generate", "--dry-run", "-b", `{"input":[{"type":"image","uri":"files/abc123"}]}`})
		if err := root.Execute(); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if filesGetCalls != 0 {
			t.Errorf("filesGetCalls = %d, want 0 under --dry-run", filesGetCalls)
		}
		stderr := root.ErrOrStderr().(*bytes.Buffer).String()
		if !strings.Contains(stderr, "GET "+srv.URL+"/v1beta/files/abc123") {
			t.Errorf("stderr missing dry-run GET preview; got:\n%s", stderr)
		}
		if !strings.Contains(stderr, `[DRY-RUN] uri "files/abc123": the file's URI and MIME type come from the files.get response; the previewed block is a placeholder.`) {
			t.Errorf("stderr missing placeholder note; got:\n%s", stderr)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(gotBody), &parsed); err != nil {
			t.Fatalf("Unmarshal body %q: %v", gotBody, err)
		}
		inputs, _ := parsed["input"].([]any)
		imgPart, _ := inputs[0].(map[string]any)
		if imgPart["type"] != "image" || imgPart["uri"] != "https://generativelanguage.googleapis.com/v1beta/files/abc123" {
			t.Errorf("imgPart = %+v, want caller type=image preserved and full v1beta files URI", imgPart)
		}
		if _, hasMime := imgPart["mime_type"]; hasMime {
			t.Errorf("imgPart unexpectedly has mime_type in dry-run preview: %+v", imgPart)
		}
	})

	t.Run("generate -b with short files/<id> and supplied mime_type under --dry-run expands URI without FilesGet preview", func(t *testing.T) {
		filesGetCalls = 0
		var gotBody string
		var gotArgs []string
		root := newTestTree(&gotBody, &gotArgs)
		root.SetArgs([]string{"generate", "--dry-run", "-b", `{"input":[{"uri":"files/abc123","mime_type":"image/png"}]}`})
		if err := root.Execute(); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if filesGetCalls != 0 {
			t.Errorf("filesGetCalls = %d, want 0 under --dry-run", filesGetCalls)
		}
		stderr := root.ErrOrStderr().(*bytes.Buffer).String()
		if strings.Contains(stderr, "/v1beta/files/abc123") {
			t.Errorf("stderr unexpectedly previewed files.get when mime_type was supplied:\n%s", stderr)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(gotBody), &parsed); err != nil {
			t.Fatalf("Unmarshal body %q: %v", gotBody, err)
		}
		inputs, _ := parsed["input"].([]any)
		imgPart, _ := inputs[0].(map[string]any)
		if imgPart["type"] != "image" || imgPart["mime_type"] != "image/png" || imgPart["uri"] != "https://generativelanguage.googleapis.com/v1beta/files/abc123" {
			t.Errorf("imgPart = %+v, want type=image, mime_type=image/png, and full v1beta files URI", imgPart)
		}
	})

	t.Run("agent run -i files/<id> with prompt resolves remote file and appends text block", func(t *testing.T) {
		filesGetCalls = 0
		var gotBody string
		var gotArgs []string
		root := newTestTree(&gotBody, &gotArgs)
		root.SetArgs([]string{"agent", "run", "describe this", "-i", "files/abc123"})
		if err := root.Execute(); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if filesGetCalls != 1 {
			t.Errorf("filesGetCalls = %d, want 1", filesGetCalls)
		}
		if len(gotArgs) != 0 {
			t.Errorf("gotArgs = %v, want empty (folded into body)", gotArgs)
		}
		var parsed map[string]any
		if err := json.Unmarshal([]byte(gotBody), &parsed); err != nil {
			t.Fatalf("Unmarshal body %q: %v", gotBody, err)
		}
		inputs := unwrapSingleUserInputContent(t, parsed)
		if len(inputs) != 2 {
			t.Fatalf("content len = %d, want 2: %v", len(inputs), inputs)
		}
		imgPart, _ := inputs[0].(map[string]any)
		if imgPart["uri"] != "https://generativelanguage.googleapis.com/v1beta/files/abc123" || imgPart["mime_type"] != "image/jpeg" {
			t.Errorf("imgPart = %+v, want resolved URI and image/jpeg", imgPart)
		}
		txtPart, _ := inputs[1].(map[string]any)
		if txtPart["type"] != "text" || txtPart["text"] != "describe this" {
			t.Errorf("txtPart = %+v, want text prompt", txtPart)
		}
	})

	t.Run("invalid files/<id> in -b fails with ExitUsage and zero network requests", func(t *testing.T) {
		filesGetCalls = 0
		var gotBody string
		var gotArgs []string
		root := newTestTree(&gotBody, &gotArgs)
		root.SetArgs([]string{"video", "-b", `{"input":[{"type":"image","uri":"files/../bad"}]}`})
		rawErr := root.Execute()
		if rawErr == nil {
			t.Fatal("expected error for invalid files URI")
		}
		err := output.CLIError(root, rawErr)
		if got := clierrors.ExitCode(err); got != clierrors.ExitUsage {
			t.Errorf("ExitCode = %d, want %d (ExitUsage)", got, clierrors.ExitUsage)
		}
		if filesGetCalls != 0 {
			t.Errorf("filesGetCalls = %d, want 0", filesGetCalls)
		}
	})

	t.Run("full Files API URI in -i resolves via FilesGet and rejects invalid file IDs", func(t *testing.T) {
		filesGetCalls = 0
		var gotBody string
		var gotArgs []string
		root := newTestTree(&gotBody, &gotArgs)
		root.SetArgs([]string{"generate", "summarize", "-i", "https://generativelanguage.googleapis.com/v1beta/files/abc123"})
		if err := root.Execute(); err != nil {
			t.Fatalf("Execute failed: %v", err)
		}
		if filesGetCalls != 1 {
			t.Errorf("filesGetCalls = %d, want 1", filesGetCalls)
		}

		rootBad := newTestTree(&gotBody, &gotArgs)
		rootBad.SetArgs([]string{"generate", "summarize", "-i", "https://generativelanguage.googleapis.com/v1beta/files/bad:id"})
		if err := rootBad.Execute(); err == nil {
			t.Fatal("expected error for invalid full Files API URI")
		}
	})

	t.Run("merging -i with array and object body input", func(t *testing.T) {
		for _, bodyJSON := range []string{
			`{"input":[{"type":"text","text":"existing array item"}]}`,
			`{"input":{"type":"text","text":"existing map item"}}`,
			`{"input":[{"type":"user_input","content":[{"type":"text","text":"existing step item"}]}]}`,
			`{"input":{"type":"user_input","content":[{"type":"text","text":"existing step map item"}]}}`,
		} {
			var gotBody string
			var gotArgs []string
			root := newTestTree(&gotBody, &gotArgs)
			root.SetArgs([]string{"generate", "-i", localImg, "-b", bodyJSON})
			if err := root.Execute(); err != nil {
				t.Fatalf("Execute(%s) failed: %v", bodyJSON, err)
			}
			var parsed map[string]any
			if err := json.Unmarshal([]byte(gotBody), &parsed); err != nil {
				t.Fatalf("Unmarshal body %q: %v", gotBody, err)
			}
			inputs := unwrapSingleUserInputContent(t, parsed)
			if len(inputs) != 2 {
				t.Errorf("content len for %s = %d, want 2: %v", bodyJSON, len(inputs), inputs)
			}
		}
	})

	t.Run("custom --server-url full Files API URI and dry-run expansion", func(t *testing.T) {
		filesGetCalls = 0
		var gotBody string
		var gotArgs []string
		root := newTestTree(&gotBody, &gotArgs)
		root.SetArgs([]string{"--server-url", srv.URL, "generate", "summarize", "-i", srv.URL + "/v1beta/files/abc123"})
		if err := root.Execute(); err != nil {
			t.Fatalf("Execute custom server-url -i failed: %v", err)
		}
		if filesGetCalls != 1 {
			t.Errorf("filesGetCalls = %d, want 1", filesGetCalls)
		}

		rootDry := newTestTree(&gotBody, &gotArgs)
		rootDry.SetArgs([]string{"--server-url", "https://custom.example.com", "--dry-run", "generate", "-b", `{"input":[{"type":"image","uri":"files/abc123"}]}`})
		if err := rootDry.Execute(); err != nil {
			t.Fatalf("Execute custom server-url --dry-run failed: %v", err)
		}
		if !strings.Contains(gotBody, "https://generativelanguage.googleapis.com/v1beta/files/abc123") || strings.Contains(gotBody, "custom.example.com") {
			t.Errorf("dry-run body = %s, want canonical Files API expansion independent of --server-url", gotBody)
		}

		filesGetCalls = 0
		rootMime := newTestTree(&gotBody, &gotArgs)
		rootMime.SetArgs([]string{"--server-url", srv.URL, "generate", "-b", `{"input":[{"type":"image","uri":"` + srv.URL + `/v1beta/files/abc123","mime_type":"image/png"},{"type":"text","text":"describe"}]}`})
		if err := rootMime.Execute(); err != nil {
			t.Fatalf("Execute custom server-url full URI with mime_type failed: %v", err)
		}
		if filesGetCalls != 0 {
			t.Errorf("filesGetCalls = %d, want 0 when mime_type is set", filesGetCalls)
		}
		if !strings.Contains(gotBody, `"uri":"https://generativelanguage.googleapis.com/v1beta/files/abc123"`) || strings.Contains(gotBody, srv.URL) {
			t.Errorf("body = %s, want --server-url Files URI rewritten to the canonical Files API URI", gotBody)
		}
	})

	t.Run("conflicting positional prompt, body input, and --input returns usage error", func(t *testing.T) {
		var gotBody string
		var gotArgs []string
		root := newTestTree(&gotBody, &gotArgs)
		root.SetArgs([]string{"generate", "extra prompt", "-i", localImg, "-b", `{"input":"body prompt"}`})
		rawErr := root.Execute()
		if rawErr == nil {
			t.Fatal("expected error when combining positional prompt, --input, and body.input")
		}
		err := output.CLIError(root, rawErr)
		if got := clierrors.ExitCode(err); got != clierrors.ExitUsage {
			t.Errorf("ExitCode = %d, want %d (ExitUsage)", got, clierrors.ExitUsage)
		}
	})

	t.Run("body and stdin preserve exact integer digits with and without -i and reject trailing JSON", func(t *testing.T) {
		const rawJSON = `{"input":[{"type":"function_result","call_id":"c1","name":"fn","result":{"id":1234567890123456789,"cursor":9007199254740993,"ratio":0.25,"code":"1234567890123456789"}}],"response_format":{"type":"text","mime_type":"application/json","schema":{"type":"object","properties":{"n":{"type":"integer","maximum":9223372036854775807}}}}}`

		for _, withInput := range []bool{false, true} {
			var gotBody string
			var gotArgs []string
			root := newTestTree(&gotBody, &gotArgs)
			args := []string{"generate", "--body", rawJSON}
			if withInput {
				args = append(args, "-i", localImg)
			}
			root.SetArgs(args)
			if err := root.Execute(); err != nil {
				t.Fatalf("Execute(withInput=%v) failed: %v", withInput, err)
			}
			for _, want := range []string{
				`"id":1234567890123456789`,
				`"cursor":9007199254740993`,
				`"maximum":9223372036854775807`,
				`"ratio":0.25`,
				`"code":"1234567890123456789"`,
			} {
				if !strings.Contains(gotBody, want) {
					t.Errorf("withInput=%v: body missing %s; got %s", withInput, want, gotBody)
				}
			}
		}

		for _, badStdin := range []string{
			`{"input":"hi"}{"extra":1}`,
			`{"input":"hi"} trailing`,
		} {
			var gotBody string
			var gotArgs []string
			root := newTestTree(&gotBody, &gotArgs)
			root.SetIn(strings.NewReader(badStdin))
			root.SetArgs([]string{"generate"})
			rawErr := root.Execute()
			if rawErr == nil {
				t.Fatalf("expected error for trailing stdin JSON %q", badStdin)
			}
			err := output.CLIError(root, rawErr)
			if got := clierrors.ExitCode(err); got != clierrors.ExitUsage {
				t.Errorf("ExitCode(%q) = %d, want %d (ExitUsage)", badStdin, got, clierrors.ExitUsage)
			}
		}
	})
}

func TestAttachInteractionInputsRejectsDriftedAgentRunLong(t *testing.T) {
	noop := func(*cobra.Command, []string) error { return nil }
	root := &cobra.Command{Use: "gemini-api"}
	for _, name := range []string{"generate", "image", "video", "music"} {
		cmd := &cobra.Command{Use: name, RunE: noop}
		cmd.Flags().String("body", "", "")
		root.AddCommand(cmd)
	}
	agentGroup := &cobra.Command{Use: "agent"}
	runCmd := &cobra.Command{
		Use:  "run [input]",
		Long: "Some unexpected generated Long help text.",
		RunE: noop,
	}
	runCmd.Flags().String("body", "", "")
	agentGroup.AddCommand(runCmd)
	root.AddCommand(agentGroup)

	err := attachInteractionInputs(root)
	if err == nil || !strings.Contains(err.Error(), "generated Long help text changed") {
		t.Fatalf("attachInteractionInputs(drifted Long) = %v, want generated Long help text drift error", err)
	}
}

func TestResolveEnvUploadAndDownloadArgsCoverage(t *testing.T) {
	if _, _, extra := resolveEnvUploadArgs([]string{"extra"}, "env1", "file1"); !extra {
		t.Error("resolveEnvUploadArgs with both flags and positional arg: want extra=true")
	}
	if _, _, extra := resolveEnvDownloadArgs([]string{"extra"}, "env1", "path1"); !extra {
		t.Error("resolveEnvDownloadArgs with both flags and positional arg: want extra=true")
	}
	for _, sub := range []string{"upload", "download"} {
		root, _, _ := newTestEnvironmentFilesRoot("http://127.0.0.1:0")
		_ = root.PersistentFlags().Set("usage", "true")
		cmd := findChild(findChild(findChild(root, "environments"), "files"), sub)
		if err := cmd.Args(cmd, nil); err != nil {
			t.Errorf("%s Args with --usage returned error: %v", sub, err)
		}
	}
}

func TestRawTransportRecordsCredentialsMissing(t *testing.T) {
	t.Setenv("GEMINI_API_KEY", "")
	t.Setenv("GEMINI_ACCESS_TOKEN", "")
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", t.TempDir())

	cases := []struct {
		name        string
		args        []string
		wantMissing bool
		wantAPIKey  string
		wantToken   string
	}{
		{
			name:        "no credentials",
			args:        []string{"--dry-run"},
			wantMissing: true,
		},
		{
			name:        "api key present",
			args:        []string{"--dry-run", "--api-key", "key-123"},
			wantMissing: false,
			wantAPIKey:  "key-123",
		},
		{
			name:        "access token present",
			args:        []string{"--dry-run", "--access-token", "tok-456"},
			wantMissing: false,
			wantToken:   "tok-456",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root, _, _ := newTestEnvironmentFilesRoot("http://127.0.0.1:0")
			if err := root.PersistentFlags().Parse(tc.args); err != nil {
				t.Fatalf("Parse(%v): %v", tc.args, err)
			}
			tr, err := newRawTransport(root)
			if err != nil {
				t.Fatalf("newRawTransport(%v): %v", tc.args, err)
			}
			if got := flagutil.CredentialsMissing(root); got != tc.wantMissing {
				t.Errorf("CredentialsMissing(%v) = %v, want %v", tc.args, got, tc.wantMissing)
			}
			if tr.apiKey != tc.wantAPIKey {
				t.Errorf("apiKey = %q, want %q", tr.apiKey, tc.wantAPIKey)
			}
			if tr.accessToken != tc.wantToken {
				t.Errorf("accessToken = %q, want %q", tr.accessToken, tc.wantToken)
			}
		})
	}
}

func TestRawTransportHeadersTimeoutAndServerURL(t *testing.T) {
	t.Run("repeated headers preserve order, Accept replaces default, Authorization removes API key", func(t *testing.T) {
		root, _, _ := newTestEnvironmentFilesRoot("https://example.com")
		args := []string{
			"--api-key", "secret-key",
			"-H", "X-A: 1",
			"-H", "x-a: 2",
			"-H", "  X-Trim:  trimmed\r\n",
			"-H", "Accept: application/vnd.custom+json",
			"-H", "Authorization: Bearer override-token",
			"--timeout", "30s",
		}
		if err := root.PersistentFlags().Parse(args); err != nil {
			t.Fatalf("Parse: %v", err)
		}
		tr, err := newRawTransport(root)
		if err != nil {
			t.Fatalf("newRawTransport: %v", err)
		}
		if tr.timeout != 30*time.Second {
			t.Errorf("timeout = %v, want 30s", tr.timeout)
		}
		req, err := tr.newRequest(t.Context(), http.MethodPost, tr.apiURL("v1/files"), nil)
		if err != nil {
			t.Fatalf("newRequest: %v", err)
		}
		if got := req.Header.Values("X-A"); !slices.Equal(got, []string{"1", "2"}) {
			t.Errorf("X-A values = %v, want [1 2]", got)
		}
		if got := req.Header.Values("X-Trim"); !slices.Equal(got, []string{"trimmed"}) {
			t.Errorf("X-Trim values = %v, want [trimmed]", got)
		}
		if got := req.Header.Values("Accept"); !slices.Equal(got, []string{"application/vnd.custom+json"}) {
			t.Errorf("Accept values = %v, want [application/vnd.custom+json]", got)
		}
		if got := req.Header.Get("Authorization"); got != "Bearer override-token" {
			t.Errorf("Authorization = %q, want Bearer override-token", got)
		}
		if got := req.Header.Get("x-goog-api-key"); got != "" {
			t.Errorf("x-goog-api-key = %q, want empty when Authorization is set", got)
		}
	})

	t.Run("invalid headers fail with exit 2 without echoing secret values", func(t *testing.T) {
		const secret = "top-secret-cred-98765"
		badHeaders := []string{
			"Authorization Bearer " + secret,
			"bad name: " + secret,
			": " + secret,
			"Authorization: Bearer " + secret + "\r\nX-Injected: 1",
			"X-Token: " + secret + "\nX-Injected: 1",
			"X-Token: " + secret + "\x00extra",
			flagutil.RepeatedHeadersMarker + ": X-A",
		}
		for _, h := range badHeaders {
			root, _, _ := newTestEnvironmentFilesRoot("https://example.com")
			if err := root.PersistentFlags().Parse([]string{"-H", h}); err != nil {
				t.Fatalf("Parse(%q): %v", h, err)
			}
			_, rawErr := newRawTransport(root)
			if rawErr == nil {
				t.Fatalf("expected error for invalid header %q", h)
			}
			if strings.Contains(rawErr.Error(), secret) {
				t.Errorf("error for %q leaked secret: %v", h, rawErr)
			}
			err := output.CLIError(root, rawErr)
			if got := clierrors.ExitCode(err); got != clierrors.ExitUsage {
				t.Errorf("ExitCode(%q) = %d, want %d", h, got, clierrors.ExitUsage)
			}
		}
	})

	t.Run("invalid timeouts and server URLs fail with exit 2", func(t *testing.T) {
		for _, badTimeout := range []string{"0s", "-1s", "abc"} {
			root, _, _ := newTestEnvironmentFilesRoot("https://example.com")
			if err := root.PersistentFlags().Parse([]string{"--timeout", badTimeout}); err != nil {
				t.Fatalf("Parse(--timeout %q): %v", badTimeout, err)
			}
			_, rawErr := newRawTransport(root)
			if rawErr == nil {
				t.Fatalf("expected error for --timeout %q", badTimeout)
			}
			err := output.CLIError(root, rawErr)
			if got := clierrors.ExitCode(err); got != clierrors.ExitUsage {
				t.Errorf("ExitCode(--timeout %q) = %d, want %d", badTimeout, got, clierrors.ExitUsage)
			}
		}

		for _, badURL := range []string{"ftp://x", "https://"} {
			root, _, _ := newTestEnvironmentFilesRoot(badURL)
			if err := root.PersistentFlags().Parse([]string{"--server-url", badURL}); err != nil {
				t.Fatalf("Parse(--server-url %q): %v", badURL, err)
			}
			uploadCmd := findChild(findChild(findChild(root, "environments"), "files"), "upload")
			_, rawErr := newRawTransport(uploadCmd)
			if rawErr == nil {
				t.Fatalf("expected error for --server-url %q", badURL)
			}
			err := output.CLIError(root, rawErr)
			if got := clierrors.ExitCode(err); got != clierrors.ExitUsage {
				t.Errorf("ExitCode(--server-url %q) = %d, want %d", badURL, got, clierrors.ExitUsage)
			}
		}
	})
}

func TestNormalizeModelFlag(t *testing.T) {
	newModelCmd := func() *cobra.Command {
		cmd := &cobra.Command{Use: "generate"}
		cmd.Flags().StringP("model", "m", "gemini-flash-latest", "")
		return cmd
	}

	t.Run("omitted flag leaves default untouched", func(t *testing.T) {
		cmd := newModelCmd()
		if err := cmd.Flags().Parse(nil); err != nil {
			t.Fatalf("Parse: %v", err)
		}
		if err := normalizeModelFlag(cmd); err != nil {
			t.Fatalf("normalizeModelFlag: %v", err)
		}
		if flagutil.FlagChanged(cmd, "model") {
			t.Error("expected model flag to remain unchanged when omitted")
		}
	})

	t.Run("explicit empty or whitespace values fail with CLI_VALIDATION exit 2", func(t *testing.T) {
		for _, blank := range []string{"", " ", "   ", "\t\n", "models/", "models/   "} {
			cmd := newModelCmd()
			if err := cmd.Flags().Parse([]string{"-m", blank}); err != nil {
				t.Fatalf("Parse(-m %q): %v", blank, err)
			}
			err := normalizeModelFlag(cmd)
			if err == nil {
				t.Fatalf("normalizeModelFlag(-m %q) succeeded; want validation error", blank)
			}
			c := output.Classify(cmd, err)
			if c.Reason != "CLI_VALIDATION" {
				t.Errorf("Classify(-m %q).Reason = %q, want CLI_VALIDATION", blank, c.Reason)
			}
			if got := output.ExitCodeFor(c); got != clierrors.ExitUsage {
				t.Errorf("ExitCodeFor(-m %q) = %d, want %d", blank, got, clierrors.ExitUsage)
			}
		}
	})

	t.Run("valid bare and prefixed models normalize in place", func(t *testing.T) {
		for _, tc := range []struct {
			in   string
			want string
		}{
			{"gemini-2.5-pro", "gemini-2.5-pro"},
			{"models/gemini-2.5-pro", "gemini-2.5-pro"},
			{"  models/gemini-flash-latest  ", "gemini-flash-latest"},
		} {
			cmd := newModelCmd()
			if err := cmd.Flags().Parse([]string{"-m", tc.in}); err != nil {
				t.Fatalf("Parse(-m %q): %v", tc.in, err)
			}
			if err := normalizeModelFlag(cmd); err != nil {
				t.Fatalf("normalizeModelFlag(-m %q): %v", tc.in, err)
			}
			got, _ := cmd.Flags().GetString("model")
			if got != tc.want {
				t.Errorf("model after normalize(%q) = %q, want %q", tc.in, got, tc.want)
			}
		}
	})
}

func TestMediaSourceBlockDryRun(t *testing.T) {
	dir := t.TempDir()
	sdkHooks := hooks.New()
	cfg := config.SDKConfiguration{}
	cfg.Globals.APIVersion = stringPtr("v1")
	hookCtx := hooks.BeforeRequestContext{
		HookContext: hooks.HookContext{
			SDKConfiguration: cfg,
			OperationID:      "CreateInteraction",
		},
	}

	newDryRunCmd := func() *cobra.Command {
		cmd := &cobra.Command{Use: "test"}
		cmd.Flags().Bool("dry-run", true, "")
		cmd.SetContext(t.Context())
		return cmd
	}

	t.Run("text file dry-run records exact escaped JSON delta and inlineBytes", func(t *testing.T) {
		txtPath := filepath.Join(dir, "sample.txt")
		raw := []byte("hello <&> world")
		if err := os.WriteFile(txtPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		root := newDryRunCmd()

		src := &mediaSource{path: txtPath, mimeType: "text/plain", ref: "--input sample.txt"}
		content, err := src.block(root)
		if err != nil {
			t.Fatalf("block: %v", err)
		}
		if src.inlineBytes != int64(len(raw)) {
			t.Errorf("inlineBytes = %d, want %d", src.inlineBytes, len(raw))
		}
		if content.TextContent == nil || content.TextContent.Text != fmt.Sprintf("<bytes:%d>", len(raw)) {
			t.Fatalf("content = %+v, want <bytes:%d>", content, len(raw))
		}

		previewJSON, _ := json.Marshal(content.TextContent.Text)
		realJSON, _ := json.Marshal(string(raw))
		wantDelta := int64(len(realJSON) - len(previewJSON))

		// Verify exact boundary: previewBodyLen + wantDelta == maxInlineRequestBytes passes; +1 fails.
		previewBody := bytes.Repeat([]byte{'a'}, int(maxInlineRequestBytes-wantDelta))
		req, err := http.NewRequestWithContext(root.Context(), http.MethodPost, "https://example.com/v1/interactions", bytes.NewReader(previewBody))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sdkHooks.BeforeRequest(hookCtx, req); err != nil {
			t.Fatalf("expected exact limit to pass, got: %v", err)
		}

		// Re-run block to record delta again and test 1 byte over limit.
		if _, err := src.block(root); err != nil {
			t.Fatalf("block: %v", err)
		}
		overBody := bytes.Repeat([]byte{'a'}, int(maxInlineRequestBytes-wantDelta+1))
		reqOver, err := http.NewRequestWithContext(root.Context(), http.MethodPost, "https://example.com/v1/interactions", bytes.NewReader(overBody))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sdkHooks.BeforeRequest(hookCtx, reqOver); err == nil {
			t.Fatal("expected 1 byte over limit to fail")
		}
	})

	t.Run("binary file dry-run records exact base64 JSON delta and inlineBytes", func(t *testing.T) {
		binPath := filepath.Join(dir, "sample.png")
		raw := bytes.Repeat([]byte{0x89, 0x50, 0x4e}, 100)
		if err := os.WriteFile(binPath, raw, 0o644); err != nil {
			t.Fatal(err)
		}
		root := newDryRunCmd()

		src := &mediaSource{path: binPath, mimeType: "image/png", ref: "--input sample.png"}
		content, err := src.block(root)
		if err != nil {
			t.Fatalf("block: %v", err)
		}
		wantInline := int64(base64.StdEncoding.EncodedLen(len(raw)))
		if src.inlineBytes != wantInline {
			t.Errorf("inlineBytes = %d, want %d", src.inlineBytes, wantInline)
		}
		if content.ImageContent == nil || content.ImageContent.Data == nil || *content.ImageContent.Data != fmt.Sprintf("<bytes:%d>", len(raw)) {
			t.Fatalf("content = %+v, want <bytes:%d>", content, len(raw))
		}

		previewJSON, _ := json.Marshal(*content.ImageContent.Data)
		wantDelta := (2 + wantInline) - int64(len(previewJSON))

		previewBody := bytes.Repeat([]byte{'a'}, int(maxInlineRequestBytes-wantDelta))
		req, err := http.NewRequestWithContext(root.Context(), http.MethodPost, "https://example.com/v1/interactions", bytes.NewReader(previewBody))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sdkHooks.BeforeRequest(hookCtx, req); err != nil {
			t.Fatalf("expected exact limit to pass, got: %v", err)
		}

		if _, err := src.block(root); err != nil {
			t.Fatalf("block: %v", err)
		}
		overBody := bytes.Repeat([]byte{'a'}, int(maxInlineRequestBytes-wantDelta+1))
		reqOver, err := http.NewRequestWithContext(root.Context(), http.MethodPost, "https://example.com/v1/interactions", bytes.NewReader(overBody))
		if err != nil {
			t.Fatal(err)
		}
		if _, err := sdkHooks.BeforeRequest(hookCtx, reqOver); err == nil {
			t.Fatal("expected 1 byte over limit to fail")
		}
	})

	t.Run("oversized file under dry-run is rejected", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			mime string
			size int64
		}{
			{"big.png", "image/png", 16 << 20},
			{"big.txt", "text/plain", maxInlineBytes + 1},
		} {
			bigPath := filepath.Join(dir, tc.name)
			f, err := os.Create(bigPath)
			if err != nil {
				t.Fatal(err)
			}
			if err := f.Truncate(tc.size); err != nil {
				_ = f.Close()
				t.Fatal(err)
			}
			_ = f.Close()

			root := newDryRunCmd()
			src := &mediaSource{path: bigPath, mimeType: tc.mime, ref: "--input " + tc.name}
			_, err = src.block(root)
			if err == nil || !strings.Contains(err.Error(), "file grew past the inline limit") {
				t.Fatalf("%s: expected inline limit error, got: %v", tc.name, err)
			}
		}
	})
}

func TestNewModelInteractionUsesUserInputStep(t *testing.T) {
	video := interactions.CreateContentVideo(interactions.VideoContent{URI: stringPtr("https://www.youtube.com/watch?v=rRJ7Jhun12I")})
	text := textContentBlock("Describe the video.")
	req := newModelInteraction("gemini-3.8-flash", video, text)
	if req.Input == nil || req.Input.Type != interactions.InteractionsInputTypeArrayOfStep {
		t.Fatalf("Input.Type = %v, want %v", req.Input, interactions.InteractionsInputTypeArrayOfStep)
	}
	if len(req.Input.ArrayOfStep) != 1 || req.Input.ArrayOfStep[0].UserInputStep == nil {
		t.Fatalf("ArrayOfStep = %+v, want a single UserInputStep", req.Input.ArrayOfStep)
	}
	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("json.Marshal: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal: %v", err)
	}
	wantInput := []any{
		map[string]any{
			"type": "user_input",
			"content": []any{
				map[string]any{"type": "video", "uri": "https://www.youtube.com/watch?v=rRJ7Jhun12I"},
				map[string]any{"type": "text", "text": "Describe the video."},
			},
		},
	}
	if !reflect.DeepEqual(decoded["input"], wantInput) {
		t.Errorf("serialized input = %#v, want %#v", decoded["input"], wantInput)
	}
}

func TestMergeMediaBlocksIntoInput(t *testing.T) {
	imgBlock := map[string]any{"type": "image", "mime_type": "image/png", "data": "b64"}
	txtBlock := map[string]any{"type": "text", "text": "hello"}
	media := []any{imgBlock}

	successCases := []struct {
		name     string
		existing any
		want     any
	}{
		{
			name:     "nil existing",
			existing: nil,
			want: []any{
				map[string]any{"type": "user_input", "content": []any{imgBlock}},
			},
		},
		{
			name:     "empty slice existing",
			existing: []any{},
			want: []any{
				map[string]any{"type": "user_input", "content": []any{imgBlock}},
			},
		},
		{
			name:     "string existing",
			existing: "hello",
			want: []any{
				map[string]any{"type": "user_input", "content": []any{imgBlock, txtBlock}},
			},
		},
		{
			name:     "empty string existing",
			existing: "",
			want: []any{
				map[string]any{"type": "user_input", "content": []any{imgBlock}},
			},
		},
		{
			name:     "single content map existing",
			existing: txtBlock,
			want: []any{
				map[string]any{"type": "user_input", "content": []any{imgBlock, txtBlock}},
			},
		},
		{
			name:     "content array existing",
			existing: []any{txtBlock},
			want: []any{
				map[string]any{"type": "user_input", "content": []any{imgBlock, txtBlock}},
			},
		},
		{
			name:     "single user_input step map with content slice",
			existing: map[string]any{"type": "user_input", "content": []any{txtBlock}},
			want: []any{
				map[string]any{"type": "user_input", "content": []any{imgBlock, txtBlock}},
			},
		},
		{
			name:     "single user_input step map with string content",
			existing: map[string]any{"type": "user_input", "content": "hello"},
			want: []any{
				map[string]any{"type": "user_input", "content": []any{imgBlock, txtBlock}},
			},
		},
		{
			name:     "single user_input step map with single content map",
			existing: map[string]any{"type": "user_input", "content": txtBlock},
			want: []any{
				map[string]any{"type": "user_input", "content": []any{imgBlock, txtBlock}},
			},
		},
		{
			name:     "single user_input step map with nil content",
			existing: map[string]any{"type": "user_input"},
			want: []any{
				map[string]any{"type": "user_input", "content": []any{imgBlock}},
			},
		},
		{
			name: "step array with prior model_output and trailing user_input preserves ordering and roles",
			existing: []any{
				map[string]any{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "prior"}}},
				map[string]any{"type": "user_input", "content": []any{txtBlock}},
			},
			want: []any{
				map[string]any{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "prior"}}},
				map[string]any{"type": "user_input", "content": []any{imgBlock, txtBlock}},
			},
		},
		{
			name: "multi-turn history with google_maps, processing, retrieval, and future step types merges into final user_input",
			existing: []any{
				map[string]any{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "turn 1"}}},
				map[string]any{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "reply 1"}}},
				map[string]any{"type": "google_maps_call", "id": "m1"},
				map[string]any{"type": "google_maps_result", "call_id": "m1"},
				map[string]any{"type": "processing_call", "id": "p1"},
				map[string]any{"type": "processing_result", "call_id": "p1"},
				map[string]any{"type": "retrieval_call", "id": "r1"},
				map[string]any{"type": "retrieval_result", "call_id": "r1"},
				map[string]any{"type": "future_server_step", "id": "f1"},
				map[string]any{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "reply 2"}}},
				map[string]any{"type": "user_input", "content": []any{txtBlock}},
			},
			want: []any{
				map[string]any{"type": "user_input", "content": []any{map[string]any{"type": "text", "text": "turn 1"}}},
				map[string]any{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "reply 1"}}},
				map[string]any{"type": "google_maps_call", "id": "m1"},
				map[string]any{"type": "google_maps_result", "call_id": "m1"},
				map[string]any{"type": "processing_call", "id": "p1"},
				map[string]any{"type": "processing_result", "call_id": "p1"},
				map[string]any{"type": "retrieval_call", "id": "r1"},
				map[string]any{"type": "retrieval_result", "call_id": "r1"},
				map[string]any{"type": "future_server_step", "id": "f1"},
				map[string]any{"type": "model_output", "content": []any{map[string]any{"type": "text", "text": "reply 2"}}},
				map[string]any{"type": "user_input", "content": []any{imgBlock, txtBlock}},
			},
		},
		{
			name: "function_result step array appends user_input step after function_result",
			existing: []any{
				map[string]any{"type": "function_result", "call_id": "c1", "name": "fn", "result": map[string]any{"ok": true}},
			},
			want: []any{
				map[string]any{"type": "function_result", "call_id": "c1", "name": "fn", "result": map[string]any{"ok": true}},
				map[string]any{"type": "user_input", "content": []any{imgBlock}},
			},
		},
		{
			name:     "single function_result step map appends user_input step after function_result",
			existing: map[string]any{"type": "function_result", "call_id": "c1", "name": "fn", "result": map[string]any{"ok": true}},
			want: []any{
				map[string]any{"type": "function_result", "call_id": "c1", "name": "fn", "result": map[string]any{"ok": true}},
				map[string]any{"type": "user_input", "content": []any{imgBlock}},
			},
		},
	}

	for _, tc := range successCases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := mergeMediaBlocksIntoInput(media, tc.existing)
			if err != nil {
				t.Fatalf("mergeMediaBlocksIntoInput(%v) unexpected error: %v", tc.existing, err)
			}
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("mergeMediaBlocksIntoInput(%v) = %#v, want %#v", tc.existing, got, tc.want)
			}
		})
	}

	errorCases := []struct {
		name     string
		existing any
		wantSub  string
	}{
		{
			name:     "primitive number existing",
			existing: 42,
			wantSub:  "non-content input",
		},
		{
			name:     "non-user_input step map",
			existing: map[string]any{"type": "model_output", "content": []any{txtBlock}},
			wantSub:  `cannot combine --input with "model_output" step`,
		},
		{
			name:     "untyped object map",
			existing: map[string]any{"foo": "bar"},
			wantSub:  "unrecognized input object",
		},
		{
			name:     "non-object in array",
			existing: []any{"bad"},
			wantSub:  "non-object element",
		},
		{
			name:     "untyped object in array",
			existing: []any{map[string]any{"foo": "bar"}},
			wantSub:  "unrecognized element",
		},
		{
			name: "mixed step and content array",
			existing: []any{
				map[string]any{"type": "user_input", "content": []any{txtBlock}},
				txtBlock,
			},
			wantSub: "mixes step objects and bare content blocks",
		},
		{
			name: "step array without user_input",
			existing: []any{
				map[string]any{"type": "model_output", "content": []any{txtBlock}},
			},
			wantSub: `do not contain a "user_input" step`,
		},
		{
			name: "step array with consecutive user_input steps",
			existing: []any{
				map[string]any{"type": "user_input", "content": []any{txtBlock}},
				map[string]any{"type": "user_input", "content": []any{txtBlock}},
			},
			wantSub: `multiple consecutive "user_input" steps`,
		},
		{
			name: "step array where user_input is not final step",
			existing: []any{
				map[string]any{"type": "user_input", "content": []any{txtBlock}},
				map[string]any{"type": "model_output", "content": []any{txtBlock}},
			},
			wantSub: `"user_input" is not the final step`,
		},
		{
			name:     "user_input step with invalid content object",
			existing: map[string]any{"type": "user_input", "content": map[string]any{"type": "model_output"}},
			wantSub:  `non-content object in "user_input" step content`,
		},
		{
			name:     "user_input step with invalid content array element",
			existing: map[string]any{"type": "user_input", "content": []any{"bad"}},
			wantSub:  `non-content element in "user_input" step content`,
		},
		{
			name:     "user_input step with invalid content primitive",
			existing: map[string]any{"type": "user_input", "content": 123},
			wantSub:  `non-content "content" in "user_input" step`,
		},
	}

	for _, tc := range errorCases {
		t.Run(tc.name, func(t *testing.T) {
			rawErr := func() error {
				_, err := mergeMediaBlocksIntoInput(media, tc.existing)
				return err
			}()
			if rawErr == nil || !strings.Contains(rawErr.Error(), tc.wantSub) {
				t.Fatalf("mergeMediaBlocksIntoInput(%v) error = %v, want substring %q", tc.existing, rawErr, tc.wantSub)
			}
			root, _, _ := newTestEnvironmentFilesRoot("http://127.0.0.1:0")
			err := output.CLIError(root, rawErr)
			if got := clierrors.ExitCode(err); got != clierrors.ExitUsage {
				t.Errorf("ExitCode = %d, want %d (ExitUsage)", got, clierrors.ExitUsage)
			}
		})
	}
}

func TestTTSVoicePrompt(t *testing.T) {
	pcmSamples := []byte{0x01, 0x02, 0x03, 0x04}
	pcmB64 := base64.StdEncoding.EncodeToString(pcmSamples)

	var (
		lastVoiceBody       map[string]any
		lastInteractionBody map[string]any
		deletedVoiceID      string
		failInteraction     bool
		failDelete          bool
		returnKeyOnly       bool
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/voices":
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &lastVoiceBody)
			idField := `"id":"voice_custom1"`
			if returnKeyOnly {
				idField = `"key":"voicekey_custom1"`
			}
			_, _ = w.Write([]byte(`{` + idField + `,"type":"prompted"}`))
		case r.Method == http.MethodDelete && r.URL.Path == "/v1beta/voices/voice_custom1":
			if failDelete {
				http.Error(w, `{"error":{"message":"delete failed"}}`, http.StatusInternalServerError)
				return
			}
			deletedVoiceID = "voice_custom1"
			_, _ = w.Write([]byte(`{}`))
		case r.Method == http.MethodPost && r.URL.Path == "/v1beta/interactions":
			raw, _ := io.ReadAll(r.Body)
			_ = json.Unmarshal(raw, &lastInteractionBody)
			if failInteraction {
				http.Error(w, `{"error":{"message":"synthesis failed"}}`, http.StatusInternalServerError)
				return
			}
			_, _ = w.Write([]byte(`{"id":"int_tts1","status":"completed","steps":[{"type":"model_output","content":[{"type":"audio","data":"` + pcmB64 + `","mime_type":"audio/l16","sample_rate":24000,"channels":1}]}]}`))
		default:
			http.Error(w, "unexpected "+r.Method+" "+r.URL.Path, http.StatusNotFound)
		}
	}))
	defer srv.Close()

	newRoot := func(args ...string) (*cobra.Command, *bytes.Buffer, *bytes.Buffer) {
		root, stdout, stderr := newTestEnvironmentFilesRoot(srv.URL)
		root.PersistentFlags().Bool("no-retries", true, "")
		ttsCmd := &cobra.Command{Use: "tts"}
		attachTTS(ttsCmd)
		root.AddCommand(ttsCmd)
		output.PreparseRenderingFlags(root, args)
		root.SetArgs(args)
		return root, stdout, stderr
	}

	existingFile := filepath.Join(t.TempDir(), "not_a_dir")
	if err := os.WriteFile(existingFile, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}

	// Flag validation errors on `tts --voice-prompt`.
	for name, tc := range map[string]struct {
		args    []string
		wantErr string
	}{
		"blank voice-prompt": {
			args:    []string{"tts", "Hello", "--voice-prompt", "   "},
			wantErr: "--voice-prompt cannot be empty",
		},
		"voice and voice-prompt conflict": {
			args:    []string{"tts", "Hello", "--voice-prompt", "warm", "--voice", "Puck"},
			wantErr: "mutually exclusive",
		},
		"multi-speaker and voice-prompt conflict": {
			args:    []string{"tts", "Alice: hi. Bob: yo.", "--voice-prompt", "warm", "--multi-speaker", "Alice=Kore,Bob=Puck"},
			wantErr: "mutually exclusive",
		},
		"invalid --out parent fails before network calls": {
			args:    []string{"tts", "Hello", "--voice-prompt", "warm", "--out", filepath.Join(existingFile, "out.wav")},
			wantErr: "is not a directory",
		},
	} {
		t.Run(name, func(t *testing.T) {
			lastVoiceBody = nil
			root, _, _ := newRoot(tc.args...)
			rawErr := root.Execute()
			if rawErr == nil || !strings.Contains(rawErr.Error(), tc.wantErr) {
				t.Fatalf("Execute(%v) err = %v, want substring %q", tc.args, rawErr, tc.wantErr)
			}
			if got := clierrors.ExitCode(output.CLIError(root, rawErr)); got != clierrors.ExitUsage {
				t.Errorf("ExitCode = %d, want %d (ExitUsage)", got, clierrors.ExitUsage)
			}
			if lastVoiceBody != nil {
				t.Errorf("expected no CreateVoice network call on validation error, got %+v", lastVoiceBody)
			}
		})
	}

	t.Run("tts --voice-prompt trims prompt and style and synthesizes WAV", func(t *testing.T) {
		outWav := filepath.Join(t.TempDir(), "out.wav")
		lastVoiceBody = nil
		lastInteractionBody = nil
		root, stdout, _ := newRoot("tts", "Hello world.", "--voice-prompt", "  A warm British voice  ", "--language", "en-GB", "--style", "  cheerfully  ", "--out", outWav)
		if err := root.Execute(); err != nil {
			t.Fatalf("Execute tts --voice-prompt: %v", err)
		}
		if lastVoiceBody["store"] != true {
			t.Errorf("store = %v, want true", lastVoiceBody["store"])
		}
		voiceObj, _ := lastVoiceBody["voice"].(map[string]any)
		if _, hasModel := voiceObj["model"]; hasModel {
			t.Errorf("voice.model = %v, want omitted so server selects default voice design model", voiceObj["model"])
		}
		promptedObj, _ := voiceObj["prompted"].(map[string]any)
		if got := promptedObj["input"]; got != "A warm British voice" {
			t.Errorf("voice.prompted.input = %q, want trimmed %q", got, "A warm British voice")
		}
		if got := voiceObj["language_code"]; got != "en-GB" {
			t.Errorf("voice.language_code = %q, want en-GB", got)
		}
		genCfg, _ := lastInteractionBody["generation_config"].(map[string]any)
		speechArr, _ := genCfg["speech_config"].([]any)
		if len(speechArr) != 1 || speechArr[0].(map[string]any)["voice"] != "voice_custom1" {
			t.Errorf("speech_config = %+v, want voice_custom1", genCfg["speech_config"])
		}
		steps, _ := lastInteractionBody["input"].([]any)
		if len(steps) != 1 {
			t.Fatalf("input steps = %+v, want 1 user_input step", steps)
		}
		contents, _ := steps[0].(map[string]any)["content"].([]any)
		if len(contents) != 1 {
			t.Fatalf("step content = %+v, want 1 text block", contents)
		}
		ann, _ := contents[0].(map[string]any)["annotations"].([]any)
		if len(ann) != 1 || ann[0].(map[string]any)["style"] != "cheerfully" {
			t.Errorf("input annotations = %+v, want trimmed style cheerfully", ann)
		}
		written, err := os.ReadFile(outWav)
		if err != nil || !bytes.HasPrefix(written, []byte("RIFF")) {
			t.Fatalf("outWav read err=%v, prefix=%q; want RIFF WAV", err, written)
		}
		if strings.TrimSpace(stdout.String()) != outWav {
			t.Errorf("stdout = %q, want %q", stdout.String(), outWav)
		}
	})

	t.Run("tts --voice-prompt deletes created voice on synthesis failure", func(t *testing.T) {
		failInteraction = true
		deletedVoiceID = ""
		defer func() {
			failInteraction = false
		}()
		rootFail, _, _ := newRoot("tts", "Hello world.", "--voice-prompt", "Warm voice", "--out", filepath.Join(t.TempDir(), "fail.wav"))
		if err := rootFail.Execute(); err == nil {
			t.Fatal("expected tts --voice-prompt to fail when interaction returns 500")
		}
		if deletedVoiceID != "voice_custom1" {
			t.Errorf("deletedVoiceID after failed tts synthesis = %q, want voice_custom1", deletedVoiceID)
		}
	})

	t.Run("tts --voice-prompt warns when cleanup delete fails", func(t *testing.T) {
		failInteraction = true
		failDelete = true
		deletedVoiceID = ""
		defer func() {
			failInteraction = false
			failDelete = false
		}()
		rootFail, _, stderr := newRoot("tts", "Hello world.", "--voice-prompt", "Warm voice", "--out", filepath.Join(t.TempDir(), "fail2.wav"))
		if err := rootFail.Execute(); err == nil {
			t.Fatal("expected tts --voice-prompt to fail when interaction returns 500")
		}
		if !strings.Contains(stderr.String(), "gemini-api voices delete voice_custom1") {
			t.Errorf("stderr = %q, want cleanup warning with 'gemini-api voices delete voice_custom1'", stderr.String())
		}
	})

	t.Run("tts --voice-prompt rejects response without voice id", func(t *testing.T) {
		returnKeyOnly = true
		deletedVoiceID = ""
		defer func() {
			returnKeyOnly = false
		}()
		rootKey, _, _ := newRoot("tts", "Hello world.", "--voice-prompt", "Warm voice", "--out", filepath.Join(t.TempDir(), "key.wav"))
		err := rootKey.Execute()
		if err == nil || !strings.Contains(err.Error(), "did not include a voice id") {
			t.Fatalf("Execute err = %v, want 'did not include a voice id'", err)
		}
		if deletedVoiceID != "" {
			t.Errorf("deletedVoiceID = %q, want empty when no id was returned", deletedVoiceID)
		}
	})
}

func TestCreateEnvironmentRequestEnv(t *testing.T) {
	cred := "credentials/cred_123"
	req := &environments.CreateEnvironmentRequest{
		Env: map[string]environments.Env{
			"PLAIN_VAR":  environments.CreateEnvStr("hello"),
			"SECRET_VAR": environments.CreateEnvEnvVar(interactions.EnvVar{Credential: &cred}),
		},
	}

	if got := req.GetEnv(); len(got) != 2 {
		t.Errorf("GetEnv() len = %d, want 2", len(got))
	}
	var nilReq *environments.CreateEnvironmentRequest
	if got := nilReq.GetEnv(); got != nil {
		t.Errorf("nil CreateEnvironmentRequest.GetEnv() = %#v, want nil", got)
	}

	raw, err := json.Marshal(req)
	if err != nil {
		t.Fatalf("json.Marshal(CreateEnvironmentRequest) failed: %v", err)
	}
	var decoded map[string]any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("json.Unmarshal(raw map) failed: %v", err)
	}
	wantEnv := map[string]any{
		"PLAIN_VAR":  "hello",
		"SECRET_VAR": map[string]any{"credential": cred},
	}
	if !reflect.DeepEqual(decoded["env"], wantEnv) {
		t.Errorf("marshaled env = %#v, want %#v", decoded["env"], wantEnv)
	}

	var roundTrip environments.CreateEnvironmentRequest
	if err := json.Unmarshal(raw, &roundTrip); err != nil {
		t.Fatalf("json.Unmarshal(CreateEnvironmentRequest) failed: %v", err)
	}
	if got := roundTrip.GetEnv()["PLAIN_VAR"]; got.Type != environments.EnvTypeStr || got.Str == nil || *got.Str != "hello" {
		t.Errorf("round-tripped PLAIN_VAR = %#v, want string \"hello\"", got)
	}
	if got := roundTrip.GetEnv()["SECRET_VAR"]; got.Type != environments.EnvTypeEnvVar || got.EnvVar == nil || got.EnvVar.Credential == nil || *got.EnvVar.Credential != cred {
		t.Errorf("round-tripped SECRET_VAR = %#v, want credential %q", got, cred)
	}

	if _, err := json.Marshal(environments.Env{}); err == nil {
		t.Error("json.Marshal(empty Env) succeeded, want error")
	}
	var invalid environments.Env
	if err := json.Unmarshal([]byte(`123`), &invalid); err == nil {
		t.Error("json.Unmarshal(123 into Env) succeeded, want error")
	}
}

func TestWrapVersionOutputSubstitutesReleaseVersion(t *testing.T) {
	if got := defaultUserAgent(); !strings.Contains(got, hooks.Version) {
		t.Fatalf("defaultUserAgent() = %q, want to contain hooks.Version %q", got, hooks.Version)
	}

	genVer := sdk.New().SDKVersion
	const bumpedVersion = "0.99.0"
	root := &cobra.Command{
		Use: "gemini-api",
		RunE: func(cmd *cobra.Command, args []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "gemini-api %s\n", genVer)
			return err
		},
	}
	root.Flags().BoolP("version", "v", false, "Print version information and exit")
	versionCmd := &cobra.Command{
		Use: "version",
		RunE: func(cmd *cobra.Command, args []string) error {
			_, err := fmt.Fprintf(cmd.OutOrStdout(), "gemini-api %s\n", genVer)
			return err
		},
	}
	root.AddCommand(versionCmd)

	wrapVersionOutput(versionCmd, nil, bumpedVersion)
	wrapVersionOutput(root, func(c *cobra.Command) bool {
		v, err := c.Flags().GetBool("version")
		return err == nil && v
	}, bumpedVersion)

	var buf bytes.Buffer
	root.SetOut(&buf)
	root.SetArgs([]string{"version"})
	if err := root.Execute(); err != nil {
		t.Fatalf("gemini-api version failed: %v", err)
	}
	if got, want := buf.String(), fmt.Sprintf("gemini-api %s\n", bumpedVersion); got != want {
		t.Errorf("gemini-api version output = %q, want %q", got, want)
	}

	buf.Reset()
	root.SetArgs([]string{"--version"})
	if err := root.Execute(); err != nil {
		t.Fatalf("gemini-api --version failed: %v", err)
	}
	if got, want := buf.String(), fmt.Sprintf("gemini-api %s\n", bumpedVersion); got != want {
		t.Errorf("gemini-api --version output = %q, want %q", got, want)
	}

	cases := []struct {
		name string
		in   string
		want string
	}{
		{
			name: "human default with build time containing version",
			in:   fmt.Sprintf("gemini-api %s\nBuilt: build-%s\n", genVer, genVer),
			want: fmt.Sprintf("gemini-api %s\nBuilt: build-%s\n", bumpedVersion, genVer),
		},
		{
			name: "human explicit prerelease override untouched",
			in:   fmt.Sprintf("gemini-api %s-rc1\n", genVer),
			want: fmt.Sprintf("gemini-api %s-rc1\n", genVer),
		},
		{
			name: "human explicit prefixed version override untouched",
			in:   fmt.Sprintf("gemini-api 1%s\n", genVer),
			want: fmt.Sprintf("gemini-api 1%s\n", genVer),
		},
		{
			name: "json default replaced",
			in:   fmt.Sprintf("{\n  \"name\": \"gemini-api\",\n  \"version\": \"%s\"\n}\n", genVer),
			want: fmt.Sprintf("{\n  \"name\": \"gemini-api\",\n  \"version\": \"%s\"\n}\n", bumpedVersion),
		},
		{
			name: "json explicit override untouched",
			in:   fmt.Sprintf("{\n  \"name\": \"gemini-api\",\n  \"version\": \"%s-rc1\"\n}\n", genVer),
			want: fmt.Sprintf("{\n  \"name\": \"gemini-api\",\n  \"version\": \"%s-rc1\"\n}\n", genVer),
		},
		{
			name: "yaml default replaced",
			in:   fmt.Sprintf("name: gemini-api\nversion: %s\n", genVer),
			want: fmt.Sprintf("name: gemini-api\nversion: %s\n", bumpedVersion),
		},
		{
			name: "yaml explicit override untouched",
			in:   fmt.Sprintf("name: gemini-api\nversion: 1%s\n", genVer),
			want: fmt.Sprintf("name: gemini-api\nversion: 1%s\n", genVer),
		},
		{
			name: "jq raw version replaced",
			in:   genVer + "\n",
			want: bumpedVersion + "\n",
		},
		{
			name: "jq raw override untouched",
			in:   genVer + "-rc1\n",
			want: genVer + "-rc1\n",
		},
		{
			name: "jq colorized quoted version replaced",
			in:   fmt.Sprintf("\x1b[32m\"%s\"\x1b[0m\n", genVer),
			want: fmt.Sprintf("\x1b[32m\"%s\"\x1b[0m\n", bumpedVersion),
		},
		{
			name: "jq colorized quoted override untouched",
			in:   fmt.Sprintf("\x1b[32m\"%s-rc1\"\x1b[0m\n", genVer),
			want: fmt.Sprintf("\x1b[32m\"%s-rc1\"\x1b[0m\n", genVer),
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := replaceExactVersion(tc.in, genVer, bumpedVersion); got != tc.want {
				t.Errorf("replaceExactVersion(%q) = %q, want %q", tc.in, got, tc.want)
			}
		})
	}
}

// TestRemoteMIMEHintListsOfficeTypes pins that the hint for an uploaded file
// of an unsupported type names every document family the API accepts.
func TestRemoteMIMEHintListsOfficeTypes(t *testing.T) {
	err := checkRemoteMIME("text/plain", "input", analyzePolicy)
	pe, ok := err.(porcelainError)
	if !ok {
		t.Fatalf("checkRemoteMIME = %v, want a usage error", err)
	}
	if hints := strings.Join(pe.hints, "\n"); !strings.Contains(hints, "Office and OpenDocument") {
		t.Errorf("hints = %q, want Office and OpenDocument named", hints)
	}
}
