package session

import (
	"errors"
	"reflect"
	"testing"
)

func TestPiToolBinaryAndLegacyNormalization(t *testing.T) {
	for in, want := range map[string]string{
		toolPi:        "pi",
		toolGeminiAgy: "agy",
		"claude":      "claude",
		"codex":       "codex",
		"grok":        "grok",
	} {
		if got := toolBinary(in); got != want {
			t.Errorf("toolBinary(%q) = %q, want %q", in, got, want)
		}
	}
	for _, legacy := range []string{"gemini", "gemini-api"} {
		if got := NormalizeToolName(legacy); got != toolPi {
			t.Errorf("NormalizeToolName(%q) = %q, want %q", legacy, got, toolPi)
		}
		if got := newRestoredSession(SessionInfo{ID: "s_1", Tool: legacy}); got.Tool != toolPi {
			t.Errorf("newRestoredSession(%q).Tool = %q, want %q", legacy, got.Tool, toolPi)
		}
	}
}

func TestPiSessionIDAndRestartArgs(t *testing.T) {
	if id, _ := assignPiSessionID([]string{"--model", "claude-opus-5-6"}); id != "" {
		t.Fatalf("assignPiSessionID unexpected id %q", id)
	}
	if id, _ := assignPiSessionID([]string{"--session-id", "pty-abc123"}); id != "pty-abc123" {
		t.Fatalf("assignPiSessionID = %q, want pty-abc123", id)
	}
	if got := launchedPiSessionID([]string{"--agent-dir", "/x", "--session-id", "pty-999"}); got != "pty-999" {
		t.Fatalf("launchedPiSessionID = %q, want pty-999", got)
	}
	got := buildRestartArgs(toolPi, []string{"--model", "claude-opus-5-6", "--continue", "--fork"}, "pty-999")
	want := []string{"--model", "claude-opus-5-6", "--session-id", "pty-999"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("buildRestartArgs = %q, want %q", got, want)
	}
	gotFallback := buildRestartArgs(toolPi, []string{"--model", "claude-opus-5-6"}, "")
	wantFallback := []string{"--model", "claude-opus-5-6", "--continue"}
	if !reflect.DeepEqual(gotFallback, wantFallback) {
		t.Fatalf("buildRestartArgs fallback = %q, want %q", gotFallback, wantFallback)
	}
}

func TestPiLauncherRequiredAndReaper(t *testing.T) {
	m := NewManager(nil, nil, ManagerOptions{})
	if _, _, _, err := m.prepareLaunch(toolPi, "/bin/pi", "/tmp", nil); !errors.Is(err, ErrToolNotFound) {
		t.Fatalf("pi without launcher: err=%v, want ErrToolNotFound", err)
	}
	m.SetToolLauncher(toolPi, func(req ToolLaunchRequest) (ToolLaunch, error) {
		return ToolLaunch{Path: "/w.sh", Args: []string{"--session-id", "pty-1"}}, nil
	})
	p, a, _, err := m.prepareLaunch(toolPi, "/bin/pi", "/work", []string{"--effort", "high"})
	if err != nil || p != "/w.sh" || !reflect.DeepEqual(a, []string{"--session-id", "pty-1"}) {
		t.Fatalf("prepareLaunch = (%q, %q, %v)", p, a, err)
	}

	var reapedDir, reapedID string
	m.SetToolReaper(toolPi, func(workDir, sid string) {
		reapedDir, reapedID = workDir, sid
	})
	m.reapTool(&Session{Tool: "gemini-api", WorkDir: "/work", ToolSessionID: "pty-1"})
	if reapedDir != "/work" || reapedID != "pty-1" {
		t.Fatalf("reapTool = (%q, %q)", reapedDir, reapedID)
	}
}
