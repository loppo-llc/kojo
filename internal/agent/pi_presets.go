package agent

import (
	"errors"
	"fmt"
	"net/url"
	"strconv"
	"strings"
	"unicode"
)

// PiPreset is one OpenAI-compatible provider that ToolPi may target when
// Agent.CustomBaseURL is set. The list is a hardcoded whitelist: an agent
// picks a preset (stored as its CustomBaseURL, which must equal the preset's
// BaseURL, or another port for PortConfigurable local presets) and can never
// point Pi at an arbitrary endpoint.
type PiPreset struct {
	ID      string `json:"id"`
	Name    string `json:"name"`
	BaseURL string `json:"baseURL"`
	// KeyOptional marks local servers that run without authentication.
	KeyOptional bool `json:"keyOptional,omitempty"`
	// PortConfigurable marks local presets whose port may differ from the
	// default: any http://<same host>:<port><same path> is accepted.
	PortConfigurable bool `json:"portConfigurable,omitempty"`
}

var piPresets = []PiPreset{
	{ID: "openrouter", Name: "OpenRouter", BaseURL: "https://openrouter.ai/api/v1"},
	{ID: "groq", Name: "Groq", BaseURL: "https://api.groq.com/openai/v1"},
	{ID: "deepseek", Name: "DeepSeek", BaseURL: "https://api.deepseek.com/v1"},
	{ID: "together", Name: "Together AI", BaseURL: "https://api.together.xyz/v1"},
	{ID: "fireworks", Name: "Fireworks AI", BaseURL: "https://api.fireworks.ai/inference/v1"},
	{ID: "mistral", Name: "Mistral", BaseURL: "https://api.mistral.ai/v1"},
	{ID: "cerebras", Name: "Cerebras", BaseURL: "https://api.cerebras.ai/v1"},
	{ID: "xai", Name: "xAI", BaseURL: "https://api.x.ai/v1"},
	{ID: "zai", Name: "Z.ai", BaseURL: "https://api.z.ai/api/paas/v4"},
	{ID: "ollama", Name: "Ollama (local)", BaseURL: "http://127.0.0.1:11434/v1", KeyOptional: true, PortConfigurable: true},
	{ID: "lmstudio", Name: "LM Studio (local)", BaseURL: "http://127.0.0.1:1234/v1", KeyOptional: true, PortConfigurable: true},
	{ID: "llamacpp", Name: "llama-server (local)", BaseURL: "http://127.0.0.1:8080/v1", KeyOptional: true, PortConfigurable: true},
}

// PiPresets returns a copy of the provider whitelist.
func PiPresets() []PiPreset {
	return append([]PiPreset(nil), piPresets...)
}

// PiPresetByBaseURL finds the preset whose BaseURL equals baseURL
// (surrounding whitespace ignored, nothing else normalised).
func PiPresetByBaseURL(baseURL string) (PiPreset, bool) {
	baseURL = strings.TrimSpace(baseURL)
	for _, p := range piPresets {
		if p.BaseURL == baseURL {
			return p, true
		}
	}
	u, err := url.Parse(baseURL)
	if err != nil || u.User != nil || u.String() != baseURL || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" || u.Opaque != "" {
		return PiPreset{}, false
	}
	port, err := strconv.Atoi(u.Port())
	if err != nil || port < 1 || port > 65535 || strconv.Itoa(port) != u.Port() {
		return PiPreset{}, false
	}
	for _, p := range piPresets {
		if !p.PortConfigurable {
			continue
		}
		pu, err := url.Parse(p.BaseURL)
		if err != nil {
			continue
		}
		if u.Scheme == pu.Scheme && u.Hostname() == pu.Hostname() && u.Path == pu.Path && u.RawPath == "" {
			p.BaseURL = baseURL
			return p, true
		}
	}
	return PiPreset{}, false
}

// piCustomModelMaxLen bounds the free-text custom model id.
const piCustomModelMaxLen = 200

// ValidatePiCustomConfig checks a ToolPi agent's (CustomBaseURL, Model) pair
// when CustomBaseURL is non-empty. An empty model is allowed at save time so a
// tool/provider switch can be saved before the model is typed.
func ValidatePiCustomConfig(baseURL, model string) error {
	if _, ok := PiPresetByBaseURL(baseURL); !ok {
		return fmt.Errorf("customBaseURL %q is not an allowed pi custom provider", strings.TrimSpace(baseURL))
	}
	return validatePiCustomModel(model)
}

func validatePiCustomModel(model string) error {
	if len(model) > piCustomModelMaxLen {
		return fmt.Errorf("model id exceeds %d bytes", piCustomModelMaxLen)
	}
	for _, r := range model {
		if unicode.IsSpace(r) || unicode.IsControl(r) || r == '{' || r == '}' {
			return fmt.Errorf("model id %q contains an unsupported character", model)
		}
	}
	return nil
}

// piCustomProviderID is the Pi models.json provider id kojo defines for a
// custom preset. The "kojo-" prefix keeps it clear of Pi's built-in providers.
func piCustomProviderID(p PiPreset) string { return "kojo-" + p.ID }

// PiCustomDefaultMaxOutputTokens is the output cap when a custom-preset Pi
// agent has no MaxOutputTokens set. Kept modest because many OpenAI-compatible
// providers reject a max_tokens above 8192.
const PiCustomDefaultMaxOutputTokens = 8192

// piCustomContextLimit is the default context window described to Pi for
// custom OpenAI-compatible models.
const piCustomContextLimit = 131072

// piCustomTurn describes a custom-preset provider target for one Pi launch.
type piCustomTurn struct {
	preset PiPreset
	model  string
}

func (c *piCustomTurn) providerID() string { return piCustomProviderID(c.preset) }

func (c *piCustomTurn) ref() string { return c.providerID() + "/" + c.model }

// preparePiCustom resolves a ToolPi agent's custom preset, model, and API key.
func (b *PiBackend) preparePiCustom(a *Agent) (*piCustomTurn, string, error) {
	preset, ok := PiPresetByBaseURL(a.CustomBaseURL)
	if !ok {
		return nil, "", fmt.Errorf("pi: provider %q is not in the allowed list; pick a provider in the agent settings", a.CustomBaseURL)
	}
	model := strings.TrimSpace(a.Model)
	if model == "" {
		return nil, "", errors.New("pi: no model configured; set a model id in the agent settings")
	}
	if err := validatePiCustomModel(model); err != nil {
		return nil, "", fmt.Errorf("pi: %w", err)
	}
	key, err := LoadCustomAPIKey(b.creds, a.ID, a.CustomBaseURL)
	if err != nil {
		return nil, "", fmt.Errorf("pi: load custom API key: %w", err)
	}
	key = strings.TrimSpace(key)
	if key == "" && !preset.KeyOptional {
		return nil, "", fmt.Errorf("pi: no API key configured for %s; set it in the agent settings", preset.Name)
	}
	if strings.ContainsAny(key, "\x00\n\r") {
		return nil, "", errors.New("pi: API key contains control characters")
	}
	return &piCustomTurn{
		preset: preset,
		model:  model,
	}, key, nil
}
