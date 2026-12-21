package muselink

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"time"
)

const (
	DefaultAPIBase    = "https://api.muse.ai"
	DefaultNoiseHost  = "hatch.metaaivm.com"
	DefaultWebBase    = "https://muse.ai"
	DefaultHatchBase  = "https://hatch-api.meta.ai"
	accessRefreshAge  = 3 * time.Hour
	accountHTTPMaxErr = 512
)

var (
	// ErrCredentialRejected indicates Muse rejected the device's SDK/refresh token (401/403).
	ErrCredentialRejected = errors.New("muselink: Muse rejected device credentials")
	// ErrSideChatNotFound indicates the target side chat session ID does not exist (404).
	ErrSideChatNotFound = errors.New("muselink: side chat not found")
	// ErrDeviceUnpaired indicates the gadget was unpaired on the Muse side.
	ErrDeviceUnpaired = errors.New("muselink: device unpaired")
	// ErrRateLimited indicates Muse returned HTTP 429.
	ErrRateLimited = errors.New("muselink: rate limited")
	// ErrNoVM indicates no eligible leased VM was returned by /fetch_vms.
	ErrNoVM = errors.New("muselink: no leased Muse VM available")
)

var (
	nodeIDRe       = regexp.MustCompile(`^[a-z]+-[0-9a-f]{6}$`)
	sdkTokenRe     = regexp.MustCompile(`^mgst_[A-Za-z0-9_-]{42}[AEIMQUYcgkosw048]$`)
	refreshTokenRe = regexp.MustCompile(`^(?:hatch_refresh:)?[A-Za-z0-9._~+/=-]+$`)
	sessionIDRe    = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)
	asciiTokenRe   = regexp.MustCompile(`^[\x21-\x7e]+$`)
)

func ValidateNodeID(v string) bool       { return nodeIDRe.MatchString(v) }
func ValidateSDKToken(v string) bool     { return sdkTokenRe.MatchString(v) }
func ValidateRefreshToken(v string) bool { return refreshTokenRe.MatchString(v) }
func ValidateSessionID(v string) bool    { return sessionIDRe.MatchString(v) }

// Device holds the credentials for one paired Muse Link gadget.
type Device struct {
	NodeID        string `json:"nodeId"`
	SDKToken      string `json:"sdkToken"`
	RefreshToken  string `json:"refreshToken"`
	AccessToken   string `json:"accessToken,omitempty"`
	AccessSavedAt int64  `json:"accessSavedAt,omitempty"` // unix millis
}

// VMLease is a leased Muse VM endpoint returned by /fetch_vms.
type VMLease struct {
	NoiseHost string
	VMID      string
	VMToken   string
	IsDefault bool
}

// Client talks to api.muse.ai and Muse Link's Noise-over-WebSocket endpoint.
type Client struct {
	APIBase    string
	NoiseHost  string
	NoiseURL   string // optional override for tests (e.g. ws://127.0.0.1:xxxx/v1/noise)
	WebBase    string // optional override for tests (default https://muse.ai)
	HatchBase  string // optional override for tests (default https://hatch-api.meta.ai)
	HTTPClient *http.Client
	Now        func() time.Time
}

func NewClient() *Client {
	return &Client{
		APIBase:   DefaultAPIBase,
		NoiseHost: DefaultNoiseHost,
		WebBase:   DefaultWebBase,
		HatchBase: DefaultHatchBase,
		HTTPClient: &http.Client{
			Timeout: 15 * time.Second,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		Now: time.Now,
	}
}

func (c *Client) apiBase() string {
	if c.APIBase != "" {
		return strings.TrimRight(c.APIBase, "/")
	}
	return DefaultAPIBase
}

func (c *Client) webBase() string {
	if c.WebBase != "" {
		return strings.TrimRight(c.WebBase, "/")
	}
	return DefaultWebBase
}

func (c *Client) hatchBase() string {
	if c.HatchBase != "" {
		return strings.TrimRight(c.HatchBase, "/")
	}
	return DefaultHatchBase
}

func (c *Client) noiseHost() string {
	if c.NoiseHost != "" {
		return c.NoiseHost
	}
	return DefaultNoiseHost
}

func (c *Client) httpClient() *http.Client {
	if c.HTTPClient != nil {
		return c.HTTPClient
	}
	return &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

func (c *Client) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

// RefreshDevice rotates the device's access and refresh tokens via
// POST /device_token/refresh. Callers must persist the returned Device's
// RefreshToken and AccessToken.
func (c *Client) RefreshDevice(ctx context.Context, dev Device) (Device, error) {
	if !ValidateNodeID(dev.NodeID) || !ValidateSDKToken(dev.SDKToken) || !ValidateRefreshToken(dev.RefreshToken) {
		return Device{}, errors.New("muselink: invalid device credentials")
	}
	rawRefresh := strings.TrimPrefix(dev.RefreshToken, "hatch_refresh:")
	body, err := json.Marshal(map[string]string{
		"device_id": dev.NodeID,
		"sdk_token": dev.SDKToken,
	})
	if err != nil {
		return Device{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.apiBase()+"/device_token/refresh", bytes.NewReader(body))
	if err != nil {
		return Device{}, err
	}
	req.Header.Set("Authorization", "Bearer hatch_refresh:"+rawRefresh)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient().Do(req)
	if err != nil {
		return Device{}, fmt.Errorf("muselink: refresh request: %w", err)
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return Device{}, ErrCredentialRejected
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return Device{}, fmt.Errorf("muselink: refresh failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(truncateBytes(respBytes, accountHTTPMaxErr)))
	}

	var raw map[string]any
	if err := json.Unmarshal(respBytes, &raw); err != nil {
		return Device{}, errors.New("muselink: invalid refresh JSON")
	}
	obj := raw
	if p, ok := raw["payload"].(map[string]any); ok {
		obj = p
	}
	accessTok, _ := obj["access_token"].(string)
	refreshTok, _ := obj["refresh_token"].(string)
	if !asciiTokenRe.MatchString(accessTok) || !ValidateRefreshToken(refreshTok) {
		return Device{}, errors.New("muselink: refresh response missing valid tokens")
	}
	updated := dev
	updated.AccessToken = accessTok
	updated.AccessSavedAt = c.now().UnixMilli()
	updated.RefreshToken = refreshTok
	return updated, nil
}

// FetchVMs returns available leased VMs (default VM first). If the cached
// access token is missing, stale (>= 3h), or rejected with 401, it rotates
// tokens via RefreshDevice and invokes onRotated before retrying.
func (c *Client) FetchVMs(ctx context.Context, dev Device, vmID string, onRotated func(Device) error) ([]VMLease, Device, error) {
	if !ValidateNodeID(dev.NodeID) || !ValidateSDKToken(dev.SDKToken) || !ValidateRefreshToken(dev.RefreshToken) {
		return nil, dev, errors.New("muselink: invalid device configuration")
	}
	rotate := func(cur Device) (Device, error) {
		next, err := c.RefreshDevice(ctx, cur)
		if err != nil {
			return cur, err
		}
		if onRotated != nil {
			if err := onRotated(next); err != nil {
				return next, fmt.Errorf("muselink: persist rotated credentials: %w", err)
			}
		}
		return next, nil
	}

	usedCached := false
	age := time.Duration(-1)
	if dev.AccessToken != "" && dev.AccessSavedAt > 0 {
		age = c.now().Sub(time.UnixMilli(dev.AccessSavedAt))
	}
	if age >= 0 && age < accessRefreshAge {
		usedCached = true
	} else {
		var err error
		dev, err = rotate(dev)
		if err != nil {
			return nil, dev, err
		}
	}

	resp, err := c.doFetchVMs(ctx, dev.AccessToken)
	if err != nil {
		return nil, dev, err
	}
	if resp.StatusCode == http.StatusUnauthorized && usedCached {
		resp.Body.Close()
		dev, err = rotate(dev)
		if err != nil {
			return nil, dev, err
		}
		resp, err = c.doFetchVMs(ctx, dev.AccessToken)
		if err != nil {
			return nil, dev, err
		}
	}
	defer resp.Body.Close()
	respBytes, _ := io.ReadAll(io.LimitReader(resp.Body, 256<<10))
	if resp.StatusCode == http.StatusUnauthorized || resp.StatusCode == http.StatusForbidden {
		return nil, dev, ErrCredentialRejected
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return nil, dev, fmt.Errorf("muselink: fetch_vms failed (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(truncateBytes(respBytes, accountHTTPMaxErr)))
	}

	var parsed struct {
		VMList []struct {
			VMID        string `json:"vm_id"`
			VMName      string `json:"vm_name"`
			VMAuthToken string `json:"vm_auth_token"`
			VMWSURL     string `json:"vm_ws_url"`
			VMURL       string `json:"vm_url"`
			Default     bool   `json:"default"`
		} `json:"vm_list"`
		ErrorTitle       any `json:"error_title"`
		BackendErrorCode any `json:"backend_error_code"`
	}
	if err := json.Unmarshal(respBytes, &parsed); err != nil {
		return nil, dev, errors.New("muselink: invalid fetch_vms JSON")
	}
	if parsed.ErrorTitle != nil || parsed.BackendErrorCode != nil {
		return nil, dev, fmt.Errorf("muselink: fetch_vms error (%v / %v)", parsed.ErrorTitle, parsed.BackendErrorCode)
	}

	var leases []VMLease
	for _, entry := range parsed.VMList {
		if entry.VMWSURL == "" && entry.VMURL == "" {
			continue
		}
		if !asciiTokenRe.MatchString(entry.VMAuthToken) {
			continue
		}
		id := entry.VMID
		if id == "" {
			id = entry.VMName
		}
		if id == "" {
			continue
		}
		if vmID != "" && id != vmID {
			continue
		}
		leases = append(leases, VMLease{
			NoiseHost: c.noiseHost(),
			VMID:      id,
			VMToken:   entry.VMAuthToken,
			IsDefault: entry.Default,
		})
	}
	if len(leases) == 0 {
		if vmID != "" {
			return nil, dev, fmt.Errorf("%w: %s", ErrNoVM, vmID)
		}
		return nil, dev, ErrNoVM
	}
	sort.SliceStable(leases, func(i, j int) bool {
		return leases[i].IsDefault && !leases[j].IsDefault
	})
	return leases, dev, nil
}

func (c *Client) doFetchVMs(ctx context.Context, accessToken string) (*http.Response, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.apiBase()+"/fetch_vms", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("X-API-Version", "1.0.0")
	return c.httpClient().Do(req)
}

func truncateBytes(b []byte, max int) string {
	if len(b) <= max {
		return string(b)
	}
	return string(b[:max])
}
