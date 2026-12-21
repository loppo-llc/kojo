package muselink

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"golang.org/x/crypto/blake2b"
	"golang.org/x/crypto/nacl/box"
)

func TestEncryptWebPassword_FormatAndDecrypt(t *testing.T) {
	pub, priv, err := box.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	now := time.Unix(1797900000, 0)
	password := "s3cr3t-p@ssw0rd-日本語"

	for _, tc := range []struct {
		name   string
		pubEnc string
	}{
		{"hex", hex.EncodeToString(pub[:])},
		{"base64", base64.StdEncoding.EncodeToString(pub[:])},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, err := EncryptWebPassword(password, 42, tc.pubEnc, now)
			if err != nil {
				t.Fatalf("EncryptWebPassword: %v", err)
			}
			parts := strings.SplitN(out, ":", 4)
			if len(parts) != 4 || parts[0] != "#PWD_BROWSER" || parts[1] != "5" || parts[2] != "1797900000" {
				t.Fatalf("unexpected header: %q", out)
			}
			env, err := base64.StdEncoding.DecodeString(parts[3])
			if err != nil {
				t.Fatalf("base64 decode: %v", err)
			}
			if len(env) < 4+80+16 {
				t.Fatalf("envelope too short: %d", len(env))
			}
			if env[0] != 1 || env[1] != 42 {
				t.Fatalf("unexpected version/keyId: %d/%d", env[0], env[1])
			}
			sealedLen := int(binary.LittleEndian.Uint16(env[2:4]))
			if sealedLen != 32+32+box.Overhead {
				t.Fatalf("sealedLen = %d, want %d", sealedLen, 32+32+box.Overhead)
			}
			sealed := env[4 : 4+sealedLen]
			tag := env[4+sealedLen : 4+sealedLen+16]
			ciphertext := env[4+sealedLen+16:]

			// Verify libsodium sealed-box nonce derivation: blake2b-24(epk || recipientPub).
			var epk [32]byte
			copy(epk[:], sealed[:32])
			h, err := blake2b.New(24, nil)
			if err != nil {
				t.Fatalf("blake2b: %v", err)
			}
			h.Write(epk[:])
			h.Write(pub[:])
			var nonce [24]byte
			copy(nonce[:], h.Sum(nil))
			aesKey, ok := box.Open(nil, sealed[32:], &nonce, &epk, priv)
			if !ok || len(aesKey) != 32 {
				t.Fatalf("box.Open failed (ok=%v len=%d)", ok, len(aesKey))
			}

			block, err := aes.NewCipher(aesKey)
			if err != nil {
				t.Fatalf("aes: %v", err)
			}
			gcm, err := cipher.NewGCM(block)
			if err != nil {
				t.Fatalf("gcm: %v", err)
			}
			iv := make([]byte, 12)
			combined := append(append([]byte{}, ciphertext...), tag...)
			plain, err := gcm.Open(nil, iv, combined, []byte("1797900000"))
			if err != nil {
				t.Fatalf("gcm.Open: %v", err)
			}
			if string(plain) != password {
				t.Fatalf("decrypted password = %q, want %q", string(plain), password)
			}
		})
	}
}

func TestGenerateNodeID(t *testing.T) {
	id, err := GenerateNodeID("")
	if err != nil {
		t.Fatalf("GenerateNodeID: %v", err)
	}
	if !strings.HasPrefix(id, "kojo-") || !ValidateNodeID(id) {
		t.Fatalf("unexpected generated node id: %q", id)
	}
	if _, err := GenerateNodeID("bad_prefix"); err == nil {
		t.Fatal("expected error for invalid prefix")
	}
}

func TestNormalizeSessionID(t *testing.T) {
	cases := []struct {
		in   string
		want string
	}{
		{"abc-123-XYZ", "abc-123-XYZ"},
		{"  abc-123  ", "abc-123"},
		{"https://muse.ai/c/side-chat-99", "side-chat-99"},
		{"https://muse.ai/chat/abc-def-123?foo=bar", "abc-def-123"},
		{"https://muse.ai/?session_id=sess-42", "sess-42"},
		{"https://muse.ai/side-chat?sessionId=sess-77", "sess-77"},
		{"https://muse.ai/chat/", "https://muse.ai/chat/"},
	}
	for _, tc := range cases {
		if got := NormalizeSessionID(tc.in); got != tc.want {
			t.Errorf("NormalizeSessionID(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}
}

func TestWebLogin_PasswordAndTwoFactorFlow(t *testing.T) {
	pub, _, err := box.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatalf("GenerateKey: %v", err)
	}
	validSDK := "mgst_" + strings.Repeat("a", 42) + "A"

	var sawSendCode int
	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/native/restart":
			http.SetCookie(w, &http.Cookie{Name: "sid", Value: "cookie1"})
			_ = json.NewEncoder(w).Encode(map[string]any{
				"csrf_token": "csrf-1",
				"flow_state": "new",
			})
		case "/api/auth/native/start":
			if r.Header.Get("X-Hatch-CSRF-Token") != "csrf-1" {
				t.Errorf("missing csrf-1: %q", r.Header.Get("X-Hatch-CSRF-Token"))
			}
			if !strings.Contains(r.Header.Get("Cookie"), "sid=cookie1") {
				t.Errorf("missing cookie: %q", r.Header.Get("Cookie"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"csrf_token": "csrf-2",
				"flow_state": "started",
				"password_encryption": map[string]any{
					"key_id":     7,
					"public_key": hex.EncodeToString(pub[:]),
				},
			})
		case "/api/auth/native/send-otp":
			if body["contact_point"] != "user@example.com" || body["region"] != "JP" {
				t.Errorf("unexpected send-otp body: %+v", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"registration_state":       "otp_sent",
				"password_login_available": true,
			})
		case "/api/auth/native/confirm-password":
			pwd, _ := body["password"].(string)
			if !strings.HasPrefix(pwd, "#PWD_BROWSER:5:") {
				t.Errorf("password not encrypted: %q", pwd)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"two_factor_required": true,
				"two_factor_methods": []map[string]any{
					{"method_id": "m-totp", "method_type": "TOTP"},
					{"method_id": "m-sms", "method_type": "SMS"},
				},
			})
		case "/api/auth/native/two-factor-send-code":
			sawSendCode++
			if body["method_id"] != "m-sms" {
				t.Errorf("expected m-sms, got %+v", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{})
		case "/api/auth/native/two-factor":
			if body["code"] != "123456" || body["method_id"] != "m-sms" {
				t.Errorf("unexpected two-factor body: %+v", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"auth_meta_session": map[string]any{
					"frl_access_token": "frl-tok-xyz",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer webSrv.Close()

	hatchSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/hatch/login":
			if r.Header.Get("Authorization") != "Bearer frl-tok-xyz" {
				t.Errorf("unexpected hatch login auth: %q", r.Header.Get("Authorization"))
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"access_token": "hatch-acc-1",
				"abra_user_id": "u-123",
			})
		case "/hatch/device_token/mint":
			if r.Header.Get("Authorization") != "Bearer hatch-acc-1" {
				t.Errorf("unexpected mint auth: %q", r.Header.Get("Authorization"))
			}
			if body["device_id"] != "kojo-a1b2c3" || body["sdk_token"] != validSDK {
				t.Errorf("unexpected mint body: %+v", body)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{
				"payload": map[string]any{
					"access_token":  "dev-access-1",
					"refresh_token": "hatch_refresh:dev-refresh-1",
				},
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer hatchSrv.Close()

	client := NewClient()
	client.WebBase = webSrv.URL
	client.HatchBase = hatchSrv.URL
	fixedNow := time.Unix(1797900100, 0)
	client.Now = func() time.Time { return fixedNow }

	sess, err := NewAuthSession("kojo-a1b2c3", validSDK)
	if err != nil {
		t.Fatalf("NewAuthSession: %v", err)
	}
	if err := client.BeginWebLogin(context.Background(), sess, "user@example.com", "jp"); err != nil {
		t.Fatalf("BeginWebLogin: %v", err)
	}
	if sess.Stage != AuthStagePassword || !sess.PasswordAvailable || !sess.OTPAvailable {
		t.Fatalf("unexpected stage after begin: %+v", sess)
	}

	dev, err := client.AdvanceWebLogin(context.Background(), sess, "password", "my-password")
	if err != nil {
		t.Fatalf("AdvanceWebLogin(password): %v", err)
	}
	if dev != nil || sess.Stage != AuthStageTwoFactor || sess.SelectedMethod != "m-sms" || sawSendCode != 1 {
		t.Fatalf("unexpected 2fa transition: dev=%v stage=%s method=%s sawSendCode=%d", dev, sess.Stage, sess.SelectedMethod, sawSendCode)
	}

	// Resend SMS code
	if dev, err := client.AdvanceWebLogin(context.Background(), sess, "send_code", ""); err != nil || dev != nil || sawSendCode != 2 {
		t.Fatalf("resend failed: dev=%v err=%v sawSendCode=%d", dev, err, sawSendCode)
	}

	// Complete 2FA
	dev, err = client.AdvanceWebLogin(context.Background(), sess, "two_factor", "123456")
	if err != nil {
		t.Fatalf("AdvanceWebLogin(two_factor): %v", err)
	}
	if dev == nil || sess.Stage != AuthStageDone {
		t.Fatalf("expected minted device, got dev=%v stage=%s", dev, sess.Stage)
	}
	if dev.NodeID != "kojo-a1b2c3" || dev.SDKToken != validSDK || dev.RefreshToken != "hatch_refresh:dev-refresh-1" || dev.AccessToken != "dev-access-1" || dev.AccessSavedAt != fixedNow.UnixMilli() {
		t.Fatalf("unexpected minted device: %+v", dev)
	}
}

func TestWebLogin_CheckpointAndErrors(t *testing.T) {
	pub, _, _ := box.GenerateKey(rand.Reader)
	validSDK := "mgst_" + strings.Repeat("b", 42) + "A"

	webSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/auth/native/restart":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"csrf_token": "csrf-1",
				"flow_state": "started",
				"password_encryption": map[string]any{
					"key_id":     1,
					"public_key": hex.EncodeToString(pub[:]),
				},
			})
		case "/api/auth/native/send-otp":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"registration_state":       "otp_sent",
				"password_login_available": false,
			})
		case "/api/auth/native/confirm-otp":
			_ = json.NewEncoder(w).Encode(map[string]any{
				"checkpoint_required": true,
			})
		default:
			http.NotFound(w, r)
		}
	}))
	defer webSrv.Close()

	client := NewClient()
	client.WebBase = webSrv.URL
	sess, _ := NewAuthSession("kojo-deadbe", validSDK)
	if err := client.BeginWebLogin(context.Background(), sess, "user@example.com", ""); err != nil {
		t.Fatalf("BeginWebLogin: %v", err)
	}
	if sess.Stage != AuthStageOTP || sess.PasswordAvailable {
		t.Fatalf("expected otp-only stage, got %+v", sess)
	}
	if _, err := client.AdvanceWebLogin(context.Background(), sess, "password", "x"); err == nil {
		t.Fatal("expected error for password in otp-only stage")
	}
	dev, err := client.AdvanceWebLogin(context.Background(), sess, "otp", "999999")
	if err != nil || dev != nil {
		t.Fatalf("unexpected result on checkpoint: dev=%v err=%v", dev, err)
	}
	if sess.Stage != AuthStageError || sess.Error == nil || sess.Error.Kind != "manual_check" {
		t.Fatalf("expected manual_check error stage, got stage=%s err=%+v", sess.Stage, sess.Error)
	}
}
