// Package cloudbackup implements encrypted daily snapshots of kojo's
// configuration directory, SQLite databases (staged consistently via
// VACUUM INTO), and native provider transcripts using restic.
package cloudbackup

import (
	"errors"
	"fmt"
	"strings"
)

const (
	// MaskPlaceholder is returned for configured secret fields on GET/PUT
	// responses and ignored when echoed back on PUT.
	MaskPlaceholder = "********"

	// DefaultDailyHourLocal is the default local hour (04:15) for daily runs.
	DefaultDailyHourLocal = 4
	// ScheduleMinuteLocal is the fixed minute past the hour (:15).
	ScheduleMinuteLocal = 15

	DefaultKeepDaily   = 14
	DefaultKeepWeekly  = 8
	DefaultKeepMonthly = 12

	// SnapshotTag tags all snapshots created by kojo cloudbackup so
	// grouping and retention apply cleanly even as staging paths vary.
	SnapshotTag = "kojo-daily"

	// ManifestFileName is written into the staging directory.
	ManifestFileName = "manifest.json"
	manifestVersion  = 1
)

// Config holds non-secret backup settings persisted in KV.
type Config struct {
	Enabled                    bool   `json:"enabled"`
	Repo                       string `json:"repo"`
	S3Region                   string `json:"s3Region,omitempty"`
	DailyHourLocal             int    `json:"dailyHourLocal"`
	IncludeProviderTranscripts bool   `json:"includeProviderTranscripts"`
	KeepDaily                  int    `json:"keepDaily"`
	KeepWeekly                 int    `json:"keepWeekly"`
	KeepMonthly                int    `json:"keepMonthly"`
}

// DefaultConfig returns the initial configuration before any user edits.
func DefaultConfig() Config {
	return Config{
		Enabled:                    false,
		Repo:                       "",
		DailyHourLocal:             DefaultDailyHourLocal,
		IncludeProviderTranscripts: true,
		KeepDaily:                  DefaultKeepDaily,
		KeepWeekly:                 DefaultKeepWeekly,
		KeepMonthly:                DefaultKeepMonthly,
	}
}

// Validate checks Config fields for range and safety invariants.
func (c Config) Validate() error {
	if strings.ContainsAny(c.Repo, "\r\n\x00") {
		return errors.New("repo must not contain control characters")
	}
	if strings.ContainsAny(c.S3Region, "\r\n\x00 \t") {
		return errors.New("s3Region must not contain whitespace or control characters")
	}
	if c.Enabled && strings.TrimSpace(c.Repo) == "" {
		return errors.New("repo is required when cloud backup is enabled")
	}
	if c.DailyHourLocal < 0 || c.DailyHourLocal > 23 {
		return fmt.Errorf("dailyHourLocal must be between 0 and 23 (got %d)", c.DailyHourLocal)
	}
	if c.KeepDaily < 0 || c.KeepDaily > 3650 {
		return fmt.Errorf("keepDaily must be between 0 and 3650 (got %d)", c.KeepDaily)
	}
	if c.KeepWeekly < 0 || c.KeepWeekly > 3650 {
		return fmt.Errorf("keepWeekly must be between 0 and 3650 (got %d)", c.KeepWeekly)
	}
	if c.KeepMonthly < 0 || c.KeepMonthly > 3650 {
		return fmt.Errorf("keepMonthly must be between 0 and 3650 (got %d)", c.KeepMonthly)
	}
	if c.KeepDaily+c.KeepWeekly+c.KeepMonthly == 0 {
		return errors.New("at least one retention count (keepDaily, keepWeekly, keepMonthly) must be positive")
	}
	return nil
}

// Secrets holds decrypted backup credentials in memory only.
// Never log or serialize this struct to plaintext responses or files.
type Secrets struct {
	S3AccessKeyID     string
	S3SecretAccessKey string
	ResticPassword    string
}

// State records the outcome of backup executions persisted in KV.
type State struct {
	LastSuccessAt  string `json:"lastSuccessAt,omitempty"`
	LastAttemptAt  string `json:"lastAttemptAt,omitempty"`
	LastError      string `json:"lastError,omitempty"`
	LastWarning    string `json:"lastWarning,omitempty"`
	LastSnapshotID string `json:"lastSnapshotId,omitempty"`
	BytesAdded     int64  `json:"bytesAdded"`
	LastPruneAt    string `json:"lastPruneAt,omitempty"`
	LastDurationMs int64  `json:"lastDurationMs,omitempty"`
}

// UpdateRequest is the payload accepted by PUT /api/v1/system/cloud-backup.
// Pointer fields allow partial updates; empty or MaskPlaceholder secret
// values leave the stored secret unchanged.
type UpdateRequest struct {
	Enabled                    *bool   `json:"enabled,omitempty"`
	Repo                       *string `json:"repo,omitempty"`
	S3Region                   *string `json:"s3Region,omitempty"`
	DailyHourLocal             *int    `json:"dailyHourLocal,omitempty"`
	IncludeProviderTranscripts *bool   `json:"includeProviderTranscripts,omitempty"`
	KeepDaily                  *int    `json:"keepDaily,omitempty"`
	KeepWeekly                 *int    `json:"keepWeekly,omitempty"`
	KeepMonthly                *int    `json:"keepMonthly,omitempty"`
	S3AccessKeyID              *string `json:"s3AccessKeyId,omitempty"`
	S3SecretAccessKey          *string `json:"s3SecretAccessKey,omitempty"`
	ResticPassword             *string `json:"resticPassword,omitempty"`
}

// StatusView is the API response shape returned by GET/PUT
// /api/v1/system/cloud-backup. Secret values are always masked.
type StatusView struct {
	Enabled                    bool   `json:"enabled"`
	Repo                       string `json:"repo"`
	S3Region                   string `json:"s3Region"`
	DailyHourLocal             int    `json:"dailyHourLocal"`
	IncludeProviderTranscripts bool   `json:"includeProviderTranscripts"`
	KeepDaily                  int    `json:"keepDaily"`
	KeepWeekly                 int    `json:"keepWeekly"`
	KeepMonthly                int    `json:"keepMonthly"`

	S3AccessKeyID               string `json:"s3AccessKeyId"`
	S3SecretAccessKey           string `json:"s3SecretAccessKey"`
	ResticPassword              string `json:"resticPassword"`
	S3AccessKeyIDConfigured     bool   `json:"s3AccessKeyIdConfigured"`
	S3SecretAccessKeyConfigured bool   `json:"s3SecretAccessKeyConfigured"`
	ResticPasswordConfigured    bool   `json:"resticPasswordConfigured"`

	Running        bool   `json:"running"`
	LastSuccessAt  string `json:"lastSuccessAt,omitempty"`
	LastAttemptAt  string `json:"lastAttemptAt,omitempty"`
	LastError      string `json:"lastError,omitempty"`
	LastWarning    string `json:"lastWarning,omitempty"`
	LastSnapshotID string `json:"lastSnapshotId,omitempty"`
	BytesAdded     int64  `json:"bytesAdded"`
	LastPruneAt    string `json:"lastPruneAt,omitempty"`
	LastDurationMs int64  `json:"lastDurationMs,omitempty"`
	NextRunAt      string `json:"nextRunAt,omitempty"`

	ResticAvailable bool   `json:"resticAvailable"`
	ResticPath      string `json:"resticPath,omitempty"`
}

// StageManifest describes the SQLite databases staged consistently via
// VACUUM INTO for a single snapshot. Written to <stage>/manifest.json.
type StageManifest struct {
	Version     int             `json:"version"`
	Timestamp   string          `json:"timestamp"`
	Host        string          `json:"host"`
	KojoVersion string          `json:"kojoVersion"`
	ConfigDir   string          `json:"configDir"`
	HomeDir     string          `json:"homeDir"`
	Databases   []StagedDBEntry `json:"databases"`
}

// StagedDBEntry records one SQLite database copied into the stage directory.
type StagedDBEntry struct {
	StageRelPath  string `json:"stageRelPath"`
	OriginKind    string `json:"originKind"` // "configdir" or "homedir"
	OriginRelPath string `json:"originRelPath"`
	Size          int64  `json:"size"`
	SHA256        string `json:"sha256"`
}
