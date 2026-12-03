package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"sync"

	"github.com/loppo-llc/kojo/internal/agent"
	"github.com/loppo-llc/kojo/internal/auth"
	"github.com/loppo-llc/kojo/internal/tts"
)

// ttsService is created lazily on first synthesis request so we don't
// pay the cost (and so tests don't need a credential store) until
// somebody actually presses the play button.
var (
	ttsServiceOnce sync.Once
	ttsService     *tts.Service
	// ttsConcurrency caps the number of in-flight synthesize requests so
	// a connected mobile UI replaying many messages doesn't fork-bomb the
	// ffmpeg subprocess pool. 4 is a deliberate small value.
	ttsConcurrency = make(chan struct{}, 4)
)

func (s *Server) ensureTTSService() *tts.Service {
	ttsServiceOnce.Do(func() {
		creds := s.agents.Credentials()
		ttsService = tts.NewService(
			func() (string, error) { return agent.LoadGeminiAPIKey(creds) },
			func() (string, error) { return agent.LoadXAIAPIKey(creds) },
		)
	})
	return ttsService
}

// resolveTTSFormat applies the shared synthesize/preview format
// policy: empty defaults to "opus"; anything outside the opus / mp3 /
// wav whitelist is refused with 400 "invalid format". Returns ok=false
// after writing the error; the caller must return immediately.
func resolveTTSFormat(w http.ResponseWriter, format string) (string, bool) {
	if format == "" {
		format = "opus"
	}
	switch format {
	case "opus", "mp3", "wav":
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "invalid format")
		return "", false
	}
	return format, true
}

// acquireTTSSlot blocks on the shared ttsConcurrency gate. Uses the
// request context so a navigation away cancels the wait (408 "synthesis
// queue timed out"). On ok=true the caller MUST defer release() to
// return the slot; on ok=false the error response has been written.
func acquireTTSSlot(w http.ResponseWriter, r *http.Request) (release func(), ok bool) {
	select {
	case ttsConcurrency <- struct{}{}:
		return func() { <-ttsConcurrency }, true
	case <-r.Context().Done():
		writeError(w, http.StatusRequestTimeout, "timeout", "synthesis queue timed out")
		return nil, false
	}
}

// ttsSynthesizeRequest is the POST body for /api/v1/agents/{id}/tts/synthesize.
// Voice and StylePrompt override the agent's stored TTS config for this
// one call: a nil StylePrompt uses the stored one, an empty string sends
// no style at all.
type ttsSynthesizeRequest struct {
	Text        string  `json:"text"`
	Format      string  `json:"format,omitempty"` // "opus" | "mp3" | "wav"
	Voice       string  `json:"voice,omitempty"`
	StylePrompt *string `json:"stylePrompt,omitempty"`
}

// ttsSynthesizeResponse describes the server-cached audio. Clients fetch
// the audio bytes via GET /api/v1/tts/audio/<hash>.<ext> so the body of
// this POST stays small (and so re-fetches go straight through the
// browser HTTP cache). With ?raw=1 the synthesize call returns the audio
// bytes instead, which is how an agent saves its own speech: the audio
// route is Owner-only.
type ttsSynthesizeResponse struct {
	Hash   string `json:"hash"`
	Format string `json:"format"`
	URL    string `json:"url"`
	Bytes  int    `json:"bytes"`
	Cached bool   `json:"cached"`
}

func (s *Server) handleTTSSynthesize(w http.ResponseWriter, r *http.Request) {
	id := r.PathValue("id")
	if s.agents == nil {
		writeError(w, http.StatusNotFound, "not_found", "agents not enabled")
		return
	}
	p := auth.FromContext(r.Context())
	if !p.CanReadFull(id) {
		writeError(w, http.StatusForbidden, "forbidden", "not allowed")
		return
	}
	a, ok := s.agents.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "agent not found")
		return
	}
	// TTSConfig.Enabled only drives the chat UI's play controls. An
	// explicit request — the agent speaking a line itself, or the Owner —
	// synthesizes regardless, with provider defaults for anything unset.
	var cfg agent.TTSConfig
	if a.TTS != nil {
		cfg = *a.TTS
	}

	var body ttsSynthesizeRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<16)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return
	}
	if strings.TrimSpace(body.Text) == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "empty text")
		return
	}
	if body.Voice != "" {
		valid := tts.IsValidVoice(body.Voice)
		if cfg.Provider == tts.ProviderGrok {
			valid = tts.IsValidGrokVoice(body.Voice)
		}
		if !valid {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid voice")
			return
		}
		cfg.Voice = body.Voice
	}
	if body.StylePrompt != nil {
		if len([]rune(*body.StylePrompt)) > 500 {
			writeError(w, http.StatusBadRequest, "bad_request", "stylePrompt too long (max 500 runes)")
			return
		}
		cfg.StylePrompt = *body.StylePrompt
	}
	format, ok := resolveTTSFormat(w, body.Format)
	if !ok {
		return
	}

	release, ok := acquireTTSSlot(w, r)
	if !ok {
		return
	}
	defer release()

	svc := s.ensureTTSService()
	res, err := svc.Synthesize(r.Context(), tts.SynthesizeRequest{
		Provider:    cfg.Provider,
		Model:       cfg.Model,
		Voice:       cfg.Voice,
		StylePrompt: cfg.StylePrompt,
		Text:        body.Text,
		Format:      format,
	})
	if err != nil {
		s.logger.Warn("tts synthesize failed", "agent", id, "err", err)
		writeError(w, http.StatusBadGateway, "tts_failed", err.Error())
		return
	}

	if r.URL.Query().Get("raw") == "1" {
		// The encoder may degrade (opus → mp3 → wav), so the caller
		// learns the real container from Content-Type / X-Kojo-TTS-Format.
		w.Header().Set("Content-Type", tts.MimeType(res.Format))
		w.Header().Set("Content-Length", strconv.Itoa(len(res.AudioBytes)))
		w.Header().Set("X-Kojo-TTS-Format", res.Format)
		w.WriteHeader(http.StatusOK)
		if _, err := w.Write(res.AudioBytes); err != nil {
			s.logger.Debug("tts raw write failed", "err", err)
		}
		return
	}

	writeJSONResponse(w, http.StatusOK, ttsSynthesizeResponse{
		Hash:   res.Hash,
		Format: res.Format,
		URL:    "/api/v1/tts/audio/" + res.Hash + "." + tts.Extension(res.Format),
		Bytes:  len(res.AudioBytes),
		Cached: res.Cached,
	})
}

// ttsPreviewRequest is the POST body for /api/v1/tts/preview. Unlike
// /agents/{id}/tts/synthesize this endpoint runs without an agent
// context so users can audition voices on the settings screen before
// committing.
type ttsPreviewRequest struct {
	Provider    string `json:"provider,omitempty"` // "gemini" (default) | "grok"
	Voice       string `json:"voice"`
	Model       string `json:"model,omitempty"`
	StylePrompt string `json:"stylePrompt,omitempty"`
	Format      string `json:"format,omitempty"`
}

// previewSampleText is read by handleTTSPreview when no custom style
// prompt is supplied. Kept short to bound preview cost — at 25 audio
// tokens/sec a one-line sample lands well under $0.01.
const previewSampleText = "テスト。これは音声サンプルです。設定で選んだ声でしゃべってる。"

func (s *Server) handleTTSPreview(w http.ResponseWriter, r *http.Request) {
	if s.agents == nil {
		writeError(w, http.StatusNotFound, "not_found", "agents not enabled")
		return
	}
	// Voice preview is owner-trusted Settings UX; we still want some
	// auth, so anyone with full read on any agent can use it. The
	// simplest available check is CanForkOrCreate (owner-only).
	p := auth.FromContext(r.Context())
	if !p.CanForkOrCreate() {
		writeError(w, http.StatusForbidden, "forbidden", "not allowed")
		return
	}

	var body ttsPreviewRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, 1<<14)).Decode(&body); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return
	}
	switch body.Provider {
	case tts.ProviderGrok:
		if !tts.IsValidGrokVoice(body.Voice) {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid voice")
			return
		}
	default:
		if !tts.IsValidVoice(body.Voice) {
			writeError(w, http.StatusBadRequest, "bad_request", "invalid voice")
			return
		}
	}
	format, ok := resolveTTSFormat(w, body.Format)
	if !ok {
		return
	}

	release, ok := acquireTTSSlot(w, r)
	if !ok {
		return
	}
	defer release()

	svc := s.ensureTTSService()
	res, err := svc.Synthesize(r.Context(), tts.SynthesizeRequest{
		Provider:    body.Provider,
		Model:       body.Model,
		Voice:       body.Voice,
		StylePrompt: body.StylePrompt,
		Text:        previewSampleText,
		Format:      format,
	})
	if err != nil {
		s.logger.Warn("tts preview failed", "voice", body.Voice, "err", err)
		writeError(w, http.StatusBadGateway, "tts_failed", err.Error())
		return
	}
	writeJSONResponse(w, http.StatusOK, ttsSynthesizeResponse{
		Hash:   res.Hash,
		Format: res.Format,
		URL:    "/api/v1/tts/audio/" + res.Hash + "." + tts.Extension(res.Format),
		Bytes:  len(res.AudioBytes),
		Cached: res.Cached,
	})
}

// handleTTSAudio serves the cached audio bytes for a previously
// synthesized request. The hash + extension form a path segment captured
// by ServeMux ("{name}.{ext}" cannot be expressed, so the path is
// "/api/v1/tts/audio/{file}" and we split inside).
func (s *Server) handleTTSAudio(w http.ResponseWriter, r *http.Request) {
	if s.agents == nil {
		writeError(w, http.StatusNotFound, "not_found", "agents not enabled")
		return
	}
	file := r.PathValue("file")
	dot := strings.LastIndexByte(file, '.')
	if dot <= 0 || dot == len(file)-1 {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid file")
		return
	}
	hash, ext := file[:dot], file[dot+1:]
	switch ext {
	case "opus", "mp3", "wav":
	default:
		writeError(w, http.StatusBadRequest, "bad_request", "invalid format")
		return
	}
	svc := s.ensureTTSService()
	data, ok := svc.LookupCached(hash, ext)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "audio expired or unknown hash")
		return
	}

	// Always emit ETag/Cache-Control — including on 304 — so the
	// browser keeps revalidating with the same key on the next refresh.
	etag := `"` + hash + `"`
	w.Header().Set("ETag", etag)
	w.Header().Set("Cache-Control", "private, max-age=86400, immutable")
	if match := r.Header.Get("If-None-Match"); match != "" && match == etag {
		w.WriteHeader(http.StatusNotModified)
		return
	}
	w.Header().Set("Content-Type", tts.MimeType(ext))
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	if r.Method == http.MethodHead {
		w.WriteHeader(http.StatusOK)
		return
	}
	if _, err := w.Write(data); err != nil {
		s.logger.Debug("tts audio write failed", "err", err)
	}
}

// handleTTSCapability reports the server's audio-encoding capabilities so
// the React client can pick a format the server can actually produce.
// `voiceCatalog` carries the descriptive trait label alongside each
// voice id; `voices` is preserved as a flat list for legacy callers.
func (s *Server) handleTTSCapability(w http.ResponseWriter, r *http.Request) {
	// Grok voice catalog: fetched live and cached in-process, falling back
	// to the static list when no xAI key is available.
	grokVoices := tts.GrokVoiceCatalog
	if s.agents != nil {
		if key, err := agent.LoadXAIAPIKey(s.agents.Credentials()); err == nil && key != "" {
			grokVoices = tts.GrokVoices(r.Context(), key)
		}
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"ffmpeg":           tts.FFmpegAvailable(),
		"formats":          tts.SupportedFormats(),
		"voices":           tts.Voices,
		"voiceCatalog":     tts.VoiceCatalog,
		"models":           tts.Models,
		"grokVoiceCatalog": grokVoices,
		"defaults": map[string]string{
			"model":     tts.DefaultModel,
			"voice":     tts.DefaultVoice,
			"grokVoice": tts.DefaultGrokVoice,
		},
	})
}
