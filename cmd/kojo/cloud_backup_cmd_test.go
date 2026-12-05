package main

import (
	"context"
	"log/slog"
	"path/filepath"
	"testing"

	"github.com/loppo-llc/kojo/internal/cloudbackup"
	"github.com/loppo-llc/kojo/internal/configdir"
	"github.com/loppo-llc/kojo/internal/store"
	"github.com/loppo-llc/kojo/internal/store/secretcrypto"
)

func TestHasRestoreCloudBackupFlag(t *testing.T) {
	cases := []struct {
		args []string
		want bool
	}{
		{[]string{"--snapshot"}, false},
		{[]string{"--restore-cloud-backup"}, true},
		{[]string{"-restore-cloud-backup", "--snapshot", "latest", "--target-dir", "/tmp/x"}, true},
		{[]string{"--restore-cloud-backup=true"}, true},
		{[]string{"--restore-cloud-backup=false"}, false},
		{[]string{"--", "--restore-cloud-backup"}, false},
	}
	for _, tc := range cases {
		if got := hasRestoreCloudBackupFlag(tc.args); got != tc.want {
			t.Errorf("hasRestoreCloudBackupFlag(%v) = %v, want %v", tc.args, got, tc.want)
		}
	}
}

func TestRestoreCloudBackupRefusesLockedLiveConfigDir(t *testing.T) {
	dir := t.TempDir()
	lock, err := configdir.Acquire(dir)
	if err != nil {
		t.Fatalf("Acquire: %v", err)
	}
	defer lock.Release()

	t.Setenv("RESTIC_REPOSITORY", "/tmp/nonexistent-repo")
	t.Setenv("RESTIC_PASSWORD", "test-pass")

	code := runRestoreCloudBackupCommand(slog.Default(), dir, "latest", "", nil)
	if code == 0 {
		t.Fatalf("expected non-zero exit when configdir lock is held")
	}
}

func TestResolveCloudBackupCredentialsFallbackToStore(t *testing.T) {
	dir := t.TempDir()
	ctx := context.Background()
	st, err := store.Open(ctx, store.Options{ConfigDir: dir})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	kek, err := secretcrypto.LoadOrCreateKEK(filepath.Join(dir, "auth"))
	if err != nil {
		t.Fatalf("LoadOrCreateKEK: %v", err)
	}

	mgr := cloudbackup.NewManager(cloudbackup.ManagerOptions{
		Store:     st,
		KEK:       kek,
		ConfigDir: dir,
		HomeDir:   dir,
	})
	repo := "s3:https://example.invalid/bucket/restic"
	ak := "ak-store"
	sk := "sk-store"
	pw := "pw-store"
	if _, err := mgr.UpdateConfig(ctx, cloudbackup.UpdateRequest{
		Repo:              &repo,
		S3AccessKeyID:     &ak,
		S3SecretAccessKey: &sk,
		ResticPassword:    &pw,
	}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	_ = st.Close()

	// Clear env vars so store fallback is exercised.
	t.Setenv("RESTIC_REPOSITORY", "")
	t.Setenv("AWS_ACCESS_KEY_ID", "")
	t.Setenv("AWS_SECRET_ACCESS_KEY", "")
	t.Setenv("RESTIC_PASSWORD", "")

	gotRepo, gotSecrets, err := resolveCloudBackupCredentials(ctx, dir)
	if err != nil {
		t.Fatalf("resolveCloudBackupCredentials: %v", err)
	}
	if gotRepo != repo || gotSecrets.S3AccessKeyID != ak || gotSecrets.S3SecretAccessKey != sk || gotSecrets.ResticPassword != pw {
		t.Fatalf("unexpected resolved credentials: repo=%q secrets=%+v", gotRepo, gotSecrets)
	}

	// Env var overrides store value.
	t.Setenv("RESTIC_PASSWORD", "pw-env-override")
	_, gotSecrets2, err := resolveCloudBackupCredentials(ctx, dir)
	if err != nil {
		t.Fatalf("resolveCloudBackupCredentials with env override: %v", err)
	}
	if gotSecrets2.ResticPassword != "pw-env-override" || gotSecrets2.S3AccessKeyID != ak {
		t.Fatalf("env override did not take precedence cleanly")
	}
}
