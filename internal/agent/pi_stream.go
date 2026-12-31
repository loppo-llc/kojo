package agent

import (
	"encoding/json"
	"fmt"
	"strings"
	"time"
)

// Pi RPC / JSONL event parsing and per-turn accumulation.
//
// Reference: @earendil-works/pi-coding-agent 1.12.0 docs/json.md & docs/rpc.md.
//
// A turn begins with a prompt command and settles on `agent_settled`. Along
// the way Pi emits:
//   - `message_update` with `assistantMessageEvent`:
//       `text_delta`, `thinking_delta`, `toolcall_start`, `toolcall_end`
//   - `tool_execution_start`, `tool_execution_end`
//   - `message_end` (authoritative assistant message with usage, cost,
//       stopReason, errorMessage)
//   - `auto_retry_start` / `auto_retry_end`
//   - `agent_settled` (`aborted`: bool)

type piRPCRecord struct {
	Type string `json:"type"`

	// Command response fields
	ID      string          `json:"id"`
	Command string          `json:"command"`
	Success bool            `json:"success"`
	Error   string          `json:"error"`
	Data    json.RawMessage `json:"data"`

	// message_update
	AssistantMessageEvent *piAssistantMsgEvent `json:"assistantMessageEvent"`

	// message_start / message_end / turn_end
	Message *piWireMessage `json:"message"`

	// tool_execution_*
	ToolCallID string          `json:"toolCallId"`
	ToolName   string          `json:"toolName"`
	Args       json.RawMessage `json:"args"`
	Result     *piToolResult   `json:"result"`
	IsError    bool            `json:"isError"`

	// agent_settled
	Aborted bool `json:"aborted"`

	// auto_retry_end
	FinalError string `json:"finalError"`

	// extension_error
	ExtensionError string `json:"errorMessage"`
}

type piAssistantMsgEvent struct {
	Type         string          `json:"type"`
	ContentIndex int             `json:"contentIndex"`
	Delta        string          `json:"delta"`
	Content      string          `json:"content"`
	ID           string          `json:"id"`
	ToolName     string          `json:"toolName"`
	ToolCall     *piWireToolCall `json:"toolCall"`
	Reason       string          `json:"reason"`
	Error        *piWireMessage  `json:"error"`
}

type piWireToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type piWireMessage struct {
	Role         string              `json:"role"`
	Content      json.RawMessage     `json:"content"`
	Provider     string              `json:"provider"`
	Model        string              `json:"model"`
	Usage        *piWireUsage        `json:"usage"`
	StopReason   string              `json:"stopReason"`
	ErrorMessage string              `json:"errorMessage"`
	Timestamp    int64               `json:"timestamp"`
}

type piWireContentBlock struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	Thinking string `json:"thinking"`
}

type piWireUsage struct {
	Input       int          `json:"input"`
	Output      int          `json:"output"`
	CacheRead   int          `json:"cacheRead"`
	CacheWrite  int          `json:"cacheWrite"`
	TotalTokens int          `json:"totalTokens"`
	Cost        *piWireCost  `json:"cost"`
}

type piWireCost struct {
	Input      float64 `json:"input"`
	Output     float64 `json:"output"`
	CacheRead  float64 `json:"cacheRead"`
	CacheWrite float64 `json:"cacheWrite"`
	Total      float64 `json:"total"`
}

type piToolResult struct {
	Content []piToolResultContent `json:"content"`
}

type piToolResultContent struct {
	Type     string `json:"type"`
	Text     string `json:"text"`
	MimeType string `json:"mimeType"`
}

func (r *piToolResult) text() string {
	if r == nil || len(r.Content) == 0 {
		return ""
	}
	var parts []string
	for _, c := range r.Content {
		if c.Type == "text" && c.Text != "" {
			parts = append(parts, c.Text)
		} else if c.Type == "image" {
			parts = append(parts, fmt.Sprintf("[image: %s]", c.MimeType))
		}
	}
	return strings.Join(parts, "\n")
}

// piTurnAccumulator collects the streamed output, thinking, tool uses, usage,
// and error state of a single Pi agent turn.
type piTurnAccumulator struct {
	provider string
	model    string

	content       strings.Builder
	thinking      strings.Builder
	stepText      strings.Builder
	stepThinking  strings.Builder
	toolUses      []ToolUse
	toolIndex     map[string]int // toolCallId -> index in toolUses
	announcedTool map[string]bool
	usage         Usage
	hasUsage      bool
	costTotal     float64
	lastErr       string
}

func newPiTurnAccumulator(provider, model string) *piTurnAccumulator {
	return &piTurnAccumulator{
		provider:      provider,
		model:         model,
		toolIndex:     make(map[string]int),
		announcedTool: make(map[string]bool),
	}
}

// handleEvent processes one parsed RPC session event and returns any ChatEvents
// to emit immediately plus settled=true when `agent_settled` arrives.
func (a *piTurnAccumulator) handleEvent(rec *piRPCRecord) (events []ChatEvent, settled bool) {
	switch rec.Type {
	case "message_start":
		if rec.Message != nil && rec.Message.Role == "assistant" {
			a.stepText.Reset()
			a.stepThinking.Reset()
		}

	case "message_update":
		ev := rec.AssistantMessageEvent
		if ev == nil {
			return nil, false
		}
		switch ev.Type {
		case "text_delta":
			if ev.Delta != "" {
				a.stepText.WriteString(ev.Delta)
				a.content.WriteString(ev.Delta)
				events = append(events, ChatEvent{Type: "text", Delta: ev.Delta})
			}
		case "thinking_delta":
			if ev.Delta != "" {
				a.stepThinking.WriteString(ev.Delta)
				a.thinking.WriteString(ev.Delta)
				events = append(events, ChatEvent{Type: "thinking", Delta: ev.Delta})
			}
		case "toolcall_end":
			if ev.ToolCall != nil && ev.ToolCall.ID != "" && !a.announcedTool[ev.ToolCall.ID] {
				input := piFormatArgs(ev.ToolCall.Arguments)
				a.recordToolStart(ev.ToolCall.ID, ev.ToolCall.Name, input)
				events = append(events, ChatEvent{
					Type:      "tool_use",
					ToolUseID: ev.ToolCall.ID,
					ToolName:  ev.ToolCall.Name,
					ToolInput: input,
				})
			}
		case "error":
			if ev.Error != nil && ev.Error.ErrorMessage != "" {
				a.lastErr = ev.Error.ErrorMessage
			}
		}

	case "tool_execution_start":
		if rec.ToolCallID != "" && !a.announcedTool[rec.ToolCallID] {
			input := piFormatArgs(rec.Args)
			a.recordToolStart(rec.ToolCallID, rec.ToolName, input)
			events = append(events, ChatEvent{
				Type:      "tool_use",
				ToolUseID: rec.ToolCallID,
				ToolName:  rec.ToolName,
				ToolInput: input,
			})
		}

	case "tool_execution_end":
		out := rec.Result.text()
		if idx, ok := a.toolIndex[rec.ToolCallID]; ok {
			a.toolUses[idx].Output = out
		} else if rec.ToolName != "" {
			a.toolUses = append(a.toolUses, ToolUse{
				ID:     rec.ToolCallID,
				Name:   rec.ToolName,
				Output: out,
			})
		}
		events = append(events, ChatEvent{
			Type:       "tool_result",
			ToolUseID:  rec.ToolCallID,
			ToolName:   rec.ToolName,
			ToolOutput: out,
		})

	case "message_end":
		msg := rec.Message
		if msg == nil || msg.Role != "assistant" {
			return nil, false
		}
		// If streaming deltas were somehow missed (non-streamed fallback),
		// recover authoritative text/thinking blocks from message_end.
		if a.stepText.Len() == 0 || a.stepThinking.Len() == 0 {
			var blocks []piWireContentBlock
			if json.Unmarshal(msg.Content, &blocks) == nil {
				for _, blk := range blocks {
					switch blk.Type {
					case "text":
						if a.stepText.Len() == 0 && blk.Text != "" {
							a.content.WriteString(blk.Text)
							events = append(events, ChatEvent{Type: "text", Delta: blk.Text})
						}
					case "thinking":
						if a.stepThinking.Len() == 0 && blk.Thinking != "" {
							a.thinking.WriteString(blk.Thinking)
							events = append(events, ChatEvent{Type: "thinking", Delta: blk.Thinking})
						}
					}
				}
			}
		}
		if msg.Usage != nil {
			a.hasUsage = true
			a.usage.InputTokens += msg.Usage.Input
			a.usage.OutputTokens += msg.Usage.Output
			a.usage.CacheReadInputTokens += msg.Usage.CacheRead
			a.usage.CacheCreationInputTokens += msg.Usage.CacheWrite
			if msg.Usage.Cost != nil && msg.Usage.Cost.Total > 0 {
				a.costTotal += msg.Usage.Cost.Total
			}
		}
		if msg.StopReason == "error" && msg.ErrorMessage != "" {
			a.lastErr = msg.ErrorMessage
		}

	case "auto_retry_end":
		if !rec.Success && rec.FinalError != "" {
			a.lastErr = rec.FinalError
		}

	case "agent_settled":
		return events, true
	}
	return events, false
}

func (a *piTurnAccumulator) recordToolStart(id, name, input string) {
	a.announcedTool[id] = true
	a.toolIndex[id] = len(a.toolUses)
	a.toolUses = append(a.toolUses, ToolUse{
		ID:    id,
		Name:  name,
		Input: input,
	})
}

func (a *piTurnAccumulator) finalUsage(now time.Time) *Usage {
	if !a.hasUsage {
		return nil
	}
	u := a.usage
	// For Google Gemini models, use kojo's date-stepped pricing table (which
	// tracks introductory price step-ups accurately); for Anthropic and custom
	// models, use Pi's own model-catalog cost calculation.
	if a.provider == "google" {
		if c := geminiUsageCostUSD(a.model, &u, now); c > 0 {
			u.CostUSD = c
		} else if a.costTotal > 0 {
			u.CostUSD = a.costTotal
		}
	} else if a.costTotal > 0 {
		u.CostUSD = a.costTotal
	}
	return &u
}

func (a *piTurnAccumulator) doneEvent(now time.Time) ChatEvent {
	return ChatEvent{
		Type: "done",
		Message: &Message{
			Role:      "assistant",
			Content:   a.content.String(),
			Thinking:  a.thinking.String(),
			ToolUses:  a.toolUses,
			Usage:     a.finalUsage(now),
			Timestamp: now.Format(time.RFC3339),
		},
	}
}

func piFormatArgs(raw json.RawMessage) string {
	trimmed := strings.TrimSpace(string(raw))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		return ""
	}
	return trimmed
}
