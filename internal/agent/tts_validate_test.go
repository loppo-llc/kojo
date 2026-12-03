package agent

import (
	"strings"
	"testing"
)

func TestValidateTTSProvider(t *testing.T) {
	cases := []struct {
		name string
		c    *TTSConfig
		ok   bool
	}{
		{"nil", nil, true},
		{"empty provider gemini defaults", &TTSConfig{Voice: "Kore"}, true},
		{"gemini explicit valid", &TTSConfig{Provider: "gemini", Voice: "Kore"}, true},
		{"gemini extended library voice", &TTSConfig{Provider: "gemini", Voice: "ja-jp-assistant-3"}, true},
		{"gemini designed voice", &TTSConfig{Voice: "voice_abc123def456"}, true},
		{"gemini invalid voice", &TTSConfig{Provider: "gemini", Voice: "bad voice!"}, false},
		{"gemini overlong voice", &TTSConfig{Provider: "gemini", Voice: strings.Repeat("a", 129)}, false},
		{"gemini invalid model", &TTSConfig{Provider: "gemini", Model: "bogus"}, false},
		{"grok builtin voice", &TTSConfig{Provider: "grok", Voice: "eve"}, true},
		{"grok voice case-insensitive", &TTSConfig{Provider: "grok", Voice: "Eve"}, true},
		{"grok custom voice", &TTSConfig{Provider: "grok", Voice: "my-custom_1"}, true},
		{"grok ignores model", &TTSConfig{Provider: "grok", Model: "anything", Voice: "eve"}, true},
		{"grok bad voice", &TTSConfig{Provider: "grok", Voice: "bad voice!"}, false},
		{"unknown provider", &TTSConfig{Provider: "azure"}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := ValidateTTS(tc.c)
			if tc.ok && err != nil {
				t.Errorf("expected ok, got %v", err)
			}
			if !tc.ok && err == nil {
				t.Errorf("expected error, got nil")
			}
		})
	}
}

func TestValidateTTSMigratesRetiredModel(t *testing.T) {
	c := &TTSConfig{Provider: "gemini", Model: "gemini-3.1-flash-tts-preview", Voice: "Kore"}
	if err := ValidateTTS(c); err != nil {
		t.Fatalf("retired model rejected: %v", err)
	}
	if c.Model != "gemini-3.8-flash-tts" {
		t.Errorf("model = %q, want gemini-3.8-flash-tts", c.Model)
	}
}

func TestNormalizeAgentMigratesRetiredTTSModel(t *testing.T) {
	st := newAgentStore(t)
	cases := []struct {
		in   TTSConfig
		want string
	}{
		{TTSConfig{Model: "gemini-2.5-flash-preview-tts"}, "gemini-3.8-flash-tts"},
		{TTSConfig{Provider: "gemini", Model: "gemini-3.1-flash-tts-preview"}, "gemini-3.8-flash-tts"},
		{TTSConfig{Provider: "gemini", Model: "gemini-3.8-flash-lite-tts"}, "gemini-3.8-flash-lite-tts"},
		{TTSConfig{Provider: "grok", Model: "gemini-2.5-pro-preview-tts"}, "gemini-2.5-pro-preview-tts"},
	}
	for _, tc := range cases {
		c := tc.in
		a := &Agent{ID: "a", TTS: &c}
		st.normalizeAgent(a)
		if a.TTS.Model != tc.want {
			t.Errorf("%+v normalized to %q, want %q", tc.in, a.TTS.Model, tc.want)
		}
	}
}
