package tts

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
)

func TestDesignGeminiVoice(t *testing.T) {
	var gotMethod, gotPath, gotKey string
	var gotBody map[string]any
	withGeminiStub(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		gotKey = r.Header.Get("x-goog-api-key")
		_ = json.NewDecoder(r.Body).Decode(&gotBody)
		_ = json.NewEncoder(w).Encode(map[string]any{
			"id":            "voice_abc123",
			"type":          "prompted",
			"display_name":  "クールな女性",
			"language_code": "ja-JP",
			"gender":        "female",
			"sample_audio": map[string]any{
				"mime_type": "audio/wav",
				"data":      "UklGRiQAAABXQVZFZm10", // English sample must be ignored
			},
			"prompted": map[string]any{
				"input":      "Calm low-pitched Japanese female voice",
				"base_voice": "Kore",
			},
		})
	})

	svc := NewService(func() (string, error) { return "gem-key", nil }, nil)
	v, err := svc.DesignGeminiVoice(context.Background(), DesignVoiceRequest{
		DisplayName: "クールな女性",
		Gender:      "female",
		Prompt:      "Calm low-pitched Japanese female voice",
		BaseVoice:   "Kore",
	})
	if err != nil {
		t.Fatalf("DesignGeminiVoice: %v", err)
	}
	if gotMethod != http.MethodPost || gotPath != "/v1beta/voices" || gotKey != "gem-key" {
		t.Fatalf("req = %s %s key=%q", gotMethod, gotPath, gotKey)
	}
	if gotBody["store"] != true {
		t.Errorf("store = %v, want true", gotBody["store"])
	}
	voiceObj := gotBody["voice"].(map[string]any)
	if voiceObj["model"] != DefaultVoiceDesignModel {
		t.Errorf("model = %v, want %s", voiceObj["model"], DefaultVoiceDesignModel)
	}
	if voiceObj["type"] != "prompted" || voiceObj["language_code"] != "ja-JP" || voiceObj["gender"] != "female" {
		t.Errorf("voice body = %v", voiceObj)
	}
	prompted := voiceObj["prompted"].(map[string]any)
	if prompted["input"] != "Calm low-pitched Japanese female voice" || prompted["base_voice"] != "Kore" {
		t.Errorf("prompted = %v", prompted)
	}
	if v.ID != "voice_abc123" || v.DisplayName != "クールな女性" || v.BaseVoice != "Kore" {
		t.Errorf("got voice = %+v", v)
	}
}

func TestDesignGeminiVoiceValidation(t *testing.T) {
	svc := NewService(func() (string, error) { return "k", nil }, nil)
	cases := []struct {
		name string
		req  DesignVoiceRequest
	}{
		{"empty name", DesignVoiceRequest{Prompt: "warm"}},
		{"empty prompt", DesignVoiceRequest{DisplayName: "v"}},
		{"bad gender", DesignVoiceRequest{DisplayName: "v", Prompt: "p", Gender: "robot"}},
		{"bad lang", DesignVoiceRequest{DisplayName: "v", Prompt: "p", LanguageCode: "ja JP!"}},
		{"bad baseVoice", DesignVoiceRequest{DisplayName: "v", Prompt: "p", BaseVoice: "bad voice!"}},
		{"long prompt", DesignVoiceRequest{DisplayName: "v", Prompt: strings.Repeat("あ", MaxVoiceDesignPromptLen+1)}},
	}
	for _, tc := range cases {
		if _, err := svc.DesignGeminiVoice(context.Background(), tc.req); err == nil {
			t.Errorf("%s: expected error", tc.name)
		}
	}
}

func TestListGeminiVoices(t *testing.T) {
	var gotQuery string
	withGeminiStub(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1beta/voices" {
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
		gotQuery = r.URL.RawQuery
		_ = json.NewEncoder(w).Encode(map[string]any{
			"voices": []any{
				map[string]any{
					"id":            "ja-jp-advisor-4",
					"type":          "prebuilt",
					"display_name":  "Authoritative Advisor 4",
					"language_code": "ja-JP",
					"gender":        "female",
					"pitch":         "medium",
					"description":   "Warm voice",
				},
				map[string]any{
					"id":           "voice_custom1",
					"type":         "prompted",
					"display_name": "My Voice",
					"prompted":     map[string]any{"input": "bright anime voice"},
				},
			},
			"next_page_token": "tok_next",
		})
	})

	svc := NewService(func() (string, error) { return "k", nil }, nil)
	res, err := svc.ListGeminiVoices(context.Background(), ListVoicesRequest{
		Type:         "prebuilt",
		LanguageCode: "ja-JP",
		Gender:       "female",
		Pitch:        "medium",
		Search:       "warm",
		PageSize:     20,
		PageToken:    "tok_prev",
	})
	if err != nil {
		t.Fatalf("ListGeminiVoices: %v", err)
	}
	for _, want := range []string{"type=prebuilt", "language_code=ja-JP", "gender=female", "pitch=medium", "search=warm", "page_size=20", "page_token=tok_prev"} {
		if !strings.Contains(gotQuery, want) {
			t.Errorf("query %q missing %q", gotQuery, want)
		}
	}
	if len(res.Voices) != 2 || res.NextPageToken != "tok_next" {
		t.Fatalf("res = %+v", res)
	}
	if res.Voices[1].Prompt != "bright anime voice" {
		t.Errorf("prompt = %q", res.Voices[1].Prompt)
	}
}

func TestListGeminiVoicesEmptySlice(t *testing.T) {
	withGeminiStub(t, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write([]byte(`{}`))
	})
	svc := NewService(func() (string, error) { return "k", nil }, nil)
	res, err := svc.ListGeminiVoices(context.Background(), ListVoicesRequest{Type: "prompted"})
	if err != nil {
		t.Fatalf("ListGeminiVoices: %v", err)
	}
	if res.Voices == nil || len(res.Voices) != 0 {
		t.Errorf("Voices = %#v, want non-nil empty slice", res.Voices)
	}
}

func TestDeleteGeminiVoice(t *testing.T) {
	var gotMethod, gotPath string
	withGeminiStub(t, func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotPath = r.URL.Path
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{}`))
	})

	svc := NewService(func() (string, error) { return "k", nil }, nil)
	if err := svc.DeleteGeminiVoice(context.Background(), "voice_abc123"); err != nil {
		t.Fatalf("DeleteGeminiVoice: %v", err)
	}
	if gotMethod != http.MethodDelete || gotPath != "/v1beta/voices/voice_abc123" {
		t.Errorf("req = %s %s", gotMethod, gotPath)
	}
}

func TestDeleteGeminiVoiceRejectsTraversalAndReturnsAPIError(t *testing.T) {
	withGeminiStub(t, func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusNotFound)
		_, _ = w.Write([]byte(`{"error":{"code":404,"message":"not found","status":"NOT_FOUND"}}`))
	})
	svc := NewService(func() (string, error) { return "k", nil }, nil)
	for _, bad := range []string{"", ".", "..", "voice_..1", "a/b", "bad id"} {
		if err := svc.DeleteGeminiVoice(context.Background(), bad); err == nil {
			t.Errorf("expected error for %q", bad)
		}
	}
	err := svc.DeleteGeminiVoice(context.Background(), "voice_missing")
	var apiErr *APIError
	if !errors.As(err, &apiErr) || apiErr.HTTPStatus != http.StatusNotFound {
		t.Fatalf("err = %#v, want *APIError 404", err)
	}
}
