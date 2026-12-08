package server

import (
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/loppo-llc/kojo/internal/auth"
	"github.com/loppo-llc/kojo/internal/cloudbackup"
	"github.com/loppo-llc/kojo/internal/store"
	"github.com/loppo-llc/kojo/internal/store/secretcrypto"
)

type stubCloudRunner struct {
	block chan struct{}
}

func (s *stubCloudRunner) EnsureRepo(ctx context.Context, resticBin, repo, s3Region string, secrets cloudbackup.Secrets, cacheDir string) (bool, error) {
	return false, nil
}

func (s *stubCloudRunner) Backup(ctx context.Context, resticBin, repo, s3Region string, secrets cloudbackup.Secrets, cacheDir string, excludes, paths []string) (cloudbackup.BackupResult, error) {
	if s.block != nil {
		<-s.block
	}
	return cloudbackup.BackupResult{SnapshotID: "snap-api-1", BytesAdded: 2048}, nil
}

func (s *stubCloudRunner) Forget(ctx context.Context, resticBin, repo, s3Region string, secrets cloudbackup.Secrets, cacheDir string, cfg cloudbackup.Config, prune bool) error {
	return nil
}

func (s *stubCloudRunner) Restore(ctx context.Context, resticBin, repo, s3Region string, secrets cloudbackup.Secrets, cacheDir, snapshotID, targetDir string, includes []string) error {
	return nil
}

func newTestCloudBackupServer(t *testing.T, runner cloudbackup.ResticRunner) (*Server, *cloudbackup.Manager) {
	t.Helper()
	dir := t.TempDir()
	st, err := store.Open(context.Background(), store.Options{ConfigDir: dir})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	kek, err := secretcrypto.LoadOrCreateKEK(filepath.Join(dir, "auth"))
	if err != nil {
		t.Fatalf("LoadOrCreateKEK: %v", err)
	}
	fakeBin := filepath.Join(dir, "fake-restic")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	mgr := cloudbackup.NewManager(cloudbackup.ManagerOptions{
		Store:      st,
		KEK:        kek,
		ConfigDir:  dir,
		HomeDir:    dir,
		ResticPath: fakeBin,
		Runner:     runner,
	})
	t.Cleanup(mgr.Stop)
	srv := &Server{
		logger:      slog.Default(),
		cloudBackup: mgr,
	}
	return srv, mgr
}

func TestCloudBackupAuthPolicyAndHandlers(t *testing.T) {
	owner := auth.Principal{Role: auth.RoleOwner}
	deputy := auth.Principal{Role: auth.RoleAgent, AgentID: "ag_dep", OwnerDeputy: true}
	priv := auth.Principal{Role: auth.RolePrivAgent, AgentID: "ag_priv"}
	agentP := auth.Principal{Role: auth.RoleAgent, AgentID: "ag_plain"}
	peerP := auth.Principal{Role: auth.RolePeer, PeerID: "peer1"}

	// Verify route policy gates strictly to Owner + OwnerDeputy.
	for _, tc := range []struct {
		method string
		path   string
		p      auth.Principal
		want   bool
	}{
		{http.MethodGet, "/api/v1/system/cloud-backup", owner, true},
		{http.MethodGet, "/api/v1/system/cloud-backup", deputy, true},
		{http.MethodGet, "/api/v1/system/cloud-backup", priv, false},
		{http.MethodGet, "/api/v1/system/cloud-backup", agentP, false},
		{http.MethodGet, "/api/v1/system/cloud-backup", peerP, false},
		{http.MethodPut, "/api/v1/system/cloud-backup", deputy, true},
		{http.MethodPut, "/api/v1/system/cloud-backup", priv, false},
		{http.MethodPost, "/api/v1/system/cloud-backup/run", deputy, true},
		{http.MethodPost, "/api/v1/system/cloud-backup/run", priv, false},
	} {
		if got := auth.AllowNonOwner(tc.p, tc.method, tc.path); got != tc.want {
			t.Errorf("AllowNonOwner(%+v, %s %s) = %v, want %v", tc.p, tc.method, tc.path, got, tc.want)
		}
	}

	srv, _ := newTestCloudBackupServer(t, &stubCloudRunner{})
	// Direct handler defense-in-depth rejects non-Owner / non-Deputy.
	for _, p := range []auth.Principal{priv, agentP, peerP} {
		rr := httptest.NewRecorder()
		srv.handleCloudBackupStatus(rr, authedRequest(httptest.NewRequest(http.MethodGet, "/api/v1/system/cloud-backup", nil), p))
		if rr.Code != http.StatusForbidden {
			t.Fatalf("GET status for %+v = %d, want 403", p, rr.Code)
		}
		rr = httptest.NewRecorder()
		srv.handleCloudBackupUpdate(rr, authedRequest(httptest.NewRequest(http.MethodPut, "/api/v1/system/cloud-backup", strings.NewReader(`{}`)), p))
		if rr.Code != http.StatusForbidden {
			t.Fatalf("PUT status for %+v = %d, want 403", p, rr.Code)
		}
		rr = httptest.NewRecorder()
		srv.handleCloudBackupRun(rr, authedRequest(httptest.NewRequest(http.MethodPost, "/api/v1/system/cloud-backup/run", nil), p))
		if rr.Code != http.StatusForbidden {
			t.Fatalf("POST run status for %+v = %d, want 403", p, rr.Code)
		}
	}
}

func TestCloudBackupHandlers_GetPutRun(t *testing.T) {
	block := make(chan struct{})
	srv, mgr := newTestCloudBackupServer(t, &stubCloudRunner{block: block})
	deputy := auth.Principal{Role: auth.RoleAgent, AgentID: "ag_dep", OwnerDeputy: true}

	// Run before configuration -> 400.
	rr := httptest.NewRecorder()
	srv.handleCloudBackupRun(rr, authedRequest(httptest.NewRequest(http.MethodPost, "/api/v1/system/cloud-backup/run", nil), deputy))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("unconfigured run status = %d, want 400 (body=%s)", rr.Code, rr.Body.String())
	}

	// Unknown JSON field -> 400.
	rr = httptest.NewRecorder()
	srv.handleCloudBackupUpdate(rr, authedRequest(httptest.NewRequest(http.MethodPut, "/api/v1/system/cloud-backup", strings.NewReader(`{"unknownField":1}`)), deputy))
	if rr.Code != http.StatusBadRequest {
		t.Fatalf("unknown field PUT status = %d, want 400", rr.Code)
	}

	// Valid PUT with secrets -> 200 and masked secrets in response.
	body := `{"enabled":true,"repo":"s3:https://example.invalid/b/r","dailyHourLocal":4,"s3AccessKeyId":"ak-raw","s3SecretAccessKey":"sk-raw","resticPassword":"pw-raw"}`
	rr = httptest.NewRecorder()
	srv.handleCloudBackupUpdate(rr, authedRequest(httptest.NewRequest(http.MethodPut, "/api/v1/system/cloud-backup", strings.NewReader(body)), deputy))
	if rr.Code != http.StatusOK {
		t.Fatalf("PUT status = %d, want 200 (body=%s)", rr.Code, rr.Body.String())
	}
	if strings.Contains(rr.Body.String(), "ak-raw") || strings.Contains(rr.Body.String(), "sk-raw") || strings.Contains(rr.Body.String(), "pw-raw") {
		t.Fatalf("PUT response leaked raw secret: %s", rr.Body.String())
	}
	var view cloudbackup.StatusView
	if err := json.Unmarshal(rr.Body.Bytes(), &view); err != nil {
		t.Fatalf("decode view: %v", err)
	}
	if !view.Enabled || view.S3AccessKeyID != cloudbackup.MaskPlaceholder || !view.ResticPasswordConfigured {
		t.Fatalf("unexpected view: %+v", view)
	}

	// Trigger async run -> 202 Accepted.
	rr = httptest.NewRecorder()
	srv.handleCloudBackupRun(rr, authedRequest(httptest.NewRequest(http.MethodPost, "/api/v1/system/cloud-backup/run", nil), deputy))
	if rr.Code != http.StatusAccepted {
		t.Fatalf("POST run status = %d, want 202 (body=%s)", rr.Code, rr.Body.String())
	}

	// Overlapping trigger -> 409 Conflict.
	rr = httptest.NewRecorder()
	srv.handleCloudBackupRun(rr, authedRequest(httptest.NewRequest(http.MethodPost, "/api/v1/system/cloud-backup/run", nil), deputy))
	if rr.Code != http.StatusConflict {
		t.Fatalf("overlapping POST run status = %d, want 409 (body=%s)", rr.Code, rr.Body.String())
	}

	// Unblock and wait for completion.
	close(block)
	mgr.Stop()

	// GET status reflects completed snapshot.
	rr = httptest.NewRecorder()
	srv.handleCloudBackupStatus(rr, authedRequest(httptest.NewRequest(http.MethodGet, "/api/v1/system/cloud-backup", nil), deputy))
	if rr.Code != http.StatusOK {
		t.Fatalf("GET status = %d, want 200", rr.Code)
	}
	var finalView cloudbackup.StatusView
	if err := json.Unmarshal(rr.Body.Bytes(), &finalView); err != nil {
		t.Fatalf("decode final view: %v", err)
	}
	if finalView.Running || finalView.LastSnapshotID != "snap-api-1" || finalView.BytesAdded != 2048 || finalView.LastError != "" {
		t.Fatalf("unexpected final status: %+v", finalView)
	}
}
