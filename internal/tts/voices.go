package tts

import "regexp"

// VoiceInfo pairs a voice id with the descriptive trait Google publishes
// in the Gemini TTS docs and the gender label Google publishes for the
// matching Cloud Text-to-Speech Chirp3-HD voice. Both are "official";
// Gender is "F" / "M" / "" (unknown).
//
// Trait source: https://ai.google.dev/gemini-api/docs/speech-generation
// Gender source: https://docs.cloud.google.com/text-to-speech/docs/list-voices-and-types
//
//	(the same voice names appear under Chirp3-HD with ssmlGender annotated)
type VoiceInfo struct {
	Name   string `json:"name"`
	Trait  string `json:"trait"`
	Gender string `json:"gender,omitempty"` // "F" | "M" | ""
}

// VoiceCatalog is the canonical, ordered list of voices supported by
// Gemini TTS as of the speech-generation docs in 2026-05.
var VoiceCatalog = []VoiceInfo{
	{"Zephyr", "Bright", "F"},
	{"Puck", "Upbeat", "M"},
	{"Charon", "Informative", "M"},
	{"Kore", "Firm", "F"},
	{"Fenrir", "Excitable", "M"},
	{"Leda", "Youthful", "F"},
	{"Orus", "Firm", "M"},
	{"Aoede", "Breezy", "F"},
	{"Callirrhoe", "Easy-going", "F"},
	{"Autonoe", "Bright", "F"},
	{"Enceladus", "Breathy", "M"},
	{"Iapetus", "Clear", "M"},
	{"Umbriel", "Easy-going", "M"},
	{"Algieba", "Smooth", "M"},
	{"Despina", "Smooth", "F"},
	{"Erinome", "Clear", "F"},
	{"Algenib", "Gravelly", "M"},
	{"Rasalgethi", "Informative", "M"},
	{"Laomedeia", "Upbeat", "F"},
	{"Achernar", "Soft", "F"},
	{"Alnilam", "Firm", "M"},
	{"Schedar", "Even", "M"},
	{"Gacrux", "Mature", "F"},
	{"Pulcherrima", "Forward", "F"},
	{"Achird", "Friendly", "M"},
	{"Zubenelgenubi", "Casual", "M"},
	{"Vindemiatrix", "Gentle", "F"},
	{"Sadachbia", "Lively", "M"},
	{"Sadaltager", "Knowledgeable", "M"},
	{"Sulafat", "Warm", "F"},
}

// Voices is a flat list of voice ids preserved for backwards compatibility
// with the existing IsValidVoice/Service signatures.
var Voices = func() []string {
	out := make([]string, len(VoiceCatalog))
	for i, v := range VoiceCatalog {
		out[i] = v.Name
	}
	return out
}()

// voiceIDRe bounds the voice ids accepted for Gemini. Besides the 30
// catalog voices, Gemini 3.8 TTS takes the Extended Voice Library ids
// listed by GET /v1beta/voices (e.g. "ja-jp-assistant-3"), saved Voice
// Design / Replication voices ("voice_...") and one-shot replication keys
// ("voicekey_..."). Google documents no grammar for them, so this only
// keeps the value a plain token; an unknown id surfaces as a 404 from the
// API at synth time.
var voiceIDRe = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

// IsValidVoice reports whether name is acceptable as a Gemini voice id.
// Empty string is rejected.
func IsValidVoice(name string) bool {
	return voiceIDRe.MatchString(name)
}

// Models is the set of TTS models we accept from clients.
var Models = []string{
	"gemini-3.8-flash-lite-tts",
	"gemini-3.8-flash-tts",
}

// retiredModels maps TTS models Google shuts down on 2026-12-18 to their
// documented replacement, so an agent that still stores one keeps speaking instead of
// failing validation or synthesis.
var retiredModels = map[string]string{
	"gemini-3.1-flash-tts-preview": "gemini-3.8-flash-tts",
	"gemini-2.5-flash-preview-tts": "gemini-3.8-flash-tts",
	"gemini-2.5-pro-preview-tts":   "gemini-3.8-flash-tts",
}

// MigrateModel returns the replacement for a retired model id and the id
// itself otherwise.
func MigrateModel(name string) string {
	if r, ok := retiredModels[name]; ok {
		return r
	}
	return name
}

// IsValidModel reports whether the given model id is in the accepted list.
func IsValidModel(name string) bool {
	for _, v := range Models {
		if v == name {
			return true
		}
	}
	return false
}
