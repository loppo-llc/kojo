package cloudbackup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/loppo-llc/kojo/internal/store"
)

const (
	defaultCatchUpDelay    = 5 * time.Minute
	catchUpStaleThreshold  = 26 * time.Hour
	pruneInterval          = 7 * 24 * time.Hour
	defaultRunTimeout      = 2 * time.Hour
)

var (
	// ErrValidation indicates invalid user-supplied configuration.
	ErrValidation = errors.New("cloudbackup: invalid configuration")
	// ErrAlreadyRunning is returned when a backup run is already in progress.
	ErrAlreadyRunning = errors.New("cloudbackup: backup already running")
	// ErrNotConfigured is returned when repo or required credentials are missing.
	ErrNotConfigured = errors.New("cloudbackup: backup not configured")
	// ErrResticUnavailable is returned when the restic binary cannot be found.
	ErrResticUnavailable = errors.New("cloudbackup: restic binary unavailable")
)

// ManagerOptions configures a cloudbackup Manager.
type ManagerOptions struct {
	Store        *store.Store
	KEK          []byte
	ConfigDir    string
	HomeDir      string
	KojoVersion  string
	ResticPath   string
	Runner       ResticRunner
	Logger       *slog.Logger
	Now          func() time.Time
	CatchUpDelay time.Duration
	RunTimeout   time.Duration
}

// Manager coordinates cloud backup configuration, single-flight execution,
// and daily + catch-up scheduling.
type Manager struct {
	store        *store.Store
	kek          []byte
	configDir    string
	homeDir      string
	kojoVersion  string
	resticPath   string
	runner       ResticRunner
	logger       *slog.Logger
	nowFn        func() time.Time
	catchUpDelay time.Duration
	runTimeout   time.Duration

	mu       sync.Mutex
	running  bool
	started  bool
	baseCtx  context.Context
	cancel   context.CancelFunc
	wakeupCh chan struct{}
	wg       sync.WaitGroup
}

// NewManager creates a Manager. Call Start to launch the background scheduler.
func NewManager(opts ManagerOptions) *Manager {
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	runner := opts.Runner
	if runner == nil {
		runner = ExecResticRunner{}
	}
	nowFn := opts.Now
	if nowFn == nil {
		nowFn = time.Now
	}
	homeDir := opts.HomeDir
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}
	catchUpDelay := opts.CatchUpDelay
	if catchUpDelay <= 0 {
		catchUpDelay = defaultCatchUpDelay
	}
	runTimeout := opts.RunTimeout
	if runTimeout <= 0 {
		runTimeout = defaultRunTimeout
	}
	var kekCopy []byte
	if len(opts.KEK) > 0 {
		kekCopy = append([]byte(nil), opts.KEK...)
	}
	return &Manager{
		store:        opts.Store,
		kek:          kekCopy,
		configDir:    opts.ConfigDir,
		homeDir:      homeDir,
		kojoVersion:  opts.KojoVersion,
		resticPath:   opts.ResticPath,
		runner:       runner,
		logger:       logger,
		nowFn:        nowFn,
		catchUpDelay: catchUpDelay,
		runTimeout:   runTimeout,
		wakeupCh:     make(chan struct{}, 1),
	}
}

// Start launches the daily and startup catch-up scheduler goroutine.
// Safe to call once; subsequent calls are no-ops.
func (m *Manager) Start(parent context.Context) {
	m.mu.Lock()
	if m.started {
		m.mu.Unlock()
		return
	}
	if parent == nil {
		parent = context.Background()
	}
	ctx, cancel := context.WithCancel(parent)
	m.baseCtx = ctx
	m.cancel = cancel
	m.started = true
	m.wg.Add(1)
	m.mu.Unlock()

	go m.schedulerLoop(ctx)
}

// Stop cancels the scheduler and waits for any in-flight backup to finish.
func (m *Manager) Stop() {
	m.mu.Lock()
	cancel := m.cancel
	m.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	m.wg.Wait()
}

// Status returns the current configuration, masked secret status, and state.
func (m *Manager) Status(ctx context.Context) (StatusView, error) {
	cfg, err := LoadConfig(ctx, m.store)
	if err != nil {
		return StatusView{}, err
	}
	stVal, err := LoadState(ctx, m.store)
	if err != nil {
		return StatusView{}, err
	}
	hasAccess, hasSecret, hasPassword, err := SecretPresence(ctx, m.store)
	if err != nil {
		return StatusView{}, err
	}

	m.mu.Lock()
	running := m.running
	m.mu.Unlock()

	resticBin, resticErr := ResolveResticPath(m.resticPath)
	view := StatusView{
		Enabled:                     cfg.Enabled,
		Repo:                        cfg.Repo,
		S3Region:                    cfg.S3Region,
		DailyHourLocal:              cfg.DailyHourLocal,
		IncludeProviderTranscripts:  cfg.IncludeProviderTranscripts,
		KeepDaily:                   cfg.KeepDaily,
		KeepWeekly:                  cfg.KeepWeekly,
		KeepMonthly:                 cfg.KeepMonthly,
		S3AccessKeyIDConfigured:     hasAccess,
		S3SecretAccessKeyConfigured: hasSecret,
		ResticPasswordConfigured:    hasPassword,
		Running:                     running,
		LastSuccessAt:               stVal.LastSuccessAt,
		LastAttemptAt:               stVal.LastAttemptAt,
		LastError:                   stVal.LastError,
		LastWarning:                 stVal.LastWarning,
		LastSnapshotID:              stVal.LastSnapshotID,
		BytesAdded:                  stVal.BytesAdded,
		LastPruneAt:                 stVal.LastPruneAt,
		LastDurationMs:              stVal.LastDurationMs,
		ResticAvailable:             resticErr == nil,
		ResticPath:                  resticBin,
	}
	if hasAccess {
		view.S3AccessKeyID = MaskPlaceholder
	}
	if hasSecret {
		view.S3SecretAccessKey = MaskPlaceholder
	}
	if hasPassword {
		view.ResticPassword = MaskPlaceholder
	}
	if cfg.Enabled {
		view.NextRunAt = NextScheduledRun(m.nowFn(), cfg.DailyHourLocal).Format(time.RFC3339)
	}
	return view, nil
}

// UpdateConfig merges req into the stored configuration and secrets, returning
// the refreshed masked StatusView.
func (m *Manager) UpdateConfig(ctx context.Context, req UpdateRequest) (StatusView, error) {
	cfg, err := LoadConfig(ctx, m.store)
	if err != nil {
		return StatusView{}, err
	}
	if req.Enabled != nil {
		cfg.Enabled = *req.Enabled
	}
	if req.Repo != nil {
		cfg.Repo = strings.TrimSpace(*req.Repo)
	}
	if req.S3Region != nil {
		cfg.S3Region = strings.TrimSpace(*req.S3Region)
	}
	if req.DailyHourLocal != nil {
		cfg.DailyHourLocal = *req.DailyHourLocal
	}
	if req.IncludeProviderTranscripts != nil {
		cfg.IncludeProviderTranscripts = *req.IncludeProviderTranscripts
	}
	if req.KeepDaily != nil {
		cfg.KeepDaily = *req.KeepDaily
	}
	if req.KeepWeekly != nil {
		cfg.KeepWeekly = *req.KeepWeekly
	}
	if req.KeepMonthly != nil {
		cfg.KeepMonthly = *req.KeepMonthly
	}
	if err := cfg.Validate(); err != nil {
		return StatusView{}, fmt.Errorf("%w: %v", ErrValidation, err)
	}

	// Validate secret updates before writing config so we don't leave partial updates.
	if err := SaveSecretUpdates(ctx, m.store, m.kek, req); err != nil {
		return StatusView{}, err
	}
	if err := SaveConfig(ctx, m.store, cfg); err != nil {
		return StatusView{}, err
	}
	m.notifySchedule()
	return m.Status(ctx)
}

// TriggerAsync validates prerequisites, claims the single-flight lock, and
// starts a backup in a background goroutine.
func (m *Manager) TriggerAsync() error {
	ctx := context.Background()
	if err := m.preflight(ctx); err != nil {
		return err
	}

	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return ErrAlreadyRunning
	}
	m.running = true
	parent := m.baseCtx
	if parent == nil {
		parent = context.Background()
	}
	m.wg.Add(1)
	m.mu.Unlock()

	go func() {
		defer m.wg.Done()
		defer func() {
			m.mu.Lock()
			m.running = false
			m.mu.Unlock()
		}()
		runCtx, cancel := context.WithTimeout(parent, m.runTimeout)
		defer cancel()
		if err := m.execute(runCtx); err != nil {
			m.logger.Error("cloudbackup: manual run failed", "err", err)
		}
	}()
	return nil
}

// RunNow executes a backup synchronously under the single-flight lock.
func (m *Manager) RunNow(ctx context.Context) error {
	if err := m.preflight(ctx); err != nil {
		return err
	}
	m.mu.Lock()
	if m.running {
		m.mu.Unlock()
		return ErrAlreadyRunning
	}
	m.running = true
	m.mu.Unlock()

	defer func() {
		m.mu.Lock()
		m.running = false
		m.mu.Unlock()
	}()

	runCtx, cancel := context.WithTimeout(ctx, m.runTimeout)
	defer cancel()
	return m.execute(runCtx)
}

func (m *Manager) preflight(ctx context.Context) error {
	cfg, err := LoadConfig(ctx, m.store)
	if err != nil {
		return err
	}
	if strings.TrimSpace(cfg.Repo) == "" {
		return fmt.Errorf("%w: repo is empty", ErrNotConfigured)
	}
	_, _, hasPassword, err := SecretPresence(ctx, m.store)
	if err != nil {
		return err
	}
	if !hasPassword {
		return fmt.Errorf("%w: restic password is not set", ErrNotConfigured)
	}
	if _, err := ResolveResticPath(m.resticPath); err != nil {
		return fmt.Errorf("%w: %v", ErrResticUnavailable, err)
	}
	return nil
}

func (m *Manager) execute(ctx context.Context) error {
	started := m.nowFn()
	CleanupStaleStageDirs(m.configDir, m.logger)

	cfg, err := LoadConfig(ctx, m.store)
	if err != nil {
		return err
	}
	stVal, err := LoadState(ctx, m.store)
	if err != nil {
		return err
	}
	stVal.LastAttemptAt = started.UTC().Format(time.RFC3339)

	fail := func(cause error) error {
		stVal.LastError = cause.Error()
		stVal.LastDurationMs = m.nowFn().Sub(started).Milliseconds()
		if saveErr := SaveState(context.Background(), m.store, stVal); saveErr != nil {
			m.logger.Warn("cloudbackup: failed to persist error state", "err", saveErr)
		}
		return cause
	}

	if strings.TrimSpace(cfg.Repo) == "" {
		return fail(fmt.Errorf("%w: repo is empty", ErrNotConfigured))
	}
	secrets, err := LoadSecrets(ctx, m.store, m.kek)
	if err != nil {
		return fail(err)
	}
	if secrets.ResticPassword == "" {
		return fail(fmt.Errorf("%w: restic password is not set", ErrNotConfigured))
	}
	resticBin, err := ResolveResticPath(m.resticPath)
	if err != nil {
		return fail(fmt.Errorf("%w: %v", ErrResticUnavailable, err))
	}

	m.logger.Info("cloudbackup: starting backup", "repo", cfg.Repo, "includeProviderTranscripts", cfg.IncludeProviderTranscripts)

	cacheDir := filepath.Join(m.configDir, "run", "restic-cache")
	if err := os.MkdirAll(cacheDir, 0o700); err != nil {
		return fail(fmt.Errorf("cloudbackup: mkdir restic cache: %w", err))
	}

	initialized, err := m.runner.EnsureRepo(ctx, resticBin, cfg.Repo, cfg.S3Region, secrets, cacheDir)
	if err != nil {
		return fail(err)
	}
	if initialized {
		m.logger.Info("cloudbackup: initialized new restic repository", "repo", cfg.Repo)
	}

	stageRes, err := StageDatabases(ctx, StageOptions{
		ConfigDir:                  m.configDir,
		HomeDir:                    m.homeDir,
		Store:                      m.store,
		IncludeProviderTranscripts: cfg.IncludeProviderTranscripts,
		KojoVersion:                m.kojoVersion,
		Now:                        started,
		Logger:                     m.logger,
	})
	if stageRes.Dir != "" {
		defer func() {
			if rerr := os.RemoveAll(stageRes.Dir); rerr != nil {
				m.logger.Warn("cloudbackup: failed to remove stage dir", "dir", stageRes.Dir, "err", rerr)
			}
		}()
	}
	if err != nil {
		return fail(err)
	}

	excludes := BuildExcludePatterns(m.configDir, m.homeDir, stageRes.Dir, cfg.IncludeProviderTranscripts)
	paths := BuildBackupPaths(m.configDir, m.homeDir, stageRes.Dir, cfg.IncludeProviderTranscripts)

	backupRes, err := m.runner.Backup(ctx, resticBin, cfg.Repo, cfg.S3Region, secrets, cacheDir, excludes, paths)
	if err != nil {
		return fail(err)
	}

	now := m.nowFn()
	stVal.LastSuccessAt = now.UTC().Format(time.RFC3339)
	stVal.LastSnapshotID = backupRes.SnapshotID
	stVal.BytesAdded = backupRes.BytesAdded
	stVal.LastError = ""
	stVal.LastWarning = backupRes.Warning
	stVal.LastDurationMs = now.Sub(started).Milliseconds()
	if backupRes.Warning != "" {
		m.logger.Warn("cloudbackup: backup completed with warnings",
			"snapshotId", backupRes.SnapshotID,
			"warning", backupRes.Warning,
		)
	}
	if err := SaveState(context.Background(), m.store, stVal); err != nil {
		m.logger.Warn("cloudbackup: failed to persist success state", "err", err)
	}

	doPrune := ShouldRunPrune(stVal, now)
	if err := m.runner.Forget(ctx, resticBin, cfg.Repo, cfg.S3Region, secrets, cacheDir, cfg, doPrune); err != nil {
		stVal.LastError = "backup succeeded, retention failed: " + err.Error()
		if saveErr := SaveState(context.Background(), m.store, stVal); saveErr != nil {
			m.logger.Warn("cloudbackup: failed to persist forget error state", "err", saveErr)
		}
		return err
	}
	if doPrune {
		stVal.LastPruneAt = m.nowFn().UTC().Format(time.RFC3339)
		stVal.LastDurationMs = m.nowFn().Sub(started).Milliseconds()
		if err := SaveState(context.Background(), m.store, stVal); err != nil {
			m.logger.Warn("cloudbackup: failed to persist prune state", "err", err)
		}
	}

	m.logger.Info("cloudbackup: backup complete",
		"snapshotId", backupRes.SnapshotID,
		"bytesAdded", backupRes.BytesAdded,
		"stagedDBs", len(stageRes.Manifest.Databases),
		"pruned", doPrune,
		"durationMs", stVal.LastDurationMs,
	)
	return nil
}

func (m *Manager) notifySchedule() {
	select {
	case m.wakeupCh <- struct{}{}:
	default:
	}
}

func (m *Manager) schedulerLoop(ctx context.Context) {
	defer m.wg.Done()

	// Schedule one-shot startup catch-up if enabled and last success is >26h old.
	var catchUpC <-chan time.Time
	var catchUpTimer *time.Timer
	if cfg, err := LoadConfig(ctx, m.store); err == nil && cfg.Enabled {
		if stVal, serr := LoadState(ctx, m.store); serr == nil && NeedsCatchUp(stVal, m.nowFn()) {
			m.logger.Info("cloudbackup: scheduling startup catch-up backup", "delay", m.catchUpDelay)
			catchUpTimer = time.NewTimer(m.catchUpDelay)
			catchUpC = catchUpTimer.C
		}
	}
	defer func() {
		if catchUpTimer != nil {
			catchUpTimer.Stop()
		}
	}()

	for {
		var dailyC <-chan time.Time
		var dailyTimer *time.Timer

		cfg, err := LoadConfig(ctx, m.store)
		if err != nil {
			m.logger.Warn("cloudbackup: scheduler failed to load config", "err", err)
			dailyTimer = time.NewTimer(time.Minute)
			dailyC = dailyTimer.C
		} else if cfg.Enabled {
			now := m.nowFn()
			next := NextScheduledRun(now, cfg.DailyHourLocal)
			wait := next.Sub(now)
			if wait < time.Second {
				wait = time.Second
			}
			dailyTimer = time.NewTimer(wait)
			dailyC = dailyTimer.C
		}

		select {
		case <-ctx.Done():
			if dailyTimer != nil {
				dailyTimer.Stop()
			}
			return
		case <-m.wakeupCh:
			if dailyTimer != nil {
				dailyTimer.Stop()
			}
			continue
		case <-catchUpC:
			if dailyTimer != nil {
				dailyTimer.Stop()
			}
			catchUpC = nil
			catchUpTimer = nil
			m.maybeRunScheduled(ctx, true)
		case <-dailyC:
			m.maybeRunScheduled(ctx, false)
		}
	}
}

func (m *Manager) maybeRunScheduled(ctx context.Context, isCatchUp bool) {
	cfg, err := LoadConfig(ctx, m.store)
	if err != nil || !cfg.Enabled {
		return
	}
	if isCatchUp {
		stVal, serr := LoadState(ctx, m.store)
		if serr != nil || !NeedsCatchUp(stVal, m.nowFn()) {
			return
		}
	}
	if err := m.RunNow(ctx); err != nil {
		if errors.Is(err, ErrAlreadyRunning) {
			m.logger.Info("cloudbackup: scheduled run skipped because a run is already active")
			return
		}
		m.logger.Error("cloudbackup: scheduled run failed", "catchUp", isCatchUp, "err", err)
	}
}

// NextScheduledRun returns the next local HH:15 timestamp strictly after now.
func NextScheduledRun(now time.Time, dailyHourLocal int) time.Time {
	loc := now.Location()
	y, mo, d := now.Date()
	candidate := time.Date(y, mo, d, dailyHourLocal, ScheduleMinuteLocal, 0, 0, loc)
	if !candidate.After(now) {
		candidate = time.Date(y, mo, d+1, dailyHourLocal, ScheduleMinuteLocal, 0, 0, loc)
	}
	return candidate
}

// NeedsCatchUp returns true if no successful backup has ever completed or if
// the last successful backup was more than 26 hours ago.
func NeedsCatchUp(stVal State, now time.Time) bool {
	if stVal.LastSuccessAt == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339, stVal.LastSuccessAt)
	if err != nil {
		return true
	}
	return now.Sub(t) > catchUpStaleThreshold
}

// ShouldRunPrune returns true if prune has never run or more than 7 days have
// elapsed since the previous prune.
func ShouldRunPrune(stVal State, now time.Time) bool {
	if stVal.LastPruneAt == "" {
		return true
	}
	t, err := time.Parse(time.RFC3339, stVal.LastPruneAt)
	if err != nil {
		return true
	}
	return now.Sub(t) >= pruneInterval
}
