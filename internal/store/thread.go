package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
)

// ThreadRecord mirrors the `threads` table: a private human↔agent side
// conversation belonging to exactly one agent.
type ThreadRecord struct {
	ID         string
	AgentID    string
	Name       string
	SessionKey string

	Seq       int64
	Version   int
	ETag      string
	CreatedAt int64
	UpdatedAt int64
	DeletedAt *int64
	PeerID    string
}

type threadETagInput struct {
	ID         string `json:"id"`
	AgentID    string `json:"agent_id"`
	Name       string `json:"name"`
	SessionKey string `json:"session_key"`
	UpdatedAt  int64  `json:"updated_at"`
	DeletedAt  *int64 `json:"deleted_at"`
}

func computeThreadETag(r *ThreadRecord) (string, error) {
	return CanonicalETag(r.Version, threadETagInput{
		ID:         r.ID,
		AgentID:    r.AgentID,
		Name:       r.Name,
		SessionKey: r.SessionKey,
		UpdatedAt:  r.UpdatedAt,
		DeletedAt:  r.DeletedAt,
	})
}

// ThreadInsertOptions mirrors GroupDMInsertOptions.
type ThreadInsertOptions struct {
	Now              int64
	Seq              int64
	CreatedAt        int64
	UpdatedAt        int64
	PeerID           string
	AllowDeadAgent   bool
}

// InsertThread creates a new thread row. By default verifies that rec.AgentID
// refers to a live agent in the `agents` table.
func (s *Store) InsertThread(ctx context.Context, rec *ThreadRecord, opts ThreadInsertOptions) (*ThreadRecord, error) {
	if rec == nil {
		return nil, errors.New("store.InsertThread: nil record")
	}
	if rec.ID == "" || rec.AgentID == "" || rec.Name == "" || rec.SessionKey == "" {
		return nil, errors.New("store.InsertThread: id/agent_id/name/session_key required")
	}

	now := opts.Now
	if now == 0 {
		now = NowMillis()
	}
	created := opts.CreatedAt
	if created == 0 {
		created = now
	}
	updated := opts.UpdatedAt
	if updated == 0 {
		updated = now
	}
	seq := opts.Seq
	if seq == 0 {
		seq = NextGlobalSeq()
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	if !opts.AllowDeadAgent {
		var alive int
		err := tx.QueryRowContext(ctx,
			`SELECT 1 FROM agents WHERE id = ? AND deleted_at IS NULL`, rec.AgentID,
		).Scan(&alive)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("store.InsertThread: agent %q: %w", rec.AgentID, ErrNotFound)
		}
		if err != nil {
			return nil, err
		}
	}

	out := *rec
	out.Seq = seq
	out.Version = 1
	out.CreatedAt = created
	out.UpdatedAt = updated
	out.PeerID = opts.PeerID
	out.DeletedAt = nil
	out.ETag, err = computeThreadETag(&out)
	if err != nil {
		return nil, err
	}

	const q = `
INSERT INTO threads (
  id, agent_id, name, session_key,
  seq, version, etag, created_at, updated_at, deleted_at, peer_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?)`
	if _, err := tx.ExecContext(ctx, q,
		out.ID, out.AgentID, out.Name, out.SessionKey,
		out.Seq, out.Version, out.ETag, out.CreatedAt, out.UpdatedAt, nullableText(out.PeerID),
	); err != nil {
		return nil, fmt.Errorf("store.InsertThread: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetThread returns the live thread by id.
func (s *Store) GetThread(ctx context.Context, id string) (*ThreadRecord, error) {
	const q = `
SELECT id, agent_id, name, session_key, seq, version, etag, created_at, updated_at, deleted_at, COALESCE(peer_id,'')
  FROM threads WHERE id = ? AND deleted_at IS NULL`
	rec, err := scanThreadRow(s.db.QueryRowContext(ctx, q, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return rec, err
}

// GetThreadBySessionKey returns the live thread matching sessionKey.
func (s *Store) GetThreadBySessionKey(ctx context.Context, sessionKey string) (*ThreadRecord, error) {
	const q = `
SELECT id, agent_id, name, session_key, seq, version, etag, created_at, updated_at, deleted_at, COALESCE(peer_id,'')
  FROM threads WHERE session_key = ? AND deleted_at IS NULL`
	rec, err := scanThreadRow(s.db.QueryRowContext(ctx, q, sessionKey))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	return rec, err
}

// ListThreads returns all live threads ordered by seq ASC.
func (s *Store) ListThreads(ctx context.Context) ([]*ThreadRecord, error) {
	const q = `
SELECT id, agent_id, name, session_key, seq, version, etag, created_at, updated_at, deleted_at, COALESCE(peer_id,'')
  FROM threads WHERE deleted_at IS NULL ORDER BY seq ASC`
	rows, err := s.db.QueryContext(ctx, q)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ThreadRecord
	for rows.Next() {
		rec, err := scanThreadRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// UpdateThread applies mutate (currently Name) inside a tx with optimistic locking.
func (s *Store) UpdateThread(ctx context.Context, id, ifMatchETag string, mutate func(*ThreadRecord) error) (*ThreadRecord, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	const sel = `
SELECT id, agent_id, name, session_key, seq, version, etag, created_at, updated_at, deleted_at, COALESCE(peer_id,'')
  FROM threads WHERE id = ? AND deleted_at IS NULL`
	cur, err := scanThreadRow(tx.QueryRowContext(ctx, sel, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrNotFound
	}
	if err != nil {
		return nil, err
	}
	if ifMatchETag != "" && cur.ETag != ifMatchETag {
		return nil, ErrETagMismatch
	}

	next := *cur
	if err := mutate(&next); err != nil {
		return nil, err
	}
	// Preserve immutable fields.
	next.ID = cur.ID
	next.AgentID = cur.AgentID
	next.SessionKey = cur.SessionKey
	next.Seq = cur.Seq
	next.CreatedAt = cur.CreatedAt
	next.DeletedAt = cur.DeletedAt
	next.PeerID = cur.PeerID

	if next.Name == "" {
		return nil, errors.New("store.UpdateThread: name required")
	}
	if next.Name == cur.Name {
		return cur, nil
	}

	next.Version = cur.Version + 1
	next.UpdatedAt = NowMillis()
	next.ETag, err = computeThreadETag(&next)
	if err != nil {
		return nil, err
	}

	const upd = `
UPDATE threads SET name = ?, version = ?, etag = ?, updated_at = ?
 WHERE id = ? AND etag = ? AND deleted_at IS NULL`
	res, err := tx.ExecContext(ctx, upd, next.Name, next.Version, next.ETag, next.UpdatedAt, id, cur.ETag)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	if n == 0 {
		return nil, ErrETagMismatch
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &next, nil
}

// TouchThread advances a thread's updated_at monotonically (and bumps version/etag).
func (s *Store) TouchThread(ctx context.Context, id string, ts int64) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	const sel = `
SELECT id, agent_id, name, session_key, seq, version, etag, created_at, updated_at, deleted_at, COALESCE(peer_id,'')
  FROM threads WHERE id = ? AND deleted_at IS NULL`
	cur, err := scanThreadRow(tx.QueryRowContext(ctx, sel, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	if ts <= cur.UpdatedAt {
		ts = NowMillis()
		if ts <= cur.UpdatedAt {
			ts = cur.UpdatedAt + 1
		}
	}
	cur.Version++
	cur.UpdatedAt = ts
	cur.ETag, err = computeThreadETag(cur)
	if err != nil {
		return err
	}

	const upd = `
UPDATE threads SET version = ?, etag = ?, updated_at = ?
 WHERE id = ? AND deleted_at IS NULL`
	if _, err := tx.ExecContext(ctx, upd, cur.Version, cur.ETag, cur.UpdatedAt, id); err != nil {
		return err
	}
	return tx.Commit()
}

// SoftDeleteThread tombstones the thread. Idempotent.
func (s *Store) SoftDeleteThread(ctx context.Context, id string) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	const sel = `
SELECT id, agent_id, name, session_key, seq, version, etag, created_at, updated_at, deleted_at, COALESCE(peer_id,'')
  FROM threads WHERE id = ? AND deleted_at IS NULL`
	cur, err := scanThreadRow(tx.QueryRowContext(ctx, sel, id))
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}

	now := NowMillis()
	cur.Version++
	cur.UpdatedAt = now
	cur.DeletedAt = &now
	newETag, err := computeThreadETag(cur)
	if err != nil {
		return err
	}

	const upd = `
UPDATE threads SET deleted_at = ?, updated_at = ?, version = ?, etag = ?
 WHERE id = ? AND deleted_at IS NULL`
	if _, err := tx.ExecContext(ctx, upd, now, now, cur.Version, newETag, id); err != nil {
		return err
	}
	return tx.Commit()
}

func scanThreadRow(r rowScanner) (*ThreadRecord, error) {
	var (
		rec       ThreadRecord
		deletedAt sql.NullInt64
	)
	if err := r.Scan(
		&rec.ID, &rec.AgentID, &rec.Name, &rec.SessionKey,
		&rec.Seq, &rec.Version, &rec.ETag, &rec.CreatedAt, &rec.UpdatedAt, &deletedAt, &rec.PeerID,
	); err != nil {
		return nil, err
	}
	if deletedAt.Valid {
		v := deletedAt.Int64
		rec.DeletedAt = &v
	}
	return &rec, nil
}

// -- thread_messages -------------------------------------------------

// ThreadMessageRecord mirrors the `thread_messages` table.
type ThreadMessageRecord struct {
	ID          string
	ThreadID    string
	Seq         int64
	AgentID     string // "" for system, UserSenderID for human operator, or agent_id
	Content     string
	Attachments json.RawMessage
	Usage       json.RawMessage
	Thinking    string
	ToolUses    json.RawMessage
	Model       string
	Effort      string
	Interrupted bool

	Version   int
	ETag      string
	CreatedAt int64
	UpdatedAt int64
	DeletedAt *int64
	PeerID    string
}

type threadMessageETagInput struct {
	ID          string          `json:"id"`
	ThreadID    string          `json:"thread_id"`
	Seq         int64           `json:"seq"`
	AgentID     string          `json:"agent_id"`
	Content     string          `json:"content"`
	Attachments json.RawMessage `json:"attachments,omitempty"`
	Usage       json.RawMessage `json:"usage,omitempty"`
	Thinking    string          `json:"thinking,omitempty"`
	ToolUses    json.RawMessage `json:"tool_uses,omitempty"`
	Model       string          `json:"model,omitempty"`
	Effort      string          `json:"effort,omitempty"`
	Interrupted bool            `json:"interrupted,omitempty"`
	UpdatedAt   int64           `json:"updated_at"`
	DeletedAt   *int64          `json:"deleted_at"`
}

func computeThreadMessageETag(r *ThreadMessageRecord) (string, error) {
	return CanonicalETag(r.Version, threadMessageETagInput{
		ID:          r.ID,
		ThreadID:    r.ThreadID,
		Seq:         r.Seq,
		AgentID:     r.AgentID,
		Content:     r.Content,
		Attachments: r.Attachments,
		Usage:       r.Usage,
		Thinking:    r.Thinking,
		ToolUses:    r.ToolUses,
		Model:       r.Model,
		Effort:      r.Effort,
		Interrupted: r.Interrupted,
		UpdatedAt:   r.UpdatedAt,
		DeletedAt:   r.DeletedAt,
	})
}

// ThreadMessageInsertOptions controls timestamps/seq on AppendThreadMessage.
type ThreadMessageInsertOptions struct {
	Now       int64
	CreatedAt int64
	UpdatedAt int64
	Seq       int64
	PeerID    string
}

// LatestThreadMessageID returns the newest live message id and seq in threadID.
func (s *Store) LatestThreadMessageID(ctx context.Context, threadID string) (id string, seq int64, err error) {
	const q = `
SELECT m.id, m.seq
  FROM thread_messages m
  JOIN threads         t ON t.id = m.thread_id
 WHERE m.thread_id = ? AND m.deleted_at IS NULL AND t.deleted_at IS NULL
 ORDER BY m.seq DESC LIMIT 1`
	row := s.db.QueryRowContext(ctx, q, threadID)
	if err := row.Scan(&id, &seq); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return "", 0, nil
		}
		return "", 0, err
	}
	return id, seq, nil
}

// ThreadMessageSeq resolves a live message ID to its per-thread seq.
func (s *Store) ThreadMessageSeq(ctx context.Context, threadID, msgID string) (int64, bool, error) {
	const q = `
SELECT m.seq
  FROM thread_messages m
  JOIN threads         t ON t.id = m.thread_id
 WHERE m.id = ? AND m.thread_id = ? AND m.deleted_at IS NULL AND t.deleted_at IS NULL`
	var seq int64
	err := s.db.QueryRowContext(ctx, q, msgID, threadID).Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return seq, true, nil
}

// AppendThreadMessage inserts a new message at the next per-thread seq.
func (s *Store) AppendThreadMessage(ctx context.Context, rec *ThreadMessageRecord, opts ThreadMessageInsertOptions) (*ThreadMessageRecord, error) {
	if rec == nil {
		return nil, errors.New("store.AppendThreadMessage: nil record")
	}
	if rec.ID == "" || rec.ThreadID == "" {
		return nil, errors.New("store.AppendThreadMessage: id/thread_id required")
	}

	now := opts.Now
	if now == 0 {
		now = NowMillis()
	}
	created := opts.CreatedAt
	if created == 0 {
		created = now
	}
	updated := opts.UpdatedAt
	if updated == 0 {
		updated = now
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var threadAgentID string
	if err := tx.QueryRowContext(ctx,
		`SELECT agent_id FROM threads WHERE id = ? AND deleted_at IS NULL`, rec.ThreadID,
	).Scan(&threadAgentID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, fmt.Errorf("store.AppendThreadMessage: thread %q: %w", rec.ThreadID, ErrNotFound)
		}
		return nil, err
	}

	if rec.AgentID != "" && rec.AgentID != UserSenderID && rec.AgentID != threadAgentID {
		return nil, fmt.Errorf("store.AppendThreadMessage: author %q does not match thread owner %q", rec.AgentID, threadAgentID)
	}

	var headSeq sql.NullInt64
	if err := tx.QueryRowContext(ctx,
		`SELECT MAX(seq) FROM thread_messages WHERE thread_id = ?`, rec.ThreadID,
	).Scan(&headSeq); err != nil {
		return nil, err
	}
	seq := opts.Seq
	if seq == 0 {
		if headSeq.Valid {
			seq = headSeq.Int64 + 1
		} else {
			seq = 1
		}
	}

	out := *rec
	out.Seq = seq
	out.Version = 1
	out.CreatedAt = created
	out.UpdatedAt = updated
	out.PeerID = opts.PeerID
	out.DeletedAt = nil
	out.Attachments, err = nullJSON(out.Attachments)
	if err != nil {
		return nil, fmt.Errorf("store.AppendThreadMessage: attachments: %w", err)
	}
	out.Usage, err = nullJSON(out.Usage)
	if err != nil {
		return nil, fmt.Errorf("store.AppendThreadMessage: usage: %w", err)
	}
	out.ToolUses, err = nullJSON(out.ToolUses)
	if err != nil {
		return nil, fmt.Errorf("store.AppendThreadMessage: tool_uses: %w", err)
	}
	out.ETag, err = computeThreadMessageETag(&out)
	if err != nil {
		return nil, err
	}

	const q = `
INSERT INTO thread_messages (
  id, thread_id, seq, agent_id, content, attachments, usage,
  thinking, tool_uses, model, effort, interrupted,
  version, etag, created_at, updated_at, deleted_at, peer_id
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, NULL, ?)`
	if _, err := tx.ExecContext(ctx, q,
		out.ID, out.ThreadID, out.Seq, nullableText(out.AgentID),
		nullableText(out.Content), nullableRaw(out.Attachments),
		nullableRaw(out.Usage), nullableText(out.Thinking), nullableRaw(out.ToolUses),
		nullableText(out.Model), nullableText(out.Effort), nullableBool(out.Interrupted),
		out.Version, out.ETag, out.CreatedAt, out.UpdatedAt, nullableText(out.PeerID),
	); err != nil {
		return nil, fmt.Errorf("store.AppendThreadMessage: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &out, nil
}

// ThreadMessageListOptions mirrors GroupDMMessageListOptions.
type ThreadMessageListOptions struct {
	Limit     int
	BeforeSeq int64
	SinceSeq  int64
	Order     string // "asc"|"desc"
}

// ListThreadMessages returns live messages for threadID.
func (s *Store) ListThreadMessages(ctx context.Context, threadID string, opts ThreadMessageListOptions) ([]*ThreadMessageRecord, error) {
	if threadID == "" {
		return nil, errors.New("store.ListThreadMessages: thread_id required")
	}
	args := []any{threadID}
	q := `
SELECT m.id, m.thread_id, m.seq, COALESCE(m.agent_id,''),
       COALESCE(m.content,''), m.attachments, m.usage,
       COALESCE(m.thinking,''), m.tool_uses,
       COALESCE(m.model,''), COALESCE(m.effort,''), COALESCE(m.interrupted,0),
       m.version, m.etag, m.created_at, m.updated_at, m.deleted_at, COALESCE(m.peer_id,'')
  FROM thread_messages m
  JOIN threads         t ON t.id = m.thread_id
 WHERE m.thread_id = ? AND m.deleted_at IS NULL AND t.deleted_at IS NULL`
	if opts.BeforeSeq > 0 {
		q += ` AND m.seq < ?`
		args = append(args, opts.BeforeSeq)
	}
	if opts.SinceSeq > 0 {
		q += ` AND m.seq > ?`
		args = append(args, opts.SinceSeq)
	}
	order := "ASC"
	if opts.Order == "desc" {
		order = "DESC"
	}
	q += ` ORDER BY m.seq ` + order
	if opts.Limit > 0 {
		q += ` LIMIT ?`
		args = append(args, opts.Limit)
	}
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []*ThreadMessageRecord
	for rows.Next() {
		rec, err := scanThreadMessageRow(rows)
		if err != nil {
			return nil, err
		}
		out = append(out, rec)
	}
	return out, rows.Err()
}

// SoftDeleteThreadMessages tombstones every live message in threadID.
func (s *Store) SoftDeleteThreadMessages(ctx context.Context, threadID string) (int64, error) {
	if threadID == "" {
		return 0, errors.New("store.SoftDeleteThreadMessages: thread_id required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer func() { _ = tx.Rollback() }()

	var alive int
	if err := tx.QueryRowContext(ctx,
		`SELECT 1 FROM threads WHERE id = ? AND deleted_at IS NULL`, threadID,
	).Scan(&alive); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return 0, ErrNotFound
		}
		return 0, err
	}

	now := NowMillis()
	res, err := tx.ExecContext(ctx, `
UPDATE thread_messages
   SET deleted_at = ?, updated_at = ?, version = version + 1
 WHERE thread_id = ? AND deleted_at IS NULL`, now, now, threadID)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if err := tx.Commit(); err != nil {
		return 0, err
	}
	return n, nil
}

// RollbackThreadMessage tombstones one daemon-created message and returns the
// remaining live head ID.
func (s *Store) RollbackThreadMessage(ctx context.Context, threadID, messageID string) (string, error) {
	if threadID == "" || messageID == "" {
		return "", errors.New("store.RollbackThreadMessage: thread_id and message_id required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	now := NowMillis()
	res, err := tx.ExecContext(ctx, `
UPDATE thread_messages
   SET deleted_at = ?, updated_at = ?, version = version + 1
 WHERE id = ? AND thread_id = ? AND deleted_at IS NULL`, now, now, messageID, threadID)
	if err != nil {
		return "", err
	}
	if n, err := res.RowsAffected(); err != nil {
		return "", err
	} else if n != 1 {
		return "", ErrNotFound
	}
	var head string
	err = tx.QueryRowContext(ctx, `
SELECT id FROM thread_messages
 WHERE thread_id = ? AND deleted_at IS NULL
 ORDER BY seq DESC LIMIT 1`, threadID).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		head, err = "", nil
	}
	if err != nil {
		return "", err
	}
	if err := tx.Commit(); err != nil {
		return "", err
	}
	return head, nil
}

// ThreadTruncateResult reports what TruncateThreadMessagesFrom removed.
type ThreadTruncateResult struct {
	Removed         int64
	HeadID          string
	BoundaryContent string
}

// TruncateThreadMessagesFrom tombstones messageID and every later live message
// in threadID (by seq).
func (s *Store) TruncateThreadMessagesFrom(ctx context.Context, threadID, messageID string) (*ThreadTruncateResult, error) {
	if threadID == "" || messageID == "" {
		return nil, errors.New("store.TruncateThreadMessagesFrom: thread_id and message_id required")
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	defer func() { _ = tx.Rollback() }()

	var (
		seq     int64
		content string
	)
	if err := tx.QueryRowContext(ctx, `
SELECT m.seq, COALESCE(m.content, '') FROM thread_messages m
  JOIN threads t ON t.id = m.thread_id
 WHERE m.id = ? AND m.thread_id = ? AND m.deleted_at IS NULL AND t.deleted_at IS NULL`,
		messageID, threadID).Scan(&seq, &content); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, ErrNotFound
		}
		return nil, err
	}
	now := NowMillis()
	res, err := tx.ExecContext(ctx, `
UPDATE thread_messages
   SET deleted_at = ?, updated_at = ?, version = version + 1
 WHERE thread_id = ? AND seq >= ? AND deleted_at IS NULL`, now, now, threadID, seq)
	if err != nil {
		return nil, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return nil, err
	}
	var head string
	err = tx.QueryRowContext(ctx, `
SELECT id FROM thread_messages
 WHERE thread_id = ? AND deleted_at IS NULL
 ORDER BY seq DESC LIMIT 1`, threadID).Scan(&head)
	if errors.Is(err, sql.ErrNoRows) {
		head, err = "", nil
	}
	if err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	return &ThreadTruncateResult{Removed: n, HeadID: head, BoundaryContent: content}, nil
}

func scanThreadMessageRow(r rowScanner) (*ThreadMessageRecord, error) {
	var (
		rec         ThreadMessageRecord
		attachments sql.NullString
		usage       sql.NullString
		toolUses    sql.NullString
		interrupted int
		deletedAt   sql.NullInt64
	)
	if err := r.Scan(
		&rec.ID, &rec.ThreadID, &rec.Seq, &rec.AgentID,
		&rec.Content, &attachments, &usage,
		&rec.Thinking, &toolUses,
		&rec.Model, &rec.Effort, &interrupted,
		&rec.Version, &rec.ETag, &rec.CreatedAt, &rec.UpdatedAt, &deletedAt, &rec.PeerID,
	); err != nil {
		return nil, err
	}
	if attachments.Valid {
		rec.Attachments = json.RawMessage(attachments.String)
	}
	if usage.Valid {
		rec.Usage = json.RawMessage(usage.String)
	}
	if toolUses.Valid {
		rec.ToolUses = json.RawMessage(toolUses.String)
	}
	rec.Interrupted = interrupted != 0
	if deletedAt.Valid {
		v := deletedAt.Int64
		rec.DeletedAt = &v
	}
	return &rec, nil
}

// -- thread_read_cursors ----------------------------------------------

// SetThreadReadCursor persists the operator's read cursor (highest read seq)
// for a thread.
func (s *Store) SetThreadReadCursor(ctx context.Context, threadID string, seq int64) error {
	if threadID == "" {
		return errors.New("store.SetThreadReadCursor: thread_id required")
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO thread_read_cursors (thread_id, last_read_seq, updated_at)
VALUES (?, ?, ?)
ON CONFLICT(thread_id) DO UPDATE SET
  last_read_seq = MAX(last_read_seq, excluded.last_read_seq),
  updated_at    = excluded.updated_at`,
		threadID, seq, NowMillis())
	return err
}

// GetThreadReadCursor returns the persisted read-cursor seq for a thread.
func (s *Store) GetThreadReadCursor(ctx context.Context, threadID string) (seq int64, ok bool, err error) {
	if threadID == "" {
		return 0, false, errors.New("store.GetThreadReadCursor: thread_id required")
	}
	row := s.db.QueryRowContext(ctx,
		`SELECT last_read_seq FROM thread_read_cursors WHERE thread_id = ?`, threadID)
	err = row.Scan(&seq)
	if errors.Is(err, sql.ErrNoRows) {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	return seq, true, nil
}
