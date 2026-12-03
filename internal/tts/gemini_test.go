package tts

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func withGeminiStub(t *testing.T, h http.HandlerFunc) {
	t.Helper()
	srv := httptest.NewServer(h)
	orig := geminiAPIBase
	geminiAPIBase = srv.URL
	t.Cleanup(func() {
		geminiAPIBase = orig
		srv.Close()
	})
}

func TestGeminiInteractionsSynthesize(t *testing.T) {
	pcm := []byte{1, 0, 2, 0, 3, 0, 4, 0}
	var gotBody map[string]any
	var gotKey string
	withGeminiStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1beta/interactions" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		gotKey = r.Header.Get("x-goog-api-key")
		b, _ := io.ReadAll(r.Body)
		_ = json.Unmarshal(b, &gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "completed",
			"steps": []any{map[string]any{
				"type": "model_output",
				"content": []any{map[string]any{
					"type":        "audio",
					"mime_type":   "audio/l16; rate=24000; channels=1",
					"sample_rate": 24000,
					"data":        base64.StdEncoding.EncodeToString(pcm),
				}},
			}},
		})
	})

	svc := NewService(func() (string, error) { return "gem-key", nil }, nil)
	res, err := svc.Synthesize(context.Background(), SynthesizeRequest{
		Model:       "gemini-3.8-flash-lite-tts",
		Voice:       "Kore",
		StylePrompt: "淡々と",
		Text:        "テスト",
		Format:      "wav",
	})
	if err != nil {
		t.Fatalf("synthesize: %v", err)
	}
	if gotKey != "gem-key" {
		t.Errorf("api key header = %q", gotKey)
	}
	if gotBody["model"] != "gemini-3.8-flash-lite-tts" {
		t.Errorf("model = %v", gotBody["model"])
	}
	// Text must be the verbatim transcript; style travels in metadata.
	input := gotBody["input"].([]any)[0].(map[string]any)
	part := input["content"].([]any)[0].(map[string]any)
	if part["text"] != "テスト" {
		t.Errorf("text = %q, want verbatim transcript", part["text"])
	}
	ann := part["annotations"].([]any)[0].(map[string]any)
	if ann["type"] != "speech_metadata" || ann["style"] != "淡々と" {
		t.Errorf("annotation = %v", ann)
	}
	rf := gotBody["response_format"].(map[string]any)
	if rf["mime_type"] != "audio/l16" {
		t.Errorf("response_format = %v", rf)
	}
	sc := gotBody["generation_config"].(map[string]any)["speech_config"].([]any)[0].(map[string]any)
	if sc["voice"] != "Kore" {
		t.Errorf("speech_config = %v", sc)
	}
	for _, k := range []string{"system_instruction", "safety_settings", "safetySettings"} {
		if _, ok := gotBody[k]; ok {
			t.Errorf("unexpected field %q sent to interactions API", k)
		}
	}
	if res.Format != "wav" || string(res.AudioBytes[44:]) != string(pcm) {
		t.Errorf("result = %s %v", res.Format, res.AudioBytes)
	}
}

func TestGeminiInteractionsRejectsWAVPayload(t *testing.T) {
	withGeminiStub(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "completed",
			"steps": []any{map[string]any{"content": []any{map[string]any{
				"type": "audio", "mime_type": "audio/wav", "data": base64.StdEncoding.EncodeToString([]byte("RIFF")),
			}}}},
		})
	})
	svc := NewService(func() (string, error) { return "k", nil }, nil)
	_, err := svc.callGemini(context.Background(), "gemini-3.8-flash-tts", "Kore", "", "x")
	if err == nil || !strings.Contains(err.Error(), "unexpected audio mime") {
		t.Fatalf("err = %v", err)
	}
}

func TestGeminiInteractionsIncompleteIsError(t *testing.T) {
	withGeminiStub(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "incomplete",
			"steps": []any{map[string]any{"content": []any{map[string]any{
				"type": "audio", "mime_type": "audio/l16; rate=24000; channels=1", "data": base64.StdEncoding.EncodeToString([]byte{0, 0}),
			}}}},
		})
	})
	svc := NewService(func() (string, error) { return "k", nil }, nil)
	_, err := svc.callGemini(context.Background(), "gemini-3.8-flash-tts", "Kore", "", "x")
	if err == nil || !strings.Contains(err.Error(), "status=incomplete") {
		t.Fatalf("partial audio from an incomplete interaction must be an error, got %v", err)
	}
}

func TestGeminiInteractionsError(t *testing.T) {
	withGeminiStub(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"message":"bad","code":"invalid_request"}}`))
	})
	svc := NewService(func() (string, error) { return "k", nil }, nil)
	_, err := svc.callGemini(context.Background(), "gemini-3.8-flash-tts", "Kore", "", "x")
	var apiErr *apiError
	if !errors.As(err, &apiErr) || apiErr.Status != "invalid_request" || apiErr.Message != "bad" || apiErr.HTTPStatus != 400 {
		t.Fatalf("err = %#v", err)
	}
}

func TestRetiredModelSynthesizesWithReplacement(t *testing.T) {
	var gotModel any
	withGeminiStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1beta/interactions" {
			t.Errorf("path = %q", r.URL.Path)
		}
		var b map[string]any
		_ = json.NewDecoder(r.Body).Decode(&b)
		gotModel = b["model"]
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "completed",
			"steps": []any{map[string]any{"content": []any{map[string]any{
				"type": "audio", "mime_type": "audio/l16; rate=24000; channels=1", "data": base64.StdEncoding.EncodeToString([]byte{0, 0}),
			}}}},
		})
	})
	svc := NewService(func() (string, error) { return "k", nil }, nil)
	if _, err := svc.Synthesize(context.Background(), SynthesizeRequest{
		Model: "gemini-2.5-pro-preview-tts", Text: "退役モデル", Format: "wav",
	}); err != nil {
		t.Fatalf("synthesize: %v", err)
	}
	if gotModel != "gemini-3.8-flash-tts" {
		t.Errorf("model = %v, want gemini-3.8-flash-tts", gotModel)
	}
}

// An empty style sends no speech_metadata annotation at all, and a voice
// outside the 30-voice catalog reaches the API unchanged.
func TestEmptyStyleOmitsAnnotationAndPassesCustomVoice(t *testing.T) {
	var gotBody map[string]any
	withGeminiStub(t, func(w http.ResponseWriter, r *http.Request) {
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "completed",
			"steps": []any{map[string]any{"content": []any{map[string]any{
				"type": "audio", "mime_type": "audio/l16; rate=24000; channels=1", "data": base64.StdEncoding.EncodeToString([]byte{0, 0}),
			}}}},
		})
	})
	svc := NewService(func() (string, error) { return "k", nil }, nil)
	if _, err := svc.Synthesize(context.Background(), SynthesizeRequest{
		Voice: "ja-jp-assistant-3", StylePrompt: "  ", Text: "<sigh> スタイル無し", Format: "wav",
	}); err != nil {
		t.Fatalf("synthesize: %v", err)
	}
	part := gotBody["input"].([]any)[0].(map[string]any)["content"].([]any)[0].(map[string]any)
	if _, ok := part["annotations"]; ok {
		t.Errorf("annotations sent for empty style: %v", part["annotations"])
	}
	if part["text"] != "<sigh> スタイル無し" {
		t.Errorf("text = %q, vocal tag must survive sanitize", part["text"])
	}
	sc := gotBody["generation_config"].(map[string]any)["speech_config"].([]any)[0].(map[string]any)
	if sc["voice"] != "ja-jp-assistant-3" {
		t.Errorf("voice = %v", sc["voice"])
	}
}

func TestMigrateModel(t *testing.T) {
	for old := range retiredModels {
		if IsValidModel(old) {
			t.Errorf("retired model %q is still accepted", old)
		}
		if got := MigrateModel(old); !IsValidModel(got) {
			t.Errorf("MigrateModel(%q) = %q, not an accepted model", old, got)
		}
	}
	for _, m := range append([]string{""}, Models...) {
		if got := MigrateModel(m); got != m {
			t.Errorf("MigrateModel(%q) = %q, want unchanged", m, got)
		}
	}
}
