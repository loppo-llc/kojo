package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/loppo-llc/kojo/internal/cloudbackup"
	"github.com/loppo-llc/kojo/internal/configdir"
	"github.com/loppo-llc/kojo/internal/store"
	"github.com/loppo-llc/kojo/internal/store/secretcrypto"
)

// hasRestoreCloudBackupFlag reports whether args invoke the
// --restore-cloud-backup CLI mode. Handled before flag.Parse() so that
// --snapshot <id> can be accepted as a string without colliding with
// kojo's existing boolean --snapshot flag.
func hasRestoreCloudBackupFlag(args []string) bool {
	for _, a := range args {
		if a == "--" {
			return false
		}
		if a == "--restore-cloud-backup" || a == "-restore-cloud-backup" {
			return true
		}
		if strings.HasPrefix(a, "--restore-cloud-backup=") || strings.HasPrefix(a, "-restore-cloud-backup=") {
			val := strings.TrimPrefix(strings.TrimPrefix(a, "--restore-cloud-backup="), "-restore-cloud-backup=")
			return val != "" && val != "false" && val != "0"
		}
	}
	return false
}

type stringSliceFlag []string

func (s *stringSliceFlag) String() string { return strings.Join(*s, ",") }
func (s *stringSliceFlag) Set(v string) error {
	*s = append(*s, v)
	return nil
}

func runRestoreCloudBackupFromArgs(args []string) int {
	fsFlags := flag.NewFlagSet("kojo --restore-cloud-backup", flag.ContinueOnError)
	fsFlags.SetOutput(os.Stderr)
	var (
		doRestore  bool
		snapshotID string
		targetDir  string
		cfgDirFlag string
		s3Region   string
		includes   stringSliceFlag
	)
	fsFlags.BoolVar(&doRestore, "restore-cloud-backup", false, "restore an encrypted restic cloud backup snapshot")
	fsFlags.StringVar(&snapshotID, "snapshot", "latest", "restic snapshot ID to restore (default: latest)")
	fsFlags.StringVar(&targetDir, "target-dir", "", "restore into an empty directory (drill/inspection mode; skips live overwrite)")
	fsFlags.StringVar(&cfgDirFlag, "config-dir", "", "override kojo config directory path")
	fsFlags.StringVar(&s3Region, "s3-region", "", "override S3 signing region (AWS_DEFAULT_REGION)")
	fsFlags.Var(&includes, "include", "with --target-dir: restic --include pattern (repeatable for partial restore drills)")

	if err := fsFlags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	applyConfigDirFlag(cfgDirFlag)
	logger := newCLILogger(slog.LevelInfo)
	return runRestoreCloudBackupCommand(logger, configdir.Path(), snapshotID, targetDir, strings.TrimSpace(s3Region), includes)
}

func runRestoreCloudBackupCommand(logger *slog.Logger, configDirPath, snapshotID, targetDir, s3RegionFlag string, includes []string) int {
	if configDirPath == "" {
		configDirPath = configdir.Path()
	}

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Hour)
	defer cancel()

	repo, s3Region, secrets, err := resolveCloudBackupCredentials(ctx, configDirPath)
	if err != nil {
		logger.Error("restore-cloud-backup: failed to load credentials", "err", err)
		fmt.Fprintf(os.Stderr, "\nrestore-cloud-backup: %v\n\n", err)
		return 1
	}
	if s3RegionFlag != "" {
		s3Region = s3RegionFlag
	}

	// Live restore (no --target-dir): refuse if target configdir is a symlink
	// or currently locked by a running kojo daemon.
	if targetDir == "" {
		if info, err := os.Lstat(configDirPath); err == nil {
			if info.Mode()&os.ModeSymlink != 0 {
				logger.Error("restore-cloud-backup: config dir is a symlink", "dir", configDirPath)
				fmt.Fprintf(os.Stderr, "\ntarget %s is a symlink. Provide the canonical path.\n\n", configDirPath)
				return 1
			}
			if !info.IsDir() {
				logger.Error("restore-cloud-backup: config dir is not a directory", "dir", configDirPath)
				fmt.Fprintf(os.Stderr, "\ntarget %s is not a directory.\n\n", configDirPath)
				return 1
			}
		} else if !errors.Is(err, fs.ErrNotExist) {
			logger.Error("restore-cloud-backup: cannot inspect config dir", "dir", configDirPath, "err", err)
			return 1
		}

		lock, err := configdir.Acquire(configDirPath)
		if err != nil {
			logger.Error("restore-cloud-backup: config dir is in use by a running kojo process",
				"dir", configDirPath, "err", err)
			fmt.Fprintf(os.Stderr, "\nStop the running kojo on %s before live --restore-cloud-backup (or pass --target-dir <empty-dir> for an isolated restore).\n\n", configDirPath)
			return 1
		}
		defer lock.Release()
	}

	homeDir, _ := os.UserHomeDir()
	res, err := cloudbackup.Restore(ctx, cloudbackup.RestoreOptions{
		SnapshotID: snapshotID,
		TargetDir:  targetDir,
		Include:    includes,
		ConfigDir:  configDirPath,
		HomeDir:    homeDir,
		Repo:       repo,
		S3Region:   s3Region,
		Secrets:    secrets,
		Logger:     logger,
	})
	if err != nil {
		logger.Error("restore-cloud-backup: failed", "err", err)
		fmt.Fprintf(os.Stderr, "\nrestore-cloud-backup failed: %v\n\n", err)
		return 1
	}

	fmt.Fprintf(os.Stderr,
		"\ncloud backup restore complete.\n  snapshot:          %s\n  manifest time:     %s\n  source host:       %s\n  restored config:   %s\n  restored home:     %s\n  databases placed:  %d (sha256 verified)\n\n",
		res.SnapshotID,
		res.Manifest.Timestamp,
		res.Manifest.Host,
		res.RestoredConfigDir,
		res.RestoredHomeDir,
		res.DatabasesRestored,
	)
	return 0
}

// resolveCloudBackupCredentials resolves restic repo and credentials from
// environment variables first (disaster-recovery workflow on a clean machine
// using the off-site recovery env file), falling back to kojo's local encrypted
// KV store when kojo.db + auth/kek.bin are present (local drill workflow).
func resolveCloudBackupCredentials(ctx context.Context, configDirPath string) (string, string, cloudbackup.Secrets, error) {
	repo := strings.TrimSpace(os.Getenv("RESTIC_REPOSITORY"))
	s3Region := strings.TrimSpace(os.Getenv("AWS_DEFAULT_REGION"))
	if s3Region == "" {
		s3Region = strings.TrimSpace(os.Getenv("AWS_REGION"))
	}
	secrets := cloudbackup.Secrets{
		S3AccessKeyID:     os.Getenv("AWS_ACCESS_KEY_ID"),
		S3SecretAccessKey: os.Getenv("AWS_SECRET_ACCESS_KEY"),
		ResticPassword:    os.Getenv("RESTIC_PASSWORD"),
	}

	needFallback := repo == "" || s3Region == "" || secrets.ResticPassword == "" ||
		(strings.HasPrefix(repo, "s3:") && (secrets.S3AccessKeyID == "" || secrets.S3SecretAccessKey == ""))

	if needFallback && configDirPath != "" {
		dbPath := filepath.Join(configDirPath, "kojo.db")
		kekPath := filepath.Join(configDirPath, "auth", secretcrypto.KEKFileName)
		if _, err := os.Stat(dbPath); err == nil {
			if st, err := store.Open(ctx, store.Options{ConfigDir: configDirPath, ReadOnly: true}); err == nil {
				defer st.Close()
				if repo == "" || s3Region == "" {
					if cfg, cerr := cloudbackup.LoadConfig(ctx, st); cerr == nil {
						if repo == "" && cfg.Repo != "" {
							repo = cfg.Repo
						}
						if s3Region == "" && cfg.S3Region != "" {
							s3Region = cfg.S3Region
						}
					}
				}
				if kek, kerr := os.ReadFile(kekPath); kerr == nil && len(kek) == secretcrypto.KEKSize {
					if stored, serr := cloudbackup.LoadSecrets(ctx, st, kek); serr == nil {
						if secrets.S3AccessKeyID == "" {
							secrets.S3AccessKeyID = stored.S3AccessKeyID
						}
						if secrets.S3SecretAccessKey == "" {
							secrets.S3SecretAccessKey = stored.S3SecretAccessKey
						}
						if secrets.ResticPassword == "" {
							secrets.ResticPassword = stored.ResticPassword
						}
					}
				}
			}
		}
	}

	if repo == "" {
		return "", "", cloudbackup.Secrets{}, errors.New("RESTIC_REPOSITORY not set and not found in local kojo config")
	}
	if secrets.ResticPassword == "" {
		return "", "", cloudbackup.Secrets{}, errors.New("RESTIC_PASSWORD not set and not found in local kojo config")
	}
	return repo, s3Region, secrets, nil
}
