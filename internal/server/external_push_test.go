package server

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/loppo-llc/kojo/internal/agent"
	"golang.org/x/crypto/nacl/box"
)

type capturedPushReq struct {
	Auth           string
	EventType      string
	IdempotencyKey string
	Payload        externalPushPayload
}

func TestExternalPushConfigCRUDAndValidation(t *testing.T) {
	srv, _, _ := newExternalTestServer(t)
	t.Cleanup(func() { srv.external.pusher.shutdown() })

	created := ownerCall(t, srv.handleCreateExternalAgent, "POST", `{"name":"Anie"}`, nil)
	id := created["id"].(string)
	if created["push"] != nil {
		t.Fatalf("expected nil push on fresh agent, got %v", created["push"])
	}

	// Validation errors
	badCases := []string{
		`{"kind":"unknown","webhookUrl":"https://example.com/hook"}`,
		`{"webhookUrl":"ftp://example.com/hook"}`,
		`{"webhookUrl":"not-a-url"}`,
		`{"webhookUrl":"https://example.com/hook","debounceSec":999}`,
		`{"webhookUrl":"https://example.com/hook","minIntervalSec":9999}`,
		`{"webhookUrl":"https://example.com/hook","maxPerHour":0}`,
		`{"webhookUrl":"https://example.com/hook","bearerToken":"bad\ntoken"}`,
	}
	for _, body := range badCases {
		if rr := extCall(t, srv.handlePutExternalPush, "PUT", "/x", body, map[string]string{"id": id}); rr.Code != http.StatusBadRequest {
			t.Fatalf("body %s: status = %d, want 400 (%s)", body, rr.Code, rr.Body.String())
		}
	}

	// Save config + bearer token
	out := ownerCall(t, srv.handlePutExternalPush, "PUT", `{
		"enabled": true,
		"kind": "webhook",
		"webhookUrl": "https://hooks.example.test/routine",
		"bearerToken": "secret-tok-1",
		"onlyWhenOffline": true,
		"onlyWhenMentioned": true,
		"debounceSec": 7,
		"minIntervalSec": 15,
		"maxPerHour": 40
	}`, map[string]string{"id": id})
	rawOut, _ := json.Marshal(out)
	if strings.Contains(string(rawOut), "secret-tok-1") {
		t.Fatalf("bearer token leaked in API response: %s", rawOut)
	}
	push := out["push"].(map[string]any)
	if push["enabled"] != true || push["kind"] != "webhook" || push["hasBearerToken"] != true ||
		push["onlyWhenOffline"] != true || push["onlyWhenMentioned"] != true ||
		int(push["debounceSec"].(float64)) != 7 || int(push["minIntervalSec"].(float64)) != 15 ||
		int(push["maxPerHour"].(float64)) != 40 {
		t.Fatalf("unexpected push view: %+v", push)
	}

	// Omitting bearerToken preserves the stored secret
	out = ownerCall(t, srv.handlePutExternalPush, "PUT", `{
		"webhookUrl": "https://hooks.example.test/routine-2",
		"debounceSec": 3
	}`, map[string]string{"id": id})
	push = out["push"].(map[string]any)
	if push["hasBearerToken"] != true || push["webhookUrl"] != "https://hooks.example.test/routine-2" {
		t.Fatalf("token not preserved: %+v", push)
	}
	tok, ok, err := srv.getExternalPushSecret(id, externalPushWebhookSecret)
	if err != nil || !ok || tok != "secret-tok-1" {
		t.Fatalf("stored token = %q ok=%v err=%v", tok, ok, err)
	}

	// Empty bearerToken clears the stored secret
	out = ownerCall(t, srv.handlePutExternalPush, "PUT", `{"bearerToken":""}`, map[string]string{"id": id})
	push = out["push"].(map[string]any)
	if push["hasBearerToken"] != false {
		t.Fatalf("token not cleared: %+v", push)
	}

	// Delete resets push config
	out = ownerCall(t, srv.handleDeleteExternalPush, "DELETE", "", map[string]string{"id": id})
	if out["push"] != nil {
		t.Fatalf("expected push cleared, got %v", out["push"])
	}
}

func TestExternalPushWebhookDeliveryBatchAndHeaders(t *testing.T) {
	srv, _, g, id, _ := pairedExternal(t)
	t.Cleanup(func() { srv.external.pusher.shutdown() })
	srv.SetExternalBaseURL("http://kojo.tailnet.ts.net:8082")

	var mu sync.Mutex
	var got []capturedPushReq
	received := make(chan struct{}, 4)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var p externalPushPayload
		if err := json.NewDecoder(r.Body).Decode(&p); err != nil {
			t.Errorf("decode payload: %v", err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		mu.Lock()
		got = append(got, capturedPushReq{
			Auth:           r.Header.Get("Authorization"),
			EventType:      r.Header.Get("X-Event-Type"),
			IdempotencyKey: r.Header.Get("Idempotency-Key"),
			Payload:        p,
		})
		mu.Unlock()
		w.WriteHeader(http.StatusAccepted)
		select {
		case received <- struct{}{}:
		default:
		}
	}))
	defer hookSrv.Close()

	ownerCall(t, srv.handlePutExternalPush, "PUT", `{
		"enabled": true,
		"kind": "webhook",
		"webhookUrl": "`+hookSrv.URL+`",
		"bearerToken": "grok-hook-secret",
		"onlyWhenOffline": true,
		"onlyWhenMentioned": false,
		"debounceSec": 1,
		"minIntervalSec": 0,
		"maxPerHour": 60
	}`, map[string]string{"id": id})

	// Enqueue two rapid messages via real GroupDM PostUserMessage so the
	// full groupdm -> ExternalBridge -> externalPusher path is exercised.
	if _, err := srv.groupdms.PostUserMessage(context.Background(), g.ID, "first ping", nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := srv.groupdms.PostUserMessage(context.Background(), g.ID, "@Bot A check this", nil, false); err != nil {
		t.Fatal(err)
	}

	select {
	case <-received:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for webhook delivery")
	}

	// Brief settle to make sure no duplicate second delivery fires.
	time.Sleep(150 * time.Millisecond)

	mu.Lock()
	defer mu.Unlock()
	if len(got) != 1 {
		t.Fatalf("got %d deliveries, want 1", len(got))
	}
	req := got[0]
	if req.Auth != "Bearer grok-hook-secret" {
		t.Fatalf("auth = %q", req.Auth)
	}
	if req.EventType != "kojo.group_message" {
		t.Fatalf("event type = %q", req.EventType)
	}
	if !strings.HasPrefix(req.IdempotencyKey, "xpush_") || req.IdempotencyKey != req.Payload.DeliveryID {
		t.Fatalf("idempotency key mismatch: %q vs %q", req.IdempotencyKey, req.Payload.DeliveryID)
	}
	if req.Payload.Event != "group_message" || req.Payload.MessageCount != 2 || !req.Payload.Mentioned {
		t.Fatalf("unexpected payload: %+v", req.Payload)
	}
	if req.Payload.KojoURL != "http://kojo.tailnet.ts.net:8082" || len(req.Payload.Groups) != 1 || len(req.Payload.Groups[0].Messages) != 2 {
		t.Fatalf("unexpected groups: %+v", req.Payload)
	}
	if !strings.Contains(req.Payload.Text, "first ping") || !strings.Contains(req.Payload.Text, "@Bot A check this") {
		t.Fatalf("text missing content: %q", req.Payload.Text)
	}

	st := srv.external.pusher.status(id)
	if st.LastStatus != http.StatusAccepted || st.LastError != "" || st.LastSuccessAt == 0 || st.SentLastHour != 1 {
		t.Fatalf("unexpected push status: %+v", st)
	}
}

func TestExternalPushTriggerFilters(t *testing.T) {
	srv, _, g, id, _ := pairedExternal(t)
	t.Cleanup(func() { srv.external.pusher.shutdown() })

	var hits atomic.Int32
	received := make(chan struct{}, 4)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
		select {
		case received <- struct{}{}:
		default:
		}
	}))
	defer hookSrv.Close()

	ownerCall(t, srv.handlePutExternalPush, "PUT", `{
		"enabled": true,
		"webhookUrl": "`+hookSrv.URL+`",
		"onlyWhenOffline": true,
		"onlyWhenMentioned": true,
		"debounceSec": 0,
		"minIntervalSec": 0,
		"maxPerHour": 60
	}`, map[string]string{"id": id})

	// 1) Non-mentioned while offline -> ignored
	srv.enqueueExternalPush(id, agent.ExternalEvent{
		Type:    agent.ExternalEventMessage,
		GroupID: g.ID,
		Message: &agent.GroupMessage{ID: "gm_1", AgentID: "user", Content: "no mention"},
	})
	time.Sleep(100 * time.Millisecond)
	if hits.Load() != 0 {
		t.Fatalf("non-mentioned triggered push: %d", hits.Load())
	}

	// 2) Mentioned while online -> ignored
	st, ok := srv.external.hub.subscribe(id)
	if !ok {
		t.Fatal("subscribe failed")
	}
	srv.enqueueExternalPush(id, agent.ExternalEvent{
		Type:      agent.ExternalEventMessage,
		GroupID:   g.ID,
		Mentioned: true,
		Message:   &agent.GroupMessage{ID: "gm_2", AgentID: "user", Content: "@Bot A while online"},
	})
	time.Sleep(100 * time.Millisecond)
	if hits.Load() != 0 {
		t.Fatalf("online agent triggered push: %d", hits.Load())
	}
	srv.external.hub.unsubscribe(id, st)

	// 3) Mentioned while offline -> delivered
	srv.enqueueExternalPush(id, agent.ExternalEvent{
		Type:      agent.ExternalEventMessage,
		GroupID:   g.ID,
		Mentioned: true,
		Message:   &agent.GroupMessage{ID: "gm_3", AgentID: "user", Content: "@Bot A wake up"},
	})
	select {
	case <-received:
	case <-time.After(3 * time.Second):
		t.Fatal("expected push delivery")
	}
	if hits.Load() != 1 {
		t.Fatalf("hits = %d, want 1", hits.Load())
	}

	// 4) Non-mentioned in a 2-member (Direct) room while offline -> delivered
	srv.enqueueExternalPush(id, agent.ExternalEvent{
		Type:    agent.ExternalEventMessage,
		GroupID: g.ID,
		Direct:  true,
		Message: &agent.GroupMessage{ID: "gm_4", AgentID: "user", Content: "direct room message without mention"},
	})
	select {
	case <-received:
	case <-time.After(3 * time.Second):
		t.Fatal("expected push delivery for Direct room without mention")
	}
	if hits.Load() != 2 {
		t.Fatalf("hits = %d, want 2", hits.Load())
	}

	// 5) Direct room while online -> still respects onlyWhenOffline
	st2, ok := srv.external.hub.subscribe(id)
	if !ok {
		t.Fatal("subscribe failed")
	}
	srv.enqueueExternalPush(id, agent.ExternalEvent{
		Type:    agent.ExternalEventMessage,
		GroupID: g.ID,
		Direct:  true,
		Message: &agent.GroupMessage{ID: "gm_5", AgentID: "user", Content: "direct while online"},
	})
	time.Sleep(100 * time.Millisecond)
	if hits.Load() != 2 {
		t.Fatalf("online agent triggered direct push: %d", hits.Load())
	}
	srv.external.hub.unsubscribe(id, st2)
}

func TestExternalPushRetryAndRateLimit(t *testing.T) {
	srv, _, g, id, _ := pairedExternal(t)
	t.Cleanup(func() { srv.external.pusher.shutdown() })
	srv.external.pusher.retryDelay = 20 * time.Millisecond

	var mu sync.Mutex
	var keys []string
	var calls atomic.Int32
	done := make(chan struct{}, 4)
	hookSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		mu.Lock()
		keys = append(keys, r.Header.Get("Idempotency-Key"))
		mu.Unlock()
		if n == 1 {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("temporary failure"))
			return
		}
		w.WriteHeader(http.StatusOK)
		select {
		case done <- struct{}{}:
		default:
		}
	}))
	defer hookSrv.Close()

	ownerCall(t, srv.handlePutExternalPush, "PUT", `{
		"enabled": true,
		"webhookUrl": "`+hookSrv.URL+`",
		"onlyWhenOffline": false,
		"onlyWhenMentioned": false,
		"debounceSec": 0,
		"minIntervalSec": 0,
		"maxPerHour": 1
	}`, map[string]string{"id": id})

	// First message: fails with 500 then succeeds on retry with same Idempotency-Key.
	srv.enqueueExternalPush(id, agent.ExternalEvent{
		Type:    agent.ExternalEventMessage,
		GroupID: g.ID,
		Message: &agent.GroupMessage{ID: "gm_1", AgentID: "user", Content: "ping 1"},
	})
	select {
	case <-done:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for retried delivery")
	}
	// Wait for flush goroutine to record status
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if srv.external.pusher.status(id).SentLastHour == 1 {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	mu.Lock()
	if len(keys) != 2 || keys[0] == "" || keys[0] != keys[1] {
		mu.Unlock()
		t.Fatalf("expected identical idempotency key across retry, got %v", keys)
	}
	mu.Unlock()

	// Second message exceeds maxPerHour=1 -> skipped without hitting webhook.
	srv.enqueueExternalPush(id, agent.ExternalEvent{
		Type:    agent.ExternalEventMessage,
		GroupID: g.ID,
		Message: &agent.GroupMessage{ID: "gm_2", AgentID: "user", Content: "ping 2"},
	})
	deadline = time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if strings.Contains(srv.external.pusher.status(id).LastError, "rate limit") {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}
	if !strings.Contains(srv.external.pusher.status(id).LastError, "rate limit") {
		t.Fatalf("expected hourly rate limit error, got %+v", srv.external.pusher.status(id))
	}
	if calls.Load() != 2 {
		t.Fatalf("rate-limited message hit webhook: calls = %d", calls.Load())
	}
}

func TestExternalPushTestEndpointAndRedirectBlocked(t *testing.T) {
	srv, _, _ := newExternalTestServer(t)
	t.Cleanup(func() { srv.external.pusher.shutdown() })

	created := ownerCall(t, srv.handleCreateExternalAgent, "POST", `{"name":"Meta"}`, nil)
	id := created["id"].(string)

	// Unconfigured test returns 400
	if rr := extCall(t, srv.handleTestExternalPush, "POST", "/x", "", map[string]string{"id": id}); rr.Code != http.StatusBadRequest {
		t.Fatalf("unconfigured test = %d", rr.Code)
	}

	var gotEventType string
	var gotPayload externalPushPayload
	okSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotEventType = r.Header.Get("X-Event-Type")
		_ = json.NewDecoder(r.Body).Decode(&gotPayload)
		w.WriteHeader(http.StatusOK)
	}))
	defer okSrv.Close()

	ownerCall(t, srv.handlePutExternalPush, "PUT", `{
		"enabled": false,
		"webhookUrl": "`+okSrv.URL+`"
	}`, map[string]string{"id": id})

	res := ownerCall(t, srv.handleTestExternalPush, "POST", "", map[string]string{"id": id})
	if res["ok"] != true || int(res["status"].(float64)) != http.StatusOK {
		t.Fatalf("test push result: %+v", res)
	}
	if gotEventType != "kojo.test" || gotPayload.Event != "test" {
		t.Fatalf("unexpected test payload: eventType=%q payload=%+v", gotEventType, gotPayload)
	}

	// Redirect must not be followed
	var followed atomic.Bool
	target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed.Store(true)
		w.WriteHeader(http.StatusOK)
	}))
	defer target.Close()
	redir := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Redirect(w, r, target.URL, http.StatusFound)
	}))
	defer redir.Close()

	ownerCall(t, srv.handlePutExternalPush, "PUT", `{"webhookUrl":"`+redir.URL+`"}`, map[string]string{"id": id})
	res = ownerCall(t, srv.handleTestExternalPush, "POST", "", map[string]string{"id": id})
	if res["ok"] != false || int(res["status"].(float64)) != http.StatusFound {
		t.Fatalf("redirect test result: %+v", res)
	}
	if followed.Load() {
		t.Fatal("webhook client followed redirect")
	}

	// Deleting external agent cleans up push secret
	ownerCall(t, srv.handlePutExternalPush, "PUT", `{"bearerToken":"cleanup-secret"}`, map[string]string{"id": id})
	if rr := extCall(t, srv.handleDeleteExternalAgent, "DELETE", "/x", "", map[string]string{"id": id}); rr.Code != http.StatusNoContent {
		t.Fatalf("delete agent = %d", rr.Code)
	}
	if _, ok, _ := srv.getExternalPushSecret(id, externalPushWebhookSecret); ok {
		t.Fatal("push secret survived agent deletion")
	}
}

func TestExternalPushMuseLinkConfigValidationAndRotation(t *testing.T) {
	srv, _, _ := newExternalTestServer(t)
	t.Cleanup(func() { srv.external.pusher.shutdown() })

	created := ownerCall(t, srv.handleCreateExternalAgent, "POST", `{"name":"Meta"}`, nil)
	id := created["id"].(string)

	const (
		validNode    = "homelink-a1b2c3"
		validSDK     = "mgst_AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA0"
		validRefresh = "hatch_refresh:init-refresh-123"
		validSession = "11111111-2222-3333-4444-555555555555"
	)

	// Invalid Muse Link inputs
	for _, body := range []string{
		`{"kind":"muse_link","museNodeId":"bad","museSessionId":"` + validSession + `"}`,
		`{"kind":"muse_link","museNodeId":"` + validNode + `","museSessionId":"bad/id"}`,
		`{"kind":"muse_link","museNodeId":"` + validNode + `","museSessionId":"` + validSession + `","museSdkToken":"not-mgst"}`,
		`{"kind":"muse_link","museNodeId":"` + validNode + `","museSessionId":"` + validSession + `","museRefreshToken":"bad token"}`,
	} {
		if rr := extCall(t, srv.handlePutExternalPush, "PUT", "/x", body, map[string]string{"id": id}); rr.Code != http.StatusBadRequest {
			t.Fatalf("body %s: status = %d, want 400", body, rr.Code)
		}
	}

	// Save valid Muse Link config and secrets
	out := ownerCall(t, srv.handlePutExternalPush, "PUT", `{
		"enabled": true,
		"kind": "muse_link",
		"museNodeId": "`+validNode+`",
		"museSessionId": "`+validSession+`",
		"museVmId": "vm-1",
		"museSdkToken": "`+validSDK+`",
		"museRefreshToken": "`+validRefresh+`"
	}`, map[string]string{"id": id})

	rawOut, _ := json.Marshal(out)
	if strings.Contains(string(rawOut), validSDK) || strings.Contains(string(rawOut), validRefresh) {
		t.Fatalf("muse secrets leaked in API response: %s", rawOut)
	}
	push := out["push"].(map[string]any)
	if push["kind"] != "muse_link" || push["museNodeId"] != validNode || push["museSessionId"] != validSession ||
		push["museVmId"] != "vm-1" || push["hasMuseSdkToken"] != true || push["hasMuseRefreshToken"] != true {
		t.Fatalf("unexpected muse_link view: %+v", push)
	}

	// Test endpoint hits mock api.muse.ai: refresh rotates token, then fetch_vms fails -> rotated refresh token is still persisted!
	apiSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/device_token/refresh":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token":  "new-access-tok",
				"refresh_token": "hatch_refresh:rotated-refresh-456",
			})
		case "/fetch_vms":
			_ = json.NewEncoder(w).Encode(map[string]any{"vm_list": []any{}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer apiSrv.Close()
	srv.external.pusher.museClient.APIBase = apiSrv.URL

	res := ownerCall(t, srv.handleTestExternalPush, "POST", "", map[string]string{"id": id})
	if res["ok"] != false || !strings.Contains(res["error"].(string), "no leased Muse VM") {
		t.Fatalf("unexpected test result: %+v", res)
	}
	gotRefresh, ok, err := srv.getExternalPushSecret(id, externalPushMuseRefreshSecret)
	if err != nil || !ok || gotRefresh != "hatch_refresh:rotated-refresh-456" {
		t.Fatalf("rotated refresh token not persisted: %q ok=%v err=%v", gotRefresh, ok, err)
	}
	gotAccess, ok, err := srv.getExternalPushSecret(id, externalPushMuseAccessSecret)
	if err != nil || !ok || !strings.Contains(gotAccess, "new-access-tok") {
		t.Fatalf("access token cache not persisted: %q ok=%v err=%v", gotAccess, ok, err)
	}

	// Clearing refresh token also drops access token cache
	ownerCall(t, srv.handlePutExternalPush, "PUT", `{"kind":"muse_link","museRefreshToken":""}`, map[string]string{"id": id})
	if _, ok, _ := srv.getExternalPushSecret(id, externalPushMuseRefreshSecret); ok {
		t.Fatal("refresh token not cleared")
	}
	if _, ok, _ := srv.getExternalPushSecret(id, externalPushMuseAccessSecret); ok {
		t.Fatal("access token cache not cleared when refresh token cleared")
	}
}

func TestExternalPushMusePairFlowAndURLSession(t *testing.T) {
	srv, _, _ := newExternalTestServer(t)
	t.Cleanup(func() { srv.external.pusher.shutdown() })

	created := ownerCall(t, srv.handleCreateExternalAgent, "POST", `{"name":"MetaPair"}`, nil)
	id := created["id"].(string)

	pub, _, err := box.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	validSDK := "mgst_" + strings.Repeat("c", 42) + "A"

	var wrongPwdOnce atomic.Bool
	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/native/restart":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"csrf_token": "csrf-1",
				"flow_state": "started",
				"password_encryption": map[string]any{
					"key_id":     3,
					"public_key": hex.EncodeToString(pub[:]),
				},
			})
		case "/api/auth/native/send-otp":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"registration_state": "password_required",
			})
		case "/api/auth/native/confirm-password":
			if !wrongPwdOnce.Swap(true) {
				w.WriteHeader(http.StatusUnauthorized)
				_ = json.NewEncoder(w).Encode(map[string]any{
					"type":       "invalid_credentials",
					"csrf_token": "csrf-2",
				})
				return
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"two_factor_required": true,
				"two_factor_methods": []map[string]any{
					{"method_id": "m-totp", "method_type": "TOTP"},
				},
			})
		case "/api/auth/native/two-factor":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"auth_meta_session": map[string]any{
					"frl_access_token": "frl-token-1",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer webSrv.Close()

	hatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/hatch/login":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "hatch-acc-1",
				"abra_user_id": "user-1",
			})
		case "/hatch/device_token/mint":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"payload": map[string]any{
					"access_token":  "minted-access-1",
					"refresh_token": "hatch_refresh:minted-refresh-1",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer hatchSrv.Close()

	srv.external.pusher.museClient.WebBase = webSrv.URL
	srv.external.pusher.museClient.HatchBase = hatchSrv.URL

	// Missing sdkToken before any token is saved -> 400
	if rr := extCall(t, srv.handleStartMusePair, "POST", "/x", `{"contact":"u@example.com"}`, map[string]string{"id": id}); rr.Code != http.StatusBadRequest {
		t.Fatalf("expected 400 when sdkToken missing, got %d: %s", rr.Code, rr.Body.String())
	}

	// Start pairing with SDK token and auto-generated nodeId
	startBody, _ := json.Marshal(map[string]any{
		"sdkToken": validSDK,
		"contact":  "u@example.com",
		"region":   "JP",
	})
	started := ownerCall(t, srv.handleStartMusePair, "POST", string(startBody), map[string]string{"id": id})
	pairID, _ := started["pairId"].(string)
	nodeID, _ := started["nodeId"].(string)
	if pairID == "" || !strings.HasPrefix(nodeID, "kojo-") || started["stage"] != "password" {
		t.Fatalf("unexpected start response: %+v", started)
	}

	// Wrong password returns upstream issue without destroying session
	badStepBody, _ := json.Marshal(map[string]any{
		"pairId": pairID,
		"action": "password",
		"value":  "wrong",
	})
	badStep := ownerCall(t, srv.handleStepMusePair, "POST", string(badStepBody), map[string]string{"id": id})
	issue, _ := badStep["issue"].(map[string]any)
	if badStep["stage"] != "password" || issue == nil || issue["kind"] != "upstream" || issue["type"] != "invalid_credentials" {
		t.Fatalf("expected retryable upstream error, got %+v", badStep)
	}

	// Retry with right password -> transitions to two_factor
	pwdStepBody, _ := json.Marshal(map[string]any{
		"pairId": pairID,
		"action": "password",
		"value":  "correct",
	})
	tfStep := ownerCall(t, srv.handleStepMusePair, "POST", string(pwdStepBody), map[string]string{"id": id})
	if tfStep["stage"] != "two_factor" || tfStep["selectedMethod"] != "m-totp" {
		t.Fatalf("expected two_factor stage, got %+v", tfStep)
	}

	// Complete 2FA without sessionId -> saved disabled, credentials encrypted
	doneBody, _ := json.Marshal(map[string]any{
		"pairId": pairID,
		"action": "two_factor",
		"value":  "654321",
	})
	done := ownerCall(t, srv.handleStepMusePair, "POST", string(doneBody), map[string]string{"id": id})
	if done["stage"] != "done" || done["nodeId"] != nodeID {
		t.Fatalf("unexpected done response: %+v", done)
	}
	agentView, _ := done["agent"].(map[string]any)
	pushView, _ := agentView["push"].(map[string]any)
	if pushView["kind"] != "muse_link" || pushView["enabled"] != false ||
		pushView["museNodeId"] != nodeID || pushView["hasMuseSdkToken"] != true || pushView["hasMuseRefreshToken"] != true {
		t.Fatalf("unexpected saved push view: %+v", pushView)
	}

	// Secrets persisted cleanly
	gotRefresh, ok, err := srv.getExternalPushSecret(id, externalPushMuseRefreshSecret)
	if err != nil || !ok || gotRefresh != "hatch_refresh:minted-refresh-1" {
		t.Fatalf("refresh secret = %q ok=%v err=%v", gotRefresh, ok, err)
	}
	gotAccess, ok, err := srv.getExternalPushSecret(id, externalPushMuseAccessSecret)
	if err != nil || !ok || !strings.Contains(gotAccess, "minted-access-1") {
		t.Fatalf("access secret = %q ok=%v err=%v", gotAccess, ok, err)
	}

	// Session is deleted after completion -> 410 Gone
	if rr := extCall(t, srv.handleStepMusePair, "POST", "/x", string(doneBody), map[string]string{"id": id}); rr.Code != http.StatusGone {
		t.Fatalf("expected 410 after completion, got %d", rr.Code)
	}

	// PUT /push accepts a full Muse side chat URL and normalizes it
	putOut := ownerCall(t, srv.handlePutExternalPush, "PUT", `{
		"kind": "muse_link",
		"enabled": true,
		"museSessionId": "https://muse.ai/chat/side-chat-abc123?tab=1"
	}`, map[string]string{"id": id})
	putPush := putOut["push"].(map[string]any)
	if putPush["museSessionId"] != "side-chat-abc123" || putPush["enabled"] != true {
		t.Fatalf("URL session normalization failed: %+v", putPush)
	}

	// Re-pair without passing sdkToken reuses saved SDK token, and cancel removes session
	reStart := ownerCall(t, srv.handleStartMusePair, "POST", `{"contact":"u@example.com"}`, map[string]string{"id": id})
	rePairID, _ := reStart["pairId"].(string)
	if rePairID == "" {
		t.Fatalf("re-pair failed: %+v", reStart)
	}
	if rr := extCall(t, srv.handleCancelMusePair, "DELETE", "/x", "", map[string]string{"id": id, "pairId": rePairID}); rr.Code != http.StatusNoContent {
		t.Fatalf("cancel returned %d", rr.Code)
	}
	cancelCheck, _ := json.Marshal(map[string]any{"pairId": rePairID, "action": "password", "value": "x"})
	if rr := extCall(t, srv.handleStepMusePair, "POST", "/x", string(cancelCheck), map[string]string{"id": id}); rr.Code != http.StatusGone {
		t.Fatalf("expected 410 after cancel, got %d", rr.Code)
	}
}
