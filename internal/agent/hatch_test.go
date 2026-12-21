package agent

import (
	"bytes"
	"image"
	"image/color"
	"image/png"
	"strings"
	"testing"
)

const sampleHatchJSON = `{
  "name": "カギモン",
  "nameOrigin": "鍵の「カギ」。",
  "motif": "鍵",
  "essence": "閉じたものを開く。",
  "stance": ["確かめてから開ける", " "],
  "temperament": ["慎重"],
  "tone": "落ち着いた話し方。",
  "role": "PRを見張る。",
  "spriteMotif": "an old brass key",
  "spriteDetail": "Its head is a key bow."
}`

func TestParseHatchIdentity_ToleratesFenceAndProse(t *testing.T) {
	for _, raw := range []string{
		sampleHatchJSON,
		"```json\n" + sampleHatchJSON + "\n```",
		"はい、以下です。\n" + sampleHatchJSON + "\n以上。",
	} {
		id, err := parseHatchIdentity(raw)
		if err != nil {
			t.Fatalf("parse %q: %v", raw[:10], err)
		}
		if id.Name != "カギモン" || len(id.Stance) != 1 || id.SpriteMotif != "an old brass key" {
			t.Fatalf("id = %+v", id)
		}
	}
	if _, err := parseHatchIdentity(`{"name":"X"}`); err == nil {
		t.Fatal("missing essence/role accepted")
	}
	if _, err := parseHatchIdentity("not json"); err == nil {
		t.Fatal("garbage accepted")
	}
}

func TestRenderPersona_FixedSectionsNoAppearance(t *testing.T) {
	id, err := parseHatchIdentity(sampleHatchJSON)
	if err != nil {
		t.Fatal(err)
	}
	p := id.RenderPersona()
	order := []string{"# カギモン", "## 名前の由来", "## 本質", "## 在り方", "## 気質", "## 口調", "## 役割"}
	last := -1
	for _, h := range order {
		i := strings.Index(p, h)
		if i <= last {
			t.Fatalf("section %q out of order in:\n%s", h, p)
		}
		last = i
	}
	// The English sprite description is image-only.
	if strings.Contains(p, "brass") || strings.Contains(p, "key bow") {
		t.Fatalf("sprite description leaked into persona:\n%s", p)
	}
}

func TestGenerateHatch_FixedNameWins(t *testing.T) {
	prev := hatchGenerate
	var gotPrompt string
	hatchGenerate = func(prompt string) (string, error) {
		gotPrompt = prompt
		return sampleHatchJSON, nil
	}
	t.Cleanup(func() { hatchGenerate = prev })

	id, err := GenerateHatch(HatchRequest{Role: "PRを見張る", Name: "ミハリモン", Hint: "静か"})
	if err != nil {
		t.Fatal(err)
	}
	if id.Name != "ミハリモン" {
		t.Fatalf("name = %q", id.Name)
	}
	for _, want := range []string{"PRを見張る", "「ミハリモン」で確定", "静か", "外見"} {
		if !strings.Contains(gotPrompt, want) {
			t.Fatalf("prompt missing %q", want)
		}
	}

	if _, err := GenerateHatch(HatchRequest{Role: "  "}); err == nil {
		t.Fatal("empty role accepted")
	}
}

func TestBuildHatchSpritePrompt(t *testing.T) {
	p := BuildHatchSpritePrompt("an old brass key", "Its head is a key bow.")
	for _, want := range []string{"an old brass key", "super-deformed", "chunky visible pixels", "white background"} {
		if !strings.Contains(p, want) {
			t.Fatalf("prompt missing %q:\n%s", want, p)
		}
	}
	for _, banned := range []string{"Digimon", "Super Famicom", "Nintendo"} {
		if strings.Contains(p, banned) {
			t.Fatalf("prompt contains trademark %q", banned)
		}
	}
}

func TestPixelateImage_ChunkyWhiteSquare(t *testing.T) {
	// 300x200 near-white image with a dark blob; transparent corner.
	src := image.NewNRGBA(image.Rect(0, 0, 300, 200))
	for y := 0; y < 200; y++ {
		for x := 0; x < 300; x++ {
			src.Set(x, y, color.NRGBA{250, 251, 249, 255})
		}
	}
	for y := 80; y < 120; y++ {
		for x := 130; x < 170; x++ {
			src.Set(x, y, color.NRGBA{20, 30, 200, 255})
		}
	}
	src.Set(50, 0, color.NRGBA{0, 0, 0, 0})
	var in bytes.Buffer
	if err := png.Encode(&in, src); err != nil {
		t.Fatal(err)
	}
	out, err := pixelateImage(in.Bytes(), 32, 384)
	if err != nil {
		t.Fatal(err)
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	b := img.Bounds()
	if b.Dx() != 384 || b.Dy() != 384 {
		t.Fatalf("size = %v", b)
	}
	// Near-white snaps to pure white.
	if r, g, bl, _ := img.At(0, 0).RGBA(); r>>8 != 255 || g>>8 != 255 || bl>>8 != 255 {
		t.Fatalf("background not white: %v", img.At(0, 0))
	}
	// Every 12x12 cell is a single colour.
	cell := 384 / 32
	for cy := 0; cy < 32; cy++ {
		for cx := 0; cx < 32; cx++ {
			c0 := img.At(cx*cell, cy*cell)
			if img.At(cx*cell+cell-1, cy*cell+cell-1) != c0 {
				t.Fatalf("cell (%d,%d) not uniform", cx, cy)
			}
		}
	}
	// The blob survives.
	if r, _, bl, _ := img.At(192, 192).RGBA(); !(bl>>8 > 150 && r>>8 < 100) {
		t.Fatalf("centre colour = %v", img.At(192, 192))
	}
}

func TestHatchBirthRecord(t *testing.T) {
	got := HatchBirthRecord(" PRを見張る ", "鍵", "トウモン (ag_x)", "2026-12-20")
	for _, want := range []string{"PRを見張る\n\n### 誕生", "2026-12-20、トウモン (ag_x) によって", "モチーフ: 鍵", "persona.md"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q:\n%s", want, got)
		}
	}
}

func TestDeriveSpriteMotif_PromptAndParse(t *testing.T) {
	prev := hatchGenerate
	var got string
	hatchGenerate = func(prompt string) (string, error) {
		got = prompt
		return "了解です。\n```json\n{\"motif\":\"フォノン\",\"spriteMotif\":\"a phonon in a crystal lattice\",\"spriteDetail\":\"Its body is a glowing distortion in a grid.\"}\n```", nil
	}
	t.Cleanup(func() { hatchGenerate = prev })

	m, err := DeriveSpriteMotif("トウモン", "# トウモン\n\n## 存在構造\n\nフォノン", "青く")
	if err != nil {
		t.Fatal(err)
	}
	if m.Motif != "フォノン" || m.SpriteMotif != "a phonon in a crystal lattice" || m.SpriteDetail == "" {
		t.Fatalf("motif = %+v", m)
	}
	for _, want := range []string{"## 名前\nトウモン", "## 存在構造", "## 追加の要望\n青く", "最優先"} {
		if !strings.Contains(got, want) {
			t.Fatalf("prompt missing %q:\n%s", want, got)
		}
	}
}

func TestDeriveSpriteMotif_Errors(t *testing.T) {
	prev := hatchGenerate
	hatchGenerate = func(string) (string, error) { return `{"motif":"","spriteMotif":""}`, nil }
	t.Cleanup(func() { hatchGenerate = prev })
	if _, err := DeriveSpriteMotif("X", "", ""); err == nil {
		t.Fatal("empty persona must error")
	}
	if _, err := DeriveSpriteMotif("X", "# X", ""); err == nil {
		t.Fatal("empty generated motif must error")
	}
	// Japanese-only motif falls back into spriteMotif.
	hatchGenerate = func(string) (string, error) { return `{"motif":"鍵"}`, nil }
	m, err := DeriveSpriteMotif("X", "# X", "")
	if err != nil || m.SpriteMotif != "鍵" {
		t.Fatalf("m = %+v err = %v", m, err)
	}
}

// The LLM prompts describe the style without naming a franchise: the
// generated persona should not borrow a trademarked brand either.
func TestHatchTextPromptsAvoidFranchiseNames(t *testing.T) {
	prompts := map[string]string{
		"hatch":  buildHatchPrompt(HatchRequest{Role: "PRを見張る"}),
		"motif":  buildSpriteMotifPrompt("ミハリモン", "# ミハリモン\n\n## 本質\n\n見張る。", ""),
		"sprite": BuildHatchSpritePrompt("an old brass key", "Its head is a key bow."),
	}
	for name, p := range prompts {
		for _, banned := range []string{"デジモン", "Digimon", "digimon", "Super Famicom", "スーパーファミコン", "Nintendo"} {
			if strings.Contains(p, banned) {
				t.Errorf("%s prompt contains %q", name, banned)
			}
		}
	}
}
