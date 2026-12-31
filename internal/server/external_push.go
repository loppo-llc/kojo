package server

import (
	"bytes"
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/loppo-llc/kojo/internal/agent"
	"github.com/loppo-llc/kojo/internal/muselink"
	"github.com/loppo-llc/kojo/internal/store"
)

const (
	externalPushKindWebhook  = "webhook"
	externalPushKindMuseLink = "muse_link"

	externalPushSecretProvider    = "external_push"
	externalPushWebhookSecret     = "webhook_token"
	externalPushMuseSDKSecret     = "muse_sdk_token"
	externalPushMuseRefreshSecret = "muse_refresh_token"
	externalPushMuseAccessSecret  = "muse_access_token"

	externalPushDefaultDebounceSec    = 5
	externalPushMaxDebounceSec        = 300
	externalPushDefaultMinIntervalSec = 30
	externalPushMaxMinIntervalSec     = 3600
	externalPushDefaultMaxPerHour     = 60
	externalPushMaxPerHour            = 300

	externalPushMaxBatchMessages  = 20
	externalPushMaxMessagePreview = 1000
	externalPushMaxTextBytes      = 4096
	externalPushMaxURLLen         = 2048
	externalPushMaxTokenLen       = 4096
	externalPushHTTPTimeout       = 15 * time.Second
	externalPushRetryDelay        = 2 * time.Second
	externalPushMaxRespSnippet    = 512
	externalPushShutdownTimeout   = 5 * time.Second
)

// externalPushConfig is persisted as JSON in external_agents.push_config_json.
// It never carries secret values; secrets live in CredentialStore under
// provider "external_push".
type externalPushConfig struct {
	Enabled           bool   `json:"enabled"`
	Kind              string `json:"kind"`
	WebhookURL        string `json:"webhookUrl,omitempty"`
	MuseNodeID        string `json:"museNodeId,omitempty"`
	MuseSessionID     string `json:"museSessionId,omitempty"`
	MuseVMID          string `json:"museVmId,omitempty"`
	OnlyWhenOffline   bool   `json:"onlyWhenOffline"`
	OnlyWhenMentioned bool   `json:"onlyWhenMentioned"`
	DebounceSec       int    `json:"debounceSec"`
	MinIntervalSec    int    `json:"minIntervalSec"`
	MaxPerHour        int    `json:"maxPerHour"`
}

// externalPushStatus tracks recent outbound push attempts in memory.
type externalPushStatus struct {
	LastAttemptAt int64  `json:"lastAttemptAt,omitempty"`
	LastSuccessAt int64  `json:"lastSuccessAt,omitempty"`
	LastStatus    int    `json:"lastStatus,omitempty"`
	LastError     string `json:"lastError,omitempty"`
	SentLastHour  int    `json:"sentLastHour"`
}

// externalPushView is the Owner API projection of an external agent's
// outbound push configuration and live status.
type externalPushView struct {
	Enabled             bool               `json:"enabled"`
	Kind                string             `json:"kind"`
	WebhookURL          string             `json:"webhookUrl,omitempty"`
	HasBearerToken      bool               `json:"hasBearerToken"`
	MuseNodeID          string             `json:"museNodeId,omitempty"`
	MuseSessionID       string             `json:"museSessionId,omitempty"`
	MuseVMID            string             `json:"museVmId,omitempty"`
	HasMuseSDKToken     bool               `json:"hasMuseSdkToken,omitempty"`
	HasMuseRefreshToken bool               `json:"hasMuseRefreshToken,omitempty"`
	OnlyWhenOffline     bool               `json:"onlyWhenOffline"`
	OnlyWhenMentioned   bool               `json:"onlyWhenMentioned"`
	DebounceSec         int                `json:"debounceSec"`
	MinIntervalSec      int                `json:"minIntervalSec"`
	MaxPerHour          int                `json:"maxPerHour"`
	Status              externalPushStatus `json:"status"`
}

type externalPushPayload struct {
	Event        string                   `json:"event"`
	DeliveryID   string                   `json:"deliveryId"`
	Timestamp    string                   `json:"timestamp"`
	Agent        externalPushAgentRef     `json:"agent"`
	KojoURL      string                   `json:"kojoUrl,omitempty"`
	Text         string                   `json:"text"`
	Mentioned    bool                     `json:"mentioned"`
	MessageCount int                      `json:"messageCount"`
	DroppedCount int                      `json:"droppedCount,omitempty"`
	Groups       []externalPushGroupBatch `json:"groups,omitempty"`
}

type externalPushAgentRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type externalPushGroupBatch struct {
	GroupID         string                `json:"groupId"`
	GroupName       string                `json:"groupName,omitempty"`
	Mentioned       bool                  `json:"mentioned"`
	LatestMessageID string                `json:"latestMessageId,omitempty"`
	Messages        []externalPushMessage `json:"messages"`
}

type externalPushMessage struct {
	ID         string `json:"id"`
	SenderID   string `json:"senderId"`
	SenderName string `json:"senderName"`
	Content    string `json:"content"`
	Mentioned  bool   `json:"mentioned,omitempty"`
	Timestamp  string `json:"timestamp,omitempty"`
}

type externalPushQueue struct {
	events   []agent.ExternalEvent
	dropped  int
	timer    *time.Timer
	sending  bool
	lastSent time.Time
	sentAt   []time.Time
	status   externalPushStatus
}

// externalPusher batches, rate-limits, and delivers outbound push
// notifications for external agents without ever blocking PublishExternal.
type externalPusher struct {
	mu               sync.Mutex
	queues           map[string]*externalPushQueue
	museLocks        map[string]*sync.Mutex
	musePairSessions map[string]*musePairEntry
	closed           bool
	ctx              context.Context
	cancelCtx        context.CancelFunc
	wg               sync.WaitGroup
	httpClient       *http.Client
	museClient       *muselink.Client
	retryDelay       time.Duration
	nowFn            func() time.Time
}

func newExternalPusher() *externalPusher {
	ctx, cancel := context.WithCancel(context.Background())
	return &externalPusher{
		queues:           map[string]*externalPushQueue{},
		museLocks:        map[string]*sync.Mutex{},
		musePairSessions: map[string]*musePairEntry{},
		ctx:              ctx,
		cancelCtx:        cancel,
		httpClient: &http.Client{
			Timeout: externalPushHTTPTimeout,
			CheckRedirect: func(*http.Request, []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		museClient: muselink.NewClient(),
		retryDelay: externalPushRetryDelay,
		nowFn:      time.Now,
	}
}

func (p *externalPusher) museLockFor(id string) *sync.Mutex {
	p.mu.Lock()
	defer p.mu.Unlock()
	m := p.museLocks[id]
	if m == nil {
		m = &sync.Mutex{}
		p.museLocks[id] = m
	}
	return m
}

func (p *externalPusher) now() time.Time {
	if p.nowFn != nil {
		return p.nowFn()
	}
	return time.Now()
}

func (p *externalPusher) queueLocked(id string) *externalPushQueue {
	q := p.queues[id]
	if q == nil {
		q = &externalPushQueue{}
		p.queues[id] = q
	}
	return q
}

func pruneHourlyWindow(ts []time.Time, now time.Time) []time.Time {
	cutoff := now.Add(-time.Hour)
	kept := ts[:0]
	for _, t := range ts {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	return kept
}

func (p *externalPusher) status(id string) externalPushStatus {
	p.mu.Lock()
	defer p.mu.Unlock()
	q := p.queues[id]
	if q == nil {
		return externalPushStatus{}
	}
	q.sentAt = pruneHourlyWindow(q.sentAt, p.now())
	st := q.status
	st.SentLastHour = len(q.sentAt)
	return st
}

// cancel drops queued events and cancels any pending debounce timer for id.
func (p *externalPusher) cancel(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if q := p.queues[id]; q != nil {
		if q.timer != nil {
			q.timer.Stop()
			q.timer = nil
		}
		q.events = nil
		q.dropped = 0
	}
}

// forget removes all in-memory push state for a deleted external agent.
func (p *externalPusher) forget(id string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if q := p.queues[id]; q != nil {
		if q.timer != nil {
			q.timer.Stop()
		}
		delete(p.queues, id)
	}
	delete(p.museLocks, id)
	for pairID, entry := range p.musePairSessions {
		if entry.externalID == id {
			delete(p.musePairSessions, pairID)
		}
	}
}

func (p *externalPusher) shutdown() {
	p.mu.Lock()
	p.closed = true
	for _, q := range p.queues {
		if q.timer != nil {
			q.timer.Stop()
			q.timer = nil
		}
		q.events = nil
		q.dropped = 0
	}
	clear(p.musePairSessions)
	p.mu.Unlock()
	p.cancelCtx()

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()
	select {
	case <-done:
	case <-time.After(externalPushShutdownTimeout):
	}
}

func parseExternalPushConfig(raw string) (externalPushConfig, bool) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return externalPushConfig{}, false
	}
	var cfg externalPushConfig
	if err := json.Unmarshal([]byte(raw), &cfg); err != nil || cfg.Kind == "" {
		return externalPushConfig{}, false
	}
	if cfg.MaxPerHour <= 0 {
		cfg.MaxPerHour = externalPushDefaultMaxPerHour
	}
	return cfg, true
}

func validateExternalWebhookURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", errors.New("webhookUrl is required")
	}
	if len(raw) > externalPushMaxURLLen || strings.ContainsAny(raw, "\r\n\t ") {
		return "", errors.New("webhookUrl is invalid")
	}
	u, err := url.Parse(raw)
	if err != nil {
		return "", errors.New("webhookUrl must be a valid URL")
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "https" && scheme != "http" {
		return "", errors.New("webhookUrl scheme must be http or https")
	}
	if u.Host == "" || u.Hostname() == "" {
		return "", errors.New("webhookUrl must include a host")
	}
	return raw, nil
}

func newExternalPushDeliveryID() string {
	b := make([]byte, 8)
	_, _ = rand.Read(b)
	return "xpush_" + hex.EncodeToString(b)
}

func (s *Server) externalPushCreds() *agent.CredentialStore {
	if s.agents == nil {
		return nil
	}
	return s.agents.Credentials()
}

func (s *Server) getExternalPushSecret(id, key string) (string, bool, error) {
	creds := s.externalPushCreds()
	if creds == nil {
		return "", false, nil
	}
	v, err := creds.GetToken(externalPushSecretProvider, "", id, key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	return v, v != "", nil
}

func (s *Server) deleteExternalPushSecrets(id string) {
	creds := s.externalPushCreds()
	if creds == nil {
		return
	}
	if err := creds.DeleteTokensBySource(externalPushSecretProvider, "", id); err != nil {
		s.logger.Warn("external push secret cleanup failed", "id", id, "err", err)
	}
}

func (s *Server) externalPushView(r *store.ExternalAgentRecord) *externalPushView {
	cfg, ok := parseExternalPushConfig(r.PushConfigJSON)
	if !ok {
		return nil
	}
	_, hasToken, _ := s.getExternalPushSecret(r.ID, externalPushWebhookSecret)
	_, hasMuseSDK, _ := s.getExternalPushSecret(r.ID, externalPushMuseSDKSecret)
	_, hasMuseRefresh, _ := s.getExternalPushSecret(r.ID, externalPushMuseRefreshSecret)
	return &externalPushView{
		Enabled:             cfg.Enabled,
		Kind:                cfg.Kind,
		WebhookURL:          cfg.WebhookURL,
		HasBearerToken:      hasToken,
		MuseNodeID:          cfg.MuseNodeID,
		MuseSessionID:       cfg.MuseSessionID,
		MuseVMID:            cfg.MuseVMID,
		HasMuseSDKToken:     hasMuseSDK,
		HasMuseRefreshToken: hasMuseRefresh,
		OnlyWhenOffline:     cfg.OnlyWhenOffline,
		OnlyWhenMentioned:   cfg.OnlyWhenMentioned,
		DebounceSec:         cfg.DebounceSec,
		MinIntervalSec:      cfg.MinIntervalSec,
		MaxPerHour:          cfg.MaxPerHour,
		Status:              s.external.pusher.status(r.ID),
	}
}

// enqueueExternalPush is called from PublishExternal and must never block.
func (s *Server) enqueueExternalPush(externalID string, ev agent.ExternalEvent) {
	if ev.Type != agent.ExternalEventMessage || ev.Message == nil {
		return
	}
	rec, ok := s.cachedExternal(externalID)
	if !ok || !rec.Enabled {
		return
	}
	cfg, ok := parseExternalPushConfig(rec.PushConfigJSON)
	if !ok || !cfg.Enabled {
		return
	}
	if cfg.OnlyWhenMentioned && !ev.Mentioned && !ev.Direct {
		return
	}
	if cfg.OnlyWhenOffline && s.external.hub.online(externalID) {
		return
	}

	p := s.external.pusher
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.closed {
		return
	}
	q := p.queueLocked(externalID)
	if len(q.events) >= externalPushMaxBatchMessages {
		// Keep the newest messages so the recipient sees the latest context.
		copy(q.events, q.events[1:])
		q.events[len(q.events)-1] = ev
		q.dropped++
	} else {
		q.events = append(q.events, ev)
	}
	if !q.sending && q.timer == nil {
		delay := nextPushDelay(cfg, q.lastSent, p.now())
		p.scheduleFlushLocked(s, externalID, q, delay)
	}
}

func nextPushDelay(cfg externalPushConfig, lastSent, now time.Time) time.Duration {
	delay := time.Duration(cfg.DebounceSec) * time.Second
	if cfg.MinIntervalSec > 0 && !lastSent.IsZero() {
		cooldownEnd := lastSent.Add(time.Duration(cfg.MinIntervalSec) * time.Second)
		if rem := cooldownEnd.Sub(now); rem > delay {
			delay = rem
		}
	}
	if delay < 0 {
		return 0
	}
	return delay
}

func (p *externalPusher) scheduleFlushLocked(s *Server, externalID string, q *externalPushQueue, delay time.Duration) {
	q.timer = time.AfterFunc(delay, func() {
		s.flushExternalPush(externalID)
	})
}

func (s *Server) flushExternalPush(externalID string) {
	p := s.external.pusher
	p.mu.Lock()
	if p.closed {
		p.mu.Unlock()
		return
	}
	q := p.queues[externalID]
	if q == nil || q.sending || len(q.events) == 0 {
		if q != nil {
			q.timer = nil
		}
		p.mu.Unlock()
		return
	}
	events := q.events
	dropped := q.dropped
	q.events = nil
	q.dropped = 0
	q.timer = nil
	q.sending = true
	p.wg.Add(1)
	p.mu.Unlock()

	defer func() {
		p.mu.Lock()
		if q := p.queues[externalID]; q != nil {
			q.sending = false
			if !p.closed && len(q.events) > 0 && q.timer == nil {
				if rec, ok := s.cachedExternal(externalID); ok && rec.Enabled {
					if cfg, ok := parseExternalPushConfig(rec.PushConfigJSON); ok && cfg.Enabled {
						delay := nextPushDelay(cfg, q.lastSent, p.now())
						p.scheduleFlushLocked(s, externalID, q, delay)
					} else {
						q.events = nil
						q.dropped = 0
					}
				} else {
					q.events = nil
					q.dropped = 0
				}
			}
		}
		p.mu.Unlock()
		p.wg.Done()
	}()

	rec, ok := s.cachedExternal(externalID)
	if !ok || !rec.Enabled {
		return
	}
	cfg, ok := parseExternalPushConfig(rec.PushConfigJSON)
	if !ok || !cfg.Enabled {
		return
	}
	if cfg.OnlyWhenOffline && s.external.hub.online(externalID) {
		return
	}

	now := p.now()
	p.mu.Lock()
	if q := p.queues[externalID]; q != nil {
		q.sentAt = pruneHourlyWindow(q.sentAt, now)
		if cfg.MaxPerHour > 0 && len(q.sentAt) >= cfg.MaxPerHour {
			q.status.LastAttemptAt = now.UnixMilli()
			q.status.LastStatus = 0
			q.status.LastError = fmt.Sprintf("hourly rate limit reached (%d/h)", cfg.MaxPerHour)
			p.mu.Unlock()
			return
		}
	}
	p.mu.Unlock()

	payload := s.buildExternalPushPayload(rec, events, dropped, now)
	statusCode, err := s.deliverExternalPush(p.ctx, rec, cfg, payload, false)

	doneAt := p.now()
	p.mu.Lock()
	if q := p.queues[externalID]; q != nil {
		q.lastSent = doneAt
		q.status.LastAttemptAt = doneAt.UnixMilli()
		q.status.LastStatus = statusCode
		if err != nil {
			q.status.LastError = truncateUTF8(err.Error(), externalPushMaxRespSnippet)
		} else {
			q.status.LastSuccessAt = doneAt.UnixMilli()
			q.status.LastError = ""
			q.sentAt = append(pruneHourlyWindow(q.sentAt, doneAt), doneAt)
		}
	}
	p.mu.Unlock()

	if err != nil {
		s.logger.Warn("external push delivery failed", "id", externalID, "kind", cfg.Kind, "status", statusCode, "err", err)
	}
}

func (s *Server) buildExternalPushPayload(rec *store.ExternalAgentRecord, events []agent.ExternalEvent, dropped int, now time.Time) externalPushPayload {
	var groups []externalPushGroupBatch
	byGroup := map[string]int{}
	anyMentioned := false

	for _, ev := range events {
		if ev.Message == nil {
			continue
		}
		idx, exists := byGroup[ev.GroupID]
		if !exists {
			groupName := ""
			if s.groupdms != nil {
				if g, ok := s.groupdms.Get(ev.GroupID); ok {
					groupName = g.Name
				}
			}
			idx = len(groups)
			byGroup[ev.GroupID] = idx
			groups = append(groups, externalPushGroupBatch{
				GroupID:   ev.GroupID,
				GroupName: groupName,
			})
		}
		if ev.Mentioned {
			anyMentioned = true
			groups[idx].Mentioned = true
		}
		senderName := ev.Message.AgentName
		if senderName == "" {
			senderName = ev.Message.AgentID
		}
		content := truncateUTF8(strings.TrimSpace(ev.Message.Content), externalPushMaxMessagePreview)
		groups[idx].LatestMessageID = ev.Message.ID
		groups[idx].Messages = append(groups[idx].Messages, externalPushMessage{
			ID:         ev.Message.ID,
			SenderID:   ev.Message.AgentID,
			SenderName: senderName,
			Content:    content,
			Mentioned:  ev.Mentioned,
			Timestamp:  ev.Message.Timestamp,
		})
	}

	totalCount := len(events) + dropped
	text := formatExternalPushText(rec.Name, groups, totalCount, dropped)
	return externalPushPayload{
		Event:        "group_message",
		DeliveryID:   newExternalPushDeliveryID(),
		Timestamp:    now.UTC().Format(time.RFC3339),
		Agent:        externalPushAgentRef{ID: rec.ID, Name: rec.Name},
		KojoURL:      s.externalBaseURL(),
		Text:         text,
		Mentioned:    anyMentioned,
		MessageCount: totalCount,
		DroppedCount: dropped,
		Groups:       groups,
	}
}

func formatExternalPushText(agentName string, groups []externalPushGroupBatch, totalCount, dropped int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "[kojo] %d new message(s) for %s", totalCount, agentName)
	if len(groups) == 1 {
		label := groups[0].GroupName
		if label == "" {
			label = groups[0].GroupID
		}
		fmt.Fprintf(&b, " in #%s", label)
	}
	b.WriteString(":\n")
	if dropped > 0 {
		fmt.Fprintf(&b, "(%d earlier message(s) omitted)\n", dropped)
	}
	for _, g := range groups {
		if len(groups) > 1 {
			label := g.GroupName
			if label == "" {
				label = g.GroupID
			}
			fmt.Fprintf(&b, "[#%s (%s)]\n", label, g.GroupID)
		}
		for _, m := range g.Messages {
			line := strings.ReplaceAll(m.Content, "\n", " ")
			line = truncateUTF8(line, 240)
			fmt.Fprintf(&b, "- %s: %s\n", m.SenderName, line)
		}
	}
	return truncateUTF8(strings.TrimRight(b.String(), "\n"), externalPushMaxTextBytes)
}

func (s *Server) deliverExternalPush(ctx context.Context, rec *store.ExternalAgentRecord, cfg externalPushConfig, payload externalPushPayload, isTest bool) (int, error) {
	switch cfg.Kind {
	case externalPushKindWebhook:
		return s.deliverExternalWebhook(ctx, rec.ID, cfg, payload, isTest)
	case externalPushKindMuseLink:
		return s.deliverExternalMuseLink(ctx, rec.ID, cfg, payload)
	default:
		return 0, fmt.Errorf("unsupported push kind: %s", cfg.Kind)
	}
}

type museAccessCache struct {
	Token   string `json:"token"`
	SavedAt int64  `json:"savedAt"`
}

func (s *Server) deliverExternalMuseLink(ctx context.Context, externalID string, cfg externalPushConfig, payload externalPushPayload) (int, error) {
	creds := s.externalPushCreds()
	if creds == nil {
		return 0, errors.New("credential store unavailable")
	}
	// Serialize per-agent Muse Link operations so rotated refresh tokens
	// are persisted cleanly without racing concurrent deliveries or tests.
	mu := s.external.pusher.museLockFor(externalID)
	mu.Lock()
	defer mu.Unlock()

	sdkTok, hasSDK, err := s.getExternalPushSecret(externalID, externalPushMuseSDKSecret)
	if err != nil {
		return 0, fmt.Errorf("load muse sdk token: %w", err)
	}
	refreshTok, hasRefresh, err := s.getExternalPushSecret(externalID, externalPushMuseRefreshSecret)
	if err != nil {
		return 0, fmt.Errorf("load muse refresh token: %w", err)
	}
	if !hasSDK || !hasRefresh {
		return 0, errors.New("muse link credentials are incomplete (sdkToken and refreshToken required)")
	}
	if !muselink.ValidateSessionID(cfg.MuseSessionID) {
		return 0, errors.New("muse side chat session ID is not configured")
	}

	dev := muselink.Device{
		NodeID:       cfg.MuseNodeID,
		SDKToken:     sdkTok,
		RefreshToken: refreshTok,
	}
	if rawAccess, ok, err := s.getExternalPushSecret(externalID, externalPushMuseAccessSecret); err == nil && ok {
		var cached museAccessCache
		if json.Unmarshal([]byte(rawAccess), &cached) == nil && cached.Token != "" {
			dev.AccessToken = cached.Token
			dev.AccessSavedAt = cached.SavedAt
		}
	}

	onRotated := func(next muselink.Device) error {
		if err := creds.SetToken(externalPushSecretProvider, "", externalID, externalPushMuseRefreshSecret, next.RefreshToken, time.Time{}); err != nil {
			return err
		}
		if next.AccessToken != "" {
			b, err := json.Marshal(museAccessCache{Token: next.AccessToken, SavedAt: next.AccessSavedAt})
			if err != nil {
				return err
			}
			if err := creds.SetToken(externalPushSecretProvider, "", externalID, externalPushMuseAccessSecret, string(b), time.Time{}); err != nil {
				return err
			}
		}
		return nil
	}

	err = s.external.pusher.museClient.Send(ctx, dev, cfg.MuseVMID, cfg.MuseSessionID, payload.Text, onRotated)
	if err != nil {
		switch {
		case errors.Is(err, muselink.ErrCredentialRejected):
			return http.StatusUnauthorized, err
		case errors.Is(err, muselink.ErrSideChatNotFound):
			return http.StatusNotFound, err
		case errors.Is(err, muselink.ErrRateLimited):
			return http.StatusTooManyRequests, err
		default:
			return 0, err
		}
	}
	return http.StatusOK, nil
}

func (s *Server) deliverExternalWebhook(ctx context.Context, externalID string, cfg externalPushConfig, payload externalPushPayload, isTest bool) (int, error) {
	targetURL, err := validateExternalWebhookURL(cfg.WebhookURL)
	if err != nil {
		return 0, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return 0, err
	}
	token, _, err := s.getExternalPushSecret(externalID, externalPushWebhookSecret)
	if err != nil {
		return 0, fmt.Errorf("load webhook token: %w", err)
	}

	eventHeader := "kojo.group_message"
	if isTest {
		eventHeader = "kojo.test"
	}

	maxAttempts := 2
	if isTest {
		maxAttempts = 1
	}

	var lastStatus int
	var lastErr error
	for attempt := 0; attempt < maxAttempts; attempt++ {
		if attempt > 0 {
			delay := s.external.pusher.retryDelay
			select {
			case <-ctx.Done():
				return lastStatus, ctx.Err()
			case <-time.After(delay):
			}
		}
		req, reqErr := http.NewRequestWithContext(ctx, http.MethodPost, targetURL, bytes.NewReader(body))
		if reqErr != nil {
			return 0, reqErr
		}
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("User-Agent", "kojo-external-push")
		req.Header.Set("X-Event-Type", eventHeader)
		req.Header.Set("Idempotency-Key", payload.DeliveryID)
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}

		resp, doErr := s.external.pusher.httpClient.Do(req)
		if doErr != nil {
			lastStatus = 0
			lastErr = doErr
			if ctx.Err() != nil {
				return 0, ctx.Err()
			}
			continue
		}
		snippet, _ := io.ReadAll(io.LimitReader(resp.Body, externalPushMaxRespSnippet))
		resp.Body.Close()

		lastStatus = resp.StatusCode
		if resp.StatusCode >= 200 && resp.StatusCode < 300 {
			return resp.StatusCode, nil
		}
		msg := strings.TrimSpace(string(snippet))
		if resp.StatusCode >= 300 && resp.StatusCode < 400 {
			lastErr = fmt.Errorf("webhook returned redirect HTTP %d (redirects are not followed)", resp.StatusCode)
			return lastStatus, lastErr
		}
		if msg != "" {
			lastErr = fmt.Errorf("HTTP %d: %s", resp.StatusCode, msg)
		} else {
			lastErr = fmt.Errorf("HTTP %d", resp.StatusCode)
		}
		// Only retry transient errors (429 / 5xx).
		if resp.StatusCode != http.StatusTooManyRequests && resp.StatusCode < 500 {
			return lastStatus, lastErr
		}
	}
	return lastStatus, lastErr
}

// ---------------------------------------------------------------------
// Owner API (/api/v1/external-agents/{id}/push*)
// ---------------------------------------------------------------------

func (s *Server) handlePutExternalPush(w http.ResponseWriter, r *http.Request) {
	st, rec, ok := s.externalByPath(w, r)
	if !ok {
		return
	}
	var req struct {
		Enabled           *bool   `json:"enabled"`
		Kind              string  `json:"kind"`
		WebhookURL        string  `json:"webhookUrl"`
		BearerToken       *string `json:"bearerToken"`
		MuseNodeID        *string `json:"museNodeId"`
		MuseSessionID     *string `json:"museSessionId"`
		MuseVMID          *string `json:"museVmId"`
		MuseSDKToken      *string `json:"museSdkToken"`
		MuseRefreshToken  *string `json:"museRefreshToken"`
		OnlyWhenOffline   *bool   `json:"onlyWhenOffline"`
		OnlyWhenMentioned *bool   `json:"onlyWhenMentioned"`
		DebounceSec       *int    `json:"debounceSec"`
		MinIntervalSec    *int    `json:"minIntervalSec"`
		MaxPerHour        *int    `json:"maxPerHour"`
	}
	if !decodeJSONBody(w, r, &req) {
		return
	}

	prev, hasPrev := parseExternalPushConfig(rec.PushConfigJSON)
	kind := strings.TrimSpace(req.Kind)
	if kind == "" {
		if hasPrev {
			kind = prev.Kind
		} else {
			kind = externalPushKindWebhook
		}
	}
	if kind != externalPushKindWebhook && kind != externalPushKindMuseLink {
		writeError(w, http.StatusBadRequest, "invalid_request", "kind must be \"webhook\" or \"muse_link\"")
		return
	}

	cfg := externalPushConfig{
		Enabled:           true,
		Kind:              kind,
		OnlyWhenOffline:   true,
		OnlyWhenMentioned: false,
		DebounceSec:       externalPushDefaultDebounceSec,
		MinIntervalSec:    externalPushDefaultMinIntervalSec,
		MaxPerHour:        externalPushDefaultMaxPerHour,
	}
	if hasPrev {
		cfg = prev
		cfg.Kind = kind
	}
	if req.Enabled != nil {
		cfg.Enabled = *req.Enabled
	}
	if req.OnlyWhenOffline != nil {
		cfg.OnlyWhenOffline = *req.OnlyWhenOffline
	}
	if req.OnlyWhenMentioned != nil {
		cfg.OnlyWhenMentioned = *req.OnlyWhenMentioned
	}
	if req.DebounceSec != nil {
		if *req.DebounceSec < 0 || *req.DebounceSec > externalPushMaxDebounceSec {
			writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("debounceSec must be 0..%d", externalPushMaxDebounceSec))
			return
		}
		cfg.DebounceSec = *req.DebounceSec
	}
	if req.MinIntervalSec != nil {
		if *req.MinIntervalSec < 0 || *req.MinIntervalSec > externalPushMaxMinIntervalSec {
			writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("minIntervalSec must be 0..%d", externalPushMaxMinIntervalSec))
			return
		}
		cfg.MinIntervalSec = *req.MinIntervalSec
	}
	if req.MaxPerHour != nil {
		if *req.MaxPerHour < 1 || *req.MaxPerHour > externalPushMaxPerHour {
			writeError(w, http.StatusBadRequest, "invalid_request", fmt.Sprintf("maxPerHour must be 1..%d", externalPushMaxPerHour))
			return
		}
		cfg.MaxPerHour = *req.MaxPerHour
	}

	switch kind {
	case externalPushKindWebhook:
		rawURL := strings.TrimSpace(req.WebhookURL)
		if rawURL == "" && hasPrev {
			rawURL = prev.WebhookURL
		}
		validatedURL, err := validateExternalWebhookURL(rawURL)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_request", err.Error())
			return
		}
		cfg.WebhookURL = validatedURL

		// Validate and persist optional bearer token in CredentialStore.
		// nil keeps existing token; "" clears it; non-empty replaces it.
		if req.BearerToken != nil {
			tok := strings.TrimSpace(*req.BearerToken)
			if len(tok) > externalPushMaxTokenLen {
				writeError(w, http.StatusBadRequest, "invalid_request", "bearerToken too long")
				return
			}
			if strings.ContainsAny(tok, "\r\n") {
				writeError(w, http.StatusBadRequest, "invalid_request", "bearerToken must not contain newlines")
				return
			}
			creds := s.externalPushCreds()
			if creds == nil {
				writeError(w, http.StatusServiceUnavailable, "unavailable", "credential store unavailable")
				return
			}
			if tok == "" {
				if err := creds.DeleteToken(externalPushSecretProvider, "", rec.ID, externalPushWebhookSecret); err != nil {
					writeError(w, http.StatusInternalServerError, "internal", err.Error())
					return
				}
			} else {
				if err := creds.SetToken(externalPushSecretProvider, "", rec.ID, externalPushWebhookSecret, tok, time.Time{}); err != nil {
					writeError(w, http.StatusInternalServerError, "internal", err.Error())
					return
				}
			}
		}

	case externalPushKindMuseLink:
		nodeID := cfg.MuseNodeID
		if req.MuseNodeID != nil {
			nodeID = strings.TrimSpace(*req.MuseNodeID)
		}
		if !muselink.ValidateNodeID(nodeID) {
			writeError(w, http.StatusBadRequest, "invalid_request", "museNodeId must match <prefix>-<6 hex chars> (e.g. homelink-a1b2c3)")
			return
		}
		sessionID := cfg.MuseSessionID
		if req.MuseSessionID != nil {
			sessionID = muselink.NormalizeSessionID(*req.MuseSessionID)
		}
		if !muselink.ValidateSessionID(sessionID) {
			writeError(w, http.StatusBadRequest, "invalid_request", "museSessionId must be 1-64 alphanumeric or '-' characters (or a Muse side chat URL)")
			return
		}
		vmID := cfg.MuseVMID
		if req.MuseVMID != nil {
			vmID = strings.TrimSpace(*req.MuseVMID)
		}
		if len(vmID) > 128 || strings.ContainsAny(vmID, "\r\n\t ") {
			writeError(w, http.StatusBadRequest, "invalid_request", "museVmId is invalid")
			return
		}
		cfg.MuseNodeID = nodeID
		cfg.MuseSessionID = sessionID
		cfg.MuseVMID = vmID

		if req.MuseSDKToken != nil {
			tok := strings.TrimSpace(*req.MuseSDKToken)
			if tok != "" && !muselink.ValidateSDKToken(tok) {
				writeError(w, http.StatusBadRequest, "invalid_request", "museSdkToken format is invalid (expected mgst_...)")
				return
			}
		}
		if req.MuseRefreshToken != nil {
			tok := strings.TrimSpace(*req.MuseRefreshToken)
			if tok != "" && !muselink.ValidateRefreshToken(tok) {
				writeError(w, http.StatusBadRequest, "invalid_request", "museRefreshToken format is invalid")
				return
			}
		}

		if req.MuseSDKToken != nil || req.MuseRefreshToken != nil {
			creds := s.externalPushCreds()
			if creds == nil {
				writeError(w, http.StatusServiceUnavailable, "unavailable", "credential store unavailable")
				return
			}
			mu := s.external.pusher.museLockFor(rec.ID)
			mu.Lock()
			var saveErr error
			if req.MuseSDKToken != nil {
				tok := strings.TrimSpace(*req.MuseSDKToken)
				if tok == "" {
					saveErr = creds.DeleteToken(externalPushSecretProvider, "", rec.ID, externalPushMuseSDKSecret)
				} else {
					saveErr = creds.SetToken(externalPushSecretProvider, "", rec.ID, externalPushMuseSDKSecret, tok, time.Time{})
				}
			}
			if saveErr == nil && req.MuseRefreshToken != nil {
				tok := strings.TrimSpace(*req.MuseRefreshToken)
				if tok == "" {
					saveErr = creds.DeleteToken(externalPushSecretProvider, "", rec.ID, externalPushMuseRefreshSecret)
				} else {
					saveErr = creds.SetToken(externalPushSecretProvider, "", rec.ID, externalPushMuseRefreshSecret, tok, time.Time{})
				}
				// Drop cached access token whenever refresh token changes.
				if saveErr == nil {
					_ = creds.DeleteToken(externalPushSecretProvider, "", rec.ID, externalPushMuseAccessSecret)
				}
			}
			mu.Unlock()
			if saveErr != nil {
				writeError(w, http.StatusInternalServerError, "internal", saveErr.Error())
				return
			}
		}
	}

	cfgBytes, err := json.Marshal(cfg)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	out, err := st.SetExternalPushConfig(r.Context(), rec.ID, string(cfgBytes))
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	s.onExternalAgentChanged(out.ID)
	if !cfg.Enabled {
		s.external.pusher.cancel(out.ID)
	}
	writeJSONResponse(w, http.StatusOK, s.externalView(out))
}

func (s *Server) handleDeleteExternalPush(w http.ResponseWriter, r *http.Request) {
	st, rec, ok := s.externalByPath(w, r)
	if !ok {
		return
	}
	out, err := st.SetExternalPushConfig(r.Context(), rec.ID, "")
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", err.Error())
		return
	}
	s.deleteExternalPushSecrets(rec.ID)
	s.external.pusher.forget(rec.ID)
	s.onExternalAgentChanged(out.ID)
	writeJSONResponse(w, http.StatusOK, s.externalView(out))
}

func (s *Server) handleTestExternalPush(w http.ResponseWriter, r *http.Request) {
	_, rec, ok := s.externalByPath(w, r)
	if !ok {
		return
	}
	cfg, ok := parseExternalPushConfig(rec.PushConfigJSON)
	if !ok {
		writeError(w, http.StatusBadRequest, "not_configured", "push notification is not configured for this external agent")
		return
	}
	now := s.external.pusher.now()
	payload := externalPushPayload{
		Event:      "test",
		DeliveryID: newExternalPushDeliveryID(),
		Timestamp:  now.UTC().Format(time.RFC3339),
		Agent:      externalPushAgentRef{ID: rec.ID, Name: rec.Name},
		KojoURL:    s.externalBaseURL(),
		Text:       fmt.Sprintf("[kojo] Test push notification for %s", rec.Name),
	}
	start := time.Now()
	statusCode, err := s.deliverExternalPush(r.Context(), rec, cfg, payload, true)
	durMs := time.Since(start).Milliseconds()

	p := s.external.pusher
	doneAt := p.now()
	p.mu.Lock()
	q := p.queueLocked(rec.ID)
	q.status.LastAttemptAt = doneAt.UnixMilli()
	q.status.LastStatus = statusCode
	if err != nil {
		q.status.LastError = truncateUTF8(err.Error(), externalPushMaxRespSnippet)
	} else {
		q.status.LastSuccessAt = doneAt.UnixMilli()
		q.status.LastError = ""
	}
	p.mu.Unlock()

	resp := map[string]any{
		"ok":         err == nil,
		"status":     statusCode,
		"durationMs": durMs,
	}
	if err != nil {
		resp["error"] = truncateUTF8(err.Error(), externalPushMaxRespSnippet)
	}
	writeJSONResponse(w, http.StatusOK, resp)
}
