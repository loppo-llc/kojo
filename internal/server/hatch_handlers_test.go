package server

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loppo-llc/kojo/internal/agent"
	"github.com/loppo-llc/kojo/internal/auth"
	"github.com/loppo-llc/kojo/internal/blob"
)

func newHatchTestServer(t *testing.T) *Server {
	t.Helper()
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	// Manager.Create kicks a background public-profile regen through the
	// claude / codex CLIs; an empty PATH makes it fail fast instead of
	// spending a real LLM call from the test.
	t.Setenv("PATH", t.TempDir())
	clearServerAvatarKeyFallbacks(t)
	mgr, err := agent.NewManager(slog.Default())
	if err != nil {
		t.Fatalf("agent.NewManager: %v", err)
	}
	t.Cleanup(func() { _ = mgr.Close() })
	bs := blob.New(t.TempDir(), blob.WithRefs(blob.NewStoreRefs(mgr.Store(), "dev_test")))
	mgr.SetBlobStore(bs)
	return &Server{agents: mgr, logger: slog.Default(), blob: bs}
}

func stubHatchIdentity(t *testing.T) {
	t.Helper()
	prev := generateHatchIdentity
	generateHatchIdentity = func(req agent.HatchRequest) (*agent.HatchIdentity, error) {
		if err := req.Validate(); err != nil {
			return nil, err
		}
		name := req.Name
		if name == "" {
			name = "カギモン"
		}
		return &agent.HatchIdentity{
			Name:         name,
			NameOrigin:   "鍵の「カギ」。閉じた扉を開く者。",
			Motif:        "鍵",
			Essence:      "閉じたものを開く。",
			Stance:       []string{"開ける前に確かめる"},
			Temperament:  []string{"慎重"},
			Tone:         "落ち着いた話し方。",
			Role:         req.Role,
			SpriteMotif:  "an old brass key",
			SpriteDetail: "Its head is a key bow.",
		}, nil
	}
	t.Cleanup(func() { generateHatchIdentity = prev })
}

func writeTestPNG(t *testing.T) string {
	t.Helper()
	dir, err := os.MkdirTemp("", "kojo-avatar-*")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	img := image.NewRGBA(image.Rect(0, 0, 8, 8))
	for i := range img.Pix {
		img.Pix[i] = 255
	}
	img.Set(3, 3, color.RGBA{200, 0, 0, 255})
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatal(err)
	}
	p := filepath.Join(dir, "avatar.png")
	if err := os.WriteFile(p, buf.Bytes(), 0o644); err != nil {
		t.Fatal(err)
	}
	return p
}

func stubHatchSprite(t *testing.T, fail bool) *[]string {
	t.Helper()
	var produced []string
	prev := generateHatchSprite
	generateHatchSprite = func(ctx context.Context, creds *agent.CredentialStore, provider, motif, detail string, logger *slog.Logger) (string, agent.AvatarProvider, error) {
		if fail {
			return "", agent.AvatarProviderGemini, errors.New("provider down")
		}
		p := writeTestPNG(t)
		produced = append(produced, p)
		return p, agent.AvatarProviderGemini, nil
	}
	t.Cleanup(func() { generateHatchSprite = prev })
	return &produced
}

func hatchPost(srv *Server, h func(http.ResponseWriter, *http.Request), path, body string, p auth.Principal) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r = authedRequest(r, p)
	w := httptest.NewRecorder()
	h(w, r)
	return w
}

func TestHatch_RequiresCreateAuthority(t *testing.T) {
	srv := newHatchTestServer(t)
	stubHatchIdentity(t)
	stubHatchSprite(t, false)
	denied := []auth.Principal{
		{Role: auth.RoleAgent, AgentID: "ag_a"},
		{Role: auth.RolePrivAgent, AgentID: "ag_p"},
		{Role: auth.RoleGuest},
	}
	handlers := map[string]func(http.ResponseWriter, *http.Request){
		"/api/v1/agents/hatch":         srv.handleHatch,
		"/api/v1/agents/hatch-preview": srv.handleHatchPreview,
		"/api/v1/agents/hatch-sprite":  srv.handleHatchSprite,
	}
	for path, h := range handlers {
		for _, p := range denied {
			w := hatchPost(srv, h, path, `{"role":"監視","name":"X","motif":"key"}`, p)
			if w.Code != http.StatusForbidden {
				t.Fatalf("%s as %+v: status = %d, want 403 (%s)", path, p, w.Code, w.Body.String())
			}
		}
	}
	if n := len(srv.agents.List()); n != 0 {
		t.Fatalf("denied hatch created %d agents", n)
	}
}

func TestHatch_OwnerDeputyOneShot(t *testing.T) {
	srv := newHatchTestServer(t)
	stubHatchIdentity(t)
	produced := stubHatchSprite(t, false)

	deputy := auth.Principal{Role: auth.RoleAgent, AgentID: "ag_deputy", OwnerDeputy: true}
	w := hatchPost(srv, srv.handleHatch, "/api/v1/agents/hatch", `{"role":"リポジトリのPRを見張る"}`, deputy)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
	var resp struct {
		Agent    agent.Agent `json:"agent"`
		Warnings []string    `json:"warnings"`
	}
	readJSONResponse(t, w, &resp)
	if resp.Agent.Name != "カギモン" {
		t.Fatalf("name = %q", resp.Agent.Name)
	}
	if resp.Agent.OwnerDeputy || resp.Agent.Privileged {
		t.Fatalf("hatch minted a grant: %+v", resp.Agent)
	}
	if !strings.Contains(resp.Agent.Persona, "## 名前の由来") || !strings.Contains(resp.Agent.Persona, "## 役割") {
		t.Fatalf("persona missing sections:\n%s", resp.Agent.Persona)
	}
	if !resp.Agent.HasAvatar {
		t.Fatalf("avatar not saved (warnings %v)", resp.Warnings)
	}
	mem, err := os.ReadFile(filepath.Join(agent.AgentDir(resp.Agent.ID), "MEMORY.md"))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"## Mission", "リポジトリのPRを見張る", "### 誕生", "ag_deputy", "モチーフ: 鍵"} {
		if !strings.Contains(string(mem), want) {
			t.Fatalf("MEMORY.md missing %q:\n%s", want, mem)
		}
	}
	for _, p := range *produced {
		if _, err := os.Stat(filepath.Dir(p)); !os.IsNotExist(err) {
			t.Fatalf("temp sprite dir %s not cleaned up", p)
		}
	}
}

func TestHatch_ReviewedDraftSkipsGeneration(t *testing.T) {
	srv := newHatchTestServer(t)
	prev := generateHatchIdentity
	generateHatchIdentity = func(agent.HatchRequest) (*agent.HatchIdentity, error) {
		t.Fatal("identity generation must not run for a reviewed draft")
		return nil, nil
	}
	t.Cleanup(func() { generateHatchIdentity = prev })
	stubHatchSprite(t, true) // must not be called either: avatarPath given

	avatar := writeTestPNG(t)
	body := `{"role":"見張り","name":"ミハリモン","persona":"# ミハリモン\n\n## 本質\n\n見張る。\n","motif":"灯台","avatarPath":"` + avatar + `"}`
	w := hatchPost(srv, srv.handleHatch, "/api/v1/agents/hatch", body, auth.Principal{Role: auth.RoleOwner})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
	var resp struct {
		Agent    agent.Agent `json:"agent"`
		Warnings []string    `json:"warnings"`
	}
	readJSONResponse(t, w, &resp)
	if resp.Agent.Name != "ミハリモン" || !strings.Contains(resp.Agent.Persona, "見張る。") {
		t.Fatalf("draft not used: %+v", resp.Agent)
	}
	if !resp.Agent.HasAvatar || len(resp.Warnings) != 0 {
		t.Fatalf("avatar = %v warnings = %v", resp.Agent.HasAvatar, resp.Warnings)
	}
	if _, err := os.Stat(filepath.Dir(avatar)); !os.IsNotExist(err) {
		t.Fatal("preview temp dir not consumed")
	}
	mem, _ := os.ReadFile(filepath.Join(agent.AgentDir(resp.Agent.ID), "MEMORY.md"))
	if !strings.Contains(string(mem), "オーナー") || !strings.Contains(string(mem), "モチーフ: 灯台") {
		t.Fatalf("birth record:\n%s", mem)
	}
}

func TestHatch_PersonaWithoutNameRejected(t *testing.T) {
	srv := newHatchTestServer(t)
	w := hatchPost(srv, srv.handleHatch, "/api/v1/agents/hatch", `{"role":"x","persona":"# p"}`, auth.Principal{Role: auth.RoleOwner})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}

func TestHatchPreview_SpriteFailureFallsBackToSVG(t *testing.T) {
	srv := newHatchTestServer(t)
	stubHatchIdentity(t)
	stubHatchSprite(t, true)
	w := hatchPost(srv, srv.handleHatchPreview, "/api/v1/agents/hatch-preview", `{"role":"見張り"}`, auth.Principal{Role: auth.RoleOwner})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
	var resp struct {
		Name    string `json:"name"`
		Persona string `json:"persona"`
		Avatar  struct {
			AvatarPath string `json:"avatarPath"`
			Fallback   bool   `json:"fallback"`
			Warning    string `json:"warning"`
		} `json:"avatar"`
		Identity agent.HatchIdentity `json:"identity"`
	}
	readJSONResponse(t, w, &resp)
	t.Cleanup(func() { cleanupTempAvatar(resp.Avatar.AvatarPath) })
	if resp.Name != "カギモン" || resp.Identity.SpriteMotif == "" {
		t.Fatalf("preview = %+v", resp)
	}
	if !resp.Avatar.Fallback || !strings.HasSuffix(resp.Avatar.AvatarPath, ".svg") || !strings.Contains(resp.Avatar.Warning, "provider down") {
		t.Fatalf("avatar = %+v", resp.Avatar)
	}
}

func TestHatchSprite_RegenerationFailureKeepsPrevious(t *testing.T) {
	srv := newHatchTestServer(t)
	stubHatchSprite(t, true)
	prevPath := writeTestPNG(t)
	body := `{"name":"カギモン","motif":"key","previousPath":"` + prevPath + `"}`
	w := hatchPost(srv, srv.handleHatchSprite, "/api/v1/agents/hatch-sprite", body, auth.Principal{Role: auth.RoleOwner})
	if w.Code == http.StatusOK {
		t.Fatalf("regeneration failure returned 200: %s", w.Body.String())
	}
	if _, err := os.Stat(prevPath); err != nil {
		t.Fatalf("previous preview removed: %v", err)
	}
}

func TestHatch_FailureBeforeCreateKeepsPreview(t *testing.T) {
	srv := newHatchTestServer(t)
	prev := generateHatchIdentity
	generateHatchIdentity = func(agent.HatchRequest) (*agent.HatchIdentity, error) {
		return nil, errors.New("llm down")
	}
	t.Cleanup(func() { generateHatchIdentity = prev })
	avatar := writeTestPNG(t)
	body := `{"role":"見張り","avatarPath":"` + avatar + `"}`
	w := hatchPost(srv, srv.handleHatch, "/api/v1/agents/hatch", body, auth.Principal{Role: auth.RoleOwner})
	if w.Code == http.StatusOK {
		t.Fatalf("identity failure returned 200: %s", w.Body.String())
	}
	if _, err := os.Stat(avatar); err != nil {
		t.Fatalf("preview removed on pre-create failure: %v", err)
	}
}

func newSpriteTarget(t *testing.T, srv *Server) *agent.Agent {
	t.Helper()
	a, err := srv.agents.Create(agent.AgentConfig{Name: "トウモン", Persona: "# トウモン\n\n## 本質\n\n共振する者。"})
	if err != nil {
		t.Fatal(err)
	}
	return a
}

func agentSpritePost(srv *Server, id, body string, p auth.Principal) *httptest.ResponseRecorder {
	r := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+id+"/hatch-sprite", strings.NewReader(body))
	r.Header.Set("Content-Type", "application/json")
	r.SetPathValue("id", id)
	r = authedRequest(r, p)
	w := httptest.NewRecorder()
	srv.handleAgentHatchSprite(w, r)
	return w
}

func stubSpriteMotif(t *testing.T, calls *int) {
	t.Helper()
	prev := deriveSpriteMotif
	deriveSpriteMotif = func(name, persona, hint string) (*agent.SpriteMotif, error) {
		*calls++
		if !strings.Contains(persona, "共振する者") {
			t.Errorf("persona not passed to motif derivation: %q", persona)
		}
		return &agent.SpriteMotif{Motif: "フォノン", SpriteMotif: "a phonon", SpriteDetail: "A glowing lattice distortion."}, nil
	}
	t.Cleanup(func() { deriveSpriteMotif = prev })
}

func TestAgentHatchSprite_RequiresOwnerOrDeputy(t *testing.T) {
	srv := newHatchTestServer(t)
	a := newSpriteTarget(t, srv)
	calls := 0
	stubSpriteMotif(t, &calls)
	produced := stubHatchSprite(t, false)
	denied := []auth.Principal{
		{Role: auth.RoleAgent, AgentID: a.ID}, // the agent itself
		{Role: auth.RolePrivAgent, AgentID: "ag_p"},
		{Role: auth.RoleGuest},
		{Role: auth.RolePeer},
	}
	for _, p := range denied {
		w := agentSpritePost(srv, a.ID, `{"apply":true}`, p)
		if w.Code != http.StatusForbidden {
			t.Fatalf("%+v: status = %d, want 403 (%s)", p, w.Code, w.Body.String())
		}
	}
	if calls != 0 || len(*produced) != 0 {
		t.Fatalf("denied caller spent quota: motif calls %d, sprites %d", calls, len(*produced))
	}
	if got, _ := srv.agents.Get(a.ID); got.HasAvatar {
		t.Fatal("denied caller changed the avatar")
	}
}

func TestAgentHatchSprite_PreviewDerivesMotifFromPersona(t *testing.T) {
	srv := newHatchTestServer(t)
	a := newSpriteTarget(t, srv)
	calls := 0
	stubSpriteMotif(t, &calls)
	stubHatchSprite(t, false)
	w := agentSpritePost(srv, a.ID, `{}`, auth.Principal{Role: auth.RoleOwner})
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
	var resp struct {
		AvatarPath   string `json:"avatarPath"`
		Motif        string `json:"motif"`
		SpriteMotif  string `json:"spriteMotif"`
		SpriteDetail string `json:"spriteDetail"`
		Applied      bool   `json:"applied"`
	}
	readJSONResponse(t, w, &resp)
	t.Cleanup(func() { cleanupTempAvatar(resp.AvatarPath) })
	if calls != 1 || resp.Motif != "フォノン" || resp.SpriteMotif != "a phonon" || resp.SpriteDetail == "" {
		t.Fatalf("calls = %d resp = %+v", calls, resp)
	}
	if resp.Applied || resp.AvatarPath == "" {
		t.Fatalf("preview applied or missing path: %+v", resp)
	}
	if _, err := os.Stat(resp.AvatarPath); err != nil {
		t.Fatalf("preview missing: %v", err)
	}
	if got, _ := srv.agents.Get(a.ID); got.HasAvatar {
		t.Fatal("preview must not change the avatar")
	}
}

func TestAgentHatchSprite_DeputyApplyWithGivenMotif(t *testing.T) {
	srv := newHatchTestServer(t)
	a := newSpriteTarget(t, srv)
	calls := 0
	stubSpriteMotif(t, &calls)
	produced := stubHatchSprite(t, false)
	prevPath := writeTestPNG(t)
	deputy := auth.Principal{Role: auth.RoleAgent, AgentID: "ag_deputy", OwnerDeputy: true}
	body := `{"motif":"a tuning fork","apply":true,"previousPath":"` + prevPath + `"}`
	w := agentSpritePost(srv, a.ID, body, deputy)
	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, body %s", w.Code, w.Body.String())
	}
	var resp struct {
		AvatarPath string `json:"avatarPath"`
		Motif      string `json:"motif"`
		Applied    bool   `json:"applied"`
	}
	readJSONResponse(t, w, &resp)
	if calls != 0 {
		t.Fatal("explicit motif must skip derivation")
	}
	if !resp.Applied || resp.AvatarPath != "" || resp.Motif != "a tuning fork" {
		t.Fatalf("resp = %+v", resp)
	}
	if got, _ := srv.agents.Get(a.ID); !got.HasAvatar {
		t.Fatal("avatar not saved")
	}
	for _, p := range append(*produced, prevPath) {
		if _, err := os.Stat(filepath.Dir(p)); !os.IsNotExist(err) {
			t.Fatalf("temp dir %s not cleaned up", p)
		}
	}
}

func TestAgentHatchSprite_FailureKeepsPreviousAndAvatar(t *testing.T) {
	srv := newHatchTestServer(t)
	a := newSpriteTarget(t, srv)
	stubHatchSprite(t, true)
	prevPath := writeTestPNG(t)
	body := `{"motif":"key","previousPath":"` + prevPath + `"}`
	w := agentSpritePost(srv, a.ID, body, auth.Principal{Role: auth.RoleOwner})
	if w.Code == http.StatusOK {
		t.Fatalf("failure returned 200: %s", w.Body.String())
	}
	if _, err := os.Stat(prevPath); err != nil {
		t.Fatalf("previous preview removed: %v", err)
	}
	if got, _ := srv.agents.Get(a.ID); got.HasAvatar {
		t.Fatal("failed generation changed the avatar (no SVG fallback expected)")
	}
}

func TestAgentHatchSprite_UnknownAgent(t *testing.T) {
	srv := newHatchTestServer(t)
	w := agentSpritePost(srv, "ag_missing", `{"motif":"key"}`, auth.Principal{Role: auth.RoleOwner})
	if w.Code != http.StatusNotFound {
		t.Fatalf("status = %d, want 404", w.Code)
	}
}

func TestAgentHatchSprite_InputErrorIs400(t *testing.T) {
	srv := newHatchTestServer(t)
	a := newSpriteTarget(t, srv)
	stubHatchSprite(t, false)
	prev := deriveSpriteMotif
	deriveSpriteMotif = func(string, string, string) (*agent.SpriteMotif, error) {
		return nil, fmt.Errorf("%w: persona is empty", agent.ErrSpriteMotifInput)
	}
	t.Cleanup(func() { deriveSpriteMotif = prev })
	w := agentSpritePost(srv, a.ID, `{}`, auth.Principal{Role: auth.RoleOwner})
	if w.Code != http.StatusBadRequest {
		t.Fatalf("status = %d, want 400", w.Code)
	}
}
