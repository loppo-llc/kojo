package cloudbackup

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
)

const (
	homebrewResticPath = "/opt/homebrew/bin/restic"
	maxErrTailBytes    = 2048
)

// ResolveResticPath locates the restic binary, checking override first, then
// Homebrew's default macOS location, then PATH via exec.LookPath.
func ResolveResticPath(override string) (string, error) {
	if override != "" {
		if info, err := os.Stat(override); err == nil && !info.IsDir() {
			return override, nil
		}
		return "", fmt.Errorf("restic binary not found at %s", override)
	}
	if runtime.GOOS == "darwin" {
		if info, err := os.Stat(homebrewResticPath); err == nil && !info.IsDir() {
			return homebrewResticPath, nil
		}
	}
	p, err := exec.LookPath("restic")
	if err != nil {
		return "", fmt.Errorf("restic binary not found in /opt/homebrew/bin or PATH: %w", err)
	}
	return p, nil
}

// BuildBackupPaths returns the existing source paths to pass to `restic backup`.
func BuildBackupPaths(configDir, homeDir, stageDir string, includeProviderTranscripts bool) []string {
	cfgClean := filepath.Clean(configDir)
	paths := []string{cfgClean}

	// Pass stageDir explicitly even when it lives under <configdir>/run/:
	// restic's `--exclude <configdir>/run/**` stops traversal at run/, so
	// listing stageDir as a backup path (paired with negative excludes)
	// ensures only the active stage directory is backed up from run/.
	if stageDir != "" {
		paths = append(paths, filepath.Clean(stageDir))
	}

	if !includeProviderTranscripts || homeDir == "" {
		return paths
	}

	candidates := []string{
		// Claude
		filepath.Join(homeDir, ".claude", "projects"),
		filepath.Join(homeDir, ".claude", "history.jsonl"),
		filepath.Join(homeDir, ".claude", "personas"),
		filepath.Join(homeDir, ".claude", "CLAUDE.md"),
		filepath.Join(homeDir, ".claude", "settings.json"),
		// Codex
		filepath.Join(homeDir, ".codex", "sessions"),
		filepath.Join(homeDir, ".codex", "history.jsonl"),
		filepath.Join(homeDir, ".codex", "generated_images"),
		filepath.Join(homeDir, ".codex", "config.toml"),
		filepath.Join(homeDir, ".codex", "AGENTS.md"),
		// Gemini (agy)
		filepath.Join(homeDir, ".gemini", "antigravity-cli", "conversations"),
		filepath.Join(homeDir, ".gemini", "antigravity-cli", "brain"),
		filepath.Join(homeDir, ".gemini", "antigravity-cli", "history.jsonl"),
		filepath.Join(homeDir, ".gemini", "antigravity-cli", "annotations"),
		filepath.Join(homeDir, ".gemini", "antigravity-cli", "implicit"),
		filepath.Join(homeDir, ".gemini", "personas"),
		filepath.Join(homeDir, ".gemini", "config"),
		// Grok
		filepath.Join(homeDir, ".grok", "sessions"),
		filepath.Join(homeDir, ".grok", "memory"),
		filepath.Join(homeDir, ".grok", "memory-v2"),
		filepath.Join(homeDir, ".grok", "projects"),
	}

	for _, p := range candidates {
		if _, err := os.Lstat(p); err == nil {
			paths = append(paths, p)
		}
	}
	return paths
}

// BuildExcludePatterns builds the restic --exclude arguments.
// Raw SQLite files (.db / -wal / -shm), caches (including attachment blobs),
// temp dirs, virtualenvs, and runtime sockets are excluded; the active
// stageDir under <configdir>/run/ is re-included via negative exclude patterns.
func BuildExcludePatterns(configDir, homeDir, stageDir string, includeProviderTranscripts bool) []string {
	cfg := filepath.Clean(configDir)
	patterns := []string{
		filepath.Join(cfg, "*.db*"),
		filepath.Join(cfg, "kojo.lock"),
		filepath.Join(cfg, "run", "**"),
	}
	if stageDir != "" {
		st := filepath.Clean(stageDir)
		patterns = append(patterns,
			"!"+st,
			"!"+filepath.Join(st, "**"),
		)
	}
	patterns = append(patterns,
		filepath.Join(cfg, "tts-cache"),
		filepath.Join(cfg, "tts-cache", "**"),
		filepath.Join(cfg, "snapshots"),
		filepath.Join(cfg, "snapshots", "**"),
		filepath.Join(cfg, "global", "agents", "*", "attach"),
		filepath.Join(cfg, "global", "agents", "*", "attach", "**"),
		filepath.Join(cfg, "agents", "*", "temp"),
		filepath.Join(cfg, "agents", "*", "temp", "**"),
		filepath.Join(cfg, "local", "agents", "*", "temp"),
		filepath.Join(cfg, "local", "agents", "*", "temp", "**"),
		filepath.Join(cfg, "agents", "*", "index"),
		filepath.Join(cfg, "agents", "*", "index", "**"),
		filepath.Join(cfg, "local", "agents", "*", "index"),
		filepath.Join(cfg, "local", "agents", "*", "index", "**"),
		filepath.Join(cfg, "agents", "*", "venv"),
		filepath.Join(cfg, "agents", "*", "venv", "**"),
		"**/.venv",
		"**/.venv/**",
		"**/node_modules",
		"**/node_modules/**",
		"**/__pycache__",
		"**/__pycache__/**",
		filepath.Join(cfg, "agents", "*", "workdir"),
		filepath.Join(cfg, "agents", "*", "workdir", "**"),
		filepath.Join(cfg, "agents", "*", "proxy_cache"),
		filepath.Join(cfg, "agents", "*", "proxy_cache", "**"),
		filepath.Join(cfg, "agents", "*", ".kojo", "attach"),
		filepath.Join(cfg, "agents", "*", ".kojo", "attach", "**"),
		filepath.Join(cfg, "agents", "*", ".opencode-home", "data", "opencode", "opencode.db*"),
		filepath.Join(cfg, "agents", "*", "memory", "*.db*"),
	)
	if includeProviderTranscripts && homeDir != "" {
		patterns = append(patterns,
			filepath.Join(filepath.Clean(homeDir), ".gemini", "antigravity-cli", "brain", "**", ".system_generated", "tasks", "*.log"),
		)
	}
	return patterns
}

// BackupResult holds parsed fields from restic's JSON summary output.
type BackupResult struct {
	SnapshotID      string
	BytesAdded      int64
	BytesAddedPack  int64
	FilesNew        int64
	FilesChanged    int64
	FilesUnmodified int64
	Warning         string
}

type resticSummaryMsg struct {
	MessageType     string `json:"message_type"`
	SnapshotID      string `json:"snapshot_id"`
	DataAdded       int64  `json:"data_added"`
	DataAddedPacked int64  `json:"data_added_packed"`
	FilesNew        int64  `json:"files_new"`
	FilesChanged    int64  `json:"files_changed"`
	FilesUnmodified int64  `json:"files_unmodified"`
	Item            string `json:"item"`
	Error           *struct {
		Message string `json:"message"`
	} `json:"error"`
}

// ResticRunner executes restic commands. Swappable in tests.
type ResticRunner interface {
	EnsureRepo(ctx context.Context, resticBin, repo, s3Region string, secrets Secrets, cacheDir string) (initialized bool, err error)
	Backup(ctx context.Context, resticBin, repo, s3Region string, secrets Secrets, cacheDir string, excludes, paths []string) (BackupResult, error)
	Forget(ctx context.Context, resticBin, repo, s3Region string, secrets Secrets, cacheDir string, cfg Config, prune bool) error
	Restore(ctx context.Context, resticBin, repo, s3Region string, secrets Secrets, cacheDir, snapshotID, targetDir string, includes []string) error
}

// ExecResticRunner runs the real restic CLI via os/exec.
type ExecResticRunner struct{}

// EnsureRepo probes the repository with `restic cat config --no-lock`.
// Exit 0 means the repository already exists; exit 10 means it is
// uninitialized and triggers `restic init`; any other error (including exit 1
// or exit 12 wrong password) is returned without touching the repository.
func (ExecResticRunner) EnsureRepo(ctx context.Context, resticBin, repo, s3Region string, secrets Secrets, cacheDir string) (bool, error) {
	env := buildResticEnv(repo, s3Region, secrets, cacheDir)

	probe := exec.CommandContext(ctx, resticBin, "cat", "config", "--no-lock")
	probe.Env = env
	out, err := probe.CombinedOutput()
	if err == nil {
		return false, nil
	}

	var exitErr *exec.ExitError
	if errors.As(err, &exitErr) && exitErr.ExitCode() == 10 {
		initCmd := exec.CommandContext(ctx, resticBin, "init")
		initCmd.Env = env
		initOut, initErr := initCmd.CombinedOutput()
		if initErr != nil {
			tail := sanitizeSecrets(tailString(string(initOut), maxErrTailBytes), secrets)
			return false, fmt.Errorf("restic init failed: %w: %s", initErr, tail)
		}
		return true, nil
	}

	tail := sanitizeSecrets(tailString(string(out), maxErrTailBytes), secrets)
	return false, fmt.Errorf("restic repository check failed: %w: %s", err, tail)
}

func (ExecResticRunner) Backup(ctx context.Context, resticBin, repo, s3Region string, secrets Secrets, cacheDir string, excludes, paths []string) (BackupResult, error) {
	args := []string{
		"backup",
		"--json",
		"--tag", SnapshotTag,
		"--group-by", "host,tags",
	}
	for _, ex := range excludes {
		args = append(args, "--exclude", ex)
	}
	args = append(args, paths...)

	cmd := exec.CommandContext(ctx, resticBin, args...)
	cmd.Env = buildResticEnv(repo, s3Region, secrets, cacheDir)
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr

	err := cmd.Run()
	summary, hasSummary, readErrItems := parseResticBackupOutput(stdout.Bytes(), stderr.Bytes())
	if err != nil {
		// Exit code 3 means restic created a complete snapshot of every
		// readable file, while skipping one or more unreadable items (for
		// example, root-owned files under ~/.claude/projects or ephemeral
		// files deleted mid-scan). Record it as a warning so retention and
		// daily scheduling continue rather than failing the whole backup.
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) && exitErr.ExitCode() == 3 && hasSummary && summary.SnapshotID != "" {
			summary.Warning = sanitizeSecrets(formatUnreadableWarning(readErrItems), secrets)
			return summary, nil
		}
		tail := sanitizeSecrets(tailString(stderr.String(), maxErrTailBytes), secrets)
		if tail == "" {
			tail = sanitizeSecrets(tailString(stdout.String(), maxErrTailBytes), secrets)
		}
		return summary, fmt.Errorf("restic backup failed: %w: %s", err, tail)
	}
	if !hasSummary {
		return BackupResult{}, errors.New("restic backup succeeded without summary JSON output")
	}
	return summary, nil
}

func (ExecResticRunner) Forget(ctx context.Context, resticBin, repo, s3Region string, secrets Secrets, cacheDir string, cfg Config, prune bool) error {
	args := []string{
		"forget",
		"--tag", SnapshotTag,
		"--group-by", "host,tags",
	}
	if cfg.KeepDaily > 0 {
		args = append(args, "--keep-daily", strconv.Itoa(cfg.KeepDaily))
	}
	if cfg.KeepWeekly > 0 {
		args = append(args, "--keep-weekly", strconv.Itoa(cfg.KeepWeekly))
	}
	if cfg.KeepMonthly > 0 {
		args = append(args, "--keep-monthly", strconv.Itoa(cfg.KeepMonthly))
	}
	if prune {
		args = append(args, "--prune")
	}
	cmd := exec.CommandContext(ctx, resticBin, args...)
	cmd.Env = buildResticEnv(repo, s3Region, secrets, cacheDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		tail := sanitizeSecrets(tailString(string(out), maxErrTailBytes), secrets)
		return fmt.Errorf("restic forget failed: %w: %s", err, tail)
	}
	return nil
}

func (ExecResticRunner) Restore(ctx context.Context, resticBin, repo, s3Region string, secrets Secrets, cacheDir, snapshotID, targetDir string, includes []string) error {
	if snapshotID == "" {
		snapshotID = "latest"
	}
	// --no-lock allows restores with read-only S3/B2 keys that cannot write lock objects.
	args := []string{
		"restore",
		"--no-lock",
		snapshotID,
		"--target", targetDir,
	}
	if snapshotID == "latest" {
		args = append(args, "--tag", SnapshotTag)
	}
	for _, inc := range includes {
		if strings.TrimSpace(inc) != "" {
			args = append(args, "--include", inc)
		}
	}
	cmd := exec.CommandContext(ctx, resticBin, args...)
	cmd.Env = buildResticEnv(repo, s3Region, secrets, cacheDir)
	out, err := cmd.CombinedOutput()
	if err != nil {
		tail := sanitizeSecrets(tailString(string(out), maxErrTailBytes), secrets)
		return fmt.Errorf("restic restore failed: %w: %s", err, tail)
	}
	return nil
}

func buildResticEnv(repo, s3Region string, secrets Secrets, cacheDir string) []string {
	drop := map[string]bool{
		"RESTIC_REPOSITORY":     true,
		"RESTIC_PASSWORD":       true,
		"RESTIC_PASSWORD_FILE":  true,
		"RESTIC_CACHE_DIR":      true,
		"AWS_ACCESS_KEY_ID":     true,
		"AWS_SECRET_ACCESS_KEY": true,
		"AWS_DEFAULT_REGION":    true,
		"AWS_REGION":            true,
	}
	base := os.Environ()
	env := make([]string, 0, len(base)+6)
	for _, kv := range base {
		k, _, ok := strings.Cut(kv, "=")
		if ok && drop[k] {
			continue
		}
		env = append(env, kv)
	}
	env = append(env, "RESTIC_REPOSITORY="+repo)
	if secrets.ResticPassword != "" {
		env = append(env, "RESTIC_PASSWORD="+secrets.ResticPassword)
	}
	if secrets.S3AccessKeyID != "" {
		env = append(env, "AWS_ACCESS_KEY_ID="+secrets.S3AccessKeyID)
	}
	if secrets.S3SecretAccessKey != "" {
		env = append(env, "AWS_SECRET_ACCESS_KEY="+secrets.S3SecretAccessKey)
	}
	if s3Region != "" {
		env = append(env, "AWS_DEFAULT_REGION="+s3Region)
	}
	if cacheDir != "" {
		env = append(env, "RESTIC_CACHE_DIR="+cacheDir)
	}
	return env
}

func parseResticBackupOutput(stdout, stderr []byte) (BackupResult, bool, []string) {
	var res BackupResult
	found := false
	seenItems := map[string]bool{}
	var unreadable []string

	scanStream := func(data []byte) {
		sc := bufio.NewScanner(bytes.NewReader(data))
		// Allow long JSON lines (e.g. error/status lines with long paths).
		sc.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
		for sc.Scan() {
			line := bytes.TrimSpace(sc.Bytes())
			if len(line) == 0 || line[0] != '{' {
				continue
			}
			var msg resticSummaryMsg
			if err := json.Unmarshal(line, &msg); err != nil {
				continue
			}
			switch msg.MessageType {
			case "summary":
				bytesAdded := msg.DataAddedPacked
				if bytesAdded == 0 {
					bytesAdded = msg.DataAdded
				}
				res = BackupResult{
					SnapshotID:      msg.SnapshotID,
					BytesAdded:      bytesAdded,
					BytesAddedPack:  msg.DataAddedPacked,
					FilesNew:        msg.FilesNew,
					FilesChanged:    msg.FilesChanged,
					FilesUnmodified: msg.FilesUnmodified,
				}
				found = true
			case "error":
				item := strings.TrimSpace(msg.Item)
				if item == "" && msg.Error != nil {
					item = strings.TrimSpace(msg.Error.Message)
				}
				if item != "" && !seenItems[item] {
					seenItems[item] = true
					unreadable = append(unreadable, item)
				}
			}
		}
	}
	scanStream(stdout)
	scanStream(stderr)
	return res, found, unreadable
}

func formatUnreadableWarning(items []string) string {
	if len(items) == 0 {
		return "snapshot created with unreadable source files (restic exit 3)"
	}
	const maxListed = 5
	shown := items
	extra := 0
	if len(items) > maxListed {
		shown = items[:maxListed]
		extra = len(items) - maxListed
	}
	msg := fmt.Sprintf("snapshot created, skipped %d unreadable item(s): %s", len(items), strings.Join(shown, ", "))
	if extra > 0 {
		msg += fmt.Sprintf(" (+%d more)", extra)
	}
	return msg
}

func tailString(s string, max int) string {
	s = strings.TrimSpace(s)
	if len(s) <= max {
		return s
	}
	return s[len(s)-max:]
}

func sanitizeSecrets(s string, secrets Secrets) string {
	for _, secret := range []string{secrets.S3SecretAccessKey, secrets.ResticPassword, secrets.S3AccessKeyID} {
		if secret != "" {
			s = strings.ReplaceAll(s, secret, "[REDACTED]")
		}
	}
	return s
}
