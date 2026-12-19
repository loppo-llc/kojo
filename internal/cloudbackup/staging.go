package cloudbackup

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/loppo-llc/kojo/internal/atomicfile"
	"github.com/loppo-llc/kojo/internal/store"

	_ "modernc.org/sqlite"
)

var sqliteHeaderMagic = []byte("SQLite format 3\x00")

// StageOptions controls SQLite staging into <configdir>/run/cloudbackup-stage-<ts>.
type StageOptions struct {
	ConfigDir                  string
	HomeDir                    string
	Store                      *store.Store
	IncludeProviderTranscripts bool
	KojoVersion                string
	Host                       string
	Now                        time.Time
	Logger                     *slog.Logger
}

// StageResult holds the created staging directory and its written manifest.
type StageResult struct {
	Dir      string
	Manifest StageManifest
}

// StageDatabases creates a 0700 staging directory under <configdir>/run/ and
// populates it with consistent SQLite copies made via VACUUM INTO, plus
// manifest.json containing sha256 checksums for every staged database.
//
// Callers MUST defer os.RemoveAll(res.Dir) when res.Dir != "".
func StageDatabases(ctx context.Context, opts StageOptions) (StageResult, error) {
	if opts.ConfigDir == "" {
		return StageResult{}, errors.New("cloudbackup: configDir required")
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	now := opts.Now
	if now.IsZero() {
		now = time.Now()
	}
	host := opts.Host
	if host == "" {
		host, _ = os.Hostname()
	}

	runDir := filepath.Join(opts.ConfigDir, "run")
	if err := os.MkdirAll(runDir, 0o700); err != nil {
		return StageResult{}, fmt.Errorf("cloudbackup: mkdir run dir: %w", err)
	}
	prefix := "cloudbackup-stage-" + now.UTC().Format("20060102T150405Z") + "-"
	stageDir, err := os.MkdirTemp(runDir, prefix)
	if err != nil {
		return StageResult{}, fmt.Errorf("cloudbackup: create stage dir: %w", err)
	}
	if err := os.Chmod(stageDir, 0o700); err != nil {
		_ = os.RemoveAll(stageDir)
		return StageResult{}, fmt.Errorf("cloudbackup: chmod stage dir: %w", err)
	}

	res := StageResult{
		Dir: stageDir,
		Manifest: StageManifest{
			Version:     manifestVersion,
			Timestamp:   now.UTC().Format(time.RFC3339),
			Host:        host,
			KojoVersion: opts.KojoVersion,
			ConfigDir:   filepath.Clean(opts.ConfigDir),
			HomeDir:     filepath.Clean(opts.HomeDir),
			Databases:   []StagedDBEntry{},
		},
	}

	type dbJob struct {
		srcPath       string
		stageRelPath  string
		originKind    string
		originRelPath string
		required      bool
		useLiveStore  bool
	}

	var jobs []dbJob

	// a) kojo.db & credentials.db
	jobs = append(jobs,
		dbJob{
			srcPath:       filepath.Join(opts.ConfigDir, "kojo.db"),
			stageRelPath:  "kojo-db/kojo.db",
			originKind:    "configdir",
			originRelPath: "kojo.db",
			required:      true,
			useLiveStore:  opts.Store != nil,
		},
		dbJob{
			srcPath:       filepath.Join(opts.ConfigDir, "credentials.db"),
			stageRelPath:  "kojo-db/credentials.db",
			originKind:    "configdir",
			originRelPath: "credentials.db",
			required:      false,
		},
	)

	// b) & c) provider SQLite databases under homeDir
	if opts.IncludeProviderTranscripts && opts.HomeDir != "" {
		codexDBs := []string{
			"thread_history_1.sqlite",
			"state_5.sqlite",
			"goals_1.sqlite",
			"logs_2.sqlite",
		}
		for _, name := range codexDBs {
			jobs = append(jobs, dbJob{
				srcPath:       filepath.Join(opts.HomeDir, ".codex", name),
				stageRelPath:  "provider-sqlite/codex/" + name,
				originKind:    "homedir",
				originRelPath: ".codex/" + name,
			})
		}
		jobs = append(jobs, dbJob{
			srcPath:       filepath.Join(opts.HomeDir, ".gemini", "antigravity-cli", "conversation_summaries.db"),
			stageRelPath:  "provider-sqlite/agy/conversation_summaries.db",
			originKind:    "homedir",
			originRelPath: ".gemini/antigravity-cli/conversation_summaries.db",
		})
	}

	// d) & e) per-agent opencode.db and memory/*.db
	agentsDir := filepath.Join(opts.ConfigDir, "agents")
	if entries, err := os.ReadDir(agentsDir); err == nil {
		sort.Slice(entries, func(i, j int) bool { return entries[i].Name() < entries[j].Name() })
		for _, entry := range entries {
			if !entry.IsDir() || entry.Type()&os.ModeSymlink != 0 {
				continue
			}
			agentID := entry.Name()
			agentRoot := filepath.Join(agentsDir, agentID)

			// d) opencode.db
			openCodeRel := filepath.ToSlash(filepath.Join("agents", agentID, ".opencode-home", "data", "opencode", "opencode.db"))
			jobs = append(jobs, dbJob{
				srcPath:       filepath.Join(agentRoot, ".opencode-home", "data", "opencode", "opencode.db"),
				stageRelPath:  "provider-sqlite/opencode/" + agentID + "/opencode.db",
				originKind:    "configdir",
				originRelPath: openCodeRel,
			})

			// e) agents/<agentId>/memory/*.db
			memDir := filepath.Join(agentRoot, "memory")
			memEntries, merr := os.ReadDir(memDir)
			if merr != nil {
				continue
			}
			sort.Slice(memEntries, func(i, j int) bool { return memEntries[i].Name() < memEntries[j].Name() })
			for _, me := range memEntries {
				if me.IsDir() || me.Type()&os.ModeSymlink != 0 {
					continue
				}
				name := me.Name()
				if !strings.HasSuffix(name, ".db") {
					continue
				}
				jobs = append(jobs, dbJob{
					srcPath:       filepath.Join(memDir, name),
					stageRelPath:  "agent-sqlite/" + agentID + "/memory/" + name,
					originKind:    "configdir",
					originRelPath: "agents/" + agentID + "/memory/" + name,
				})
			}
		}
	} else if !errors.Is(err, fs.ErrNotExist) {
		return res, fmt.Errorf("cloudbackup: read agents dir: %w", err)
	}

	for _, job := range jobs {
		if ctx.Err() != nil {
			return res, ctx.Err()
		}
		dstPath := filepath.Join(stageDir, filepath.FromSlash(job.stageRelPath))

		if job.useLiveStore {
			if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
				return res, fmt.Errorf("cloudbackup: mkdir for %s: %w", job.stageRelPath, err)
			}
			if err := vacuumIntoDB(ctx, opts.Store.DB(), dstPath); err != nil {
				return res, fmt.Errorf("cloudbackup: stage %s: %w", job.originRelPath, err)
			}
		} else {
			ok, skipReason, err := inspectSQLiteCandidate(job.srcPath)
			if err != nil {
				if job.required {
					return res, fmt.Errorf("cloudbackup: inspect %s: %w", job.originRelPath, err)
				}
				logger.Warn("cloudbackup: skipping unreadable sqlite candidate",
					"path", job.srcPath, "err", err)
				continue
			}
			if !ok {
				if job.required {
					return res, fmt.Errorf("cloudbackup: required database %s skipped (%s)", job.originRelPath, skipReason)
				}
				if skipReason != "not_exist" {
					logger.Debug("cloudbackup: skipping sqlite candidate",
						"path", job.srcPath, "reason", skipReason)
				}
				continue
			}
			if err := os.MkdirAll(filepath.Dir(dstPath), 0o700); err != nil {
				return res, fmt.Errorf("cloudbackup: mkdir for %s: %w", job.stageRelPath, err)
			}
			if err := vacuumIntoFile(ctx, job.srcPath, dstPath); err != nil {
				if job.required || job.originRelPath == "credentials.db" {
					return res, fmt.Errorf("cloudbackup: stage %s: %w", job.originRelPath, err)
				}
				// Provider/agent auxiliary DBs may occasionally be corrupt or unsupported;
				// surface errors on required DBs and fail loudly for real SQLite errors
				// unless the file vanished mid-run.
				if errors.Is(err, fs.ErrNotExist) {
					continue
				}
				return res, fmt.Errorf("cloudbackup: stage %s: %w", job.originRelPath, err)
			}
		}

		if job.originKind == "configdir" && job.originRelPath == "kojo.db" {
			if err := pruneExcludedBlobRefs(ctx, dstPath); err != nil {
				return res, fmt.Errorf("cloudbackup: prune excluded blob_refs in %s: %w", job.originRelPath, err)
			}
		}

		if err := os.Chmod(dstPath, 0o600); err != nil {
			return res, fmt.Errorf("cloudbackup: chmod %s: %w", job.stageRelPath, err)
		}
		sum, size, err := sha256File(dstPath)
		if err != nil {
			return res, fmt.Errorf("cloudbackup: hash %s: %w", job.stageRelPath, err)
		}
		res.Manifest.Databases = append(res.Manifest.Databases, StagedDBEntry{
			StageRelPath:  job.stageRelPath,
			OriginKind:    job.originKind,
			OriginRelPath: job.originRelPath,
			Size:          size,
			SHA256:        sum,
		})
	}

	manifestPath := filepath.Join(stageDir, ManifestFileName)
	if err := atomicfile.WriteJSON(manifestPath, res.Manifest, 0o600); err != nil {
		return res, fmt.Errorf("cloudbackup: write manifest: %w", err)
	}
	return res, nil
}

// CleanupStaleStageDirs removes abandoned cloudbackup-stage-* directories left
// behind by an unexpected crash (e.g. SIGKILL). Only call while holding the
// single-flight backup lock so an active stage is never deleted.
func CleanupStaleStageDirs(configDir string, logger *slog.Logger) {
	if configDir == "" {
		return
	}
	runDir := filepath.Join(configDir, "run")
	entries, err := os.ReadDir(runDir)
	if err != nil {
		return
	}
	for _, e := range entries {
		if !e.IsDir() || !strings.HasPrefix(e.Name(), "cloudbackup-stage-") {
			continue
		}
		p := filepath.Join(runDir, e.Name())
		if err := os.RemoveAll(p); err != nil && logger != nil {
			logger.Warn("cloudbackup: failed to remove stale stage dir", "dir", p, "err", err)
		}
	}
}

func inspectSQLiteCandidate(path string) (ok bool, reason string, err error) {
	info, err := os.Lstat(path)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, "not_exist", nil
		}
		return false, "", err
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return false, "symlink", nil
	}
	if !info.Mode().IsRegular() {
		return false, "non_regular", nil
	}
	if info.Size() == 0 {
		return false, "empty", nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, "", err
	}
	defer f.Close()
	hdr := make([]byte, len(sqliteHeaderMagic))
	n, err := io.ReadFull(f, hdr)
	if err != nil {
		if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
			return false, "too_small", nil
		}
		return false, "", err
	}
	if n != len(sqliteHeaderMagic) || !bytes.Equal(hdr, sqliteHeaderMagic) {
		return false, "not_sqlite", nil
	}
	return true, "", nil
}

func sqliteFileDSN(path string) string {
	u := url.URL{
		Scheme:   "file",
		Path:     filepath.ToSlash(path),
		RawQuery: "_pragma=busy_timeout(30000)",
	}
	return u.String()
}

func vacuumIntoFile(ctx context.Context, srcPath, dstPath string) error {
	db, err := sql.Open("sqlite", sqliteFileDSN(srcPath))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	return vacuumIntoDB(ctx, db, dstPath)
}

func vacuumIntoDB(ctx context.Context, db *sql.DB, dstPath string) error {
	if _, err := os.Lstat(dstPath); err == nil {
		return fmt.Errorf("destination %s already exists", dstPath)
	}
	if strings.ContainsRune(dstPath, '\x00') {
		return fmt.Errorf("invalid destination path containing NUL")
	}
	escaped := strings.ReplaceAll(dstPath, "'", "''")
	_, err := db.ExecContext(ctx, "VACUUM INTO '"+escaped+"'")
	return err
}

// isExcludedBlobRefURI reports whether a blob_refs URI refers to a cache/temp
// tree excluded from cloud backup snapshots by BuildExcludePatterns:
//   - kojo://global/agents/<agentID>/attach/... (attachment cache)
//   - kojo://local/agents/<agentID>/temp/...
//   - kojo://local/agents/<agentID>/index/...
func isExcludedBlobRefURI(uri string) bool {
	if rest, ok := strings.CutPrefix(uri, "kojo://global/agents/"); ok {
		if slash := strings.IndexByte(rest, '/'); slash > 0 {
			return strings.HasPrefix(rest[slash+1:], "attach/")
		}
		return false
	}
	if rest, ok := strings.CutPrefix(uri, "kojo://local/agents/"); ok {
		if slash := strings.IndexByte(rest, '/'); slash > 0 {
			tail := rest[slash+1:]
			return strings.HasPrefix(tail, "temp/") || strings.HasPrefix(tail, "index/")
		}
		return false
	}
	return false
}

// pruneExcludedBlobRefs deletes blob_refs rows for backup-excluded cache/temp
// blobs from the staged kojo.db copy (never the live DB) so a restored
// snapshot has no dangling blob_refs rows without on-disk bodies.
func pruneExcludedBlobRefs(ctx context.Context, dbPath string) error {
	db, err := sql.Open("sqlite", sqliteFileDSN(dbPath))
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	var tableName string
	err = db.QueryRowContext(ctx,
		`SELECT name FROM sqlite_master WHERE type = 'table' AND name = 'blob_refs'`,
	).Scan(&tableName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	rows, err := db.QueryContext(ctx, `SELECT uri FROM blob_refs WHERE scope IN ('global', 'local')`)
	if err != nil {
		return err
	}
	var toDelete []string
	for rows.Next() {
		var uri string
		if err := rows.Scan(&uri); err != nil {
			_ = rows.Close()
			return err
		}
		if isExcludedBlobRefURI(uri) {
			toDelete = append(toDelete, uri)
		}
	}
	if err := rows.Err(); err != nil {
		_ = rows.Close()
		return err
	}
	if err := rows.Close(); err != nil {
		return err
	}
	if len(toDelete) == 0 {
		return nil
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	stmt, err := tx.PrepareContext(ctx, `DELETE FROM blob_refs WHERE uri = ?`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	for _, uri := range toDelete {
		if _, err := stmt.ExecContext(ctx, uri); err != nil {
			_ = stmt.Close()
			_ = tx.Rollback()
			return err
		}
	}
	if err := stmt.Close(); err != nil {
		_ = tx.Rollback()
		return err
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, `VACUUM`); err != nil {
		return err
	}
	return nil
}

func sha256File(path string) (string, int64, error) {
	f, err := os.Open(path)
	if err != nil {
		return "", 0, err
	}
	defer f.Close()
	h := sha256.New()
	n, err := io.Copy(h, f)
	if err != nil {
		return "", 0, err
	}
	return hex.EncodeToString(h.Sum(nil)), n, nil
}
