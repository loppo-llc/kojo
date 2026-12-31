package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/loppo-llc/kojo/internal/auth"
	"github.com/loppo-llc/kojo/internal/store"
)

func TestPeerAgentSyncSkipsObsoleteOpenCodeSessionWithNotice(t *testing.T) {
	srv := newSTTTestServer(t)

	now := time.Now().UTC().Unix()
	payload := map[string]any{
		"source_device_id": "dev_old_peer",
		"op_id":            "op_obsolete_oc_1",
		"agent": &store.AgentRecord{
			ID:   "ag_oc_legacy",
			Name: "LegacyGemini",
			Settings: map[string]any{
				"tool":  "gemini-api",
				"model": "gemini-4-argon",
			},
			CreatedAt: now,
			UpdatedAt: now,
		},
		"opencode_session": map[string]any{
			"refs":  []map[string]any{{"session_id": "ses_0123456789abAAAAAAAAAAAAAA"}},
			"files": []map[string]any{{"rel_path": "ses_0123456789abAAAAAAAAAAAAAA.json", "content_b64": "e30="}},
		},
	}
	body, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/v1/peers/agent-sync", bytes.NewReader(body))
	req = authedRequest(req, auth.Principal{Role: auth.RoleOwner})
	rr := httptest.NewRecorder()
	srv.handlePeerAgentSync(rr, req)

	if rr.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rr.Code, rr.Body.String())
	}

	rec, err := srv.agents.Store().GetAgent(context.Background(), "ag_oc_legacy")
	if err != nil {
		t.Fatalf("GetAgent from store: %v", err)
	}
	rawSkips, err := json.Marshal(rec.Settings["lastTransferSkips"])
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(rawSkips, []byte("obsolete_opencode_format")) || !bytes.Contains(rawSkips, []byte("opencode_session")) {
		t.Fatalf("expected obsolete_opencode_format skip in settings, got %s (all settings=%+v)", string(rawSkips), rec.Settings)
	}
}
