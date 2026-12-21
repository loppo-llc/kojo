package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	_ "image/jpeg" // decode provider JPEG output
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	xdraw "golang.org/x/image/draw"
	_ "golang.org/x/image/webp" // decode provider WebP output
)

// Hatch ("孵化") generates a monster-style identity for a new agent from a
// role description: a monster name ending in "モン", a persona written in
// the same section layout the long-lived kojo agents use (名前の由来 /
// 本質 / 在り方 / 気質 / 口調 / 役割), and a coarse pixel-art sprite avatar
// whose creature/object motif is derived from the role.
//
// This is deliberately separate from GeneratePersona/GenerateName/
// GenerateAvatarWithAI: those produce a human persona and a portrait and
// stay as-is for existing callers.

const (
	hatchMaxRoleRunes = 4000
	hatchMaxHintRunes = 2000
	hatchMaxNameRunes = 40

	// hatchSpriteDefaultPixels is the logical sprite resolution the
	// provider image is snapped to (then nearest-neighbour upscaled).
	// 48 keeps the chunky 16-bit-console look while leaving enough cells
	// for a readable face; KOJO_HATCH_SPRITE_PIXELS overrides it.
	hatchSpriteDefaultPixels = 48
	hatchSpriteMinPixels     = 16
	hatchSpriteMaxPixels     = 128
	hatchSpriteOutputPixels  = 384
	// hatchPosterizeLevels per channel: snaps the near-white background
	// to pure white and removes the soft gradients image models add.
	hatchPosterizeLevels = 6
)

// HatchRequest is the input to GenerateHatch.
type HatchRequest struct {
	// Role is the job the new agent will do (required).
	Role string `json:"role"`
	// Name is optional; empty means "let the generator pick".
	Name string `json:"name,omitempty"`
	// Hint is optional extra direction (tone, motif preference, ...).
	Hint string `json:"hint,omitempty"`
}

// HatchIdentity is the generated identity. Motif/Sprite are only used to
// build the image prompt (and to regenerate the sprite); they are not
// persisted anywhere — the persona's 名前の由来 carries the meaning.
type HatchIdentity struct {
	Name        string   `json:"name"`
	NameOrigin  string   `json:"nameOrigin"`
	Motif       string   `json:"motif"`
	Essence     string   `json:"essence"`
	Stance      []string `json:"stance"`
	Temperament []string `json:"temperament"`
	Tone        string   `json:"tone"`
	Role        string   `json:"role"`
	// SpriteMotif / SpriteDetail are English, for the image model.
	SpriteMotif  string `json:"spriteMotif"`
	SpriteDetail string `json:"spriteDetail"`
}

// Validate normalises and checks a hatch request.
func (r *HatchRequest) Validate() error {
	r.Role = strings.TrimSpace(r.Role)
	r.Name = strings.TrimSpace(r.Name)
	r.Hint = strings.TrimSpace(r.Hint)
	if r.Role == "" {
		return fmt.Errorf("role is required")
	}
	if utf8.RuneCountInString(r.Role) > hatchMaxRoleRunes {
		return fmt.Errorf("role exceeds %d characters", hatchMaxRoleRunes)
	}
	if utf8.RuneCountInString(r.Hint) > hatchMaxHintRunes {
		return fmt.Errorf("hint exceeds %d characters", hatchMaxHintRunes)
	}
	if utf8.RuneCountInString(r.Name) > hatchMaxNameRunes {
		return fmt.Errorf("name exceeds %d characters", hatchMaxNameRunes)
	}
	return nil
}

// hatchGenerate is the LLM indirection (tests stub it).
var hatchGenerate = generate

// GenerateHatch runs one LLM call that derives a motif from the role and
// returns the full identity.
func GenerateHatch(req HatchRequest) (*HatchIdentity, error) {
	if err := req.Validate(); err != nil {
		return nil, err
	}
	out, err := hatchGenerate(buildHatchPrompt(req))
	if err != nil {
		return nil, err
	}
	id, err := parseHatchIdentity(out)
	if err != nil {
		return nil, err
	}
	if req.Name != "" {
		// A caller-fixed name always wins over whatever the model echoed.
		id.Name = req.Name
	}
	return id, nil
}

func buildHatchPrompt(req HatchRequest) string {
	var b strings.Builder
	b.WriteString(`あなたは、電脳世界に生まれる小さなモンスターたちの設定作家です。AIエージェントシステムに新しく生まれる一体のモンスターの「アイデンティティ」を創作してください。

## 手順
1. 与えられた役割の本質を一言で捉える（その役割が世界に対して何をする存在なのか）
2. その本質を体現する生物・物体・現象をモチーフとして一つ選ぶ（役割名をそのまま擬人化するのではなく、本質からの連想で選ぶ）
3. モチーフと本質から名前を決める（カタカナで「〇〇モン」、全体で4〜7文字程度。既存の作品・商品のキャラクター名は避ける）
4. 名前の由来・本質・在り方・気質・口調・役割を書く

## 書くもの / 書かないもの
- 書く: その存在が何者で、何を大切にし、どう振る舞うか（アイデンティティ）
- 書かない: 外見・服装・年齢・経歴・家族・趣味・好きな食べ物などアイデンティティと関係ない設定
- 姿や外見の描写は spriteMotif / spriteDetail（英語、画像生成用）にだけ書き、日本語の各項目には書かない
- 由来は短い詩的な説明でよいが、役割と本質の結びつきが伝わること
- 気質は役割遂行に効いてくる性質を中心に。在り方は行動原則として書く

` + neutralToneRule + `

## 出力形式
次のキーを持つ JSON オブジェクトだけを出力する（コードフェンス・前置き・解説は不要）。
{
  "name": "〇〇モン",
  "nameOrigin": "名前の由来（1〜3文）",
  "motif": "モチーフ（日本語、短く）",
  "essence": "本質（2〜4文）",
  "stance": ["在り方（行動原則）を3〜5個"],
  "temperament": ["気質を3〜5個"],
  "tone": "口調（1〜2文）",
  "role": "役割（1〜3文）",
  "spriteMotif": "the motif as a short English noun phrase",
  "spriteDetail": "one English sentence on how the motif shows in the monster's body"
}

## 役割
`)
	b.WriteString(truncateRunes(req.Role, hatchMaxRoleRunes))
	b.WriteString("\n")
	if req.Name != "" {
		b.WriteString("\n## 名前（確定）\n「")
		b.WriteString(req.Name)
		b.WriteString("」で確定。name にはこの名前をそのまま入れ、モチーフと由来はこの名前に合うように解釈すること。\n")
	}
	if req.Hint != "" {
		b.WriteString("\n## 追加の要望\n")
		b.WriteString(truncateRunes(req.Hint, hatchMaxHintRunes))
		b.WriteString("\n")
	}
	return b.String()
}

func parseHatchIdentity(raw string) (*HatchIdentity, error) {
	s := strings.TrimSpace(stripCodeFence(strings.TrimSpace(raw)))
	// Tolerate stray prose around the object.
	if i := strings.Index(s, "{"); i > 0 {
		s = s[i:]
	}
	if j := strings.LastIndex(s, "}"); j >= 0 && j < len(s)-1 {
		s = s[:j+1]
	}
	var id HatchIdentity
	if err := json.Unmarshal([]byte(s), &id); err != nil {
		return nil, fmt.Errorf("hatch: parse generated identity: %w", err)
	}
	id.Name = strings.TrimSpace(id.Name)
	id.NameOrigin = strings.TrimSpace(id.NameOrigin)
	id.Motif = strings.TrimSpace(id.Motif)
	id.Essence = strings.TrimSpace(id.Essence)
	id.Tone = strings.TrimSpace(id.Tone)
	id.Role = strings.TrimSpace(id.Role)
	id.SpriteMotif = strings.TrimSpace(id.SpriteMotif)
	id.SpriteDetail = strings.TrimSpace(id.SpriteDetail)
	id.Stance = trimNonEmpty(id.Stance)
	id.Temperament = trimNonEmpty(id.Temperament)
	if id.Name == "" || id.Essence == "" || id.Role == "" {
		return nil, fmt.Errorf("hatch: generated identity is missing name/essence/role")
	}
	if utf8.RuneCountInString(id.Name) > hatchMaxNameRunes {
		return nil, fmt.Errorf("hatch: generated name is too long")
	}
	return &id, nil
}

func trimNonEmpty(in []string) []string {
	out := make([]string, 0, len(in))
	for _, v := range in {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// RenderPersona renders persona.md in the fixed section layout.
func (id *HatchIdentity) RenderPersona() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# %s\n", id.Name)
	section := func(title, body string) {
		if body = strings.TrimSpace(body); body != "" {
			fmt.Fprintf(&b, "\n## %s\n\n%s\n", title, body)
		}
	}
	list := func(title string, items []string) {
		if len(items) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n## %s\n\n", title)
		for _, it := range items {
			fmt.Fprintf(&b, "- %s\n", it)
		}
	}
	section("名前の由来", id.NameOrigin)
	section("本質", id.Essence)
	list("在り方", id.Stance)
	list("気質", id.Temperament)
	section("口調", id.Tone)
	section("役割", id.Role)
	return b.String()
}

// SpriteMotifOrMotif returns the English sprite motif, falling back to the
// Japanese motif when the model omitted it.
func (id *HatchIdentity) SpriteMotifOrMotif() string {
	if id.SpriteMotif != "" {
		return id.SpriteMotif
	}
	return id.Motif
}

// BuildHatchSpritePrompt builds the pixel-art monster prompt from a motif.
func BuildHatchSpritePrompt(motif, detail string) string {
	motif = truncateRunes(strings.TrimSpace(motif), 300)
	detail = truncateRunes(strings.TrimSpace(detail), 600)
	var b strings.Builder
	b.WriteString("A single cute super-deformed monster character whose motif is ")
	b.WriteString(motif)
	b.WriteString(".\n")
	if detail != "" {
		b.WriteString(detail)
		b.WriteString("\n")
	}
	b.WriteString(`Low-resolution 16-bit era console RPG sprite: very chunky visible pixels (about a 32x32 sprite scaled up), limited palette of about 16 colors, dark outline, hard edges, no anti-aliasing, no gradients, no dithering noise.
Big head, small body, expressive eyes, friendly creature design.
Full body, centered, plain pure white background, no ground shadow. No text, no logo, no border, no frame.`)
	return b.String()
}

// GenerateHatchSprite generates the sprite via the configured image
// provider and snaps it to a coarse pixel grid. When both Gemini and
// OpenAI keys are configured and no provider is requested, Gemini is
// used (the hatch flow is also driven by agents over the API, where an
// interactive provider choice is not available).
func GenerateHatchSprite(ctx context.Context, creds *CredentialStore, requestedProvider, motif, detail string, logger *slog.Logger) (string, AvatarProvider, error) {
	provider, apiKey, err := resolveHatchProvider(creds, requestedProvider)
	if err != nil {
		return "", provider, err
	}
	path, err := hatchImageGenerate(ctx, provider, apiKey, BuildHatchSpritePrompt(motif, detail), logger)
	if err != nil {
		return "", provider, err
	}
	pixPath, perr := pixelateAvatarFile(path, hatchSpritePixels())
	// PNG/JPEG/WebP all decode, so a failure here means a corrupt image
	// or a disk error — not something to save as a finished sprite.
	removeTempAvatarDir(path)
	if perr != nil {
		return "", provider, fmt.Errorf("pixelate sprite: %w", perr)
	}
	return pixPath, provider, nil
}

// hatchImageGenerate is the provider indirection (tests stub it).
var hatchImageGenerate = generateImageWithProvider

func resolveHatchProvider(creds *CredentialStore, requested string) (AvatarProvider, string, error) {
	if strings.TrimSpace(requested) == "" {
		if key, err := LoadGeminiAPIKey(creds); err == nil {
			return AvatarProviderGemini, key, nil
		}
	}
	return resolveAvatarProvider(creds, requested)
}

func hatchSpritePixels() int {
	if v := strings.TrimSpace(os.Getenv("KOJO_HATCH_SPRITE_PIXELS")); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= hatchSpriteMinPixels && n <= hatchSpriteMaxPixels {
			return n
		}
	}
	return hatchSpriteDefaultPixels
}

// pixelateAvatarFile center-crops the image to a square, area-downsamples
// it to cells×cells, posterizes, and nearest-neighbour upscales the result
// to a crisp PNG in a fresh kojo-avatar-* temp dir.
func pixelateAvatarFile(path string, cells int) (string, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	out, err := pixelateImage(raw, cells, hatchSpriteOutputPixels)
	if err != nil {
		return "", err
	}
	return writeTempAvatar(out, ".png")
}

func pixelateImage(raw []byte, cells, outSize int) ([]byte, error) {
	src, _, err := image.Decode(bytes.NewReader(raw))
	if err != nil {
		return nil, fmt.Errorf("decode image: %w", err)
	}
	bnd := src.Bounds()
	side := bnd.Dx()
	if bnd.Dy() < side {
		side = bnd.Dy()
	}
	if side <= 0 {
		return nil, fmt.Errorf("empty image")
	}
	x0 := bnd.Min.X + (bnd.Dx()-side)/2
	y0 := bnd.Min.Y + (bnd.Dy()-side)/2
	crop := image.Rect(x0, y0, x0+side, y0+side)

	small := image.NewRGBA(image.Rect(0, 0, cells, cells))
	// Fill white first so transparent PNG input lands on white.
	xdraw.Draw(small, small.Bounds(), image.NewUniform(color.White), image.Point{}, xdraw.Src)
	xdraw.ApproxBiLinear.Scale(small, small.Bounds(), src, crop, xdraw.Over, nil)
	posterize(small, hatchPosterizeLevels)

	if outSize < cells {
		outSize = cells
	}
	scale := outSize / cells
	big := image.NewRGBA(image.Rect(0, 0, cells*scale, cells*scale))
	xdraw.NearestNeighbor.Scale(big, big.Bounds(), small, small.Bounds(), xdraw.Src, nil)

	var buf bytes.Buffer
	if err := png.Encode(&buf, big); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

func posterize(img *image.RGBA, levels int) {
	if levels < 2 {
		return
	}
	step := 255.0 / float64(levels-1)
	q := func(v uint8) uint8 {
		n := int(float64(v)/step + 0.5)
		r := int(float64(n)*step + 0.5)
		if r > 255 {
			r = 255
		}
		return uint8(r)
	}
	for i := 0; i+3 < len(img.Pix); i += 4 {
		img.Pix[i] = q(img.Pix[i])
		img.Pix[i+1] = q(img.Pix[i+1])
		img.Pix[i+2] = q(img.Pix[i+2])
		img.Pix[i+3] = 255
	}
}

// removeTempAvatarDir deletes a kojo-avatar-* temp dir produced by the
// provider step once its content has been replaced.
func removeTempAvatarDir(path string) {
	abs, err := ValidateTempAvatarPath(path)
	if err != nil {
		return
	}
	dir := filepath.Dir(abs)
	if !strings.HasPrefix(filepath.Base(dir), "kojo-avatar-") {
		return
	}
	_ = os.RemoveAll(dir)
}

// HatchBirthRecord is seeded into MEMORY.md (via the transient Mission
// field, which ensureAgentDir renders under "## Mission") so the new agent
// knows what it is for and how it was born.
func HatchBirthRecord(role, motif, hatcher, date string) string {
	var b strings.Builder
	b.WriteString(strings.TrimSpace(role))
	b.WriteString("\n\n### 誕生\n\n")
	fmt.Fprintf(&b, "- %s、%s によってこの役割のために孵化した。\n", date, hatcher)
	if motif = strings.TrimSpace(motif); motif != "" {
		fmt.Fprintf(&b, "- モチーフ: %s\n", motif)
	}
	b.WriteString("- 名前の由来・本質・在り方は persona.md にある。経験を通じて変わったら persona.md を育ててよい。\n")
	return b.String()
}
