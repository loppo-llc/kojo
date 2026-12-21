package agent

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"unicode/utf8"
)

// SpriteMotif is the drawable motif of an existing agent, derived from its
// persona so agents that were not hatched (no recorded motif) can still get
// a hatch-style pixel-art sprite.
type SpriteMotif struct {
	// Motif is the Japanese motif shown to the operator.
	Motif string `json:"motif"`
	// SpriteMotif / SpriteDetail are English, for the image model.
	SpriteMotif  string `json:"spriteMotif"`
	SpriteDetail string `json:"spriteDetail"`
}

// ErrSpriteMotifInput marks a caller-side input problem (empty persona,
// oversized hint) as opposed to an LLM failure.
var ErrSpriteMotifInput = errors.New("invalid sprite motif input")

const (
	spriteMotifPersonaRunes = 6000
	spriteMotifHintRunes    = 500
)

// DeriveSpriteMotif runs one LLM call that picks a creature/object motif
// embodying the agent's persona. A motif the persona already states
// (e.g. a モチーフ line or a 存在構造 section) is preferred over a new one.
func DeriveSpriteMotif(name, persona, hint string) (*SpriteMotif, error) {
	name = strings.TrimSpace(name)
	persona = strings.TrimSpace(persona)
	hint = strings.TrimSpace(hint)
	if persona == "" {
		return nil, fmt.Errorf("%w: persona is empty; pass a motif explicitly", ErrSpriteMotifInput)
	}
	if utf8.RuneCountInString(hint) > spriteMotifHintRunes {
		return nil, fmt.Errorf("%w: hint exceeds %d characters", ErrSpriteMotifInput, spriteMotifHintRunes)
	}
	out, err := hatchGenerate(buildSpriteMotifPrompt(name, persona, hint))
	if err != nil {
		return nil, err
	}
	return parseSpriteMotif(out)
}

func buildSpriteMotifPrompt(name, persona, hint string) string {
	var b strings.Builder
	b.WriteString(`あなたは、電脳世界に生まれる小さなモンスターたちのデザイナーです。AIエージェントシステムで既に活動している一体のモンスターについて、ドット絵スプライトを描くための「モチーフ」を決めてください。

## 手順
1. 下のペルソナから、この存在の本質（世界に対して何をする存在なのか）を読み取る
2. ペルソナにモチーフ・姿・存在構造などが既に書かれていれば、それを最優先でそのまま使う
3. 書かれていなければ、本質と名前の由来を体現する生物・物体・現象を一つ選ぶ（役割名をそのまま擬人化するのではなく、本質からの連想で選ぶ）
4. そのモチーフがデフォルメされたモンスターの体にどう表れるかを一文で描写する

## 出力形式
次のキーを持つ JSON オブジェクトだけを出力する（コードフェンス・前置き・解説は不要）。
{
  "motif": "モチーフ（日本語、短く）",
  "spriteMotif": "the motif as a short English noun phrase",
  "spriteDetail": "one English sentence on how the motif shows in the monster's body"
}

`)
	if name != "" {
		b.WriteString("## 名前\n")
		b.WriteString(name)
		b.WriteString("\n\n")
	}
	b.WriteString("## ペルソナ\n")
	b.WriteString(truncateRunes(persona, spriteMotifPersonaRunes))
	b.WriteString("\n")
	if hint != "" {
		b.WriteString("\n## 追加の要望\n")
		b.WriteString(hint)
		b.WriteString("\n")
	}
	return b.String()
}

func parseSpriteMotif(raw string) (*SpriteMotif, error) {
	s := strings.TrimSpace(stripCodeFence(strings.TrimSpace(raw)))
	if i := strings.Index(s, "{"); i > 0 {
		s = s[i:]
	}
	if j := strings.LastIndex(s, "}"); j >= 0 && j < len(s)-1 {
		s = s[:j+1]
	}
	var m SpriteMotif
	if err := json.Unmarshal([]byte(s), &m); err != nil {
		return nil, fmt.Errorf("sprite motif: parse generated motif: %w", err)
	}
	m.Motif = strings.TrimSpace(m.Motif)
	m.SpriteMotif = strings.TrimSpace(m.SpriteMotif)
	m.SpriteDetail = strings.TrimSpace(m.SpriteDetail)
	if m.SpriteMotif == "" {
		m.SpriteMotif = m.Motif
	}
	if m.SpriteMotif == "" {
		return nil, fmt.Errorf("sprite motif: generated motif is empty")
	}
	if m.Motif == "" {
		m.Motif = m.SpriteMotif
	}
	return &m, nil
}
