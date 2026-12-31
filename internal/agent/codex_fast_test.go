package agent

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"
)

func TestUsesCodexFast(t *testing.T) {
	cases := []struct {
		name string
		a    *Agent
		want bool
	}{
		{"nil agent", nil, false},
		{"codex default off", &Agent{Tool: ToolCodex}, false},
		{"codex on", &Agent{Tool: ToolCodex, CodexFast: true}, true},
		{"custom-codex ignored", &Agent{Tool: ToolCustomCodex, CodexFast: true}, false},
		{"claude ignored", &Agent{Tool: ToolClaude, CodexFast: true}, false},
	}
	for _, tc := range cases {
		if got := tc.a.UsesCodexFast(); got != tc.want {
			t.Errorf("%s: UsesCodexFast() = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestCodexServiceTierParam(t *testing.T) {
	cases := []struct {
		name    string
		fast    bool
		prev    string
		wantSet bool
		wantVal any
	}{
		{"fast on fresh", true, "", true, codexFastServiceTier},
		{"fast on already fast", true, codexFastServiceTier, true, codexFastServiceTier},
		{"off after kojo fast resets", false, codexFastServiceTier, true, nil},
		{"off untouched leaves CLI default", false, "", false, nil},
		{"off ignores unknown prev", false, "flex", false, nil},
	}
	for _, tc := range cases {
		v, ok := codexServiceTierParam(tc.fast, tc.prev)
		if ok != tc.wantSet || v != tc.wantVal {
			t.Errorf("%s: got (%v, %v), want (%v, %v)", tc.name, v, ok, tc.wantVal, tc.wantSet)
		}
	}
}

func TestCodexFastUpdateIsHolderOnly(t *testing.T) {
	on := true
	if (&AgentUpdateConfig{CodexFast: &on}).HubLocalOnly() {
		t.Fatal("codexFast PATCH must be holder-only")
	}
	if IsHubLocalSafePatchKey("codexfast") {
		t.Fatal("codexfast must not be hub-local-safe")
	}
}

func TestCodexFastPersistsInSettingsJSON(t *testing.T) {
	b, err := json.Marshal(&Agent{ID: "ag_x", Tool: ToolCodex, CodexFast: true})
	if err != nil {
		t.Fatal(err)
	}
	var back Agent
	if err := json.Unmarshal(b, &back); err != nil {
		t.Fatal(err)
	}
	if !back.CodexFast {
		t.Fatalf("codexFast round-trip lost: %s", b)
	}
	b, _ = json.Marshal(&Agent{ID: "ag_y", Tool: ToolCodex})
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if _, ok := m["codexFast"]; ok {
		t.Fatalf("false codexFast must be omitted: %s", b)
	}
}

func TestSanitizeCodexServiceTier(t *testing.T) {
	for in, want := range map[string]string{"": "", "priority": "priority", "flex": "", "../x": ""} {
		if got := sanitizeCodexServiceTier(in); got != want {
			t.Errorf("sanitizeCodexServiceTier(%q) = %q, want %q", in, got, want)
		}
	}
}

// TestCodexChatServiceTierLifecycle drives the real backend against the
// app-server fixture: Fast on a fresh thread, Fast kept on resume, reset to
// the standard tier (explicit null) when turned off, then left alone.
func TestCodexChatServiceTierLifecycle(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("fixture launcher uses POSIX shell")
	}
	id, _ := setupCodexTransferTest(t)
	dir := t.TempDir()
	state := filepath.Join(dir, "state")
	calls := filepath.Join(dir, "calls")
	if err := os.WriteFile(state, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	script := fmt.Sprintf("#!/bin/sh\nexec %q -test.run=^TestGoalRPCProcess$ -- goal-rpc-fixture %q %q\n", exe, state, calls)
	if err := os.WriteFile(filepath.Join(dir, "codex"), []byte(script), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	steps := []struct {
		fast       bool
		wantMethod string
		wantSet    bool
		wantVal    any
		wantRef    string
	}{
		{true, "thread/start", true, codexFastServiceTier, codexFastServiceTier},
		{true, "thread/resume", true, codexFastServiceTier, codexFastServiceTier},
		{false, "thread/resume", true, nil, ""},
		{false, "thread/resume", false, nil, ""},
	}
	for i, st := range steps {
		_ = os.Remove(calls)
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		ev, err := NewCodexBackend(slog.Default()).Chat(ctx, &Agent{ID: id, Tool: ToolCodex, CodexFast: st.fast}, "hello", "", ChatOptions{})
		if err != nil {
			cancel()
			t.Fatalf("step %d: %v", i, err)
		}
		for e := range ev {
			if e.Type == "error" {
				t.Fatalf("step %d: backend error: %s", i, e.ErrorMessage)
			}
		}
		cancel()
		log, err := os.ReadFile(calls)
		if err != nil {
			t.Fatal(err)
		}
		var params map[string]any
		sc := bufio.NewScanner(bytes.NewReader(log))
		sc.Buffer(make([]byte, 1<<20), 1<<24)
		for sc.Scan() {
			var q struct {
				Method string         `json:"method"`
				Params map[string]any `json:"params"`
			}
			if json.Unmarshal(sc.Bytes(), &q) == nil && (q.Method == "thread/start" || q.Method == "thread/resume") {
				if q.Method != st.wantMethod {
					t.Fatalf("step %d: method %s, want %s", i, q.Method, st.wantMethod)
				}
				params = q.Params
			}
		}
		if params == nil {
			t.Fatalf("step %d: no %s call:\n%s", i, st.wantMethod, log)
		}
		v, ok := params["serviceTier"]
		if ok != st.wantSet || v != st.wantVal {
			t.Errorf("step %d: serviceTier = (%v, present=%v), want (%v, present=%v)", i, v, ok, st.wantVal, st.wantSet)
		}
		ref, err := readCodexThreadRef(id, "")
		if err != nil || ref == nil {
			t.Fatalf("step %d: read ref: %v", i, err)
		}
		if ref.ServiceTier != st.wantRef {
			t.Errorf("step %d: ref.ServiceTier = %q, want %q", i, ref.ServiceTier, st.wantRef)
		}
	}
}

// TestCodexSessionTransferCarriesServiceTier: the Fast marker survives a
// device switch (so the target can still reset it) and a peer cannot plant
// an arbitrary value in the target's ref.
func TestCodexSessionTransferCarriesServiceTier(t *testing.T) {
	agentID, codexRoot := setupCodexTransferTest(t)
	threadID := "019e7cc9-dd5e-7971-b654-7840c683879e"
	rel := filepath.Join("sessions", "2026", "05", "31", "rollout-2026-05-31T00-00-00-"+threadID+".jsonl")
	rolloutPath := filepath.Join(codexRoot, rel)
	if err := os.MkdirAll(filepath.Dir(rolloutPath), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(rolloutPath, []byte(`{"type":"session_meta"}`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	writeCodexThreadRef(agentID, "", codexThreadRef{ThreadID: threadID, RolloutPath: rolloutPath, ServiceTier: codexFastServiceTier}, slog.Default())
	got, _, err := ReadCodexSessionFiles(agentID)
	if err != nil || got == nil || len(got.Threads) != 1 {
		t.Fatalf("ReadCodexSessionFiles: %v %v", got, err)
	}
	if got.Threads[0].ServiceTier != codexFastServiceTier {
		t.Fatalf("exported ServiceTier = %q", got.Threads[0].ServiceTier)
	}

	for in, want := range map[string]string{codexFastServiceTier: codexFastServiceTier, "flex": ""} {
		target, _ := setupCodexTransferTest(t)
		th := got.Threads[0]
		th.ServiceTier = in
		commit, _, err := StageCodexSession(target, &CodexSessionTransfer{Threads: []CodexThreadTransfer{th}})
		if err != nil {
			t.Fatalf("StageCodexSession(%q): %v", in, err)
		}
		commit()
		ref, err := readCodexThreadRef(target, "")
		if err != nil || ref == nil {
			t.Fatalf("read staged ref: %v", err)
		}
		if ref.ServiceTier != want {
			t.Errorf("staged ServiceTier for %q = %q, want %q", in, ref.ServiceTier, want)
		}
	}
}
