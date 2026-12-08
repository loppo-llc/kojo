package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"path/filepath"
	"testing"
)

func TestThreadCRUDAndMessages(t *testing.T) {
	ctx := context.Background()
	s, err := Open(ctx, Options{ConfigDir: t.TempDir()})
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	if _, err := s.InsertAgent(ctx, &AgentRecord{ID: "ag_alice", Name: "Alice"}, AgentInsertOptions{}); err != nil {
		t.Fatalf("InsertAgent: %v", err)
	}

	th, err := s.InsertThread(ctx, &ThreadRecord{
		ID:         "th_1",
		AgentID:    "ag_alice",
		Name:       "無題のスレッド",
		SessionKey: "thread:th_1",
	}, ThreadInsertOptions{})
	if err != nil {
		t.Fatalf("InsertThread: %v", err)
	}
	if th.ETag == "" || th.Version != 1 {
		t.Fatalf("unexpected thread metadata: %+v", th)
	}

	// Lookup by id and by session_key.
	got, err := s.GetThread(ctx, "th_1")
	if err != nil || got.AgentID != "ag_alice" || got.SessionKey != "thread:th_1" {
		t.Fatalf("GetThread: got=%+v err=%v", got, err)
	}
	byKey, err := s.GetThreadBySessionKey(ctx, "thread:th_1")
	if err != nil || byKey.ID != "th_1" {
		t.Fatalf("GetThreadBySessionKey: got=%+v err=%v", byKey, err)
	}

	// Rename with optimistic locking.
	if _, err := s.UpdateThread(ctx, "th_1", "wrong-etag", func(r *ThreadRecord) error {
		r.Name = "Renamed"
		return nil
	}); !errors.Is(err, ErrETagMismatch) {
		t.Fatalf("expected ErrETagMismatch, got %v", err)
	}
	updated, err := s.UpdateThread(ctx, "th_1", th.ETag, func(r *ThreadRecord) error {
		r.Name = "Renamed"
		return nil
	})
	if err != nil || updated.Name != "Renamed" || updated.Version != 2 {
		t.Fatalf("UpdateThread: got=%+v err=%v", updated, err)
	}

	// Messages: user, owner agent, and reject foreign agent.
	m1, err := s.AppendThreadMessage(ctx, &ThreadMessageRecord{
		ID: "tm_1", ThreadID: "th_1", AgentID: UserSenderID, Content: "hello",
	}, ThreadMessageInsertOptions{})
	if err != nil || m1.Seq != 1 {
		t.Fatalf("AppendThreadMessage m1: got=%+v err=%v", m1, err)
	}
	m2, err := s.AppendThreadMessage(ctx, &ThreadMessageRecord{
		ID: "tm_2", ThreadID: "th_1", AgentID: "ag_alice", Content: "world",
		Thinking: "thought", Model: "claude-opus", Effort: "low",
		Usage: json.RawMessage(`{"inputTokens":10,"outputTokens":20}`),
	}, ThreadMessageInsertOptions{})
	if err != nil || m2.Seq != 2 {
		t.Fatalf("AppendThreadMessage m2: got=%+v err=%v", m2, err)
	}
	if _, err := s.AppendThreadMessage(ctx, &ThreadMessageRecord{
		ID: "tm_bad", ThreadID: "th_1", AgentID: "ag_other", Content: "intruder",
	}, ThreadMessageInsertOptions{}); err == nil {
		t.Fatalf("expected error for non-owner agent author")
	}

	// Read cursor monotonicity.
	if err := s.SetThreadReadCursor(ctx, "th_1", 2); err != nil {
		t.Fatalf("SetThreadReadCursor: %v", err)
	}
	if err := s.SetThreadReadCursor(ctx, "th_1", 1); err != nil {
		t.Fatalf("SetThreadReadCursor lower: %v", err)
	}
	seq, ok, err := s.GetThreadReadCursor(ctx, "th_1")
	if err != nil || !ok || seq != 2 {
		t.Fatalf("GetThreadReadCursor: seq=%d ok=%v err=%v", seq, ok, err)
	}

	// Truncate from m2.
	tr, err := s.TruncateThreadMessagesFrom(ctx, "th_1", "tm_2")
	if err != nil || tr.Removed != 1 || tr.HeadID != "tm_1" {
		t.Fatalf("TruncateThreadMessagesFrom: tr=%+v err=%v", tr, err)
	}

	// Soft delete hides thread and messages.
	if err := s.SoftDeleteThread(ctx, "th_1"); err != nil {
		t.Fatalf("SoftDeleteThread: %v", err)
	}
	if _, err := s.GetThread(ctx, "th_1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
	msgs, err := s.ListThreadMessages(ctx, "th_1", ThreadMessageListOptions{})
	if err != nil || len(msgs) != 0 {
		t.Fatalf("expected 0 messages after delete, got %d err=%v", len(msgs), err)
	}
}

func TestMigration0034ThreadsSeparation(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "kojo.db")

	// Bootstrap DB up to migration 0033 by applying migrations 1..33 manually.
	dsn := buildDSN(dbPath, false)
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	s := &Store{db: db, path: dbPath}
	if err := s.ensureSchemaTable(ctx); err != nil {
		t.Fatalf("ensureSchemaTable: %v", err)
	}
	for v := 1; v <= 33; v++ {
		entries, err := migrationsFS.ReadDir("migrations")
		if err != nil {
			t.Fatalf("ReadDir: %v", err)
		}
		for _, e := range entries {
			mv, name, err := parseMigrationName(e.Name())
			if err != nil || mv != v {
				continue
			}
			body, err := migrationsFS.ReadFile("migrations/" + e.Name())
			if err != nil {
				t.Fatalf("ReadFile %s: %v", e.Name(), err)
			}
			if err := s.applyOne(ctx, migrationFile{version: mv, name: name, body: string(body)}); err != nil {
				t.Fatalf("applyOne %d: %v", mv, err)
			}
		}
	}

	// Seed agents and pre-migration groupdms:
	// 1. gd_corrupt: kind='thread' with 2 members (accidentally added intruder)
	// 2. gd_legacy_dm: kind='dm' with 1 member (legacy thread shape)
	// 3. gd_pair_dm: kind='dm' with 2 members (must stay in groupdms)
	// 4. gd_group: kind='group' with 2 members (must stay in groupdms)
	if _, err := s.InsertAgent(ctx, &AgentRecord{ID: "ag_owner", Name: "Sagume"}, AgentInsertOptions{}); err != nil {
		t.Fatalf("InsertAgent ag_owner: %v", err)
	}
	if _, err := s.InsertAgent(ctx, &AgentRecord{ID: "ag_intruder", Name: "Uzume"}, AgentInsertOptions{}); err != nil {
		t.Fatalf("InsertAgent ag_intruder: %v", err)
	}
	seedStmts := []string{
		`INSERT INTO groupdms (id, name, members_json, style, cooldown, venue, max_hops, kind, seq, version, etag, created_at, updated_at)
		 VALUES ('gd_corrupt', 'Duct DIY', '[{"agent_id":"ag_owner"},{"agent_id":"ag_intruder"}]', 'efficient', 0, 'chatroom', 0, 'thread', 10, 1, '1-c', 1000, 2000)`,
		`INSERT INTO groupdms (id, name, members_json, style, cooldown, venue, max_hops, kind, seq, version, etag, created_at, updated_at)
		 VALUES ('gd_legacy_dm', 'Legacy Thread', '[{"agent_id":"ag_owner"}]', 'efficient', 0, 'chatroom', 0, 'dm', 11, 1, '1-d', 1000, 2100)`,
		`INSERT INTO groupdms (id, name, members_json, style, cooldown, venue, max_hops, kind, dm_member_key, seq, version, etag, created_at, updated_at)
		 VALUES ('gd_pair_dm', 'Pair DM', '[{"agent_id":"ag_owner"},{"agent_id":"ag_intruder"}]', 'efficient', 0, 'chatroom', 0, 'dm', 'ag_intruder' || char(10) || 'ag_owner', 12, 1, '1-e', 1000, 2200)`,
		`INSERT INTO groupdms (id, name, members_json, style, cooldown, venue, max_hops, kind, seq, version, etag, created_at, updated_at)
		 VALUES ('gd_group', 'Real Group', '[{"agent_id":"ag_owner"},{"agent_id":"ag_intruder"}]', 'efficient', 0, 'chatroom', 0, 'group', 13, 1, '1-f', 1000, 2300)`,
		`INSERT INTO groupdm_messages (id, groupdm_id, seq, agent_id, content, version, etag, created_at, updated_at)
		 VALUES ('gm_1', 'gd_corrupt', 1, 'user', 'hi', 1, '1-m1', 1100, 1100)`,
		`INSERT INTO groupdm_messages (id, groupdm_id, seq, agent_id, content, version, etag, created_at, updated_at)
		 VALUES ('gm_2', 'gd_corrupt', 2, 'ag_intruder', 'intruder reply', 1, '1-m2', 1200, 1200)`,
		`INSERT INTO groupdm_messages (id, groupdm_id, seq, agent_id, content, version, etag, created_at, updated_at)
		 VALUES ('gm_3', 'gd_group', 1, 'ag_owner', 'group msg', 1, '1-m3', 1300, 1300)`,
		`INSERT INTO groupdm_read_cursors (groupdm_id, last_read_seq, updated_at) VALUES ('gd_corrupt', 2, 1200)`,
		`INSERT INTO groupdm_read_cursors (groupdm_id, last_read_seq, updated_at) VALUES ('gd_group', 1, 1300)`,
		`INSERT INTO kv (namespace, key, value, type, secret, scope, version, etag, created_at, updated_at)
		 VALUES ('groupdm.thread_fresh_session', 'gd_corrupt', '1', 'string', 0, 'local', 1, '1-kv', 1200, 1200)`,
	}
	for _, stmt := range seedStmts {
		if _, err := db.ExecContext(ctx, stmt); err != nil {
			t.Fatalf("seed %q: %v", stmt, err)
		}
	}
	db.Close()

	// Re-open through Store.Open to apply 0034_threads.sql.
	reopened, err := Open(ctx, Options{Path: dbPath})
	if err != nil {
		t.Fatalf("reopen with 0034: %v", err)
	}
	defer reopened.Close()

	threads, err := reopened.ListThreads(ctx)
	if err != nil {
		t.Fatalf("ListThreads: %v", err)
	}
	if len(threads) != 2 {
		t.Fatalf("expected 2 migrated threads, got %d", len(threads))
	}
	corrupt, err := reopened.GetThread(ctx, "gd_corrupt")
	if err != nil {
		t.Fatalf("GetThread gd_corrupt: %v", err)
	}
	if corrupt.AgentID != "ag_owner" {
		t.Fatalf("gd_corrupt owner not repaired: got %q want ag_owner", corrupt.AgentID)
	}
	if corrupt.SessionKey != "groupdm:gd_corrupt" {
		t.Fatalf("gd_corrupt session_key: got %q want groupdm:gd_corrupt", corrupt.SessionKey)
	}

	// Historical messages (including the intruder's past message) were preserved.
	tmsgs, err := reopened.ListThreadMessages(ctx, "gd_corrupt", ThreadMessageListOptions{})
	if err != nil || len(tmsgs) != 2 || tmsgs[1].AgentID != "ag_intruder" {
		t.Fatalf("migrated messages unexpected: len=%d err=%v", len(tmsgs), err)
	}
	cseq, cok, err := reopened.GetThreadReadCursor(ctx, "gd_corrupt")
	if err != nil || !cok || cseq != 2 {
		t.Fatalf("migrated cursor unexpected: seq=%d ok=%v err=%v", cseq, cok, err)
	}
	if _, err := reopened.GetKV(ctx, "thread.fresh_session", "gd_corrupt"); err != nil {
		t.Fatalf("migrated fresh_session kv missing: %v", err)
	}

	// Only real groups and 2-agent DMs remain in groupdms.
	groups, err := reopened.ListGroupDMs(ctx)
	if err != nil {
		t.Fatalf("ListGroupDMs: %v", err)
	}
	if len(groups) != 2 {
		t.Fatalf("expected 2 remaining groupdms, got %d", len(groups))
	}
	for _, g := range groups {
		if g.ID != "gd_pair_dm" && g.ID != "gd_group" {
			t.Fatalf("unexpected groupdm left behind: %s (kind=%s)", g.ID, g.Kind)
		}
	}
}
