package cloudbackup

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

// RestoreOptions controls restoring a restic cloud backup snapshot.
type RestoreOptions struct {
	SnapshotID string
	// TargetDir, when non-empty, restores into an isolated empty directory and
	// places staged SQLite databases into their canonical paths inside TargetDir.
	// When empty, restores into live ConfigDir and HomeDir (caller MUST hold the
	// configdir lock so a running daemon cannot be overwritten).
	TargetDir  string
	// Include optionally narrows a --target-dir restore to matching restic paths
	// (e.g. for fast partial recovery drills). Always includes stage manifest.
	Include    []string
	ConfigDir  string
	HomeDir    string
	Repo       string
	S3Region   string
	Secrets    Secrets
	ResticPath string
	Runner     ResticRunner
	Logger     *slog.Logger
}

// RestoreResult summarizes a completed cloud backup restore.
type RestoreResult struct {
	SnapshotID        string
	TargetDir         string
	RestoredConfigDir string
	RestoredHomeDir   string
	Manifest          StageManifest
	DatabasesRestored int
}

// Restore downloads a snapshot with restic, verifies every staged SQLite
// database against manifest.json's SHA-256 checksums, and places the databases
// into their target locations.
func Restore(ctx context.Context, opts RestoreOptions) (RestoreResult, error) {
	if strings.TrimSpace(opts.Repo) == "" {
		return RestoreResult{}, errors.New("cloudbackup restore: repository is required")
	}
	if opts.Secrets.ResticPassword == "" {
		return RestoreResult{}, errors.New("cloudbackup restore: restic password is required")
	}
	snapshotID := opts.SnapshotID
	if snapshotID == "" {
		snapshotID = "latest"
	}
	runner := opts.Runner
	if runner == nil {
		runner = ExecResticRunner{}
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}
	resticBin, err := ResolveResticPath(opts.ResticPath)
	if err != nil {
		return RestoreResult{}, err
	}

	homeDir := opts.HomeDir
	if homeDir == "" {
		homeDir, _ = os.UserHomeDir()
	}

	// Case 1: Isolated restore / recovery drill into --target-dir.
	if opts.TargetDir != "" {
		targetDir, err := prepareEmptyTargetDir(opts.TargetDir)
		if err != nil {
			return RestoreResult{}, err
		}
		includes := append([]string(nil), opts.Include...)
		partial := len(includes) > 0
		if partial {
			// Always include the stage manifest so any included staged DBs can be verified and placed.
			includes = append(includes, "**/cloudbackup-stage-*/manifest.json")
		}
		if err := runner.Restore(ctx, resticBin, opts.Repo, opts.S3Region, opts.Secrets, "", snapshotID, targetDir, includes); err != nil {
			return RestoreResult{}, err
		}
		stageDir, manifest, err := findAndVerifyStage(targetDir, partial)
		if err != nil {
			return RestoreResult{}, err
		}
		restoredConfigDir, restoredHomeDir := resolveRestoredRoots(targetDir, stageDir, manifest)
		count, err := placeStagedDatabases(stageDir, manifest, restoredConfigDir, restoredHomeDir, partial)
		if err != nil {
			return RestoreResult{}, err
		}
		logger.Info("cloudbackup restore: drill restore complete",
			"targetDir", targetDir,
			"configDir", restoredConfigDir,
			"databases", count,
			"partial", partial,
		)
		return RestoreResult{
			SnapshotID:        snapshotID,
			TargetDir:         targetDir,
			RestoredConfigDir: restoredConfigDir,
			RestoredHomeDir:   restoredHomeDir,
			Manifest:          manifest,
			DatabasesRestored: count,
		}, nil
	}

	// Case 2: Live restore into ConfigDir and HomeDir.
	if len(opts.Include) > 0 {
		return RestoreResult{}, errors.New("cloudbackup restore: --include is only supported with --target-dir")
	}
	if opts.ConfigDir == "" {
		return RestoreResult{}, errors.New("cloudbackup restore: configDir is required for live restore")
	}
	tmpDir, err := os.MkdirTemp("", "kojo-cloud-restore-*")
	if err != nil {
		return RestoreResult{}, fmt.Errorf("cloudbackup restore: create temp dir: %w", err)
	}
	defer os.RemoveAll(tmpDir)
	if err := os.Chmod(tmpDir, 0o700); err != nil {
		return RestoreResult{}, fmt.Errorf("cloudbackup restore: chmod temp dir: %w", err)
	}

	if err := runner.Restore(ctx, resticBin, opts.Repo, opts.S3Region, opts.Secrets, "", snapshotID, tmpDir, nil); err != nil {
		return RestoreResult{}, err
	}
	stageDir, manifest, err := findAndVerifyStage(tmpDir, false)
	if err != nil {
		return RestoreResult{}, err
	}
	restoredConfigDir, restoredHomeDir := resolveRestoredRoots(tmpDir, stageDir, manifest)

	// Copy restored configDir contents into live ConfigDir (skipping kojo.lock and stage dir).
	if err := copyRestoredTree(restoredConfigDir, opts.ConfigDir, stageDir, true); err != nil {
		return RestoreResult{}, fmt.Errorf("cloudbackup restore: apply configDir: %w", err)
	}

	// Copy restored provider files under restoredHomeDir into live HomeDir, if present.
	if homeDir != "" && restoredHomeDir != "" {
		if info, err := os.Stat(restoredHomeDir); err == nil && info.IsDir() {
			if err := copyRestoredProviderRoots(restoredHomeDir, homeDir); err != nil {
				return RestoreResult{}, fmt.Errorf("cloudbackup restore: apply provider transcripts: %w", err)
			}
		}
	}

	// Place verified SQLite databases into live ConfigDir and HomeDir.
	count, err := placeStagedDatabases(stageDir, manifest, opts.ConfigDir, homeDir, false)
	if err != nil {
		return RestoreResult{}, err
	}

	logger.Info("cloudbackup restore: live restore complete",
		"configDir", opts.ConfigDir,
		"homeDir", homeDir,
		"databases", count,
	)
	return RestoreResult{
		SnapshotID:        snapshotID,
		TargetDir:         opts.ConfigDir,
		RestoredConfigDir: opts.ConfigDir,
		RestoredHomeDir:   homeDir,
		Manifest:          manifest,
		DatabasesRestored: count,
	}, nil
}

func prepareEmptyTargetDir(dir string) (string, error) {
	abs, err := filepath.Abs(dir)
	if err != nil {
		return "", fmt.Errorf("cloudbackup restore: abs target-dir: %w", err)
	}
	info, err := os.Lstat(abs)
	if err != nil {
		if !errors.Is(err, fs.ErrNotExist) {
			return "", fmt.Errorf("cloudbackup restore: stat target-dir: %w", err)
		}
		if err := os.MkdirAll(abs, 0o700); err != nil {
			return "", fmt.Errorf("cloudbackup restore: mkdir target-dir: %w", err)
		}
		return abs, nil
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return "", fmt.Errorf("cloudbackup restore: target-dir %s is a symlink", abs)
	}
	if !info.IsDir() {
		return "", fmt.Errorf("cloudbackup restore: target-dir %s is not a directory", abs)
	}
	entries, err := os.ReadDir(abs)
	if err != nil {
		return "", fmt.Errorf("cloudbackup restore: read target-dir: %w", err)
	}
	if len(entries) > 0 {
		return "", fmt.Errorf("cloudbackup restore: target-dir %s is not empty", abs)
	}
	return abs, nil
}

func findAndVerifyStage(root string, allowMissing bool) (string, StageManifest, error) {
	var stageDirs []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.IsDir() && strings.HasPrefix(d.Name(), "cloudbackup-stage-") {
			if _, serr := os.Stat(filepath.Join(p, ManifestFileName)); serr == nil {
				stageDirs = append(stageDirs, p)
				return filepath.SkipDir
			}
		}
		return nil
	})
	if err != nil {
		return "", StageManifest{}, fmt.Errorf("cloudbackup restore: search stage manifest: %w", err)
	}
	if len(stageDirs) == 0 {
		return "", StageManifest{}, errors.New("cloudbackup restore: no cloudbackup-stage-*/manifest.json found in restored snapshot")
	}
	if len(stageDirs) > 1 {
		return "", StageManifest{}, fmt.Errorf("cloudbackup restore: multiple stage directories found (%d)", len(stageDirs))
	}
	stageDir := stageDirs[0]

	raw, err := os.ReadFile(filepath.Join(stageDir, ManifestFileName))
	if err != nil {
		return "", StageManifest{}, fmt.Errorf("cloudbackup restore: read manifest: %w", err)
	}
	var m StageManifest
	if err := json.Unmarshal(raw, &m); err != nil {
		return "", StageManifest{}, fmt.Errorf("cloudbackup restore: parse manifest: %w", err)
	}
	if m.Version != manifestVersion {
		return "", StageManifest{}, fmt.Errorf("cloudbackup restore: unsupported manifest version %d", m.Version)
	}

	for _, entry := range m.Databases {
		src, err := safeJoinUnder(stageDir, entry.StageRelPath)
		if err != nil {
			return "", StageManifest{}, fmt.Errorf("cloudbackup restore: invalid stage path %q: %w", entry.StageRelPath, err)
		}
		sum, size, err := sha256File(src)
		if err != nil {
			if allowMissing && errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return "", StageManifest{}, fmt.Errorf("cloudbackup restore: read staged db %s: %w", entry.StageRelPath, err)
		}
		if size != entry.Size {
			return "", StageManifest{}, fmt.Errorf("cloudbackup restore: db %s size mismatch (%d != %d)", entry.StageRelPath, size, entry.Size)
		}
		if sum != entry.SHA256 {
			return "", StageManifest{}, fmt.Errorf("cloudbackup restore: db %s sha256 mismatch", entry.StageRelPath)
		}
	}
	return stageDir, m, nil
}

func resolveRestoredRoots(targetDir, stageDir string, m StageManifest) (restoredConfigDir, restoredHomeDir string) {
	// stageDir is always <restoredConfigDir>/run/cloudbackup-stage-<ts>.
	if filepath.Base(filepath.Dir(stageDir)) == "run" {
		restoredConfigDir = filepath.Dir(filepath.Dir(stageDir))
	} else if m.ConfigDir != "" {
		restoredConfigDir = mapRestoredPath(targetDir, m.ConfigDir)
	}
	if m.HomeDir != "" {
		restoredHomeDir = mapRestoredPath(targetDir, m.HomeDir)
		// If symlink normalization shifted the prefix (e.g. /var -> /private/var)
		// and ConfigDir lived under HomeDir, derive restoredHomeDir relative to
		// restoredConfigDir.
		if _, err := os.Stat(restoredHomeDir); err != nil && restoredConfigDir != "" && m.ConfigDir != "" {
			if rel, rerr := filepath.Rel(filepath.Clean(m.HomeDir), filepath.Clean(m.ConfigDir)); rerr == nil && !strings.HasPrefix(rel, "..") && rel != "." {
				depth := len(strings.Split(filepath.ToSlash(rel), "/"))
				derived := restoredConfigDir
				for i := 0; i < depth; i++ {
					derived = filepath.Dir(derived)
				}
				if strings.HasPrefix(derived, targetDir) {
					restoredHomeDir = derived
				}
			}
		}
	}
	return restoredConfigDir, restoredHomeDir
}

func mapRestoredPath(targetDir, origAbs string) string {
	clean := filepath.Clean(origAbs)
	vol := filepath.VolumeName(clean)
	rest := strings.TrimPrefix(clean, vol)
	rest = strings.TrimLeft(filepath.ToSlash(rest), "/")
	if vol != "" {
		vol = strings.TrimSuffix(vol, ":")
		return filepath.Join(targetDir, vol, filepath.FromSlash(rest))
	}
	return filepath.Join(targetDir, filepath.FromSlash(rest))
}

func placeStagedDatabases(stageDir string, m StageManifest, configDst, homeDst string, allowMissing bool) (int, error) {
	placed := 0
	for _, entry := range m.Databases {
		src, err := safeJoinUnder(stageDir, entry.StageRelPath)
		if err != nil {
			return placed, fmt.Errorf("cloudbackup restore: bad stage path %q: %w", entry.StageRelPath, err)
		}
		if allowMissing {
			if _, serr := os.Stat(src); errors.Is(serr, fs.ErrNotExist) {
				continue
			}
		}
		var base string
		switch entry.OriginKind {
		case "configdir":
			base = configDst
		case "homedir":
			base = homeDst
			if base == "" {
				continue
			}
		default:
			return placed, fmt.Errorf("cloudbackup restore: unknown originKind %q", entry.OriginKind)
		}
		dst, err := safeJoinUnder(base, entry.OriginRelPath)
		if err != nil {
			return placed, fmt.Errorf("cloudbackup restore: bad origin path %q: %w", entry.OriginRelPath, err)
		}
		// Remove any stale WAL/SHM sidecar files before placing the clean VACUUM INTO copy.
		_ = os.Remove(dst + "-wal")
		_ = os.Remove(dst + "-shm")
		if err := copyFileAtomic(src, dst, 0o600); err != nil {
			return placed, fmt.Errorf("cloudbackup restore: place %s: %w", entry.OriginRelPath, err)
		}
		placed++
	}
	return placed, nil
}

func safeJoinUnder(root, relSlash string) (string, error) {
	if root == "" {
		return "", errors.New("empty root")
	}
	if strings.ContainsRune(relSlash, '\x00') {
		return "", errors.New("path contains NUL")
	}
	cleaned := filepath.Clean(filepath.FromSlash(relSlash))
	if filepath.IsAbs(cleaned) || cleaned == ".." || strings.HasPrefix(cleaned, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("path escapes root: %q", relSlash)
	}
	rootAbs, err := filepath.Abs(root)
	if err != nil {
		return "", err
	}
	joined := filepath.Join(rootAbs, cleaned)
	rel, err := filepath.Rel(rootAbs, joined)
	if err != nil || rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) {
		return "", fmt.Errorf("resolved path escapes root: %q", relSlash)
	}
	return joined, nil
}

func copyRestoredProviderRoots(restoredHomeDir, liveHomeDir string) error {
	providerDirs := []string{
		".claude",
		".codex",
		".gemini",
		".grok",
	}
	for _, sub := range providerDirs {
		src := filepath.Join(restoredHomeDir, sub)
		info, err := os.Lstat(src)
		if err != nil {
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			return err
		}
		if !info.IsDir() {
			continue
		}
		dst := filepath.Join(liveHomeDir, sub)
		if err := copyRestoredTree(src, dst, "", false); err != nil {
			return err
		}
	}
	return nil
}

func copyRestoredTree(srcRoot, dstRoot, skipDir string, skipKojoLock bool) error {
	srcRoot = filepath.Clean(srcRoot)
	dstRoot = filepath.Clean(dstRoot)
	if skipDir != "" {
		skipDir = filepath.Clean(skipDir)
	}
	return filepath.WalkDir(srcRoot, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if skipDir != "" && p == skipDir {
			return filepath.SkipDir
		}
		rel, err := filepath.Rel(srcRoot, p)
		if err != nil {
			return err
		}
		if rel == "." {
			return os.MkdirAll(dstRoot, 0o700)
		}
		if skipKojoLock && rel == "kojo.lock" {
			return nil
		}
		dst := filepath.Join(dstRoot, rel)
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			target, err := os.Readlink(p)
			if err != nil {
				return err
			}
			if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
				return err
			}
			_ = os.Remove(dst)
			return os.Symlink(target, dst)
		}
		if d.IsDir() {
			return os.MkdirAll(dst, info.Mode().Perm())
		}
		if !info.Mode().IsRegular() {
			return nil
		}
		return copyFileAtomic(p, dst, info.Mode().Perm())
	})
}

func copyFileAtomic(src, dst string, perm os.FileMode) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmpName := tmp.Name()
	defer func() { _ = os.Remove(tmpName) }()
	if _, err := io.Copy(tmp, in); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	return os.Rename(tmpName, dst)
}
