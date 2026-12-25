package server

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/loppo-llc/kojo/internal/agent"
	"github.com/loppo-llc/kojo/internal/auth"
)

// --- Hatch Handlers ---
//
// "Hatch" creates a monster-style agent from a role: the server derives a
// creature/object motif, a "〇〇モン" name (unless one is given), a persona
// in the long-lived agents' section layout, and a coarse pixel-art sprite.
// The new agent is told how it was born via a seeded MEMORY.md section.
//
// All three endpoints share handleCreateAgent's gate (Owner or an
// owner-deputy): they either create an agent or spend LLM / image
// provider quota on behalf of one being created.

// Indirections keep the handlers testable without an LLM / image provider.
var (
	generateHatchIdentity = agent.GenerateHatch
	generateHatchSprite   = agent.GenerateHatchSprite
	deriveSpriteMotif     = agent.DeriveSpriteMotif
)

const hatchRequestCap = 256 << 10

type hatchSpriteResult struct {
	AvatarPath string `json:"avatarPath,omitempty"`
	Provider   string `json:"provider,omitempty"`
	Fallback   bool   `json:"fallback"`
	Warning    string `json:"warning,omitempty"`
}

func requireCanCreateAgent(w http.ResponseWriter, r *http.Request) bool {
	if p := auth.FromContext(r.Context()); !p.CanCreateAgent() {
		writeError(w, http.StatusForbidden, "forbidden",
			"agent creation requires the Owner or an owner-deputy")
		return false
	}
	return true
}

func validHatchProvider(p string) bool {
	return p == "" || p == string(agent.AvatarProviderGemini) || p == string(agent.AvatarProviderOpenAI)
}

// hatchSprite generates the sprite, falling back to the initials SVG when
// the image provider is unavailable so hatching is never blocked on it.
func (s *Server) hatchSprite(ctx context.Context, provider, name, motif, detail string, allowFallback bool) (hatchSpriteResult, error) {
	var res hatchSpriteResult
	var genErr error
	if strings.TrimSpace(motif) == "" {
		genErr = errors.New("no motif to draw")
	} else {
		path, prov, err := generateHatchSprite(ctx, s.agents.Credentials(), provider, motif, detail, s.logger)
		res.Provider = string(prov)
		if err == nil {
			res.AvatarPath = path
			return res, nil
		}
		genErr = err
	}
	s.logger.Warn("hatch sprite generation failed", "provider", res.Provider, "err", genErr)
	if !allowFallback {
		return res, genErr
	}
	if ctx.Err() != nil {
		return res, ctx.Err()
	}
	svgPath, err := agent.GenerateSVGAvatarFile(name)
	if err != nil {
		return res, err
	}
	res.AvatarPath = svgPath
	res.Fallback = true
	res.Warning = genErr.Error()
	return res, nil
}

func writeAvatarGenerationError(w http.ResponseWriter, err error) {
	status := http.StatusBadGateway
	code := "avatar_generation_failed"
	var generationErr *agent.AvatarGenerationError
	if errors.As(err, &generationErr) {
		status = generationErr.HTTPStatus
		code = generationErr.Code
	}
	writeError(w, status, code, err.Error())
}

// handleHatchPreview generates an identity draft (and, unless skipped, a
// sprite) without creating anything. The Web UI shows it for review and
// then posts it back to /hatch.
func (s *Server) handleHatchPreview(w http.ResponseWriter, r *http.Request) {
	if !requireCanCreateAgent(w, r) {
		return
	}
	var req struct {
		agent.HatchRequest
		Provider   string `json:"provider"`
		SkipAvatar bool   `json:"skipAvatar"`
	}
	if !readCappedJSON(w, r, 64<<10, "request body too large", "invalid request body", &req) {
		return
	}
	if err := req.HatchRequest.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if !validHatchProvider(req.Provider) {
		writeError(w, http.StatusBadRequest, "bad_request", "provider must be gemini or openai")
		return
	}
	id, err := generateHatchIdentity(req.HatchRequest)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
		return
	}
	resp := map[string]any{
		"identity": id,
		"name":     id.Name,
		"persona":  id.RenderPersona(),
	}
	var spritePath string
	if !req.SkipAvatar {
		sprite, err := s.hatchSprite(r.Context(), req.Provider, id.Name, id.SpriteMotifOrMotif(), id.SpriteDetail, true)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		spritePath = sprite.AvatarPath
		resp["avatar"] = sprite
	}
	if r.Context().Err() != nil {
		cleanupTempAvatar(spritePath)
		return
	}
	if !writeAvatarJSONResponse(w, http.StatusOK, resp) && spritePath != "" {
		cleanupTempAvatar(spritePath)
	}
}

// handleHatchSprite (re)generates only the sprite for a draft. A failed
// regeneration keeps the caller's previous preview (no SVG fallback when
// previousPath is set), mirroring handleGenerateAvatar.
func (s *Server) handleHatchSprite(w http.ResponseWriter, r *http.Request) {
	if !requireCanCreateAgent(w, r) {
		return
	}
	var req struct {
		Name         string `json:"name"`
		Motif        string `json:"motif"`
		SpriteDetail string `json:"spriteDetail"`
		Provider     string `json:"provider"`
		PreviousPath string `json:"previousPath"`
	}
	if !readCappedJSON(w, r, 16<<10, "request body too large", "invalid request body", &req) {
		return
	}
	req.Name = strings.TrimSpace(req.Name)
	req.Motif = strings.TrimSpace(req.Motif)
	if req.Name == "" || req.Motif == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "name and motif are required")
		return
	}
	if !validHatchProvider(req.Provider) {
		writeError(w, http.StatusBadRequest, "bad_request", "provider must be gemini or openai")
		return
	}
	sprite, err := s.hatchSprite(r.Context(), req.Provider, req.Name, req.Motif, req.SpriteDetail, req.PreviousPath == "")
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		writeAvatarGenerationError(w, err)
		return
	}
	if r.Context().Err() != nil {
		cleanupTempAvatar(sprite.AvatarPath)
		return
	}
	if !writeAvatarJSONResponse(w, http.StatusOK, sprite) {
		cleanupTempAvatar(sprite.AvatarPath)
		return
	}
	if req.PreviousPath != "" {
		cleanupTempAvatar(req.PreviousPath)
	}
}

// handleAgentHatchSprite draws a hatch-style pixel-art sprite for an
// existing agent. Agents that were not hatched have no recorded motif, so
// an empty motif is derived from the agent's persona by one LLM call. The
// result is a temp preview (adopt it with POST /avatar/generated, drop it
// with DELETE /preview-avatar) unless apply is set, which saves it as the
// agent's avatar in the same call — the path API callers (owner-deputies)
// use. There is no initials fallback: a failure keeps the current avatar
// and the caller's previous preview.
//
// Gate: the Owner or an owner-deputy, like the other hatch endpoints — the
// agent itself (and a plain privileged agent) may still upload an avatar
// but may not spend LLM / image-provider quota on one.
func (s *Server) handleAgentHatchSprite(w http.ResponseWriter, r *http.Request) {
	p := auth.FromContext(r.Context())
	if p.IsPeer() {
		// The Hub proxies requests for agents held elsewhere; the holder
		// would see a peer principal and spend its own provider quota.
		writeError(w, http.StatusForbidden, "forbidden",
			"sprite generation is not available for an agent held on another peer")
		return
	}
	if !p.CanCreateAgent() {
		writeError(w, http.StatusForbidden, "forbidden",
			"sprite generation requires the Owner or an owner-deputy")
		return
	}
	id := r.PathValue("id")
	a, ok := s.agents.Get(id)
	if !ok {
		writeError(w, http.StatusNotFound, "not_found", "agent not found: "+id)
		return
	}
	var req struct {
		Motif        string `json:"motif"`
		SpriteDetail string `json:"spriteDetail"`
		Hint         string `json:"hint"`
		Provider     string `json:"provider"`
		PreviousPath string `json:"previousPath"`
		Apply        bool   `json:"apply"`
	}
	if !readCappedJSON(w, r, 16<<10, "request body too large", "invalid request body", &req) {
		return
	}
	if !validHatchProvider(req.Provider) {
		writeError(w, http.StatusBadRequest, "bad_request", "provider must be gemini or openai")
		return
	}
	if req.PreviousPath != "" {
		if _, err := agent.ValidateTempAvatarPath(req.PreviousPath); err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
	}
	motif := strings.TrimSpace(req.Motif)
	spriteMotif := motif
	spriteDetail := strings.TrimSpace(req.SpriteDetail)
	if spriteMotif == "" {
		m, err := deriveSpriteMotif(a.Name, a.Persona, req.Hint)
		if errors.Is(err, agent.ErrSpriteMotifInput) {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		motif = m.Motif
		spriteMotif = m.SpriteMotif
		if spriteDetail == "" {
			spriteDetail = m.SpriteDetail
		}
	}
	if r.Context().Err() != nil {
		return
	}
	sprite, err := s.hatchSprite(r.Context(), req.Provider, a.Name, spriteMotif, spriteDetail, false)
	if err != nil {
		if r.Context().Err() != nil {
			return
		}
		writeAvatarGenerationError(w, err)
		return
	}
	if r.Context().Err() != nil {
		cleanupTempAvatar(sprite.AvatarPath)
		return
	}
	resp := map[string]any{
		"provider":     sprite.Provider,
		"motif":        motif,
		"spriteMotif":  spriteMotif,
		"spriteDetail": spriteDetail,
	}
	if req.Apply {
		err := s.saveHatchAvatar(id, sprite.AvatarPath)
		cleanupTempAvatar(sprite.AvatarPath)
		if err != nil {
			if errors.Is(err, agent.ErrAgentBusy) {
				writeError(w, http.StatusConflict, "agent_busy", err.Error())
				return
			}
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		resp["applied"] = true
		writeJSONResponse(w, http.StatusOK, resp)
		if req.PreviousPath != "" {
			cleanupTempAvatar(req.PreviousPath)
		}
		return
	}
	resp["avatarPath"] = sprite.AvatarPath
	resp["applied"] = false
	if !writeAvatarJSONResponse(w, http.StatusOK, resp) {
		cleanupTempAvatar(sprite.AvatarPath)
		return
	}
	if req.PreviousPath != "" {
		cleanupTempAvatar(req.PreviousPath)
	}
}

// handleHatch creates the agent. With a reviewed draft (persona + name)
// it skips identity generation; the sprite is still generated unless
// avatarPath or skipAvatar is given. With only a role it runs the whole
// pipeline in one call, which is the path agents (owner-deputies) use
// over the API.
func (s *Server) handleHatch(w http.ResponseWriter, r *http.Request) {
	if !requireCanCreateAgent(w, r) {
		return
	}
	var req struct {
		agent.AgentConfig
		Role         string `json:"role"`
		Hint         string `json:"hint"`
		Provider     string `json:"provider"`
		Motif        string `json:"motif"`
		SpriteMotif  string `json:"spriteMotif"`
		SpriteDetail string `json:"spriteDetail"`
		AvatarPath   string `json:"avatarPath"`
		SkipAvatar   bool   `json:"skipAvatar"`
	}
	if !readCappedJSON(w, r, hatchRequestCap, "request body too large", "invalid request body", &req) {
		return
	}
	// A supplied preview stays the caller's until the agent exists: a
	// failure before Create leaves it in place so the UI can retry with
	// the same path (it discards previews itself on unmount/regenerate).
	var avatarAbs string
	if req.AvatarPath != "" {
		abs, err := agent.ValidateTempAvatarPath(req.AvatarPath)
		if err != nil {
			writeError(w, http.StatusBadRequest, "bad_request", err.Error())
			return
		}
		avatarAbs = abs
	}
	submittedAvatar := avatarAbs
	hreq := agent.HatchRequest{Role: req.Role, Name: req.Name, Hint: req.Hint}
	if err := hreq.Validate(); err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if !validHatchProvider(req.Provider) {
		writeError(w, http.StatusBadRequest, "bad_request", "provider must be gemini or openai")
		return
	}

	cfg := req.AgentConfig
	cfg.Name = strings.TrimSpace(cfg.Name)
	motif := strings.TrimSpace(req.Motif)
	spriteMotif := strings.TrimSpace(req.SpriteMotif)
	spriteDetail := strings.TrimSpace(req.SpriteDetail)
	if strings.TrimSpace(cfg.Persona) == "" {
		id, err := generateHatchIdentity(hreq)
		if err != nil {
			writeError(w, http.StatusInternalServerError, "internal_error", err.Error())
			return
		}
		cfg.Name = id.Name
		cfg.Persona = id.RenderPersona()
		motif = id.Motif
		spriteMotif = id.SpriteMotifOrMotif()
		spriteDetail = id.SpriteDetail
	} else if cfg.Name == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "name is required when persona is supplied")
		return
	}
	if spriteMotif == "" {
		spriteMotif = motif
	}

	var warnings []string
	if avatarAbs == "" && !req.SkipAvatar {
		sprite, err := s.hatchSprite(r.Context(), req.Provider, cfg.Name, spriteMotif, spriteDetail, true)
		if err != nil {
			if r.Context().Err() != nil {
				return
			}
			warnings = append(warnings, "avatar: "+err.Error())
		} else {
			avatarAbs = sprite.AvatarPath
			defer cleanupTempAvatar(avatarAbs)
			if sprite.Warning != "" {
				warnings = append(warnings, "avatar fallback: "+sprite.Warning)
			}
		}
	}
	if r.Context().Err() != nil {
		return
	}

	birthMotif := motif
	if birthMotif == "" {
		birthMotif = spriteMotif
	}
	cfg.Mission = agent.HatchBirthRecord(hreq.Role, birthMotif, s.hatcherLabel(r.Context()), time.Now().Format("2006-01-02"))

	a, err := s.agents.Create(cfg)
	if err != nil {
		if errors.Is(err, agent.ErrAgentBusy) {
			writeError(w, http.StatusConflict, "agent_busy", err.Error())
			return
		}
		writeError(w, http.StatusBadRequest, "bad_request", err.Error())
		return
	}
	if submittedAvatar != "" {
		defer cleanupTempAvatar(submittedAvatar)
	}
	s.reconcileLocalAgentLifecycle(r.Context(), a.ID)

	if avatarAbs != "" {
		if err := s.saveHatchAvatar(a.ID, avatarAbs); err != nil {
			s.logger.Warn("hatch: save avatar failed", "agent", a.ID, "err", err)
			warnings = append(warnings, "avatar: "+err.Error())
		} else if fresh, ok := s.agents.Get(a.ID); ok {
			a = fresh
		}
	}
	writeJSONResponse(w, http.StatusOK, map[string]any{
		"agent":    a,
		"warnings": warnings,
	})
}

func (s *Server) saveHatchAvatar(id, absPath string) error {
	releaseMut, err := s.agents.AcquireMutation(id)
	if err != nil {
		return err
	}
	defer releaseMut()
	src, err := os.Open(absPath)
	if err != nil {
		return fmt.Errorf("open avatar: %w", err)
	}
	defer src.Close()
	// Same lock-and-recheck contract as handleUploadGeneratedAvatar.
	release := s.agents.LockPatch(id)
	defer release()
	if _, ok := s.agents.Get(id); !ok {
		return fmt.Errorf("agent not found: %s", id)
	}
	return agent.SaveAvatar(s.blob, id, src, strings.ToLower(filepath.Ext(absPath)))
}

// hatcherLabel names who hatched the agent for its birth record.
func (s *Server) hatcherLabel(ctx context.Context) string {
	p := auth.FromContext(ctx)
	if p.IsOwner() {
		return "オーナー"
	}
	if p.AgentID != "" {
		if a, ok := s.agents.Get(p.AgentID); ok && strings.TrimSpace(a.Name) != "" {
			return fmt.Sprintf("%s (%s)", a.Name, p.AgentID)
		}
		return p.AgentID
	}
	return "不明"
}
