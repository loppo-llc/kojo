package muselink

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/base64"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/nacl/box"
)

const (
	gadgetAppID          = 1503079994796347
	authMaxResponseBytes = 64 << 10
	authUserAgent        = "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/141.0.0.0 Safari/537.36"
)

var (
	// ErrInvalidLoginStep indicates the requested action is not valid for the current auth stage.
	ErrInvalidLoginStep = errors.New("muselink: invalid login step")

	authPrefixRe   = regexp.MustCompile(`^[a-z]+$`)
	authRegionRe   = regexp.MustCompile(`^[A-Za-z]{2}$`)
	authIssueType  = regexp.MustCompile(`^[A-Za-z0-9_./-]{1,100}$`)
	hexPublicKeyRe = regexp.MustCompile(`^[0-9a-fA-F]{64}$`)
)

// AuthStage represents the current step of an interactive Muse web pairing session.
type AuthStage string

const (
	AuthStageContact   AuthStage = "contact"
	AuthStagePassword  AuthStage = "password"
	AuthStageOTP       AuthStage = "otp"
	AuthStageTwoFactor AuthStage = "two_factor"
	AuthStageDone      AuthStage = "done"
	AuthStageError     AuthStage = "error"
)

// TwoFactorMethod describes one second-factor option returned by Muse.
type TwoFactorMethod struct {
	ID   string `json:"id"`
	Type string `json:"type"`
}

// AuthIssue is a sanitized, UI-safe description of a pairing failure.
type AuthIssue struct {
	Kind   string `json:"kind"`             // "upstream" | "manual_check" | "invalid_step" | "generic"
	Status int    `json:"status,omitempty"` // upstream HTTP status when kind == "upstream"
	Type   string `json:"type,omitempty"`   // upstream problem type when present
}

// AuthError wraps a non-2xx JSON response from Muse's auth endpoints.
type AuthError struct {
	Status  int
	Problem map[string]any
}

func (e *AuthError) Error() string {
	if typ := jsonString(e.Problem["type"]); typ != "" {
		return fmt.Sprintf("muselink: Muse authentication failed (HTTP %d: %s)", e.Status, typ)
	}
	return fmt.Sprintf("muselink: Muse authentication failed (HTTP %d)", e.Status)
}

// AuthSession holds ephemeral in-memory state for one interactive Muse web login
// and gadget token minting flow.
type AuthSession struct {
	NodeID            string
	SDKToken          string
	WaterfallID       string
	CSRF              string
	KeyID             int
	HasKeyID          bool
	PublicKey         string
	Cookies           map[string]string
	Methods           []TwoFactorMethod
	SelectedMethod    string
	PasswordAvailable bool
	OTPAvailable      bool
	Stage             AuthStage
	Error             *AuthIssue
}

// GenerateNodeID creates a new random Muse Gadget node ID like "kojo-a1b2c3".
func GenerateNodeID(prefix string) (string, error) {
	p := strings.ToLower(strings.TrimSpace(prefix))
	if p == "" {
		p = "kojo"
	}
	if !authPrefixRe.MatchString(p) {
		return "", errors.New("muselink: invalid node id prefix")
	}
	var b [3]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	return p + "-" + hex.EncodeToString(b[:]), nil
}

// reservedSideChatPathSegments are path segments that appear before a chat ID
// in web URLs and should never be mistaken for a side chat session ID.
var reservedSideChatPathSegments = map[string]bool{
	"c":         true,
	"chat":      true,
	"chats":     true,
	"side-chat": true,
	"sidechat":  true,
	"settings":  true,
	"home":      true,
	"login":     true,
	"new":       true,
	"app":       true,
}

// NormalizeSessionID trims input and extracts a side chat session ID if the user
// pasted a full Muse side chat URL.
func NormalizeSessionID(raw string) string {
	s := strings.TrimSpace(raw)
	if s == "" {
		return ""
	}
	if ValidateSessionID(s) {
		return s
	}
	if !strings.HasPrefix(s, "http://") && !strings.HasPrefix(s, "https://") {
		return s
	}
	u, err := url.Parse(s)
	if err != nil {
		return s
	}
	q := u.Query()
	for _, key := range []string{"session_id", "sessionId", "chat", "c"} {
		if v := strings.TrimSpace(q.Get(key)); v != "" && ValidateSessionID(v) {
			return v
		}
	}
	parts := strings.Split(strings.Trim(u.Path, "/"), "/")
	for i := len(parts) - 1; i >= 0; i-- {
		seg := strings.TrimSpace(parts[i])
		if seg == "" {
			continue
		}
		if reservedSideChatPathSegments[strings.ToLower(seg)] {
			continue
		}
		if ValidateSessionID(seg) {
			return seg
		}
		break
	}
	return s
}

// NewAuthSession initializes a new web pairing session for a node ID and SDK token.
func NewAuthSession(nodeID, sdkToken string) (*AuthSession, error) {
	if !ValidateNodeID(nodeID) {
		return nil, errors.New("muselink: invalid node id")
	}
	if !ValidateSDKToken(sdkToken) {
		return nil, errors.New("muselink: invalid sdk token")
	}
	return &AuthSession{
		NodeID:      nodeID,
		SDKToken:    sdkToken,
		WaterfallID: uuid.NewString(),
		Cookies:     map[string]string{},
		Stage:       AuthStageContact,
	}, nil
}

// EncryptWebPassword encrypts a Muse web password using Meta's #PWD_BROWSER:5
// envelope (AES-256-GCM with 12-byte zero IV + timestamp AAD, AES key wrapped
// in a libsodium crypto_box_seal anonymous sealed box).
func EncryptWebPassword(password string, keyID int, publicKey string, now time.Time) (string, error) {
	if keyID < 0 || keyID > 255 {
		return "", errors.New("muselink: invalid password key id")
	}
	recipient, err := decodePublicKey(publicKey)
	if err != nil {
		return "", err
	}
	stamp := strconv.FormatInt(now.Unix(), 10)
	aesKey := make([]byte, 32)
	if _, err := rand.Read(aesKey); err != nil {
		return "", err
	}
	plain := []byte(password)
	defer func() {
		clear(aesKey)
		clear(plain)
	}()

	block, err := aes.NewCipher(aesKey)
	if err != nil {
		return "", err
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return "", err
	}
	iv := make([]byte, gcm.NonceSize()) // 12 zero bytes
	encrypted := gcm.Seal(nil, iv, plain, []byte(stamp))
	if len(encrypted) < 16 {
		return "", errors.New("muselink: unexpected AES-GCM output")
	}
	tag := encrypted[len(encrypted)-16:]
	ciphertext := encrypted[:len(encrypted)-16]

	sealed, err := box.SealAnonymous(nil, aesKey, &recipient, rand.Reader)
	if err != nil {
		return "", err
	}
	if len(sealed) > math.MaxUint16 {
		return "", errors.New("muselink: sealed key too large")
	}

	envelope := make([]byte, 4+len(sealed)+len(tag)+len(ciphertext))
	envelope[0] = 1
	envelope[1] = byte(keyID)
	binary.LittleEndian.PutUint16(envelope[2:4], uint16(len(sealed)))
	copy(envelope[4:], sealed)
	copy(envelope[4+len(sealed):], tag)
	copy(envelope[4+len(sealed)+len(tag):], ciphertext)

	return "#PWD_BROWSER:5:" + stamp + ":" + base64.StdEncoding.EncodeToString(envelope), nil
}

func decodePublicKey(value string) ([32]byte, error) {
	var out [32]byte
	s := strings.TrimSpace(value)
	if hexPublicKeyRe.MatchString(s) {
		b, err := hex.DecodeString(s)
		if err != nil || len(b) != 32 {
			return out, errors.New("muselink: invalid password public key")
		}
		copy(out[:], b)
		return out, nil
	}
	b, err := base64.StdEncoding.DecodeString(s)
	if err != nil {
		b, err = base64.RawStdEncoding.DecodeString(s)
	}
	if err != nil || len(b) != 32 {
		return out, errors.New("muselink: invalid password public key")
	}
	copy(out[:], b)
	return out, nil
}

// BeginWebLogin initiates Muse's native web sign-in flow for the given email
// address or phone number (plus optional 2-letter ISO country code).
func (c *Client) BeginWebLogin(ctx context.Context, session *AuthSession, contact, region string) error {
	if session == nil {
		return errors.New("muselink: nil auth session")
	}
	contact = strings.TrimSpace(contact)
	if contact == "" || len(contact) > 256 {
		return errors.New("muselink: contact is required")
	}
	region = strings.TrimSpace(region)
	if region != "" {
		if !authRegionRe.MatchString(region) {
			return errors.New("muselink: region must be a 2-letter country code")
		}
		region = strings.ToUpper(region)
	}

	restarted, err := c.postWeb(ctx, session, "/api/auth/native/restart", map[string]any{})
	if err != nil {
		return err
	}
	if jsonString(restarted["csrf_token"]) == "" {
		session.CSRF = ""
		return errors.New("muselink: Muse did not provide CSRF token")
	}

	started := restarted
	if jsonString(restarted["flow_state"]) == "new" {
		started, err = c.postWeb(ctx, session, "/api/auth/native/start", map[string]any{})
		if err != nil {
			return err
		}
	}
	if jsonString(started["flow_state"]) != "started" {
		return errors.New("muselink: unsupported Muse login flow")
	}

	enc, ok := started["password_encryption"].(map[string]any)
	if !ok {
		return errors.New("muselink: Muse did not provide password encryption key")
	}
	keyIDFloat, ok := enc["key_id"].(float64)
	pubKey := jsonString(enc["public_key"])
	if !ok || math.Trunc(keyIDFloat) != keyIDFloat || keyIDFloat < 0 || keyIDFloat > 255 || pubKey == "" {
		return errors.New("muselink: Muse provided invalid password encryption key")
	}
	session.KeyID = int(keyIDFloat)
	session.HasKeyID = true
	session.PublicKey = pubKey

	fields := map[string]any{"contact_point": contact}
	if region != "" {
		fields["region"] = region
	}
	sent, err := c.postWeb(ctx, session, "/api/auth/native/send-otp", fields)
	if err != nil {
		return err
	}
	regState := jsonString(sent["registration_state"])
	pwdAvail := true
	if b, ok := sent["password_login_available"].(bool); ok {
		pwdAvail = b
	}

	switch {
	case regState == "password_required":
		session.PasswordAvailable = true
		session.OTPAvailable = false
		session.Stage = AuthStagePassword
	case regState == "otp_sent" && pwdAvail:
		session.PasswordAvailable = true
		session.OTPAvailable = true
		session.Stage = AuthStagePassword
	case regState == "otp_sent":
		session.PasswordAvailable = false
		session.OTPAvailable = true
		session.Stage = AuthStageOTP
	default:
		return errors.New("muselink: unsupported Muse login state")
	}
	session.Error = nil
	return nil
}

// AdvanceWebLogin executes one verification step ("password", "otp", "two_factor",
// "send_code", or "select_method"). When authentication finishes and gadget
// credentials are minted, it sets session.Stage to AuthStageDone and returns the
// minted Device.
func (c *Client) AdvanceWebLogin(ctx context.Context, session *AuthSession, action, value string) (*Device, error) {
	if session == nil {
		return nil, errors.New("muselink: nil auth session")
	}
	var (
		resp map[string]any
		err  error
	)
	switch action {
	case "password":
		if (session.Stage != AuthStagePassword && session.Stage != AuthStageOTP) ||
			!session.PasswordAvailable || !session.HasKeyID || session.PublicKey == "" {
			return nil, ErrInvalidLoginStep
		}
		if value == "" || len(value) > 1024 {
			return nil, errors.New("muselink: password is required")
		}
		enc, encErr := EncryptWebPassword(value, session.KeyID, session.PublicKey, c.now())
		if encErr != nil {
			return nil, encErr
		}
		resp, err = c.postWeb(ctx, session, "/api/auth/native/confirm-password", map[string]any{
			"password":                        enc,
			"remember_device":                 false,
			"supports_muse_link_transparency": true,
			"security_key_related_origins":    true,
		})

	case "otp":
		if session.Stage != AuthStageOTP && !session.OTPAvailable {
			return nil, ErrInvalidLoginStep
		}
		code := strings.TrimSpace(value)
		if code == "" || len(code) > 32 {
			return nil, errors.New("muselink: verification code is required")
		}
		resp, err = c.postWeb(ctx, session, "/api/auth/native/confirm-otp", map[string]any{
			"otp_code":  code,
			"return_to": "/",
		})

	case "two_factor":
		if session.Stage != AuthStageTwoFactor || session.SelectedMethod == "" {
			return nil, ErrInvalidLoginStep
		}
		code := strings.TrimSpace(value)
		if code == "" || len(code) > 32 {
			return nil, errors.New("muselink: two-factor code is required")
		}
		resp, err = c.postWeb(ctx, session, "/api/auth/native/two-factor", map[string]any{
			"code":                         code,
			"method_id":                    session.SelectedMethod,
			"remember_device":              false,
			"security_key_related_origins": true,
		})

	case "send_code":
		if session.Stage != AuthStageTwoFactor || !session.selectedMethodIsSMS() {
			return nil, ErrInvalidLoginStep
		}
		if _, err = c.postWeb(ctx, session, "/api/auth/native/two-factor-send-code", map[string]any{
			"method_id": session.SelectedMethod,
		}); err != nil {
			return nil, err
		}
		session.Error = nil
		return nil, nil

	case "select_method":
		if session.Stage != AuthStageTwoFactor {
			return nil, ErrInvalidLoginStep
		}
		target := strings.TrimSpace(value)
		found := false
		for _, m := range session.Methods {
			if m.ID == target {
				found = true
				break
			}
		}
		if !found {
			return nil, ErrInvalidLoginStep
		}
		session.SelectedMethod = target
		if session.selectedMethodIsSMS() {
			if _, err = c.postWeb(ctx, session, "/api/auth/native/two-factor-send-code", map[string]any{
				"method_id": session.SelectedMethod,
			}); err != nil {
				return nil, err
			}
		}
		session.Error = nil
		return nil, nil

	default:
		return nil, ErrInvalidLoginStep
	}
	if err != nil {
		return nil, err
	}
	session.Error = nil
	return c.acceptCredentials(ctx, session, resp)
}

func (s *AuthSession) selectedMethodIsSMS() bool {
	for _, m := range s.Methods {
		if m.ID == s.SelectedMethod && strings.EqualFold(m.Type, "SMS") {
			return true
		}
	}
	return false
}

func (c *Client) acceptCredentials(ctx context.Context, session *AuthSession, data map[string]any) (*Device, error) {
	if isTruthy(data["checkpoint_required"]) ||
		isTruthy(data["checkpoint_url"]) ||
		isTruthy(data["reactivation_required"]) ||
		isTruthy(data["account_selection_required"]) {
		session.Stage = AuthStageError
		session.Error = &AuthIssue{Kind: "manual_check"}
		return nil, nil
	}

	if isTruthy(data["two_factor_required"]) {
		var methods []TwoFactorMethod
		if rawList, ok := data["two_factor_methods"].([]any); ok {
			for _, item := range rawList {
				obj, ok := item.(map[string]any)
				if !ok {
					continue
				}
				id := jsonString(obj["method_id"])
				typ := jsonString(obj["method_type"])
				if id != "" && typ != "" {
					methods = append(methods, TwoFactorMethod{ID: id, Type: typ})
				}
			}
		}
		if len(methods) == 0 {
			return nil, errors.New("muselink: unsupported two-factor challenge")
		}
		session.Methods = methods
		session.SelectedMethod = methods[0].ID
		for _, m := range methods {
			if strings.EqualFold(m.Type, "SMS") {
				session.SelectedMethod = m.ID
				break
			}
		}
		session.Stage = AuthStageTwoFactor
		if session.selectedMethodIsSMS() {
			if _, err := c.postWeb(ctx, session, "/api/auth/native/two-factor-send-code", map[string]any{
				"method_id": session.SelectedMethod,
			}); err != nil {
				return nil, err
			}
		}
		return nil, nil
	}

	meta, _ := data["auth_meta_session"].(map[string]any)
	frl := ""
	if meta != nil {
		frl = jsonString(meta["frl_access_token"])
	}
	if frl == "" {
		return nil, errors.New("muselink: Muse login did not return a session")
	}

	exchanged, err := c.postHatch(ctx, "/hatch/login", map[string]any{
		"frl_access_token": frl,
	}, frl)
	if err != nil {
		return nil, err
	}
	hatchAccess := jsonString(exchanged["access_token"])
	if hatchAccess == "" || jsonString(exchanged["abra_user_id"]) == "" {
		return nil, errors.New("muselink: Muse did not return a Hatch session")
	}

	minted, err := c.postHatch(ctx, "/hatch/device_token/mint", map[string]any{
		"device_id":            session.NodeID,
		"sdk_token":            session.SDKToken,
		"abra_device_app_fbid": gadgetAppID,
	}, hatchAccess)
	if err != nil {
		return nil, err
	}
	payload := minted
	if nested, ok := minted["payload"].(map[string]any); ok {
		payload = nested
	}
	accessTok := jsonString(payload["access_token"])
	refreshTok := jsonString(payload["refresh_token"])
	if !asciiTokenRe.MatchString(accessTok) || !ValidateRefreshToken(refreshTok) {
		return nil, errors.New("muselink: Muse did not return complete gadget credentials")
	}

	dev := &Device{
		NodeID:        session.NodeID,
		SDKToken:      session.SDKToken,
		RefreshToken:  refreshTok,
		AccessToken:   accessTok,
		AccessSavedAt: c.now().UnixMilli(),
	}
	session.Stage = AuthStageDone
	return dev, nil
}

// ClassifyAuthError converts an auth error into a safe UI-facing AuthIssue.
func ClassifyAuthError(err error) AuthIssue {
	var ae *AuthError
	if errors.As(err, &ae) {
		issue := AuthIssue{
			Kind:   "upstream",
			Status: ae.Status,
		}
		if typ := jsonString(ae.Problem["type"]); typ != "" && authIssueType.MatchString(typ) {
			issue.Type = typ
		}
		return issue
	}
	if errors.Is(err, ErrInvalidLoginStep) {
		return AuthIssue{Kind: "invalid_step"}
	}
	return AuthIssue{Kind: "generic"}
}

func (c *Client) postWeb(ctx context.Context, session *AuthSession, path string, body map[string]any) (map[string]any, error) {
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	base := c.webBase()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, base+path, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json, text/html;q=0.9, */*;q=0.8")
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", base)
	req.Header.Set("Referer", base+"/")
	req.Header.Set("User-Agent", authUserAgent)
	req.Header.Set("Sec-Fetch-Site", "same-origin")
	req.Header.Set("Sec-Fetch-Mode", "cors")
	req.Header.Set("Sec-Fetch-Dest", "empty")
	req.Header.Set("X-Hatch-Waterfall-Id", session.WaterfallID)
	if session.CSRF != "" {
		req.Header.Set("X-Hatch-CSRF-Token", session.CSRF)
	}
	if len(session.Cookies) > 0 {
		names := make([]string, 0, len(session.Cookies))
		for k := range session.Cookies {
			names = append(names, k)
		}
		sort.Strings(names)
		parts := make([]string, 0, len(names))
		for _, k := range names {
			parts = append(parts, k+"="+session.Cookies[k])
		}
		req.Header.Set("Cookie", strings.Join(parts, "; "))
	}

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("muselink: web auth request: %w", err)
	}
	defer resp.Body.Close()

	if session.Cookies == nil {
		session.Cookies = map[string]string{}
	}
	for _, setCookie := range resp.Header.Values("Set-Cookie") {
		pair := setCookie
		if idx := strings.IndexByte(pair, ';'); idx >= 0 {
			pair = pair[:idx]
		}
		if eq := strings.IndexByte(pair, '='); eq > 0 {
			name := strings.TrimSpace(pair[:eq])
			val := strings.TrimSpace(pair[eq+1:])
			if name != "" {
				session.Cookies[name] = val
			}
		}
	}

	data, err := readAuthJSON(resp)
	if err != nil {
		var ae *AuthError
		if errors.As(err, &ae) {
			if csrf := jsonString(ae.Problem["csrf_token"]); csrf != "" {
				session.CSRF = csrf
			}
		}
		return nil, err
	}
	if csrf := jsonString(data["csrf_token"]); csrf != "" {
		session.CSRF = csrf
	}
	return data, nil
}

func (c *Client) postHatch(ctx context.Context, path string, body map[string]any, bearer string) (map[string]any, error) {
	bodyBytes, err := json.Marshal(body)
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.hatchBase()+path, bytes.NewReader(bodyBytes))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("Content-Type", "application/json; charset=utf-8")
	req.Header.Set("X-API-Version", "1.0.0")
	req.Header.Set("Authorization", "Bearer "+bearer)

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return nil, fmt.Errorf("muselink: hatch request: %w", err)
	}
	defer resp.Body.Close()
	return readAuthJSON(resp)
}

func readAuthJSON(resp *http.Response) (map[string]any, error) {
	b, err := io.ReadAll(io.LimitReader(resp.Body, authMaxResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("muselink: read auth response: %w", err)
	}
	if len(b) > authMaxResponseBytes {
		return nil, errors.New("muselink: Muse response too large")
	}
	if resp.StatusCode >= 200 && resp.StatusCode < 300 && len(bytes.TrimSpace(b)) == 0 {
		return map[string]any{}, nil
	}
	var data map[string]any
	if err := json.Unmarshal(b, &data); err != nil || data == nil {
		return nil, errors.New("muselink: invalid Muse response")
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, &AuthError{Status: resp.StatusCode, Problem: data}
	}
	return data, nil
}

func jsonString(v any) string {
	s, ok := v.(string)
	if !ok {
		return ""
	}
	s = strings.TrimSpace(s)
	return s
}

func isTruthy(v any) bool {
	if v == nil {
		return false
	}
	switch x := v.(type) {
	case bool:
		return x
	case string:
		return x != ""
	case float64:
		return x != 0
	case int:
		return x != 0
	default:
		return true
	}
}
