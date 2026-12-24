package avalai

import (
	"bytes"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"testing"

	"dental-server/internal/ai/provider"
)

func TestTranscribe(t *testing.T) {
	for _, test := range []struct{ mime, name, model, languageField string }{
		{"audio/webm", "audio.webm", "gpt-transcribe", ""}, // takes "languages", and never both
		{"audio/mpeg", "audio.mp3", "scribe_v2", ""},
		{"audio/wav", "audio.wav", "whisper-1", "language"},
		{"audio/wav", "audio.wav", "gpt-4o-transcribe", "language"},
		{"audio/wav", "audio.wav", "gpt-4o-mini-transcribe", "language"},
	} {
		mime, name := test.mime, test.name
		server, calls := serve(t, func(w http.ResponseWriter, r *http.Request) {
			if r.Method != "POST" || r.URL.Path != "/v1/audio/transcriptions" || r.Header.Get("Authorization") != "Bearer "+canary {
				t.Errorf("request %s %s", r.Method, r.URL)
			}
			if err := r.ParseMultipartForm(1 << 20); err != nil {
				t.Error(err)
				return
			}
			want := map[string][]string{"model": {test.model}, "response_format": {"json"}}
			if test.languageField != "" {
				want[test.languageField] = []string{"fa"}
			}
			if !reflect.DeepEqual(r.MultipartForm.Value, want) {
				t.Errorf("fields %v", r.MultipartForm.Value)
			}
			file := r.MultipartForm.File["file"]
			if len(r.MultipartForm.File) != 1 || len(file) != 1 || file[0].Filename != name || file[0].Header.Get("Content-Type") != mime {
				t.Errorf("files %v", r.MultipartForm.File)
				return
			}
			sound, _ := file[0].Open()
			if data, _ := io.ReadAll(sound); string(data) != "sound" {
				t.Errorf("sent %q", data)
			}
			w.Header().Set("avalai-request-id", "req-1")
			_, _ = io.WriteString(w, `{"text":"سلام","usage":{"type":"duration","seconds":2.5}}`)
		})
		reply, err := newTestClient(server.URL, on).Transcribe(t.Context(),
			provider.TranscriptionRequest{Model: test.model, MimeType: mime, Audio: []byte("sound"), Language: "fa"})
		if err != nil || calls.Load() != 1 || reply.Text != "سلام" || reply.RequestID != "req-1" || reply.Usage != nil || *reply.AudioMilliseconds != 2500 {
			t.Errorf("%s: %+v, %v after %d calls", mime, reply, err, calls.Load())
		}
	}
}

func TestTranscriptionAnswers(t *testing.T) {
	for body, want := range map[string]struct {
		ok    bool
		reply provider.TranscriptionReply
	}{
		`{"text":""}`: {true, provider.TranscriptionReply{}},
		`{"text":"a","usage":{"type":"tokens","input_tokens":14,"output_tokens":3,"total_tokens":17}}`: {true,
			provider.TranscriptionReply{Text: "a", Usage: &provider.Usage{Input: 14, Output: 3, Total: 17}}},
		`{"text":"a","usage":{"seconds":-1}}`:   {true, provider.TranscriptionReply{Text: "a"}},
		`{"text":"a","usage":{"seconds":1e12}}`: {true, provider.TranscriptionReply{Text: "a"}},
		`{"error":"x"}`:                         {false, provider.TranscriptionReply{}},
		`<html>`:                                {false, provider.TranscriptionReply{}},
	} {
		if reply, ok := parseTranscription([]byte(body)); ok != want.ok || !reflect.DeepEqual(reply, want.reply) {
			t.Errorf("%s: %+v, %v", body, reply, ok)
		}
	}
}

func TestTranscriptionErrors(t *testing.T) {
	const marker = "MARKER-WORD"
	server, calls := serve(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("avalai-request-id", "req-2")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = io.WriteString(w, marker)
	})
	req := provider.TranscriptionRequest{Model: "m", MimeType: "audio/wav", Audio: []byte(marker), Language: "fa"}
	reply, err := newTestClient(server.URL, on).Transcribe(t.Context(), req)
	wantError(t, err, provider.BadRequest, 400, marker)
	if reply.RequestID != "req-2" || calls.Load() != 1 {
		t.Errorf("%+v after %d calls", reply, calls.Load())
	}

	// The log has AvalAI's reason in the documented form, shortened, and nothing of an answer in another form.
	var log bytes.Buffer
	before := slog.Default()
	slog.SetDefault(slog.New(slog.NewTextHandler(&log, nil)))
	defer slog.SetDefault(before)
	reason := `{"error":{"message":"Unsupported file` + strings.Repeat("x", 1000) + `","type":"invalid_request_error","param":"file","code":null}}`
	for answer, want := range map[string]bool{marker: false, reason: true} {
		log.Reset()
		refusing, _ := serve(t, func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, answer)
		})
		_, err = newTestClient(refusing.URL, on).Transcribe(t.Context(), req)
		wantError(t, err, provider.BadRequest, 400, marker)
		text := log.String()
		if strings.Contains(text, "Unsupported file") != want || strings.Contains(text, "param=file") != want || strings.Contains(text, marker) || len(text) > 700 {
			t.Errorf("log = %s", text)
		}
	}

	// Nothing is sent for another format.
	req.MimeType = "audio/ogg"
	_, err = newTestClient(server.URL, on).Transcribe(t.Context(), req)
	if failed, ok := errors.AsType[*provider.Error](err); !ok || failed.Category != provider.BadRequest || calls.Load() != 1 {
		t.Errorf("another format: %v after %d calls", err, calls.Load())
	}
}
