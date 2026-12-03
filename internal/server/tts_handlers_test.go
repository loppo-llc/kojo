package server

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/loppo-llc/kojo/internal/auth"
)

func postTTSSynthesize(t *testing.T, srv *Server, agentID, body string, p auth.Principal) *httptest.ResponseRecorder {
	t.Helper()
	r := httptest.NewRequest(http.MethodPost, "/api/v1/agents/"+agentID+"/tts/synthesize?raw=1", bytes.NewBufferString(body))
	r.SetPathValue("id", agentID)
	r = authedRequest(r, p)
	rr := httptest.NewRecorder()
	srv.handleTTSSynthesize(rr, r)
	return rr
}

// TestTTSSynthesize_SelfWithTTSDisabled: the fixture agents have no TTS
// config. The agent itself (kojo-tts-speak) must get past the old
// tts_disabled gate; with no Gemini key anywhere the call then fails
// upstream instead of with 403.
func TestTTSSynthesize_SelfWithTTSDisabled(t *testing.T) {
	for _, env := range []string{"KOJO_GEMINI_API_KEY", "GEMINI_API_KEY", "GOOGLE_API_KEY", "GOOGLE_GENERATIVE_AI_API_KEY"} {
		t.Setenv(env, "")
	}
	srv, self, _, _ := newAttentionTestServer(t)
	rr := postTTSSynthesize(t, srv, self, `{"text":"<sigh> テスト","format":"wav"}`, auth.Principal{Role: auth.RoleAgent, AgentID: self})
	if rr.Code == http.StatusForbidden {
		t.Fatalf("self synthesis refused: %d %s", rr.Code, rr.Body.String())
	}
	if rr.Code != http.StatusBadGateway || !strings.Contains(rr.Body.String(), "tts_failed") {
		t.Errorf("status = %d body = %s, want 502 tts_failed without a key", rr.Code, rr.Body.String())
	}
}

func TestTTSSynthesize_OtherAgentForbidden(t *testing.T) {
	srv, self, other, _ := newAttentionTestServer(t)
	rr := postTTSSynthesize(t, srv, other, `{"text":"x"}`, auth.Principal{Role: auth.RoleAgent, AgentID: self})
	if rr.Code != http.StatusForbidden {
		t.Errorf("status = %d, want 403", rr.Code)
	}
}

func TestTTSSynthesize_RejectsBadOverrides(t *testing.T) {
	srv, self, _, _ := newAttentionTestServer(t)
	p := auth.Principal{Role: auth.RoleAgent, AgentID: self}
	for name, body := range map[string]string{
		"bad voice":      `{"text":"x","voice":"bad voice!"}`,
		"long style":     `{"text":"x","stylePrompt":"` + strings.Repeat("あ", 501) + `"}`,
		"empty text":     `{"text":"  "}`,
		"invalid format": `{"text":"x","format":"flac"}`,
	} {
		rr := postTTSSynthesize(t, srv, self, body, p)
		if rr.Code != http.StatusBadRequest {
			t.Errorf("%s: status = %d body = %s, want 400", name, rr.Code, rr.Body.String())
		}
	}
}
