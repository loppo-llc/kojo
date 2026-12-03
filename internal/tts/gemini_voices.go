package tts

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
)

// Defaults for Gemini Voice Design.
const (
	DefaultVoiceDesignModel  = "gemini-3.8-flash-tts"
	DefaultVoiceLanguageCode = "ja-JP"
	MaxVoiceDesignPromptLen  = 2000
	MaxVoiceDisplayNameLen   = 120
	MaxVoiceSearchLen        = 200
)

var bcp47Re = regexp.MustCompile(`^[A-Za-z]{2,3}(?:-[A-Za-z0-9]{2,8}){0,3}$`)

// IsValidLanguageCode checks a BCP-47 language tag such as "ja-JP" or "en-US".
func IsValidLanguageCode(s string) bool {
	return bcp47Re.MatchString(s)
}

// IsValidVoiceGender reports whether s is an accepted Gemini Voices gender.
func IsValidVoiceGender(s string) bool {
	switch s {
	case "female", "male", "neutral":
		return true
	default:
		return false
	}
}

// IsValidVoicePitch reports whether s is an accepted Gemini Voices pitch filter.
func IsValidVoicePitch(s string) bool {
	switch s {
	case "high", "medium", "low":
		return true
	default:
		return false
	}
}

// IsValidVoiceType reports whether s is an accepted Gemini Voices type filter.
func IsValidVoiceType(s string) bool {
	switch s {
	case "prompted", "prebuilt", "replicated":
		return true
	default:
		return false
	}
}

// IsDeletableVoiceID validates a voice id passed in a DELETE path segment.
// Rejects dot-segments so a crafted id cannot traverse the upstream path.
func IsDeletableVoiceID(id string) bool {
	if !IsValidVoice(id) {
		return false
	}
	if id == "." || id == ".." || strings.Contains(id, "..") {
		return false
	}
	return true
}

// GeminiVoice represents a voice resource returned by Gemini's
// /v1beta/voices API (both Extended Voice Library prebuilt entries and
// saved Voice Design / Replication custom voices). Sample audio returned
// by Gemini on create is intentionally omitted because it is English-only.
type GeminiVoice struct {
	ID           string `json:"id"`
	Type         string `json:"type,omitempty"`
	DisplayName  string `json:"display_name,omitempty"`
	LanguageCode string `json:"language_code,omitempty"`
	RegionCode   string `json:"region_code,omitempty"`
	Accent       string `json:"accent,omitempty"`
	Persona      string `json:"persona,omitempty"`
	Context      string `json:"context,omitempty"`
	Gender       string `json:"gender,omitempty"`
	Pitch        string `json:"pitch,omitempty"`
	Description  string `json:"description,omitempty"`
	Model        string `json:"model,omitempty"`
	ExpireTime   string `json:"expire_time,omitempty"`
	Prompt       string `json:"prompt,omitempty"`
	BaseVoice    string `json:"base_voice,omitempty"`
}

type rawGeminiVoice struct {
	ID           string `json:"id"`
	Name         string `json:"name"`
	Type         string `json:"type"`
	DisplayName  string `json:"display_name"`
	LanguageCode string `json:"language_code"`
	RegionCode   string `json:"region_code"`
	Accent       string `json:"accent"`
	Persona      string `json:"persona"`
	Context      string `json:"context"`
	Gender       string `json:"gender"`
	Pitch        string `json:"pitch"`
	Description  string `json:"description"`
	Model        string `json:"model"`
	ExpireTime   string `json:"expire_time"`
	Prompted     *struct {
		Input     string `json:"input"`
		BaseVoice string `json:"base_voice"`
	} `json:"prompted"`
}

func (r rawGeminiVoice) toPublic() GeminiVoice {
	id := r.ID
	if id == "" && strings.HasPrefix(r.Name, "voices/") {
		id = strings.TrimPrefix(r.Name, "voices/")
	}
	v := GeminiVoice{
		ID:           id,
		Type:         r.Type,
		DisplayName:  r.DisplayName,
		LanguageCode: r.LanguageCode,
		RegionCode:   r.RegionCode,
		Accent:       r.Accent,
		Persona:      r.Persona,
		Context:      r.Context,
		Gender:       r.Gender,
		Pitch:        r.Pitch,
		Description:  r.Description,
		Model:        r.Model,
		ExpireTime:   r.ExpireTime,
	}
	if r.Prompted != nil {
		v.Prompt = r.Prompted.Input
		v.BaseVoice = r.Prompted.BaseVoice
	}
	return v
}

// DesignVoiceRequest is the input to Service.DesignGeminiVoice.
type DesignVoiceRequest struct {
	DisplayName  string
	Gender       string // "" | "female" | "male" | "neutral"
	LanguageCode string // "" defaults to "ja-JP"
	Prompt       string
	BaseVoice    string // optional: remix an existing voice id
	Model        string // "" defaults to "gemini-3.8-flash-tts"
}

// DesignGeminiVoice calls POST /v1beta/voices with store=true and
// type="prompted", returning the created voice metadata (without
// Gemini's English sample_audio).
func (s *Service) DesignGeminiVoice(ctx context.Context, req DesignVoiceRequest) (*GeminiVoice, error) {
	if s == nil {
		return nil, errors.New("tts service not initialized")
	}
	displayName := strings.TrimSpace(req.DisplayName)
	if displayName == "" {
		return nil, errors.New("displayName is required")
	}
	if len([]rune(displayName)) > MaxVoiceDisplayNameLen {
		return nil, fmt.Errorf("displayName too long (max %d runes)", MaxVoiceDisplayNameLen)
	}
	prompt := strings.TrimSpace(req.Prompt)
	if prompt == "" {
		return nil, errors.New("prompt is required")
	}
	if len([]rune(prompt)) > MaxVoiceDesignPromptLen {
		return nil, fmt.Errorf("prompt too long (max %d runes)", MaxVoiceDesignPromptLen)
	}
	gender := strings.TrimSpace(req.Gender)
	if gender != "" && !IsValidVoiceGender(gender) {
		return nil, fmt.Errorf("invalid gender: %q", gender)
	}
	lang := strings.TrimSpace(req.LanguageCode)
	if lang == "" {
		lang = DefaultVoiceLanguageCode
	}
	if !IsValidLanguageCode(lang) {
		return nil, fmt.Errorf("invalid languageCode: %q", lang)
	}
	baseVoice := strings.TrimSpace(req.BaseVoice)
	if baseVoice != "" && !IsValidVoice(baseVoice) {
		return nil, fmt.Errorf("invalid baseVoice: %q", baseVoice)
	}
	model := MigrateModel(strings.TrimSpace(req.Model))
	if model == "" {
		model = DefaultVoiceDesignModel
	}
	if !IsValidModel(model) {
		return nil, fmt.Errorf("invalid model: %q", model)
	}

	apiKey, err := s.geminiAPIKey()
	if err != nil {
		return nil, err
	}

	type promptedBody struct {
		Input     string `json:"input"`
		BaseVoice string `json:"base_voice,omitempty"`
	}
	type voiceBody struct {
		Model        string       `json:"model"`
		Type         string       `json:"type"`
		DisplayName  string       `json:"display_name"`
		Gender       string       `json:"gender,omitempty"`
		LanguageCode string       `json:"language_code"`
		Prompted     promptedBody `json:"prompted"`
	}
	payload := struct {
		Store bool      `json:"store"`
		Voice voiceBody `json:"voice"`
	}{
		Store: true,
		Voice: voiceBody{
			Model:        model,
			Type:         "prompted",
			DisplayName:  displayName,
			Gender:       gender,
			LanguageCode: lang,
			Prompted: promptedBody{
				Input:     prompt,
				BaseVoice: baseVoice,
			},
		},
	}

	buf, err := json.Marshal(payload)
	if err != nil {
		return nil, err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, geminiAPIBase+"/v1beta/voices", bytes.NewReader(buf))
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	httpReq.Header.Set("x-goog-api-key", apiKey)

	resp, err := s.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gemini voices create failed: %w", err)
	}
	defer resp.Body.Close()
	// Responses can carry a base64 sample_audio WAV; cap generously and discard it during decode.
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 32<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseAPIError(resp.StatusCode, respBody)
	}

	var parsed struct {
		rawGeminiVoice
		Voice *rawGeminiVoice `json:"voice"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("gemini voices create decode: %w (body=%s)", err, truncate(string(respBody), 200))
	}
	v := parsed.rawGeminiVoice.toPublic()
	if v.ID == "" && parsed.Voice != nil {
		v = parsed.Voice.toPublic()
	}
	if v.ID == "" {
		return nil, errors.New("gemini voices create returned no voice id")
	}
	// Preserve caller-supplied metadata when Gemini omits it from the create response.
	if v.DisplayName == "" {
		v.DisplayName = displayName
	}
	if v.LanguageCode == "" {
		v.LanguageCode = lang
	}
	if v.Gender == "" {
		v.Gender = gender
	}
	if v.Prompt == "" {
		v.Prompt = prompt
	}
	if v.BaseVoice == "" {
		v.BaseVoice = baseVoice
	}
	return &v, nil
}

// ListVoicesRequest filters GET /v1beta/voices.
type ListVoicesRequest struct {
	Type         string // "" | "prompted" | "prebuilt" | "replicated"
	LanguageCode string
	Gender       string // "" | "female" | "male" | "neutral"
	Pitch        string // "" | "high" | "medium" | "low"
	Search       string
	PageSize     int // 0 = upstream default; capped at 200
	PageToken    string
}

// ListVoicesResult is the normalized list response.
type ListVoicesResult struct {
	Voices        []GeminiVoice `json:"voices"`
	NextPageToken string        `json:"next_page_token,omitempty"`
}

// ListGeminiVoices proxies GET /v1beta/voices with validated filter params.
func (s *Service) ListGeminiVoices(ctx context.Context, req ListVoicesRequest) (*ListVoicesResult, error) {
	if s == nil {
		return nil, errors.New("tts service not initialized")
	}
	q := url.Values{}
	if t := strings.TrimSpace(req.Type); t != "" {
		if !IsValidVoiceType(t) {
			return nil, fmt.Errorf("invalid type: %q", t)
		}
		q.Set("type", t)
	}
	if lang := strings.TrimSpace(req.LanguageCode); lang != "" {
		if !IsValidLanguageCode(lang) {
			return nil, fmt.Errorf("invalid language_code: %q", lang)
		}
		q.Set("language_code", lang)
	}
	if g := strings.TrimSpace(req.Gender); g != "" {
		if !IsValidVoiceGender(g) {
			return nil, fmt.Errorf("invalid gender: %q", g)
		}
		q.Set("gender", g)
	}
	if p := strings.TrimSpace(req.Pitch); p != "" {
		if !IsValidVoicePitch(p) {
			return nil, fmt.Errorf("invalid pitch: %q", p)
		}
		q.Set("pitch", p)
	}
	if search := strings.TrimSpace(req.Search); search != "" {
		if len([]rune(search)) > MaxVoiceSearchLen {
			return nil, fmt.Errorf("search too long (max %d runes)", MaxVoiceSearchLen)
		}
		q.Set("search", search)
	}
	if req.PageSize < 0 || req.PageSize > 200 {
		return nil, fmt.Errorf("invalid page_size: %d (must be 1..200)", req.PageSize)
	}
	if req.PageSize > 0 {
		q.Set("page_size", strconv.Itoa(req.PageSize))
	}
	if tok := strings.TrimSpace(req.PageToken); tok != "" {
		if len(tok) > 512 {
			return nil, errors.New("page_token too long")
		}
		q.Set("page_token", tok)
	}

	apiKey, err := s.geminiAPIKey()
	if err != nil {
		return nil, err
	}

	endpoint := geminiAPIBase + "/v1beta/voices"
	if encoded := q.Encode(); encoded != "" {
		endpoint += "?" + encoded
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return nil, err
	}
	httpReq.Header.Set("x-goog-api-key", apiKey)

	resp, err := s.http.Do(httpReq)
	if err != nil {
		return nil, fmt.Errorf("gemini voices list failed: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, parseAPIError(resp.StatusCode, respBody)
	}

	var parsed struct {
		Voices        []rawGeminiVoice `json:"voices"`
		NextPageToken string           `json:"next_page_token"`
	}
	if err := json.Unmarshal(respBody, &parsed); err != nil {
		return nil, fmt.Errorf("gemini voices list decode: %w (body=%s)", err, truncate(string(respBody), 200))
	}
	out := make([]GeminiVoice, 0, len(parsed.Voices))
	for _, rv := range parsed.Voices {
		out = append(out, rv.toPublic())
	}
	return &ListVoicesResult{
		Voices:        out,
		NextPageToken: parsed.NextPageToken,
	}, nil
}

// DeleteGeminiVoice calls DELETE /v1beta/voices/{voiceId} to remove a
// stored custom voice from the Gemini API project.
func (s *Service) DeleteGeminiVoice(ctx context.Context, voiceID string) error {
	if s == nil {
		return errors.New("tts service not initialized")
	}
	voiceID = strings.TrimSpace(voiceID)
	if !IsDeletableVoiceID(voiceID) {
		return fmt.Errorf("invalid voiceId: %q", voiceID)
	}
	apiKey, err := s.geminiAPIKey()
	if err != nil {
		return err
	}

	endpoint := geminiAPIBase + "/v1beta/voices/" + url.PathEscape(voiceID)
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	httpReq.Header.Set("x-goog-api-key", apiKey)

	resp, err := s.http.Do(httpReq)
	if err != nil {
		return fmt.Errorf("gemini voices delete failed: %w", err)
	}
	defer resp.Body.Close()
	respBody, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return parseAPIError(resp.StatusCode, respBody)
	}
	return nil
}
