package tts

// DefaultModel is the Gemini TTS model used by default.
const DefaultModel = "gemini-3.8-flash-lite-tts"

// DefaultVoice is the default voice from the 30-voice Gemini TTS catalogue.
const DefaultVoice = "Kore"

// MaxChars caps input text length to bound cost and latency. Anything
// longer is truncated with a trailing ellipsis before being sent.
const MaxChars = 800
