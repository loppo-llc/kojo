package agent

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/loppo-llc/kojo/internal/configdir"
	"github.com/loppo-llc/kojo/internal/store"
	"github.com/loppo-llc/kojo/internal/tts"
)

// globalStore is the package-level handle used by the file-scoped helpers
// (transcript, memory, groupdm) that don't carry a *Manager reference.
//
// NewManager registers the agentStore's *store.Store here on success and
// agentStore.Close() clears it. Tests within this package run sequentially
// by default, so the last NewManager wins — sufficient because no test
// creates two managers in flight at once. Concurrent NewManager calls
// (e.g. t.Parallel inside the same package) are not supported and would
// produce undefined cross-test reads on the global handle.
var globalStore atomic.Pointer[store.Store]

// getGlobalStore returns the active *store.Store or nil if NewManager
// hasn't run yet. Callers MUST handle nil — for test fixtures that
// poke *Agent maps without going through NewManager, the helpers return
// a clear error rather than panic on a nil DB handle.
func getGlobalStore() *store.Store { return globalStore.Load() }

// setGlobalStore registers s as the active handle. Pass nil from
// agentStore.Close() so a follow-up helper call after shutdown gets a
// clean "store closed" error rather than reading from a freed *sql.DB.
func setGlobalStore(s *store.Store) { globalStore.Store(s) }

// cronPausedFile names the legacy v0 marker file. Read once at boot during
// migration (LoadCronPaused) and removed after the value is mirrored into
// the kv table; runtime writes go to kv only.
const cronPausedFile = "cron_paused"

// cron_paused is now backed by the kv table per design doc §2.3
//
//	namespace = "scheduler", key = "paused", scope = global, type = string
//
// Value is the literal "true" / "false". A missing row means "not paused"
// (cron defaults to running). Global scope so a deliberate pause
// propagates across peers — the v0 marker file was implicitly per-device
// only because there was no shared layer; the schedule itself is global.
const (
	cronPausedKVNamespace = "scheduler"
	cronPausedKVKey       = "paused"
)

// cronPausedKVTimeout bounds each kv read / write. The flag is touched
// at boot (one read) and on operator pause/resume (one write) — no hot
// path — so a generous timeout is fine; the bound is purely a guard
// against a deadlocked DB wedging the manager.
const cronPausedKVTimeout = 5 * time.Second

// cronPausedMigrationTestHook is a test-only injection point fired
// inside LoadCronPaused AFTER the initial GetKV miss + legacy file
// detection but BEFORE the IfMatchAny PutKV. Tests use it to seed a
// colliding row and exercise the ErrETagMismatch resolution branch
// that is otherwise unreachable via timing in a single-goroutine
// test. Production keeps it nil — the if-guard is a single
// nil-pointer compare in a non-hot path.
var cronPausedMigrationTestHook func()

// reservedAgentKeys lists the JSON fields routed to typed columns or to
// adjacent tables (agent_persona) instead of being parked in
// agents.settings_json on Save. Keep aligned with internal/migrate/importers
// agentsImporter — a key that's stripped on import must also be stripped
// here so the on-disk layout stays consistent across both write paths.
//
//   - id, name, persona       → typed columns / agent_persona
//   - createdAt, updatedAt    → typed int64 columns (rebuilt to RFC3339 on Load)
//   - lastMessage             → runtime cache (would churn etag on every msg)
//   - intervalMinutes,
//     activeStart,activeEnd   → legacy fields stripped on Save (already
//     migrated into cronExpr / silentStart on Load)
//   - cronMessage             → moved to agent_workspace_files (kind=checkin).
//     Must be stripped on Save so a cleared
//     legacy field doesn't survive via the
//     prior-merge path below (omitempty drops
//     the field from m, so without this stripping
//     the prior settings_json's cronMessage would
//     leak back in and resurrect the migration on
//     every subsequent Load).
//
// cronExpr is intentionally NOT reserved — it's the canonical persisted
// field for schedules in v1, and stripping it from settings_json would
// silently discard every schedule on the next Save/Load cycle.
var reservedAgentKeys = map[string]bool{
	"id":              true,
	"name":            true,
	"persona":         true,
	"createdAt":       true,
	"updatedAt":       true,
	"lastMessage":     true,
	"intervalMinutes": true,
	"activeStart":     true,
	"activeEnd":       true,
	"cronMessage":     true,
	// notifySources was the legacy notify-source subsystem (Gmail). The
	// feature is gone; strip the key so a Save migrates the row off the
	// stale field on the next write.
	"notifySources": true,
	// holderPeer / holderPeerName / holderPeerStatus are runtime-only
	// fields populated by Manager.GetRemote / Manager.ListRemote from
	// agent_locks + peer_registry. They MUST NOT leak into
	// settings_json — that would let a stale snapshot of "who held the
	// lock at write time" outlive the lock itself and resurface on the
	// next Load, contradicting the live agent_locks view. The current
	// write path never Saves remote agents (the in-memory map only
	// holds local ones), but stripping defensively here closes the
	// door on a future code path inadvertently routing a GetRemote
	// result through agentToSettings.
	"holderPeer":       true,
	"holderPeerName":   true,
	"holderPeerStatus": true,
	"busy":             true,
	"awaitingAnswer":   true,
	// attention* is the agent-raised "look at me" flag. Runtime-only
	// like busy/awaitingAnswer: a persisted copy would resurrect a
	// stale page on the next Load, long after the operator cleared it.
	"attention":       true,
	"attentionReason": true,
	"attentionAt":     true,
	"attentionCount":  true,
	// Derived from lastTransferSkipsOpID (or a legacy content hash) on load.
	// It is response/runtime state, not a second persisted source of truth.
	"lastTransferSkipsGeneration": true,
	// mission is a create-time transient (materialised into MEMORY.md
	// by ensureAgentDir, then cleared). Strip defensively so no future
	// Save path can leak a still-set value into settings_json.
	"mission": true,
}

// lowerKeySet returns a copy of src whose keys are all canonical-lower.
// Used to build case-insensitive lookup variants of reservedAgentKeys /
// loadStripKeys so a settings_json row with a case-variant key (e.g.
// "NotifySources", "HolderPeer") doesn't slip past the prior-merge /
// load-strip filters. The original maps stay camelCase because the
// delete-by-key loops in agentToSettings / settingsToAgent need to match
// the canonical camelCase shape that json.Marshal(a) emits — only the
// case-insensitive lookups need the lower variant.
func lowerKeySet(src map[string]bool) map[string]bool {
	out := make(map[string]bool, len(src))
	for k, v := range src {
		if !v {
			continue
		}
		out[strings.ToLower(k)] = true
	}
	return out
}

var (
	reservedAgentKeysLower = lowerKeySet(reservedAgentKeys)
	loadStripKeysLower     = lowerKeySet(loadStripKeys)
)

// modeledAgentKeys is the set of JSON keys declared on the Agent struct,
// computed once via reflection at init. Used by agentToSettings to skip
// the forward-compat prior-merge for keys this binary already models.
//
// Without this guard, any Agent field with `omitempty` (or a pointer field
// reset to nil) that the user explicitly CLEARED would be dropped by
// json.Marshal AND then resurrected from prior on the next Save — silently
// rolling back the clear. Visible symptom: user toggles Silent Hours off,
// UI shows the cleared state from the in-memory snapshot, but DB still
// carries the old value and the next DB read (e.g. after kojo-switch-device
// releases the in-memory agent on source) reverts the UI to the prior value.
// TestAgentToSettings_StripsLegacyCronMessage documents the same shape for
// `cronMessage`, which `reservedAgentKeys` handles ad-hoc; this map handles
// every other modeled key uniformly.
//
// The forward-compat merge itself stays in place for keys NOT in this set,
// so a row written by a successor binary that defines new fields still
// survives a downgrade.
var modeledAgentKeys = computeModeledAgentKeys()

func computeModeledAgentKeys() map[string]bool {
	out := make(map[string]bool)
	t := reflect.TypeOf(Agent{})
	for i := 0; i < t.NumField(); i++ {
		f := t.Field(i)
		// Anonymous embedded fields with a JSON-visible shape would
		// promote the inner struct's JSON fields without appearing
		// here, silently re-opening the resurrect window for every
		// promoted key. Panic at init so a future Agent struct edit
		// that adds such an embed fails loud instead of regressing
		// the silent-rollback fix. A `json:"-"` embed (explicit
		// opt-out of JSON exposure) is harmless — its fields never
		// reach settings_json — so allow it through.
		if f.Anonymous && f.Tag.Get("json") != "-" {
			panic("agent.computeModeledAgentKeys: JSON-visible anonymous embedded field on Agent is not supported; extend the loop to walk promoted JSON keys or mark the embed with `json:\"-\"`")
		}
		if !f.IsExported() {
			continue
		}
		tag := f.Tag.Get("json")
		if tag == "" || tag == "-" {
			continue
		}
		name, _, _ := strings.Cut(tag, ",")
		if name == "" {
			name = f.Name
		}
		// Index by lower-case key so the prior-merge lookup in
		// agentToSettings stays case-insensitive — settings_json
		// written by this package is always canonical-lower, but a
		// future binary (or a hand-edited row) could ship a key with
		// different casing, and encoding/json itself is
		// case-insensitive on Unmarshal. Keeping the lookup
		// canonical-lower closes that loophole so a "SilentStart"
		// key can't slip past the modeled-key guard and resurrect.
		out[strings.ToLower(name)] = true
	}
	return out
}

// loadStripKeys lists the keys settingsToAgent() must filter out before
// rehydrating — i.e. keys whose value is owned by a typed column or that
// would actively confuse the unmarshal. The legacy fields stay OUT of this
// set: settingsToAgent must let intervalMinutes / activeStart / activeEnd
// through so normalizeAgent's migration step can read them via the
// transient Legacy* fields and translate them into cronExpr / silentStart.
//
// Save-side stripping (reservedAgentKeys above) is what eventually retires
// the legacy keys from on-disk storage; Load-side stripping cannot, because
// agents that haven't been re-Saved since the cutover still carry them.
var loadStripKeys = map[string]bool{
	"id":          true,
	"name":        true,
	"persona":     true,
	"createdAt":   true,
	"updatedAt":   true,
	"lastMessage": true,
	// holder* fields are runtime-only; strip on Load too in case an
	// older binary wrote them into settings_json before the Save-side
	// guard above existed. Without this a stale "holderPeer=oldPeer"
	// row could surface for a freshly-local agent.
	"holderPeer":       true,
	"holderPeerName":   true,
	"holderPeerStatus": true,
	"busy":             true,
	"awaitingAnswer":   true,
	"attention":        true,
	"attentionReason":  true,
	"attentionAt":      true,
	"attentionCount":   true,
	// mission mirrors the Save-side strip above: a row written by a
	// binary predating that guard must not rehydrate a transient
	// Mission and re-trigger materialisation on an existing agent.
	"mission": true,
}

// agentStore persists agent metadata to the v1 SQLite store.
//
// store.Save / store.Load no longer touch agents.json; the file lives on
// in v0 dirs only. v1 reads and writes go through internal/store APIs
// (agents + agent_persona tables) so the change feed, etag, and version
// columns stay in sync with what the importer wrote during --migrate.
//
// cron_paused was migrated to the kv table in Phase 2c-2 slice 8 — see
// LoadCronPaused / SaveCronPaused. The legacy `<configdir>/agents/cron_paused`
// marker is read once on first LoadCronPaused after upgrade and removed
// after the value is mirrored into kv.
type agentStore struct {
	mu sync.Mutex

	// db is shared with subsystems via the manager.Store() accessor once
	// Phase 2c-2 is complete. The agentStore owns it and closes it via
	// Close().
	db *store.Store

	// dir is the v1 configdir, captured at newStore() time. Used by
	// LoadCronPaused / SaveCronPaused for the legacy marker file
	// migration + cleanup. configdir.Path() racing with shutdown can't
	// redirect those operations to a stale path.
	dir string

	logger *slog.Logger
}

// newStore opens kojo.db at the active configdir and returns an agent-side
// wrapper around it. The caller (NewManager) owns the returned *agentStore
// and is responsible for invoking Close() on shutdown.
func newStore(logger *slog.Logger) (*agentStore, error) {
	dir := configdir.Path()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return nil, fmt.Errorf("ensure configdir: %w", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	db, err := store.Open(ctx, store.Options{ConfigDir: dir})
	if err != nil {
		return nil, fmt.Errorf("open kojo.db: %w", err)
	}
	setGlobalStore(db)
	return &agentStore{db: db, dir: dir, logger: logger}, nil
}

// Store returns the underlying *store.Store so other subsystems (in
// follow-up cutover slices: messages, memory, groupdm) can share the
// connection rather than each opening their own *sql.DB.
func (st *agentStore) Store() *store.Store {
	if st == nil {
		return nil
	}
	return st.db
}

// Close releases the underlying SQLite connection. Idempotent and
// nil-safe so the shutdown path doesn't have to special-case a manager
// whose store was never opened.
func (st *agentStore) Close() error {
	if st == nil || st.db == nil {
		return nil
	}
	// Clear the package-level handle BEFORE closing so a helper call
	// racing with shutdown sees nil rather than a closed *sql.DB. The
	// CompareAndSwap guard avoids clearing a successor manager's handle
	// in tests that overlap newStore() / Close() on the same global.
	globalStore.CompareAndSwap(st.db, nil)
	return st.db.Close()
}

// Save persists every agent in the snapshot. New agents are inserted;
// existing rows are updated. Save is upsert-only — agents removed from
// the in-memory map are tombstoned via the explicit Delete() path, NOT
// inferred here from the snapshot. That separation matters because
// m.save() is fire-and-forget and called from many goroutines: a stale
// snapshot reaching Save() last would otherwise tombstone a concurrently-
// created agent.
//
// Errors are logged but do not abort the loop — manager.save() is fire-
// and-forget in many call sites (some are even `go m.save()`), and
// surfacing a per-row failure to a void return wouldn't help any caller.
// Persistent failures will reproduce on the next save.
func (st *agentStore) Save(agents []*Agent) {
	st.mu.Lock()
	defer st.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	for _, a := range agents {
		if err := st.upsertAgent(ctx, a); err != nil {
			st.logger.Warn("failed to upsert agent", "agent", a.ID, "err", err)
		}
	}
}

// SaveAgentRowOnly writes ONE agent's metadata (agents row only,
// not the persona row) under the store mutex. Used by
// Manager.syncPersona / PutAgentPersona AFTER they have already
// updated the persona row inline under personaSyncMu AND released
// that lock. Calling this while still holding personaSyncMu would
// invert the canonical lock order (m.save() takes store.mu THEN
// personaSyncMu via upsertAgent) and risk deadlock.
//
// Returns the underlying error rather than logging-and-continuing
// so callers can decide whether to surface the failure to the user.
//
// Crucially, this does NOT iterate all agents (unlike Save).
// Iterating while holding a per-agent personaSyncMu would
// deadlock if two syncPersonas for different agents both raced
// through the iteration: each would hold its own persona lock and
// try to acquire the other's via the upsertAgent path. Even with
// the release-before-save discipline above, single-agent semantics
// keeps the API resilient to future regressions.
func (st *agentStore) SaveAgentRowOnly(a *Agent) error {
	if st == nil || st.db == nil {
		return errors.New("agentStore: not initialized")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return st.upsertAgentSkipPersona(ctx, a)
}

// UpdateAgentSetting updates one settings_json field against the current DB
// row. Hub-owned integrations use this while the agent runtime is remote: a
// load-modify-save of the Hub's whole mirror could overwrite unrelated fields
// with a stale snapshot from before the handoff.
func (st *agentStore) UpdateAgentSetting(id, key string, value any, remove bool) error {
	if st == nil || st.db == nil {
		return errors.New("agentStore: not initialized")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	_, err := st.db.UpdateAgent(ctx, id, "", func(rec *store.AgentRecord) error {
		if rec.Settings == nil {
			rec.Settings = make(map[string]any)
		}
		for existing := range rec.Settings {
			if strings.EqualFold(existing, key) {
				delete(rec.Settings, existing)
			}
		}
		if remove {
			return nil
		}
		raw, err := json.Marshal(value)
		if err != nil {
			return err
		}
		var normalized any
		if err := json.Unmarshal(raw, &normalized); err != nil {
			return err
		}
		rec.Settings[key] = normalized
		return nil
	})
	return err
}

const (
	transferSkipsKey             = "lastTransferSkips"
	transferSkipsOpIDKey         = "lastTransferSkipsOpID"
	transferSkipsDismissedGenKey = "lastTransferSkipsDismissedGeneration"
)

var transferSkipsMetadataKeys = [...]string{
	transferSkipsKey,
	transferSkipsOpIDKey,
	transferSkipsDismissedGenKey,
}

// preserveTransferSkipsMetadata makes dst retain the DB's current transfer
// warning state. Manager snapshots do not own these keys, even when their
// Agent value was loaded from an older version of the same row.
func preserveTransferSkipsMetadata(dst, current map[string]any) {
	for _, key := range transferSkipsMetadataKeys {
		delete(dst, key)
		if value, ok := current[key]; ok {
			dst[key] = value
		}
	}
}

// transferSkipsGeneration returns the compare-and-set token for the warning
// currently represented by settings. New rows use the switch op_id. Existing
// rows from before generation tracking get a stable hash of their skip list so
// they remain dismissible after upgrade.
func transferSkipsGeneration(settings map[string]any) string {
	if settings == nil || settings[transferSkipsKey] == nil {
		return ""
	}
	if opID, _ := settings[transferSkipsOpIDKey].(string); opID != "" {
		return opID
	}
	body, err := json.Marshal(settings[transferSkipsKey])
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(body)
	return "legacy-" + hex.EncodeToString(sum[:])
}

// AcknowledgeTransferSkips records acknowledgement of exactly one warning
// generation. The acknowledgement key is intentionally not modeled on Agent:
// agentToSettings therefore preserves it across an older in-flight m.save()
// snapshot, preventing a stale full-row save from resurrecting the warning.
func (st *agentStore) AcknowledgeTransferSkips(id, expectedGeneration string) (bool, error) {
	if st == nil || st.db == nil {
		return false, errors.New("agentStore: not initialized")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	errNoChange := errors.New("transfer skips acknowledgement unchanged")
	const maxAttempts = 3
	for attempt := 0; attempt < maxAttempts; attempt++ {
		acknowledged := false
		_, err := st.db.UpdateAgent(ctx, id, "", func(rec *store.AgentRecord) error {
			generation := transferSkipsGeneration(rec.Settings)
			if generation == "" {
				return errNoChange
			}
			if generation != expectedGeneration {
				return ErrTransferSkipsChanged
			}
			if dismissed, _ := rec.Settings[transferSkipsDismissedGenKey].(string); dismissed == generation {
				return errNoChange
			}
			rec.Settings[transferSkipsDismissedGenKey] = generation
			acknowledged = true
			return nil
		})
		switch {
		case err == nil:
			return acknowledged, nil
		case errors.Is(err, errNoChange):
			return false, nil
		case !errors.Is(err, store.ErrETagMismatch):
			return false, err
		}
		// UpdateAgent detected a concurrent, unrelated row write. Re-read and
		// retry the generation CAS a bounded number of times rather than
		// surfacing a transient 500 to the dismiss button.
	}

	// If the retry budget was exhausted, distinguish a genuinely replaced
	// warning (409) from continued unrelated write contention (500).
	rec, err := st.db.GetAgent(ctx, id)
	if err != nil {
		return false, err
	}
	if transferSkipsGeneration(rec.Settings) != expectedGeneration {
		return false, ErrTransferSkipsChanged
	}
	return false, store.ErrETagMismatch
}

// Upsert writes a single agent through upsertAgent under the store
// mutex and returns the underlying error rather than logging-and-
// continuing as Save() does. Used by paths that must observe the
// write succeed before doing further work — chiefly the fork pre-
// registration that satisfies agent_messages' FK-on-agent_id during
// transcript replay.
func (st *agentStore) Upsert(a *Agent) error {
	if st == nil || st.db == nil {
		return errors.New("agentStore: not initialized")
	}
	st.mu.Lock()
	defer st.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	return st.upsertAgent(ctx, a)
}

// Delete tombstones the agent row. Called from the manager's Delete
// path so the row is invisible whether or not the next Save() runs.
// Idempotent: SoftDeleteAgent is a no-op for already-tombstoned rows.
//
// Only the agents row is tombstoned here. agent_persona / agent_memory
// / agent_messages rows stay live in the DB; they become unreachable
// via the public Get/List APIs because those join against agents and
// filter on deleted_at IS NULL.
func (st *agentStore) Delete(id string) error {
	if st == nil || st.db == nil {
		return errors.New("agentStore: not initialized")
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	return st.db.SoftDeleteAgent(ctx, id)
}

// upsertAgent writes one agent's metadata into the agents table and its
// persona into agent_persona. Both writes use AllowOverwrite-style
// daemon-internal paths because Manager already serializes Save calls
// against per-agent state via the in-memory mu — etag round-tripping
// would only re-add the lock contention without changing observable
// behavior.
//
// Calls Manager.syncPersona / PutAgentPersona must NOT route through
// here while holding personaSyncMu(a.ID) — the lockPersonaSync below
// would self-deadlock. Use upsertAgentSkipPersona for those paths.
func (st *agentStore) upsertAgent(ctx context.Context, a *Agent) error {
	return st.upsertAgentInner(ctx, a, false)
}

// upsertAgentSkipPersona is the variant for callers that already
// updated the persona row inline (under personaSyncMu) and want to
// flush the agents-row metadata without re-acquiring that lock.
// syncPersona is the only intended caller.
func (st *agentStore) upsertAgentSkipPersona(ctx context.Context, a *Agent) error {
	return st.upsertAgentInner(ctx, a, true)
}

func (st *agentStore) upsertAgentInner(ctx context.Context, a *Agent, skipPersona bool) error {
	created, updated := resolveAgentTimestamps(a)
	if err := st.upsertAgentRow(ctx, a, created, updated); err != nil {
		return err
	}
	// CRITICAL: syncPersona / PutAgentPersona MUST NOT call this path
	// while holding personaSyncMu — that would self-deadlock.
	// They handle their own persona-row update inline under the
	// lock, then call upsertAgentSkipPersona which routes here
	// with skipPersona=true.
	if skipPersona {
		return nil
	}
	return st.syncAgentPersonaRow(ctx, a, updated)
}

// resolveAgentTimestamps picks created_at / updated_at from a.CreatedAt
// / a.UpdatedAt, falling back to NowMillis() and to updated for a
// missing created. Pure helper extracted from upsertAgentInner so the
// DB-row and persona-sync halves can be split without duplicating the
// timestamp logic.
func resolveAgentTimestamps(a *Agent) (created, updated int64) {
	created = parseAgentRFC3339Millis(a.CreatedAt)
	updated = parseAgentRFC3339Millis(a.UpdatedAt)
	if updated == 0 {
		updated = store.NowMillis()
	}
	if created == 0 {
		created = updated
	}
	return created, updated
}

// upsertAgentRow performs the agents-row half of upsertAgentInner:
// insert when missing, update with forward-compat settings merge when
// present, no-op when name+settings are byte-identical. Does NOT touch
// the persona row.
func (st *agentStore) upsertAgentRow(ctx context.Context, a *Agent, created, updated int64) error {
	cur, err := st.db.GetAgent(ctx, a.ID)
	switch {
	case errors.Is(err, store.ErrNotFound):
		settings, err := agentToSettings(a, nil)
		if err != nil {
			return fmt.Errorf("encode settings: %w", err)
		}
		rec := &store.AgentRecord{
			ID:       a.ID,
			Name:     a.Name,
			Settings: settings,
		}
		if _, err := st.db.InsertAgent(ctx, rec, store.AgentInsertOptions{
			CreatedAt: created,
			UpdatedAt: updated,
		}); err != nil {
			return fmt.Errorf("insert: %w", err)
		}
		return nil
	case err != nil:
		return fmt.Errorf("get: %w", err)
	}
	// Forward-compat: keys present in cur.Settings that this binary
	// doesn't know about are preserved by merging into the new
	// settings map. Without this a v1.x daemon downgraded to v1
	// would silently drop fields its successor wrote — a regression
	// the design doc (§3.3) calls out explicitly.
	nextSettings, err := agentToSettings(a, cur.Settings)
	if err != nil {
		return fmt.Errorf("encode settings: %w", err)
	}
	// No-op skip: m.save() runs on every state transition (interval
	// changes, message-preview updates, busy clears) and many of those
	// don't change settings at all. Without this short-circuit each
	// bench-clear or shutdown bumps version/etag for every agent and
	// floods the change feed. reflect.DeepEqual works on the JSON-
	// roundtripped maps because every leaf is a JSON-native type.
	if cur.Name == a.Name && reflect.DeepEqual(cur.Settings, nextSettings) {
		return nil
	}
	if _, err := st.db.UpdateAgent(ctx, a.ID, "", func(r *store.AgentRecord) error {
		r.Name = a.Name
		// The row may have changed since the GetAgent above because peer sync
		// writes through the shared store directly. Rebase DB-owned transfer
		// metadata on the transactional value rather than the earlier snapshot.
		latestSettings := make(map[string]any, len(nextSettings)+len(transferSkipsMetadataKeys))
		for key, value := range nextSettings {
			latestSettings[key] = value
		}
		preserveTransferSkipsMetadata(latestSettings, r.Settings)
		r.Settings = latestSettings
		return nil
	}); err != nil {
		return fmt.Errorf("update: %w", err)
	}
	return nil
}

// syncAgentPersonaRow performs the persona-row half of upsertAgentInner:
// take personaSyncMu (per-agent), re-read the live persona.md, then
// either hydrate disk from DB (file missing + DB has body), no-op
// (already in sync / no prior row + empty body), or upsert the DB row
// from disk content.
//
// Persona row mirrors persona.md. Post-cutover (Phase 2c-2) the DB is
// canonical and disk is a hydrated mirror (docs §2.3 / §5.5) — but the
// CLI process still edits persona.md directly, so this sync path
// remains. Skip the upsert when (a) body is unchanged — a fresh
// BodySHA256 equality is the same check the store would do internally
// — or (b) body is empty AND no prior row exists (creating an empty
// row would etag-churn it on the next real persona write).
//
// Lock ordering: this method does NOT take store.mu itself, but its
// callers (Manager.save / Upsert / SaveAgentRowOnly via upsertAgent
// → upsertAgentInner) typically hold store.mu when they reach
// here. The per-agent personaSyncMu is acquired here, so the
// effective acquisition order is store.mu → personaSyncMu — the
// established project-wide ordering. PutAgentPersona / syncPersona
// take personaSyncMu themselves so the read-then-upsert pair below
// cannot race a concurrent Web-client PUT.
func (st *agentStore) syncAgentPersonaRow(ctx context.Context, a *Agent, updated int64) error {
	releaseSync := lockPersonaSync(a.ID)
	defer releaseSync()
	if AgentSealed(a.ID) {
		// Directory is encrypted away: neither hydrate persona.md
		// back nor treat the missing file as a cleared persona.
		return nil
	}

	// Stale-snapshot defeat: m.save() captures `a` early (under
	// m.mu) and releases the manager mutex before this call lands.
	// If a concurrent PutAgentPersona / syncPersona updated disk +
	// DB between snapshot and now, releasing our personaSyncMu
	// during their write means we'd reach this point with `a`
	// reflecting the OLD persona. Writing a.Persona blindly would
	// roll back the DB to the snapshot's view. Re-read the file
	// under personaSyncMu (canonical for the CLI process per the
	// design doc) to get the live state.
	//
	// Branch on read result:
	//   - present + readable: use disk content
	//   - ENOENT (file deleted out from under us): treat as ""
	//     so the row tombstones / no-ops correctly
	//   - real I/O error: SKIP the persona-row write entirely. A
	//     fallback to snapshot would let a stale `a.Persona` from
	//     a long-ago in-memory state revert a fresh DB row that a
	//     concurrent PUT just landed. Better to log + leave the DB
	//     untouched; the next sync retry (no longer in I/O-error
	//     state) reconciles.
	livePersona, fileExists, fileReadErr := readPersonaForSync(a.ID)
	if fileReadErr != nil {
		st.logger.Warn("upsertAgent: skipping persona row write (disk read failed)",
			"agent", a.ID, "err", fileReadErr)
		return nil
	}
	prev, perr := st.db.GetAgentPersona(ctx, a.ID)
	if perr != nil && !errors.Is(perr, store.ErrNotFound) {
		return fmt.Errorf("read persona: %w", perr)
	}

	// Disk-hydrate path. Post-cutover the DB is canonical for persona;
	// disk is a local mirror the CLI reads. On missing-disk + live DB
	// row, hydrate disk from DB instead of clobbering DB to "" — this
	// covers (a) first boot after v0→v1 migration where the importer
	// populated the DB but never wrote disk, (b) any later boot where
	// the operator wiped agentDir manually. Trade-off: `rm persona.md`
	// from the CLI no longer auto-clears; the next load re-hydrates.
	// CLI users that genuinely want to clear persona must round-trip
	// through Web UI / API PUT body="" (PutAgentPersona writes through
	// to DB) or PATCH /api/v1/agents/{id} with persona="" (Manager.
	// Update writes through to DB). There is no SoftDeleteAgentPersona
	// — the schema treats body="" as the canonical clear state. See
	// docs §2.3 / §5.5 (DB canonical, disk mirror).
	if !fileExists && prev != nil && prev.DeletedAt == nil && prev.Body != "" {
		if err := writePersonaFile(a.ID, prev.Body); err != nil {
			st.logger.Warn("upsertAgent: hydrate persona disk from DB failed",
				"agent", a.ID, "err", err)
		}
		return nil
	}

	if !fileExists {
		livePersona = ""
	}
	newSHA := sha256Hex(livePersona)
	switch {
	case prev != nil && prev.BodySHA256 == newSHA:
		// already in sync
	case prev == nil && livePersona == "":
		// no prior row, nothing to write
	default:
		if _, err := st.db.UpsertAgentPersona(ctx, a.ID, livePersona, "", store.AgentInsertOptions{
			UpdatedAt:      updated,
			AllowOverwrite: true,
		}); err != nil {
			return fmt.Errorf("upsert persona: %w", err)
		}
	}
	return nil
}

// sha256Hex returns the lowercase hex-encoded SHA256 of body. Mirrors
// store.SHA256Hex without pulling that helper into the agent package's
// public surface — the import dependency is fine, but the name
// collision with future kojo-side helpers is a foot-gun we'd rather
// avoid.
func sha256Hex(body string) string {
	sum := sha256.Sum256([]byte(body))
	return hex.EncodeToString(sum[:])
}

// Load reads every live agent from the DB, joining persona, and applies
// the same legacy-data normalization the file-based loader did so
// downstream code doesn't have to know which path the row came from.
//
// A row whose settings_json fails to decode is logged and skipped; the
// rest of the agent set still loads. Aborting on one bad row would
// strand every other agent on the daemon.
func (st *agentStore) Load() ([]*Agent, error) {
	st.mu.Lock()
	defer st.mu.Unlock()

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	recs, err := st.db.ListAgents(ctx)
	if err != nil {
		return nil, fmt.Errorf("list agents: %w", err)
	}

	agents := make([]*Agent, 0, len(recs))
	for _, rec := range recs {
		a := &Agent{}
		if err := settingsToAgent(rec, a); err != nil {
			st.logger.Warn("failed to decode agent settings; skipping", "agent", rec.ID, "err", err)
			continue
		}
		// Persona join — best-effort, missing persona is normal for
		// agents created before persona.md was written.
		//
		// upsertAgent skips the agents-row Update when only the persona
		// changed, so agents.updated_at can lag behind persona.updated_at.
		// Take max(agent, persona) for Agent.UpdatedAt so the API surface
		// reflects the most recent mutation regardless of which row it
		// landed in. Without this a persona-only edit looks "older" than
		// it is across a daemon restart.
		if p, err := st.db.GetAgentPersona(ctx, rec.ID); err == nil {
			a.Persona = p.Body
			if p.UpdatedAt > rec.UpdatedAt {
				a.UpdatedAt = millisToRFC3339(p.UpdatedAt)
			}
		} else if !errors.Is(err, store.ErrNotFound) {
			st.logger.Warn("failed to load persona", "agent", rec.ID, "err", err)
		}
		st.normalizeAgent(a)
		agents = append(agents, a)
	}

	// Reconcile MEMORY.md and memory/*.md from disk into their DB
	// rows for every agent we just loaded. This catches:
	//   - legacy agents created before the cutover (no DB row yet)
	//   - CLI-direct edits that landed while the daemon was down
	//   - file deletions that need to tombstone DB rows
	// Best-effort: a single agent's sync failure logs and the rest
	// proceed, so one bad on-disk file can't strand the whole load.
	for _, a := range agents {
		if err := SyncAgentMemoryFromDisk(ctx, st.db, a.ID, st.logger); err != nil {
			st.logger.Warn("memory sync at load failed", "agent", a.ID, "err", err)
		}
	}
	return agents, nil
}

// LoadByID returns a single agent loaded freshly from the
// store. Used by the §3.7 device-switch agent-sync hook to
// reflect a peer-pushed row into the in-memory Manager cache
// without re-running the full Load() side effects (memory.md
// disk sync) that boot wants. Returns store.ErrNotFound when no
// row exists for id.
func (st *agentStore) LoadByID(id string) (*Agent, error) {
	st.mu.Lock()
	defer st.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	rec, err := st.db.GetAgent(ctx, id)
	if err != nil {
		return nil, err
	}
	a := &Agent{}
	if err := settingsToAgent(rec, a); err != nil {
		return nil, fmt.Errorf("settings decode: %w", err)
	}
	if p, perr := st.db.GetAgentPersona(ctx, rec.ID); perr == nil {
		a.Persona = p.Body
		if p.UpdatedAt > rec.UpdatedAt {
			a.UpdatedAt = millisToRFC3339(p.UpdatedAt)
		}
	} else if !errors.Is(perr, store.ErrNotFound) {
		return nil, fmt.Errorf("persona: %w", perr)
	}
	st.normalizeAgent(a)
	return a, nil
}

// agentToSettings encodes Agent into the settings_json blob, dropping
// fields routed to typed columns or to adjacent tables, and merging in
// any previously-unknown keys from prior so a downgraded binary doesn't
// silently strip forward-compatible fields a successor wrote.
//
// The roundtrip via JSON is deliberate: settings_json is canonicalized
// by the same json.Marshal path the rest of the store uses, so the
// computed etag is stable across Save/Load cycles.
func agentToSettings(a *Agent, prior map[string]any) (map[string]any, error) {
	buf, err := json.Marshal(a)
	if err != nil {
		return nil, err
	}
	var m map[string]any
	if err := json.Unmarshal(buf, &m); err != nil {
		return nil, err
	}
	for k := range reservedAgentKeys {
		delete(m, k)
	}
	// Transfer-loss metadata is DB-owned. It is written only by peer sync
	// and the generation-aware acknowledgement path; ordinary Manager.save
	// snapshots must never create, clear, or replace it. In particular, a
	// snapshot captured before a newer transfer must not land afterward and
	// erase that transfer's warning.
	preserveTransferSkipsMetadata(m, prior)
	// Forward-compat: copy keys from prior that this binary doesn't
	// model on Agent. Known keys are owned by the current Agent type
	// (m already has them); unknown keys come from prior so they survive
	// a write by a binary that didn't define them.
	//
	// modeledAgentKeys guard: a field declared on Agent with `omitempty`
	// (or a nil pointer) drops out of json.Marshal when the user clears
	// it. A naive `if _, known := m[k]; known { continue }` would then
	// treat the absence as "prior wins" and resurrect the cleared value
	// — that's the silent-rollback bug behind the user-visible
	// "Silent Hours が kojo-switch-device で巻き戻る" symptom. Skipping
	// every modeled key keeps clears authoritative while still letting
	// genuinely-unknown future fields survive the merge.
	for k, v := range prior {
		// Canonical-lower lookup so a hand-edited / future-binary row
		// that wrote "SilentStart" (or any case variant) is still
		// classified as a modeled / reserved key — encoding/json
		// itself is case-insensitive on Unmarshal, so the wire shape
		// can vary even when this package's writes are canonical.
		kl := strings.ToLower(k)
		if reservedAgentKeysLower[kl] {
			continue
		}
		if modeledAgentKeys[kl] {
			continue
		}
		if _, known := m[k]; known {
			continue
		}
		m[k] = v
	}
	return m, nil
}

// settingsToAgent rehydrates an Agent from a record's column data and
// settings_json. Persona is filled in by Load() after the join; this
// helper deliberately leaves a.Persona zero so an out-of-band caller
// can't accidentally surface stale settings_json["persona"] (the
// reserved-key guard would already have removed it on save, but a row
// written by an older binary may still carry it).
//
// CreatedAt/UpdatedAt are sourced from the typed int64 columns — those
// are authoritative after the importer ran, and the prior file-based
// store wrote RFC3339 strings into both places on every Save. The
// settings JSON copy (if present) is ignored to avoid divergence.
func settingsToAgent(rec *store.AgentRecord, out *Agent) error {
	m := make(map[string]any, len(rec.Settings)+4)
	transferGeneration := transferSkipsGeneration(rec.Settings)
	dismissedGeneration, _ := rec.Settings[transferSkipsDismissedGenKey].(string)
	for k, v := range rec.Settings {
		// loadStripKeys (NOT reservedAgentKeys) — Load must let legacy
		// keys through so normalizeAgent's transient Legacy* fields can
		// catch them and run the migration. The Save side filters them
		// out via the broader reservedAgentKeys set.
		//
		// Case-insensitive lookup via loadStripKeysLower: a hand-edited
		// row (or a future binary writing different casing) could carry
		// "HolderPeer" or "Persona" etc. encoding/json's later
		// Unmarshal into Agent is itself case-insensitive on field
		// match, so without folding the strip the runtime-only holder*
		// fields could still survive into the Agent struct.
		if loadStripKeysLower[strings.ToLower(k)] {
			continue
		}
		m[k] = v
	}
	// Keep the underlying loss record for diagnostics, but suppress it from
	// API/runtime views once this exact transfer generation was acknowledged.
	// A later sync clears the acknowledgement and stamps a fresh op_id.
	if transferGeneration != "" && dismissedGeneration == transferGeneration {
		delete(m, transferSkipsKey)
	}
	m["id"] = rec.ID
	m["name"] = rec.Name
	if rec.CreatedAt != 0 {
		m["createdAt"] = millisToRFC3339(rec.CreatedAt)
	}
	if rec.UpdatedAt != 0 {
		m["updatedAt"] = millisToRFC3339(rec.UpdatedAt)
	}
	buf, err := json.Marshal(m)
	if err != nil {
		return err
	}
	if err := json.Unmarshal(buf, out); err != nil {
		return err
	}
	if len(out.LastTransferSkips) > 0 {
		out.LastTransferSkipsGeneration = transferGeneration
	}
	return nil
}

// normalizeAgent runs the post-load fixups: timestamp normalization,
// legacy intervalMinutes → cronExpr migration, legacy activeStart/activeEnd
// → silentStart/silentEnd, and validation of clamp-able fields. Mutations
// are mirrored back into the DB only on the next Save() — load itself never
// writes (a re-save loop on every boot would churn the change feed for
// cosmetic fixups).
//
// WorkDir is intentionally NOT cleared here even when the path doesn't
// resolve on this peer: agents are global but workDir is peer-local, so
// dropping it would propagate the empty value to every other peer on
// the next Save(). The runtime check at PTY launch time still validates
// existence; an unreachable WorkDir surfaces there as a "directory does
// not exist" error rather than a silent reset. (Phase 4 introduces
// workspace_paths to lift this per-peer.)
func (st *agentStore) normalizeAgent(a *Agent) {
	a.CreatedAt = normalizeTimestamp(a.CreatedAt)
	a.UpdatedAt = normalizeTimestamp(a.UpdatedAt)

	// Migrate the pre-rename backend identifiers ("custom" → "custom-claude",
	// "llama.cpp" → "custom-bare"). Read-path only, like the grok model
	// rewrite above it: the row keeps the old string until its next save, so
	// a peer still running an older kojo build can continue to read it.
	if migrated := NormalizeToolName(a.Tool); migrated != a.Tool {
		st.logger.Debug("migrated legacy tool name", "agent", a.ID, "from", a.Tool, "to", migrated)
		// Preserve legacy gemini / gemini-api default model before moving to ToolPi.
		if (a.Tool == "gemini" || a.Tool == "gemini-api") && a.Model == "" && a.CustomBaseURL == "" {
			a.Model = GeminiDefaultModel
		}
		a.Tool = migrated
	}

	// Rewrite a retired Gemini TTS model to its replacement. Read-path
	// only, like the migrations around it: the row keeps the old id until
	// its next save.
	if a.TTS != nil && (a.TTS.Provider == "" || a.TTS.Provider == tts.ProviderGemini) {
		a.TTS.Model = tts.MigrateModel(a.TTS.Model)
	}

	// Migrate retired grok model ids to the current default. grok CLI
	// 0.2.91 dropped "grok-build" and 1.0.3 dropped
	// "grok-composer-2.5-fast" (1.0.40's models endpoint lists grok-4.7,
	// grok-4.7-build-fast, grok-4.6 and grok-4.5); passing a dropped id
	// errors "unknown model id". After the model rewrite, clamp any effort
	// the new model no longer accepts (e.g. a legacy composer agent stored
	// max, which no grok model advertises) back down to "high".
	// This is a read-path rewrite (the row itself keeps the old value until
	// the next save), so it runs on every hydration — log at Debug to avoid
	// per-turn spam. The clamp is scoped to grok models: rewriting effort
	// for every unknown/future model would silently downgrade custom
	// configurations on their next save.
	if current := normalizeRetiredGrokModel(a.Tool, a.Model); current != a.Model {
		st.logger.Debug("migrated retired grok model", "agent", a.ID, "from", a.Model, "to", current)
		a.Model = current
	}
	if a.Tool == "grok" && grokEffortModels[a.Model] && a.Effort != "" && !ValidToolModelEffort(a.Tool, a.Model, a.Effort) {
		st.logger.Debug("stored effort no longer valid for grok model, clamping to high",
			"agent", a.ID, "model", a.Model, "effort", a.Effort)
		a.Effort = "high"
	}

	// Migrate legacy intervalMinutes → cronExpr. The transient
	// LegacyIntervalMinutes field captures the old JSON key so a row
	// written before the cutover can be rehydrated; intervalToCronExpr
	// returns "" for values outside the legacy whitelist (5/10/30/60/240/
	// 1440), in which case we disable scheduling rather than translate to
	// a silently-wrong cadence.
	if a.CronExpr == "" && a.LegacyIntervalMinutes > 0 {
		a.CronExpr = intervalToCronExpr(a.LegacyIntervalMinutes, a.ID)
		if a.CronExpr == "" {
			st.logger.Warn("legacy intervalMinutes outside allowed whitelist; disabling schedule",
				"agent", a.ID, "intervalMinutes", a.LegacyIntervalMinutes)
		}
	}
	a.LegacyIntervalMinutes = 0

	// Validate loaded cronExpr — clear invalid values so the agent
	// loads with scheduling disabled instead of crashing the cron
	// scheduler at Start(). Also expand any "@preset:N" sentinel that
	// somehow landed in the DB (peer-replicated row, hand-edited JSON,
	// pre-resolve regression) so the runtime scheduler always sees a
	// real 5-field expression. The Save side resolves sentinels too;
	// this is a belt-and-suspenders for inputs that bypassed it.
	if a.CronExpr != "" {
		if err := ValidateCronExpr(a.CronExpr); err != nil {
			st.logger.Warn("invalid cronExpr in stored data, disabling schedule",
				"agent", a.ID, "cronExpr", a.CronExpr, "err", err)
			a.CronExpr = ""
		} else {
			a.CronExpr = ResolveCronPreset(a.CronExpr, a.ID)
		}
	}

	if !ValidResumeIdle(a.ResumeIdleMinutes) {
		st.logger.Warn("invalid resumeIdleMinutes in stored data, resetting to default",
			"agent", a.ID, "value", a.ResumeIdleMinutes)
		a.ResumeIdleMinutes = 0
	}
	if !ValidBackgroundMax(a.BackgroundMaxMinutes) {
		st.logger.Warn("invalid backgroundMaxMinutes in stored data, resetting to default",
			"agent", a.ID, "value", a.BackgroundMaxMinutes)
		a.BackgroundMaxMinutes = 0
	}
	if !ValidThreadIdle(a.ThreadIdleMinutes) {
		st.logger.Warn("invalid threadIdleMinutes in stored data, resetting to default",
			"agent", a.ID, "value", a.ThreadIdleMinutes)
		a.ThreadIdleMinutes = 0
	}
	// Same defence for timeoutMinutes: cronRunContext treats any negative
	// value as "no timeout", so a hand-edited -5 would silently mean
	// unbounded. Normalize out-of-range values to 0 (= runtime default).
	if !ValidTimeout(a.TimeoutMinutes) {
		st.logger.Warn("invalid timeoutMinutes in stored data, resetting to default",
			"agent", a.ID, "value", a.TimeoutMinutes)
		a.TimeoutMinutes = 0
	}
	if a.LegacyActiveStart != "" && a.LegacyActiveEnd != "" && a.SilentStart == "" && a.SilentEnd == "" {
		a.SilentStart = a.LegacyActiveEnd
		a.SilentEnd = a.LegacyActiveStart
		if a.NotifyDuringSilent == nil {
			t := true
			a.NotifyDuringSilent = &t
		}
		st.logger.Info("migrated active hours → silent hours",
			"agent", a.ID,
			"silentStart", a.SilentStart, "silentEnd", a.SilentEnd)
	}
	a.LegacyActiveStart = ""
	a.LegacyActiveEnd = ""

	if err := ValidSilentHours(a.SilentStart, a.SilentEnd); err != nil {
		st.logger.Warn("invalid silent hours in stored data, clearing",
			"agent", a.ID, "start", a.SilentStart, "end", a.SilentEnd, "err", err)
		a.SilentStart = ""
		a.SilentEnd = ""
	}
}

// parseAgentRFC3339Millis converts an RFC3339 string to ms-since-epoch
// for the agents table's int64 created_at / updated_at columns. Returns
// 0 when the input is empty or unparseable; upsertAgent falls back to
// store.NowMillis() in that case so the DB row never carries a 0
// timestamp.
//
// The agents.go importer has a similar helper; this one is local to
// avoid pulling internal/migrate/importers (a sibling package) into
// the agent runtime path.
func parseAgentRFC3339Millis(s string) int64 {
	if s == "" {
		return 0
	}
	t, err := time.Parse(time.RFC3339, s)
	if err != nil {
		return 0
	}
	return t.UnixMilli()
}

// millisToRFC3339 converts ms-since-epoch back to a local-tz RFC3339
// string for *Agent.CreatedAt / UpdatedAt. Returns "" for a zero input
// so callers can treat 0 as "unset".
func millisToRFC3339(ms int64) string {
	if ms == 0 {
		return ""
	}
	return time.UnixMilli(ms).Local().Format(time.RFC3339)
}

// parseCronPausedRow returns the boolean reading of a kv row claiming to
// hold the cron pause state. Returns ok=false if the row is malformed —
// type/scope/secret mismatch or value other than the literal "true"/"false".
// Caller fails closed on ok=false (treats the flag as paused) so a corrupt
// row produced by peer replication or manual SQL surgery doesn't silently
// run schedules on what should be a paused install.
func parseCronPausedRow(rec *store.KVRecord) (paused, ok bool) {
	if rec == nil {
		return false, false
	}
	if rec.Type != store.KVTypeString || rec.Scope != store.KVScopeGlobal || rec.Secret {
		return false, false
	}
	switch rec.Value {
	case "true":
		return true, true
	case "false":
		return false, true
	default:
		return false, false
	}
}

// LoadCronPaused returns true if cron is paused. The flag is canonically
// stored in the kv table (namespace="scheduler", key="paused"); a missing
// row means "not paused".
//
// Migration: on first call after upgrade from v0, if the kv row is absent
// AND the legacy marker file exists, mirror the value into kv (using
// IfMatchAny so a concurrent peer-replicated insert can't be silently
// overwritten) and remove the file. A failed kv write leaves the file in
// place so a retry on the next boot picks it up.
//
// Failure posture: kv read errors and malformed rows fail CLOSED (return
// true). An operator who deliberately paused cron does not want a transient
// DB hiccup or a corrupt-row peer-replication event to silently resume
// schedules. The legitimate "fresh install / no row / no file" case is
// distinguished by store.ErrNotFound and falls through to the file check;
// any OTHER error path biases toward staying paused. Operator sees the
// Warn log and investigates the DB rather than discovering cron silently
// ran during a paused window.
func (st *agentStore) LoadCronPaused() bool {
	ctx, cancel := context.WithTimeout(context.Background(), cronPausedKVTimeout)
	defer cancel()

	rec, err := st.db.GetKV(ctx, cronPausedKVNamespace, cronPausedKVKey)
	switch {
	case err == nil:
		// Row present — value is the source of truth. Validate
		// row-shape; treat malformed rows as "paused" (fail closed)
		// so a peer-replicated junk row doesn't silently un-pause.
		paused, ok := parseCronPausedRow(rec)
		if !ok {
			st.logger.Warn("LoadCronPaused: malformed kv row; failing closed (paused)",
				"value", rec.Value, "type", rec.Type, "scope", rec.Scope, "secret", rec.Secret)
			return true
		}
		// Tolerate a pre-existing legacy file (e.g. a v0 → v1 → v0 → v1
		// round trip) by removing it once kv is authoritative; best-
		// effort.
		_ = os.Remove(filepath.Join(st.dir, "agents", cronPausedFile))
		return paused
	case errors.Is(err, store.ErrNotFound):
		// Fall through to legacy-file migration.
	default:
		st.logger.Warn("LoadCronPaused: kv read failed; failing closed (paused)",
			"err", err)
		return true
	}

	// kv miss. Check legacy marker file.
	legacyPath := filepath.Join(st.dir, "agents", cronPausedFile)
	if _, statErr := os.Stat(legacyPath); statErr != nil {
		if errors.Is(statErr, fs.ErrNotExist) {
			// No file either → never been paused. Default false
			// (legitimate fresh-install case, not an error).
			return false
		}
		// Real I/O error reading the legacy path (EACCES on a
		// hardened filesystem, transient I/O failure, etc.). We
		// can't tell whether the file says "paused" or not, so
		// fail closed for this boot — operator's prior pause may
		// or may not still be in effect, biasing toward "paused"
		// matches the kv-error policy and the rest of the routine.
		st.logger.Warn("LoadCronPaused: legacy file stat failed; failing closed (paused)",
			"path", legacyPath, "err", statErr)
		return true
	}

	// Test-only injection point: tests use this to slide a colliding
	// kv row into the table before the migration PutKV runs, so the
	// IfMatchAny ErrETagMismatch branch is exercised end-to-end.
	if cronPausedMigrationTestHook != nil {
		cronPausedMigrationTestHook()
	}

	// File exists → "paused". Mirror into kv with IfMatchAny so a
	// concurrent insert (peer replication, two processes booting
	// simultaneously) doesn't get clobbered. On collision, re-read
	// the row and honour whatever's there.
	mig := &store.KVRecord{
		Namespace: cronPausedKVNamespace,
		Key:       cronPausedKVKey,
		Value:     "true",
		Type:      store.KVTypeString,
		Scope:     store.KVScopeGlobal,
	}
	_, err = st.db.PutKV(ctx, mig, store.KVPutOptions{IfMatchETag: store.IfMatchAny})
	switch {
	case err == nil:
		// We won the race. Drop the legacy file.
		if rmErr := os.Remove(legacyPath); rmErr != nil && !os.IsNotExist(rmErr) {
			st.logger.Warn("LoadCronPaused: legacy file unlink failed after kv mirror",
				"path", legacyPath, "err", rmErr)
		}
		return true
	case errors.Is(err, store.ErrETagMismatch):
		// Someone beat us to the row. Re-read; honour whatever
		// they wrote. The legacy file is no longer authoritative
		// regardless of what we read back, so drop it.
		rec, getErr := st.db.GetKV(ctx, cronPausedKVNamespace, cronPausedKVKey)
		if getErr != nil {
			// Re-read failed. Keep the file in place; next boot
			// retries. Fail closed for this boot.
			st.logger.Warn("LoadCronPaused: post-collision kv re-read failed; failing closed (paused)",
				"err", getErr)
			return true
		}
		paused, ok := parseCronPausedRow(rec)
		if !ok {
			st.logger.Warn("LoadCronPaused: post-collision kv row malformed; failing closed (paused)",
				"value", rec.Value, "type", rec.Type, "scope", rec.Scope, "secret", rec.Secret)
			return true
		}
		if rmErr := os.Remove(legacyPath); rmErr != nil && !os.IsNotExist(rmErr) {
			st.logger.Warn("LoadCronPaused: legacy file unlink failed after collision-resolve",
				"path", legacyPath, "err", rmErr)
		}
		return paused
	default:
		st.logger.Warn("LoadCronPaused: legacy file present but kv mirror failed; will retry next boot, failing closed for this boot",
			"err", err)
		return true // honour the file so the operator's pause sticks.
	}
}

// SaveCronPaused upserts the kv row reflecting the paused flag and best-
// effort removes the legacy marker file. Returns an error so the caller
// (Manager.SetCronPaused → HTTP handler) can refuse the toggle when the
// underlying store is unreachable, rather than acknowledging a request
// that hasn't been persisted.
//
// The legacy file is NOT written as a fallback on kv failure: a stray
// file from a prior boot would confuse the next LoadCronPaused, which
// already favours "paused" on any ambiguous read. Cleanup of the legacy
// file is best-effort; failures there are logged but do not fail the
// SaveCronPaused call (kv is authoritative once written).
func (st *agentStore) SaveCronPaused(paused bool) error {
	ctx, cancel := context.WithTimeout(context.Background(), cronPausedKVTimeout)
	defer cancel()

	val := "false"
	if paused {
		val = "true"
	}
	rec := &store.KVRecord{
		Namespace: cronPausedKVNamespace,
		Key:       cronPausedKVKey,
		Value:     val,
		Type:      store.KVTypeString,
		Scope:     store.KVScopeGlobal,
	}
	if _, err := st.db.PutKV(ctx, rec, store.KVPutOptions{}); err != nil {
		st.logger.Warn("SaveCronPaused: kv write failed", "paused", paused, "err", err)
		return fmt.Errorf("save cron paused: %w", err)
	}

	// Remove the legacy marker if it survived a prior crash between
	// the kv write and the file unlink. Best-effort — kv is already
	// authoritative; a leftover file gets cleaned up by the next
	// LoadCronPaused or by `kojo --clean legacy` (slice 19).
	legacyPath := filepath.Join(st.dir, "agents", cronPausedFile)
	if err := os.Remove(legacyPath); err != nil && !os.IsNotExist(err) {
		st.logger.Warn("SaveCronPaused: legacy file unlink failed",
			"path", legacyPath, "err", err)
	}
	return nil
}

// agentsDir returns the base directory for all per-agent on-disk
// artifacts. After the Phase 2c-2 cutover (slices 5–13) the only
// files still hosted under each per-agent subdir are:
//
//   - the FTS index dir (index/)
//   - the persona.md / MEMORY.md / memory/*.md disk mirrors that
//     the CLI subprocess (claude / codex / grok) reads at chat time
//   - persona_summary.md (regeneratable cache)
//   - the per-agent CLI workspace (.claude/ and .codex/ if the
//     codex CLI happens to create one — codex's primary session
//     store is global at ~/.codex/sessions/, see
//     docs/multi-device-storage.md §5.5.1.3)
//   - chat_history/ (external-platform — Slack etc. — local cache;
//     cursor lives in DB, see internal/chathistory/store.go)
//   - any legacy file left mid-migration that the runtime now
//     reads from kv / DB / blob: tasks.json (slice 5),
//     autosummary_marker (slice 9), .cron_last (slice 12),
//     avatar.<ext> (slice 13), and credentials.json (migrated
//     into credentials.db by internal/agent/credential.go's
//     migrateLegacy)
//
// Canonical persona, MEMORY, memory entries, transcripts, tasks,
// the autosummary marker (kv), cron pause state (kv), the cron
// throttle (kv slice 12), the avatar blob (blob.ScopeGlobal slice
// 13), credentials, etc. all live outside agentsDir: the avatar
// BODY at <configdir>/global/agents/<id>/avatar.<ext> (blob.Store's
// root is configdir.Path itself, the per-scope subdir is just the
// scope name) with its metadata in the blob_refs table;
// credentials.db sits at configdir.Path() directly; everything
// else is in kojo.db.
func agentsDir() string {
	return filepath.Join(configdir.Path(), "agents")
}

// agentDir returns the data directory for a specific agent.
func agentDir(id string) string {
	return filepath.Join(agentsDir(), id)
}
