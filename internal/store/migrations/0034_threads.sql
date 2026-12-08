-- 0034_threads.sql — Separate human↔agent side-threads from group DMs.
--
-- Previously, side-threads lived in `groupdms` with kind='thread' (and
-- legacy single-member kind='dm'). Because they shared the same table,
-- manager, and /api/v1/groupdms/* routes, agents could see threads in
-- GroupsForAgent / system prompts and even add other agents to a thread.
--
-- This migration introduces dedicated `threads`, `thread_messages`, and
-- `thread_read_cursors` tables, moves every existing thread room (including
-- tombstoned ones) out of `groupdms`, repairs any multi-member thread to its
-- original owner (members_json[0]), and preserves `session_key='groupdm:'||id`
-- on migrated rows so existing backend session files and peer state continue
-- seamlessly.

CREATE TABLE threads (
  id          TEXT PRIMARY KEY,
  agent_id    TEXT NOT NULL,
  name        TEXT NOT NULL,
  session_key TEXT NOT NULL UNIQUE,
  -- common --
  seq         INTEGER NOT NULL,
  version     INTEGER NOT NULL DEFAULT 1,
  etag        TEXT NOT NULL,
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  deleted_at  INTEGER,
  peer_id     TEXT
);
CREATE UNIQUE INDEX idx_threads_seq ON threads(seq);
CREATE INDEX idx_threads_agent_updated ON threads(agent_id, updated_at DESC)
  WHERE deleted_at IS NULL;

CREATE TABLE thread_messages (
  id          TEXT PRIMARY KEY,
  thread_id   TEXT NOT NULL REFERENCES threads(id) ON DELETE CASCADE,
  seq         INTEGER NOT NULL,
  agent_id    TEXT,                           -- NULL for system, 'user' for human operator
  content     TEXT,
  attachments TEXT,                           -- JSON
  usage       TEXT,                           -- JSON
  thinking    TEXT,
  tool_uses   TEXT,                           -- JSON
  model       TEXT,
  effort      TEXT,
  interrupted INTEGER,
  -- common --
  version     INTEGER NOT NULL DEFAULT 1,
  etag        TEXT NOT NULL,
  created_at  INTEGER NOT NULL,
  updated_at  INTEGER NOT NULL,
  deleted_at  INTEGER,
  peer_id     TEXT,
  UNIQUE (thread_id, seq)
);
CREATE INDEX idx_thread_messages_thread_seq ON thread_messages(thread_id, seq);

CREATE TABLE thread_read_cursors (
  thread_id     TEXT    PRIMARY KEY,
  last_read_seq INTEGER NOT NULL,
  updated_at    INTEGER NOT NULL
);

-- Migrate all thread rooms (kind='thread' and legacy single-member kind='dm').
INSERT INTO threads (
  id, agent_id, name, session_key,
  seq, version, etag, created_at, updated_at, deleted_at, peer_id
)
SELECT
  id,
  COALESCE(json_extract(members_json, '$[0].agent_id'), ''),
  name,
  'groupdm:' || id,
  seq, version, etag, created_at, updated_at, deleted_at, peer_id
FROM groupdms
WHERE kind = 'thread'
   OR (kind = 'dm' AND json_valid(members_json) AND json_array_length(members_json) = 1);

-- Migrate messages belonging to migrated threads.
INSERT INTO thread_messages (
  id, thread_id, seq, agent_id, content, attachments,
  usage, thinking, tool_uses, model, effort, interrupted,
  version, etag, created_at, updated_at, deleted_at, peer_id
)
SELECT
  m.id, m.groupdm_id, m.seq, m.agent_id, m.content, m.attachments,
  m.usage, m.thinking, m.tool_uses, m.model, m.effort, m.interrupted,
  m.version, m.etag, m.created_at, m.updated_at, m.deleted_at, m.peer_id
FROM groupdm_messages m
WHERE m.groupdm_id IN (SELECT id FROM threads);

-- Migrate operator read cursors for migrated threads.
INSERT INTO thread_read_cursors (thread_id, last_read_seq, updated_at)
SELECT c.groupdm_id, c.last_read_seq, c.updated_at
FROM groupdm_read_cursors c
WHERE c.groupdm_id IN (SELECT id FROM threads);

-- Migrate any pending fresh-session rewind markers.
UPDATE OR IGNORE kv
   SET namespace = 'thread.fresh_session'
 WHERE namespace = 'groupdm.thread_fresh_session';
DELETE FROM kv WHERE namespace = 'groupdm.thread_fresh_session';

-- Remove migrated thread rows from groupdm tables.
DELETE FROM groupdm_read_cursors WHERE groupdm_id IN (SELECT id FROM threads);
DELETE FROM groupdm_dead_letters WHERE groupdm_id IN (SELECT id FROM threads);
DELETE FROM groupdm_external_trust WHERE groupdm_id IN (SELECT id FROM threads);
DELETE FROM groupdm_messages WHERE groupdm_id IN (SELECT id FROM threads);
DELETE FROM groupdms WHERE id IN (SELECT id FROM threads);
