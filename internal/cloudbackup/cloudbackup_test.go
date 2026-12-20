package cloudbackup

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/loppo-llc/kojo/internal/blob"
	"github.com/loppo-llc/kojo/internal/store"
	"github.com/loppo-llc/kojo/internal/store/secretcrypto"
)

func openTestStore(t *testing.T, dir string) (*store.Store, []byte) {
	t.Helper()
	st, err := store.Open(context.Background(), store.Options{ConfigDir: dir})
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })
	kek, err := secretcrypto.LoadOrCreateKEK(filepath.Join(dir, "auth"))
	if err != nil {
		t.Fatalf("LoadOrCreateKEK: %v", err)
	}
	return st, kek
}

func createWALSQLite(t *testing.T, path, table, val string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatalf("open %s: %v", path, err)
	}
	defer db.Close()
	for _, q := range []string{
		"PRAGMA journal_mode=WAL;",
		"CREATE TABLE " + table + " (id INTEGER PRIMARY KEY, val TEXT);",
		"INSERT INTO " + table + " (val) VALUES ('" + val + "');",
	} {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("exec %q on %s: %v", q, path, err)
		}
	}
}

func querySingleText(t *testing.T, dbPath, query string) string {
	t.Helper()
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open %s: %v", dbPath, err)
	}
	defer db.Close()
	var out string
	if err := db.QueryRow(query).Scan(&out); err != nil {
		t.Fatalf("query %q on %s: %v", query, dbPath, err)
	}
	return out
}

func TestConfigAndSecretsRoundTrip(t *testing.T) {
	dir := t.TempDir()
	st, kek := openTestStore(t, dir)
	ctx := context.Background()

	mgr := NewManager(ManagerOptions{
		Store:     st,
		KEK:       kek,
		ConfigDir: dir,
		HomeDir:   dir,
	})

	view, err := mgr.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if view.Enabled || view.DailyHourLocal != 4 || !view.IncludeProviderTranscripts ||
		view.KeepDaily != 7 || view.KeepWeekly != 0 || view.KeepMonthly != 0 {
		t.Fatalf("unexpected defaults: %+v", view)
	}
	if view.S3AccessKeyIDConfigured || view.S3SecretAccessKeyConfigured || view.ResticPasswordConfigured {
		t.Fatalf("expected secrets unconfigured initially")
	}

	enabled := true
	repo := "s3:https://example.invalid/bucket/restic"
	hour := 3
	ak := "key-id-123"
	sk := "secret-key-456"
	pw := "restic-pass-789"

	updated, err := mgr.UpdateConfig(ctx, UpdateRequest{
		Enabled:           &enabled,
		Repo:              &repo,
		DailyHourLocal:    &hour,
		S3AccessKeyID:     &ak,
		S3SecretAccessKey: &sk,
		ResticPassword:    &pw,
	})
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if !updated.Enabled || updated.Repo != repo || updated.DailyHourLocal != 3 {
		t.Fatalf("unexpected updated config: %+v", updated)
	}
	if updated.S3AccessKeyID != MaskPlaceholder || updated.S3SecretAccessKey != MaskPlaceholder || updated.ResticPassword != MaskPlaceholder {
		t.Fatalf("secrets were not masked in response: %+v", updated)
	}
	if !updated.S3AccessKeyIDConfigured || !updated.S3SecretAccessKeyConfigured || !updated.ResticPasswordConfigured {
		t.Fatalf("expected all secrets configured")
	}

	// Verify KV rows are encrypted and have empty plaintext Value.
	for _, k := range []string{kvKeyS3AccessKeyID, kvKeyS3SecretAccessKey, kvKeyResticPassword} {
		rec, err := st.GetKV(ctx, kvNamespace, k)
		if err != nil {
			t.Fatalf("GetKV %s: %v", k, err)
		}
		if !rec.Secret || rec.Value != "" || len(rec.ValueEncrypted) == 0 || rec.Scope != store.KVScopeMachine {
			t.Fatalf("secret row %s not properly sealed: secret=%v valLen=%d encLen=%d scope=%s",
				k, rec.Secret, len(rec.Value), len(rec.ValueEncrypted), rec.Scope)
		}
	}

	// Echoing MaskPlaceholder or empty string must preserve existing secrets.
	mask := MaskPlaceholder
	empty := ""
	newHour := 5
	if _, err := mgr.UpdateConfig(ctx, UpdateRequest{
		DailyHourLocal:    &newHour,
		S3AccessKeyID:     &mask,
		S3SecretAccessKey: &empty,
		ResticPassword:    &mask,
	}); err != nil {
		t.Fatalf("UpdateConfig preserve secrets: %v", err)
	}

	secs, err := LoadSecrets(ctx, st, kek)
	if err != nil {
		t.Fatalf("LoadSecrets: %v", err)
	}
	if secs.S3AccessKeyID != ak || secs.S3SecretAccessKey != sk || secs.ResticPassword != pw {
		t.Fatalf("secrets did not survive placeholder update")
	}

	// Validation failure: enabled with empty repo.
	if _, err := mgr.UpdateConfig(ctx, UpdateRequest{Repo: &empty}); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for enabled+empty repo, got %v", err)
	}
	badHour := 24
	if _, err := mgr.UpdateConfig(ctx, UpdateRequest{DailyHourLocal: &badHour}); !errors.Is(err, ErrValidation) {
		t.Fatalf("expected ErrValidation for bad hour, got %v", err)
	}
}

func TestStageDatabasesConsistentAndSkipsNonSQLite(t *testing.T) {
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".config", "kojo-v1")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, _ := openTestStore(t, cfgDir)
	ctx := context.Background()

	// Write a KV row to kojo.db so we can confirm live VACUUM INTO captures it.
	if _, err := st.PutKV(ctx, &store.KVRecord{
		Namespace: "test", Key: "marker", Value: "live-data",
		Type: store.KVTypeString, Scope: store.KVScopeGlobal,
	}, store.KVPutOptions{}); err != nil {
		t.Fatalf("PutKV: %v", err)
	}

	createWALSQLite(t, filepath.Join(cfgDir, "credentials.db"), "creds", "cred-ok")
	createWALSQLite(t, filepath.Join(home, ".codex", "state_5.sqlite"), "st", "codex-ok")
	createWALSQLite(t, filepath.Join(home, ".gemini", "antigravity-cli", "conversation_summaries.db"), "sums", "agy-ok")
	createWALSQLite(t, filepath.Join(cfgDir, "agents", "ag_1", ".opencode-home", "data", "opencode", "opencode.db"), "oc", "opencode-ok")
	createWALSQLite(t, filepath.Join(cfgDir, "agents", "ag_1", "memory", "notes.db"), "mem", "mem-ok")

	// Empty and non-SQLite .db files must be skipped safely.
	if err := os.WriteFile(filepath.Join(cfgDir, "agents", "ag_1", "memory", "empty.db"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(cfgDir, "agents", "ag_1", "memory", "notadb.db"), []byte("hello world"), 0o600); err != nil {
		t.Fatal(err)
	}

	res, err := StageDatabases(ctx, StageOptions{
		ConfigDir:                  cfgDir,
		HomeDir:                    home,
		Store:                      st,
		IncludeProviderTranscripts: true,
		KojoVersion:                "v0.test",
		Now:                        time.Date(2026, 12, 6, 4, 15, 0, 0, time.UTC),
	})
	if res.Dir != "" {
		defer os.RemoveAll(res.Dir)
	}
	if err != nil {
		t.Fatalf("StageDatabases: %v", err)
	}

	info, err := os.Stat(res.Dir)
	if err != nil {
		t.Fatalf("stat stage dir: %v", err)
	}
	if info.Mode().Perm() != 0o700 {
		t.Fatalf("expected 0700 stage dir, got %o", info.Mode().Perm())
	}

	got := map[string]StagedDBEntry{}
	for _, e := range res.Manifest.Databases {
		got[e.StageRelPath] = e
	}
	wantPaths := []string{
		"kojo-db/kojo.db",
		"kojo-db/credentials.db",
		"provider-sqlite/codex/state_5.sqlite",
		"provider-sqlite/agy/conversation_summaries.db",
		"provider-sqlite/opencode/ag_1/opencode.db",
		"agent-sqlite/ag_1/memory/notes.db",
	}
	if len(got) != len(wantPaths) {
		t.Fatalf("staged db count = %d, want %d; got keys: %+v", len(got), len(wantPaths), got)
	}
	for _, wp := range wantPaths {
		e, ok := got[wp]
		if !ok {
			t.Fatalf("missing staged db %s", wp)
		}
		if e.SHA256 == "" || e.Size == 0 {
			t.Fatalf("empty hash/size for %s: %+v", wp, e)
		}
		p := filepath.Join(res.Dir, filepath.FromSlash(wp))
		if ic := querySingleText(t, p, "PRAGMA integrity_check;"); ic != "ok" {
			t.Fatalf("integrity_check %s = %q", wp, ic)
		}
	}
	if v := querySingleText(t, filepath.Join(res.Dir, "kojo-db", "kojo.db"), "SELECT value FROM kv WHERE namespace='test' AND key='marker'"); v != "live-data" {
		t.Fatalf("staged kojo.db missing kv marker: got %q", v)
	}
}

func TestSchedulingHelpers(t *testing.T) {
	loc := time.FixedZone("JST", 9*3600)
	t1 := time.Date(2026, 12, 6, 3, 0, 0, 0, loc)
	next1 := NextScheduledRun(t1, 4)
	want1 := time.Date(2026, 12, 6, 4, 15, 0, 0, loc)
	if !next1.Equal(want1) {
		t.Fatalf("NextScheduledRun(%v) = %v, want %v", t1, next1, want1)
	}

	t2 := time.Date(2026, 12, 6, 4, 15, 0, 0, loc)
	next2 := NextScheduledRun(t2, 4)
	want2 := time.Date(2026, 12, 7, 4, 15, 0, 0, loc)
	if !next2.Equal(want2) {
		t.Fatalf("NextScheduledRun(%v) = %v, want %v", t2, next2, want2)
	}

	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	if !NeedsCatchUp(State{}, now) {
		t.Fatalf("empty state should need catch-up")
	}
	if NeedsCatchUp(State{LastSuccessAt: now.Add(-25 * time.Hour).Format(time.RFC3339)}, now) {
		t.Fatalf("25h ago should not need catch-up")
	}
	if !NeedsCatchUp(State{LastSuccessAt: now.Add(-27 * time.Hour).Format(time.RFC3339)}, now) {
		t.Fatalf("27h ago should need catch-up")
	}

	if !ShouldRunPrune(State{}, now) {
		t.Fatalf("empty prune time should run prune")
	}
	if ShouldRunPrune(State{LastPruneAt: now.Add(-6 * 24 * time.Hour).Format(time.RFC3339)}, now) {
		t.Fatalf("6d ago should skip prune")
	}
	if !ShouldRunPrune(State{LastPruneAt: now.Add(-8 * 24 * time.Hour).Format(time.RFC3339)}, now) {
		t.Fatalf("8d ago should run prune")
	}
}

type fakeRunner struct {
	mu          sync.Mutex
	backupBlock chan struct{}
	backupCalls int
	forgetCalls []bool
	backupErr   error
}

func (f *fakeRunner) EnsureRepo(ctx context.Context, resticBin, repo, s3Region string, secrets Secrets, cacheDir string) (bool, error) {
	return false, nil
}

func (f *fakeRunner) Backup(ctx context.Context, resticBin, repo, s3Region string, secrets Secrets, cacheDir string, excludes, paths []string) (BackupResult, error) {
	if f.backupBlock != nil {
		<-f.backupBlock
	}
	f.mu.Lock()
	f.backupCalls++
	f.mu.Unlock()
	if f.backupErr != nil {
		return BackupResult{}, f.backupErr
	}
	return BackupResult{SnapshotID: "snap12345678", BytesAdded: 4096}, nil
}

func (f *fakeRunner) Forget(ctx context.Context, resticBin, repo, s3Region string, secrets Secrets, cacheDir string, cfg Config, prune bool) error {
	f.mu.Lock()
	f.forgetCalls = append(f.forgetCalls, prune)
	f.mu.Unlock()
	return nil
}

func (f *fakeRunner) Restore(ctx context.Context, resticBin, repo, s3Region string, secrets Secrets, cacheDir, snapshotID, targetDir string, includes []string) error {
	return nil
}

func TestExecResticBackupHandlesExit3WithSummary(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test")
	}
	dir := t.TempDir()
	script := filepath.Join(dir, "fake-restic-exit3.sh")
	body := `#!/bin/sh
echo '{"message_type":"error","error":{"message":"permission denied"},"item":"/home/u/.claude/projects/root-owned/a.jsonl"}' >&2
echo '{"message_type":"summary","snapshot_id":"snapexit3abcd","data_added":1234,"data_added_packed":567}'
exit 3
`
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}
	res, err := (ExecResticRunner{}).Backup(context.Background(), script, "/tmp/r", "", Secrets{ResticPassword: "pw"}, "", nil, []string{dir})
	if err != nil {
		t.Fatalf("expected warning-only success on exit 3 with summary, got err: %v", err)
	}
	if res.SnapshotID != "snapexit3abcd" || res.BytesAdded != 567 {
		t.Fatalf("unexpected backup result: %+v", res)
	}
	if !strings.Contains(res.Warning, "root-owned/a.jsonl") {
		t.Fatalf("expected unreadable item in warning, got %q", res.Warning)
	}
}

func TestExecResticEnsureRepoExitCodeDispatch(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test")
	}

	makeScript := func(t *testing.T, probeExit int) (string, string) {
		t.Helper()
		dir := t.TempDir()
		logFile := filepath.Join(dir, "calls.log")
		script := filepath.Join(dir, "fake-restic.sh")
		body := "#!/bin/sh\n" +
			"echo \"$*\" >> \"" + logFile + "\"\n" +
			"if [ \"$1\" = \"cat\" ] && [ \"$2\" = \"config\" ]; then\n" +
			"  echo 'probe-output' >&2\n" +
			"  exit " + string(rune('0'+probeExit/10)) + string(rune('0'+probeExit%10)) + "\n" +
			"fi\n" +
			"if [ \"$1\" = \"init\" ]; then\n" +
			"  exit 0\n" +
			"fi\n" +
			"exit 99\n"
		if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
			t.Fatal(err)
		}
		return script, logFile
	}

	ctx := context.Background()
	runner := ExecResticRunner{}
	secs := Secrets{ResticPassword: "pw"}

	// Exit 0: already initialized, init must NOT be called.
	s0, log0 := makeScript(t, 0)
	inited, err := runner.EnsureRepo(ctx, s0, "/tmp/r", "", secs, "")
	if err != nil || inited {
		t.Fatalf("exit 0: inited=%v err=%v, want false/nil", inited, err)
	}
	b0, _ := os.ReadFile(log0)
	if strings.Contains(string(b0), "init") {
		t.Fatalf("exit 0 must not call init; calls:\n%s", string(b0))
	}

	// Exit 10: uninitialized, init MUST be called.
	s10, log10 := makeScript(t, 10)
	inited, err = runner.EnsureRepo(ctx, s10, "/tmp/r", "", secs, "")
	if err != nil || !inited {
		t.Fatalf("exit 10: inited=%v err=%v, want true/nil", inited, err)
	}
	b10, _ := os.ReadFile(log10)
	if !strings.Contains(string(b10), "cat config --no-lock") || !strings.Contains(string(b10), "\ninit\n") {
		t.Fatalf("exit 10 expected cat config --no-lock then init; calls:\n%s", string(b10))
	}

	// Exit 1 and Exit 12: must return error and NOT call init.
	for _, code := range []int{1, 12} {
		sc, logc := makeScript(t, code)
		inited, err = runner.EnsureRepo(ctx, sc, "/tmp/r", "", secs, "")
		if err == nil || inited {
			t.Fatalf("exit %d: expected error and inited=false, got inited=%v err=%v", code, inited, err)
		}
		bc, _ := os.ReadFile(logc)
		if strings.Contains(string(bc), "init") {
			t.Fatalf("exit %d must NOT call init; calls:\n%s", code, string(bc))
		}
	}
}

func TestRealResticEnsureRepoAutoInitAndWrongPassword(t *testing.T) {
	resticBin, err := ResolveResticPath("")
	if err != nil {
		t.Skipf("restic not installed: %v", err)
	}

	root := t.TempDir()
	home := filepath.Join(root, "home")
	cfgDir := filepath.Join(home, ".config", "kojo-v1")
	emptyRepo := filepath.Join(root, "brand-new-empty-repo")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(emptyRepo, 0o700); err != nil {
		t.Fatal(err)
	}

	st, kek := openTestStore(t, cfgDir)
	ctx := context.Background()

	// Do NOT run `restic init` manually — Manager.RunNow must auto-init the empty repo.
	mgr := NewManager(ManagerOptions{
		Store:       st,
		KEK:         kek,
		ConfigDir:   cfgDir,
		HomeDir:     home,
		KojoVersion: "v0.test",
		ResticPath:  resticBin,
	})
	enabled := true
	goodPW := "correct-repo-password"
	includeTranscripts := false
	if _, err := mgr.UpdateConfig(ctx, UpdateRequest{
		Enabled:                    &enabled,
		Repo:                       &emptyRepo,
		IncludeProviderTranscripts: &includeTranscripts,
		ResticPassword:             &goodPW,
	}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	if err := mgr.RunNow(ctx); err != nil {
		t.Fatalf("first RunNow on empty repo should auto-init and succeed: %v", err)
	}
	view, err := mgr.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if view.LastSnapshotID == "" || view.LastError != "" {
		t.Fatalf("unexpected status after auto-init backup: %+v", view)
	}

	// Capture repo config bytes after auto-init to verify wrong password does not re-init.
	cfgBytesBefore, err := os.ReadFile(filepath.Join(emptyRepo, "config"))
	if err != nil {
		t.Fatalf("read repo config after auto-init: %v", err)
	}

	// Re-checking with good password must report already initialized (initialized=false).
	inited, err := (ExecResticRunner{}).EnsureRepo(ctx, resticBin, emptyRepo, "", Secrets{ResticPassword: goodPW}, filepath.Join(root, "cache"))
	if err != nil || inited {
		t.Fatalf("EnsureRepo on existing repo: inited=%v err=%v, want false/nil", inited, err)
	}

	// Wrong password must fail (exit 12) and MUST NOT run restic init or alter repo config.
	wrongPW := "wrong-repo-password"
	if _, err := mgr.UpdateConfig(ctx, UpdateRequest{ResticPassword: &wrongPW}); err != nil {
		t.Fatalf("UpdateConfig wrong password: %v", err)
	}
	err = mgr.RunNow(ctx)
	if err == nil {
		t.Fatalf("RunNow with wrong password unexpectedly succeeded")
	}
	if !strings.Contains(err.Error(), "exit status 12") && !strings.Contains(strings.ToLower(err.Error()), "wrong password") {
		t.Fatalf("expected exit 12 / wrong password error, got: %v", err)
	}
	cfgBytesAfter, err := os.ReadFile(filepath.Join(emptyRepo, "config"))
	if err != nil {
		t.Fatalf("read repo config after wrong-password run: %v", err)
	}
	if string(cfgBytesBefore) != string(cfgBytesAfter) {
		t.Fatalf("repo config changed on wrong password attempt")
	}
}

func TestManagerSingleFlightAndPruneCadence(t *testing.T) {
	dir := t.TempDir()
	st, kek := openTestStore(t, dir)
	ctx := context.Background()

	// Create a dummy executable so ResolveResticPath succeeds even without restic installed.
	fakeBin := filepath.Join(dir, "fake-restic")
	if err := os.WriteFile(fakeBin, []byte("#!/bin/sh\nexit 0\n"), 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Date(2026, 12, 6, 4, 15, 0, 0, time.UTC)
	runner := &fakeRunner{backupBlock: make(chan struct{})}
	mgr := NewManager(ManagerOptions{
		Store:      st,
		KEK:        kek,
		ConfigDir:  dir,
		HomeDir:    dir,
		ResticPath: fakeBin,
		Runner:     runner,
		Now:        func() time.Time { return now },
	})

	enabled := true
	repo := "/tmp/fake-repo"
	pw := "secret-pw"
	if _, err := mgr.UpdateConfig(ctx, UpdateRequest{
		Enabled:        &enabled,
		Repo:           &repo,
		ResticPassword: &pw,
	}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	if err := mgr.TriggerAsync(); err != nil {
		t.Fatalf("first TriggerAsync: %v", err)
	}
	if err := mgr.TriggerAsync(); !errors.Is(err, ErrAlreadyRunning) {
		t.Fatalf("expected ErrAlreadyRunning on overlap, got %v", err)
	}
	close(runner.backupBlock)
	mgr.Stop()

	view, err := mgr.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if view.Running || view.LastSnapshotID != "snap12345678" || view.BytesAdded != 4096 || view.LastError != "" || view.LastPruneAt == "" {
		t.Fatalf("unexpected state after first run: %+v", view)
	}
	if len(runner.forgetCalls) != 1 || !runner.forgetCalls[0] {
		t.Fatalf("expected first run to prune, got %v", runner.forgetCalls)
	}

	// Second run 1 day later must NOT prune.
	now = now.Add(24 * time.Hour)
	runner.backupBlock = nil
	if err := mgr.RunNow(ctx); err != nil {
		t.Fatalf("second RunNow: %v", err)
	}
	if len(runner.forgetCalls) != 2 || runner.forgetCalls[1] {
		t.Fatalf("expected second run after 1d to skip prune, got %v", runner.forgetCalls)
	}

	// Third run 8 days later MUST prune.
	now = now.Add(7 * 24 * time.Hour)
	if err := mgr.RunNow(ctx); err != nil {
		t.Fatalf("third RunNow: %v", err)
	}
	if len(runner.forgetCalls) != 3 || !runner.forgetCalls[2] {
		t.Fatalf("expected third run after 8d to prune, got %v", runner.forgetCalls)
	}
}

func TestRealResticBackupAndRestoreRoundTrip(t *testing.T) {
	resticBin, err := ResolveResticPath("")
	if err != nil {
		t.Skipf("restic not installed: %v", err)
	}

	root := t.TempDir()
	home := filepath.Join(root, "home")
	cfgDir := filepath.Join(home, ".config", "kojo-v1")
	repoDir := filepath.Join(root, "restic-repo")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}

	st, kek := openTestStore(t, cfgDir)
	ctx := context.Background()

	// Seed kojo.db, memory, transcripts, and excluded junk.
	if _, err := st.PutKV(ctx, &store.KVRecord{
		Namespace: "roundtrip", Key: "hello", Value: "world-42",
		Type: store.KVTypeString, Scope: store.KVScopeGlobal,
	}, store.KVPutOptions{}); err != nil {
		t.Fatal(err)
	}
	createWALSQLite(t, filepath.Join(cfgDir, "credentials.db"), "creds", "secret-row")
	createWALSQLite(t, filepath.Join(home, ".codex", "state_5.sqlite"), "state", "codex-row")
	createWALSQLite(t, filepath.Join(cfgDir, "agents", "ag_test", "memory", "extra.db"), "notes", "mem-db-row")

	mustWrite := func(p, content string) {
		t.Helper()
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(content), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	// Included files
	mustWrite(filepath.Join(cfgDir, "agents", "ag_test", "MEMORY.md"), "# Agent Memory\nremember-me")
	mustWrite(filepath.Join(cfgDir, "credentials.key"), "0123456789abcdef0123456789abcdef")
	mustWrite(filepath.Join(home, ".claude", "history.jsonl"), `{"msg":"claude-transcript"}`+"\n")
	mustWrite(filepath.Join(home, ".gemini", "antigravity-cli", "brain", "conv1", "note.md"), "brain-note")
	mustWrite(filepath.Join(home, ".grok", "sessions", "s1.json"), `{"grok":true}`)

	// Excluded files
	mustWrite(filepath.Join(cfgDir, "kojo.lock"), "lock")
	mustWrite(filepath.Join(cfgDir, "tts-cache", "x.mp3"), "audio")
	mustWrite(filepath.Join(cfgDir, "agents", "ag_test", "temp", "scratch.txt"), "junk")
	mustWrite(filepath.Join(cfgDir, "agents", "ag_test", "venv", "lib.py"), "venv")
	mustWrite(filepath.Join(cfgDir, "agents", "ag_test", "workdir", "node_modules", "pkg.js"), "nm")
	mustWrite(filepath.Join(home, ".gemini", "antigravity-cli", "brain", "conv1", ".system_generated", "tasks", "t1.log"), "task-log")

	// Blobs via blob.Store: avatar (kept) vs attachment cache (excluded from backup & staged blob_refs).
	bs := blob.New(cfgDir, blob.WithRefs(blob.NewStoreRefs(st, "test-peer")), blob.WithHomePeer("test-peer"))
	if _, err := bs.Put(blob.ScopeGlobal, "agents/ag_test/avatar.png", strings.NewReader("avatar-bytes"), blob.PutOptions{}); err != nil {
		t.Fatalf("put avatar blob: %v", err)
	}
	if _, err := bs.Put(blob.ScopeGlobal, "agents/ag_test/attach/msg_1/photo.png", strings.NewReader("attach-bytes"), blob.PutOptions{}); err != nil {
		t.Fatalf("put attach blob: %v", err)
	}

	// Initialize local restic repository.
	pw := "unit-test-restic-pass"
	initCmd := exec.Command(resticBin, "init")
	initCmd.Env = buildResticEnv(repoDir, "", Secrets{ResticPassword: pw}, filepath.Join(root, "cache"))
	if out, err := initCmd.CombinedOutput(); err != nil {
		t.Fatalf("restic init: %v\n%s", err, out)
	}

	mgr := NewManager(ManagerOptions{
		Store:       st,
		KEK:         kek,
		ConfigDir:   cfgDir,
		HomeDir:     home,
		KojoVersion: "v0.test",
		ResticPath:  resticBin,
	})
	enabled := true
	if _, err := mgr.UpdateConfig(ctx, UpdateRequest{
		Enabled:        &enabled,
		Repo:           &repoDir,
		ResticPassword: &pw,
	}); err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}

	if err := mgr.RunNow(ctx); err != nil {
		t.Fatalf("RunNow: %v", err)
	}
	view, err := mgr.Status(ctx)
	if err != nil {
		t.Fatalf("Status: %v", err)
	}
	if view.LastSnapshotID == "" || view.LastSuccessAt == "" || view.LastError != "" {
		t.Fatalf("unexpected status after real backup: %+v", view)
	}

	// Verify exclusions in the created restic snapshot.
	lsCmd := exec.Command(resticBin, "ls", "latest")
	lsCmd.Env = buildResticEnv(repoDir, "", Secrets{ResticPassword: pw}, filepath.Join(root, "cache"))
	lsOut, err := lsCmd.CombinedOutput()
	if err != nil {
		t.Fatalf("restic ls: %v\n%s", err, lsOut)
	}
	lsText := string(lsOut)
	for _, forbidden := range []string{
		"/kojo-v1/kojo.db\n",
		"kojo.db-wal",
		"kojo.lock",
		"tts-cache",
		"/global/agents/ag_test/attach/msg_1/photo.png",
		"/temp/scratch.txt",
		"/venv/lib.py",
		"node_modules",
		"/tasks/t1.log",
		"/agents/ag_test/memory/extra.db\n",
	} {
		if strings.Contains(lsText, forbidden) {
			t.Fatalf("snapshot unexpectedly contains excluded entry %q:\n%s", forbidden, lsText)
		}
	}
	if !strings.Contains(lsText, "/global/agents/ag_test/avatar.png") {
		t.Fatalf("snapshot missing expected avatar blob:\n%s", lsText)
	}

	// 1) Isolated drill restore into --target-dir.
	drillDir := filepath.Join(root, "drill-restore")
	res, err := Restore(ctx, RestoreOptions{
		SnapshotID: "latest",
		TargetDir:  drillDir,
		Repo:       repoDir,
		Secrets:    Secrets{ResticPassword: pw},
		ResticPath: resticBin,
	})
	if err != nil {
		t.Fatalf("drill Restore: %v", err)
	}
	if res.DatabasesRestored != 4 {
		t.Fatalf("DatabasesRestored = %d, want 4", res.DatabasesRestored)
	}

	restoredKojoDB := filepath.Join(res.RestoredConfigDir, "kojo.db")
	if ic := querySingleText(t, restoredKojoDB, "PRAGMA integrity_check;"); ic != "ok" {
		t.Fatalf("restored kojo.db integrity_check = %q", ic)
	}
	if v := querySingleText(t, restoredKojoDB, "SELECT value FROM kv WHERE namespace='roundtrip' AND key='hello'"); v != "world-42" {
		t.Fatalf("restored kojo.db kv = %q", v)
	}
	if v := querySingleText(t, filepath.Join(res.RestoredConfigDir, "agents", "ag_test", "memory", "extra.db"), "SELECT val FROM notes"); v != "mem-db-row" {
		t.Fatalf("restored agent memory db = %q", v)
	}
	if v := querySingleText(t, filepath.Join(res.RestoredHomeDir, ".codex", "state_5.sqlite"), "SELECT val FROM state"); v != "codex-row" {
		t.Fatalf("restored codex db = %q", v)
	}
	if b, err := os.ReadFile(filepath.Join(res.RestoredConfigDir, "agents", "ag_test", "MEMORY.md")); err != nil || !strings.Contains(string(b), "remember-me") {
		t.Fatalf("restored MEMORY.md mismatch: %v %q", err, string(b))
	}
	if b, err := os.ReadFile(filepath.Join(res.RestoredHomeDir, ".claude", "history.jsonl")); err != nil || !strings.Contains(string(b), "claude-transcript") {
		t.Fatalf("restored claude transcript mismatch: %v %q", err, string(b))
	}

	// Non-empty target-dir must be refused.
	if _, err := Restore(ctx, RestoreOptions{
		SnapshotID: "latest",
		TargetDir:  drillDir,
		Repo:       repoDir,
		Secrets:    Secrets{ResticPassword: pw},
		ResticPath: resticBin,
	}); err == nil {
		t.Fatalf("expected error on non-empty target-dir")
	}

	// 2) Live restore into fresh liveConfigDir / liveHomeDir.
	liveHome := filepath.Join(root, "live-home")
	liveCfg := filepath.Join(liveHome, ".config", "kojo-v1")
	mustWrite(filepath.Join(liveCfg, "kojo.db-wal"), "stale-wal")
	liveRes, err := Restore(ctx, RestoreOptions{
		SnapshotID: "latest",
		ConfigDir:  liveCfg,
		HomeDir:    liveHome,
		Repo:       repoDir,
		Secrets:    Secrets{ResticPassword: pw},
		ResticPath: resticBin,
	})
	if err != nil {
		t.Fatalf("live Restore: %v", err)
	}
	if liveRes.DatabasesRestored != 4 {
		t.Fatalf("live DatabasesRestored = %d, want 4", liveRes.DatabasesRestored)
	}
	if _, err := os.Stat(filepath.Join(liveCfg, "kojo.db-wal")); !os.IsNotExist(err) {
		t.Fatalf("stale kojo.db-wal should be removed during live restore")
	}
	if ic := querySingleText(t, filepath.Join(liveCfg, "kojo.db"), "PRAGMA integrity_check;"); ic != "ok" {
		t.Fatalf("live restored kojo.db integrity_check = %q", ic)
	}
	if v := querySingleText(t, filepath.Join(liveHome, ".codex", "state_5.sqlite"), "SELECT val FROM state"); v != "codex-row" {
		t.Fatalf("live restored codex db = %q", v)
	}

	// Verify restored DB + filesystem consistency via blob.Scrubber:
	// avatar.png is present and OK; excluded attachment cache has neither file nor blob_refs row.
	liveStore, err := store.Open(ctx, store.Options{ConfigDir: liveCfg})
	if err != nil {
		t.Fatalf("open live restored store: %v", err)
	}
	defer liveStore.Close()
	liveBlobs := blob.New(liveCfg, blob.WithRefs(blob.NewStoreRefs(liveStore, "test-peer")), blob.WithHomePeer("test-peer"))
	scrubRes := blob.NewScrubber(liveStore, liveBlobs, nil, blob.ScrubberOpts{}).ScrubOnce(ctx)
	if scrubRes.Total != 1 || scrubRes.OK != 1 || scrubRes.Missing != 0 || scrubRes.Mismatch != 0 || scrubRes.Errors != 0 {
		t.Fatalf("unexpected scrub result after live restore: %+v", scrubRes)
	}
	if _, err := os.Stat(filepath.Join(liveCfg, "global", "agents", "ag_test", "attach", "msg_1", "photo.png")); !os.IsNotExist(err) {
		t.Fatalf("attachment cache file should not be present after restore")
	}
}

func TestStageDatabasesPrunesExcludedBlobRefs(t *testing.T) {
	home := t.TempDir()
	cfgDir := filepath.Join(home, ".config", "kojo-v1")
	if err := os.MkdirAll(cfgDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st, _ := openTestStore(t, cfgDir)
	ctx := context.Background()

	bs := blob.New(cfgDir, blob.WithRefs(blob.NewStoreRefs(st, "peer-a")), blob.WithHomePeer("peer-a"))
	puts := []struct {
		scope blob.Scope
		path  string
	}{
		{blob.ScopeGlobal, "agents/ag_1/avatar.png"},
		{blob.ScopeGlobal, "agents/ag_1/notes/attach/keep.txt"},
		{blob.ScopeGlobal, "agents/ag_1/attach/msg_1/pic.png"},
		{blob.ScopeLocal, "agents/ag_1/temp/scratch.bin"},
		{blob.ScopeLocal, "agents/ag_1/index/fts.bin"},
	}
	for _, p := range puts {
		if _, err := bs.Put(p.scope, p.path, strings.NewReader("data-"+p.path), blob.PutOptions{}); err != nil {
			t.Fatalf("put %s/%s: %v", p.scope, p.path, err)
		}
	}

	res, err := StageDatabases(ctx, StageOptions{
		ConfigDir:                  cfgDir,
		HomeDir:                    home,
		Store:                      st,
		IncludeProviderTranscripts: false,
		KojoVersion:                "v0.test",
		Now:                        time.Date(2026, 12, 20, 4, 15, 0, 0, time.UTC),
	})
	if res.Dir != "" {
		defer os.RemoveAll(res.Dir)
	}
	if err != nil {
		t.Fatalf("StageDatabases: %v", err)
	}

	// Live DB must remain untouched (all 5 rows intact).
	liveRefs, err := st.ListBlobRefs(ctx, store.ListBlobRefsOptions{})
	if err != nil {
		t.Fatalf("live ListBlobRefs: %v", err)
	}
	if len(liveRefs) != 5 {
		t.Fatalf("live blob_refs count = %d, want 5", len(liveRefs))
	}

	// Staged kojo.db must only keep the 2 non-excluded rows and match manifest hash/size.
	stagedPath := filepath.Join(res.Dir, "kojo-db", "kojo.db")
	if ic := querySingleText(t, stagedPath, "PRAGMA integrity_check;"); ic != "ok" {
		t.Fatalf("staged kojo.db integrity_check = %q", ic)
	}
	db, err := sql.Open("sqlite", stagedPath)
	if err != nil {
		t.Fatalf("open staged kojo.db: %v", err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT uri FROM blob_refs ORDER BY uri ASC")
	if err != nil {
		t.Fatalf("query staged blob_refs: %v", err)
	}
	var gotURIs []string
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			t.Fatal(err)
		}
		gotURIs = append(gotURIs, u)
	}
	_ = rows.Close()
	wantURIs := []string{
		"kojo://global/agents/ag_1/avatar.png",
		"kojo://global/agents/ag_1/notes/attach/keep.txt",
	}
	if len(gotURIs) != len(wantURIs) || gotURIs[0] != wantURIs[0] || gotURIs[1] != wantURIs[1] {
		t.Fatalf("staged blob_refs = %v, want %v", gotURIs, wantURIs)
	}

	// Manifest checksum must reflect the post-prune staged file.
	sum, size, err := sha256File(stagedPath)
	if err != nil {
		t.Fatalf("sha256 staged kojo.db: %v", err)
	}
	var foundEntry *StagedDBEntry
	for i := range res.Manifest.Databases {
		if res.Manifest.Databases[i].StageRelPath == "kojo-db/kojo.db" {
			foundEntry = &res.Manifest.Databases[i]
			break
		}
	}
	if foundEntry == nil || foundEntry.SHA256 != sum || foundEntry.Size != size {
		t.Fatalf("manifest entry mismatch after prune: entry=%+v actual=(%s, %d)", foundEntry, sum, size)
	}
}

func TestExecResticForgetDefaultRetention(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("shell script test")
	}
	dir := t.TempDir()
	logFile := filepath.Join(dir, "args.log")
	script := filepath.Join(dir, "fake-restic.sh")
	body := "#!/bin/sh\necho \"$*\" > \"" + logFile + "\"\nexit 0\n"
	if err := os.WriteFile(script, []byte(body), 0o700); err != nil {
		t.Fatal(err)
	}

	cfg := DefaultConfig()
	if err := (ExecResticRunner{}).Forget(context.Background(), script, "/tmp/r", "", Secrets{ResticPassword: "pw"}, "", cfg, false); err != nil {
		t.Fatalf("Forget: %v", err)
	}
	raw, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	got := strings.TrimSpace(string(raw))
	if !strings.Contains(got, "--keep-daily 7") {
		t.Fatalf("expected --keep-daily 7 in forget args, got %q", got)
	}
	if strings.Contains(got, "--keep-weekly") || strings.Contains(got, "--keep-monthly") {
		t.Fatalf("unexpected weekly/monthly flags for default retention: %q", got)
	}
}

func TestS3RegionConfigAndEnv(t *testing.T) {
	t.Setenv("AWS_DEFAULT_REGION", "stale-default")
	t.Setenv("AWS_REGION", "stale-region")

	// Empty s3Region drops inherited AWS region env vars cleanly.
	envEmpty := buildResticEnv("s3:https://s3.example.com/bucket/kojo", "", Secrets{ResticPassword: "pw"}, "")
	for _, kv := range envEmpty {
		if strings.HasPrefix(kv, "AWS_DEFAULT_REGION=") || strings.HasPrefix(kv, "AWS_REGION=") {
			t.Fatalf("expected inherited region vars to be dropped when s3Region is empty, got %q", kv)
		}
	}

	// Non-empty s3Region injects AWS_DEFAULT_REGION and drops inherited AWS_REGION.
	envSet := buildResticEnv("s3:https://s3.example.com/bucket/kojo", "ap-northeast-1", Secrets{ResticPassword: "pw"}, "")
	found := false
	for _, kv := range envSet {
		if strings.HasPrefix(kv, "AWS_REGION=") {
			t.Fatalf("expected AWS_REGION to be dropped, got %q", kv)
		}
		if kv == "AWS_DEFAULT_REGION=ap-northeast-1" {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected AWS_DEFAULT_REGION=ap-northeast-1 in restic env")
	}

	// Validation rejects whitespace/control chars in S3Region.
	bad := DefaultConfig()
	bad.S3Region = "ap-northeast-1 extra"
	if err := bad.Validate(); err == nil {
		t.Fatalf("expected validation error for whitespace in S3Region")
	}

	// Persist and read back through Manager.
	dir := t.TempDir()
	st, kek := openTestStore(t, dir)
	ctx := context.Background()
	mgr := NewManager(ManagerOptions{Store: st, KEK: kek, ConfigDir: dir, HomeDir: dir})
	repo := "s3:https://s3.example.com/bucket/kojo"
	region := "  auto  "
	view, err := mgr.UpdateConfig(ctx, UpdateRequest{Repo: &repo, S3Region: &region})
	if err != nil {
		t.Fatalf("UpdateConfig: %v", err)
	}
	if view.S3Region != "auto" {
		t.Fatalf("StatusView.S3Region = %q, want %q", view.S3Region, "auto")
	}
	// Clearing s3Region with empty string succeeds.
	empty := ""
	view2, err := mgr.UpdateConfig(ctx, UpdateRequest{S3Region: &empty})
	if err != nil {
		t.Fatalf("UpdateConfig clear s3Region: %v", err)
	}
	if view2.S3Region != "" {
		t.Fatalf("StatusView.S3Region after clear = %q, want empty", view2.S3Region)
	}
}
