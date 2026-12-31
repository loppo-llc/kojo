package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/loppo-llc/kojo/internal/store"
)

// DefaultThreadName is the placeholder title a new thread carries until its
// first agent reply auto-titles it (see maybeAutoTitleThread).
const DefaultThreadName = "無題のスレッド"

// ThreadSessionKeyPrefix is the session-key prefix for newly created WebUI
// threads ("thread:<threadID>").
const ThreadSessionKeyPrefix = "thread:"

// LegacyThreadSessionKeyPrefix is the session-key prefix retained by threads
// migrated from the legacy `groupdms` table ("groupdm:<oldGroupID>").
const LegacyThreadSessionKeyPrefix = "groupdm:"

// IsWebUIThreadSessionKey reports whether sessionKey identifies a WebUI
// side-thread (either a new "thread:<id>" or a migrated "groupdm:<id>").
func IsWebUIThreadSessionKey(sessionKey string) bool {
	_, ok := ParseWebUIThreadSessionKey(sessionKey)
	return ok
}

// ParseWebUIThreadSessionKey extracts the thread ID from a WebUI thread
// session key ("thread:<id>" or migrated "groupdm:<id>").
func ParseWebUIThreadSessionKey(sessionKey string) (string, bool) {
	if id, ok := strings.CutPrefix(sessionKey, ThreadSessionKeyPrefix); ok && id != "" {
		return id, true
	}
	if id, ok := strings.CutPrefix(sessionKey, LegacyThreadSessionKeyPrefix); ok && id != "" {
		return id, true
	}
	return "", false
}

// ErrThreadNotFound is returned when a thread ID does not exist or was archived.
var ErrThreadNotFound = errors.New("thread not found")

// ErrThreadNotOwned is returned when an agent attempts to write into a thread
// that belongs to a different agent.
var ErrThreadNotOwned = errors.New("thread belongs to another agent")

// Thread is a private human↔agent side conversation belonging to exactly one
// agent. Unlike a GroupDM, it has no membership list, no agent-to-agent fan-out,
// and is never exposed to agents as a group room.
type Thread struct {
	ID         string `json:"id"`
	AgentID    string `json:"agentId"`
	AgentName  string `json:"agentName"`
	Name       string `json:"name"`
	SessionKey string `json:"sessionKey"`
	CreatedAt  string `json:"createdAt"`
	UpdatedAt  string `json:"updatedAt"`
}

// ThreadMessage is a single message in a thread transcript.
type ThreadMessage struct {
	ID          string              `json:"id"`
	AgentID     string              `json:"agentId"`
	AgentName   string              `json:"agentName"`
	Content     string              `json:"content"`
	Attachments []MessageAttachment `json:"attachments,omitempty"`
	Timestamp   string              `json:"timestamp"`
	Usage       *Usage              `json:"usage,omitempty"`
	Thinking    string              `json:"thinking,omitempty"`
	ToolUses    []ToolUse           `json:"toolUses,omitempty"`
	Model       string              `json:"model,omitempty"`
	Effort      string              `json:"effort,omitempty"`
	Interrupted bool                `json:"interrupted,omitempty"`
}

func generateThreadID() string {
	return generatePrefixedID("th_")
}

func generateThreadMessageID() string {
	return generatePrefixedID("tm_")
}

func newThreadMessage(agentID, agentName, content string, attachments []MessageAttachment) *ThreadMessage {
	return &ThreadMessage{
		ID:          generateThreadMessageID(),
		AgentID:     agentID,
		AgentName:   agentName,
		Content:     content,
		Attachments: attachments,
		Timestamp:   time.Now().Format(time.RFC3339),
	}
}

func appendThreadMessage(threadID string, msg *ThreadMessage) error {
	if msg == nil {
		return errors.New("appendThreadMessage: nil message")
	}
	db := getGlobalStore()
	if db == nil {
		return errStoreNotReady
	}
	rec := &store.ThreadMessageRecord{
		ID:          msg.ID,
		ThreadID:    threadID,
		AgentID:     msg.AgentID,
		Content:     msg.Content,
		Thinking:    msg.Thinking,
		Model:       msg.Model,
		Effort:      msg.Effort,
		Interrupted: msg.Interrupted,
	}
	if len(msg.Attachments) > 0 {
		buf, err := jsonMarshalAttachments(msg.Attachments)
		if err != nil {
			return fmt.Errorf("appendThreadMessage: marshal attachments: %w", err)
		}
		rec.Attachments = buf
	}
	if msg.Usage != nil {
		buf, err := json.Marshal(msg.Usage)
		if err != nil {
			return fmt.Errorf("appendThreadMessage: marshal usage: %w", err)
		}
		rec.Usage = buf
	}
	if len(msg.ToolUses) > 0 {
		buf, err := json.Marshal(msg.ToolUses)
		if err != nil {
			return fmt.Errorf("appendThreadMessage: marshal tool_uses: %w", err)
		}
		rec.ToolUses = buf
	}
	ts := parseAgentRFC3339Millis(msg.Timestamp)
	if ts == 0 {
		ts = store.NowMillis()
	}
	ctx, cancel := transcriptCtx()
	defer cancel()
	if _, err := db.AppendThreadMessage(ctx, rec, store.ThreadMessageInsertOptions{
		CreatedAt: ts,
		UpdatedAt: ts,
	}); err != nil {
		return err
	}
	if msg.Timestamp == "" {
		msg.Timestamp = millisToRFC3339(ts)
	}
	return nil
}

func loadThreadMessages(threadID string, limit int, before string) ([]*ThreadMessage, bool, string, error) {
	db := getGlobalStore()
	if db == nil {
		return nil, false, "", errStoreNotReady
	}
	ctx, cancel := transcriptCtx()
	defer cancel()

	var beforeSeq int64
	if before != "" {
		bs, ok, err := db.ThreadMessageSeq(ctx, threadID, before)
		if err != nil {
			return nil, false, "", fmt.Errorf("resolve before cursor: %w", err)
		}
		if ok {
			beforeSeq = bs
		}
	}

	listOpts := store.ThreadMessageListOptions{
		BeforeSeq: beforeSeq,
		Order:     "desc",
	}
	if limit > 0 {
		listOpts.Limit = limit + 1
	}
	recs, err := db.ListThreadMessages(ctx, threadID, listOpts)
	if err != nil {
		return nil, false, "", err
	}
	hasMore := false
	if limit > 0 && len(recs) > limit {
		hasMore = true
		recs = recs[:limit]
	}

	var headID string
	if beforeSeq == 0 {
		if len(recs) > 0 {
			headID = recs[0].ID
		}
	} else {
		hid, _, err := db.LatestThreadMessageID(ctx, threadID)
		if err != nil {
			return nil, false, "", err
		}
		headID = hid
	}

	if len(recs) == 0 {
		return nil, false, headID, nil
	}
	out := reverseThreadRecordsToOldestFirst(recs)
	if err := populateThreadAgentNames(ctx, db, out); err != nil {
		return nil, false, "", err
	}
	return out, hasMore, headID, nil
}

func loadThreadMessagesThroughContext(parent context.Context, threadID string, limit int, throughID string) ([]*ThreadMessage, error) {
	db := getGlobalStore()
	if db == nil {
		return nil, errStoreNotReady
	}
	ctx, cancel := boundedCtx(parent)
	defer cancel()
	throughSeq, ok, err := db.ThreadMessageSeq(ctx, threadID, throughID)
	if err != nil {
		return nil, fmt.Errorf("resolve through cursor: %w", err)
	}
	if !ok {
		return nil, store.ErrNotFound
	}
	opts := store.ThreadMessageListOptions{
		BeforeSeq: throughSeq + 1,
		Order:     "desc",
		Limit:     limit,
	}
	recs, err := db.ListThreadMessages(ctx, threadID, opts)
	if err != nil {
		return nil, err
	}
	out := reverseThreadRecordsToOldestFirst(recs)
	if err := populateThreadAgentNames(ctx, db, out); err != nil {
		return nil, err
	}
	return out, nil
}

func loadLatestThreadMessageID(threadID string) (string, error) {
	db := getGlobalStore()
	if db == nil {
		return "", errStoreNotReady
	}
	ctx, cancel := transcriptCtx()
	defer cancel()
	id, _, err := db.LatestThreadMessageID(ctx, threadID)
	return id, err
}

func loadThreadMessagesAfter(threadID, afterID string, limit int) ([]*ThreadMessage, bool, error) {
	db := getGlobalStore()
	if db == nil {
		return nil, false, errStoreNotReady
	}
	ctx, cancel := transcriptCtx()
	defer cancel()

	if afterID == "" {
		listOpts := store.ThreadMessageListOptions{Order: "desc"}
		if limit > 0 {
			listOpts.Limit = limit + 1
		}
		recs, err := db.ListThreadMessages(ctx, threadID, listOpts)
		if err != nil {
			return nil, false, err
		}
		hasMore := false
		if limit > 0 && len(recs) > limit {
			hasMore = true
			recs = recs[:limit]
		}
		out := reverseThreadRecordsToOldestFirst(recs)
		if err := populateThreadAgentNames(ctx, db, out); err != nil {
			return nil, false, err
		}
		return out, hasMore, nil
	}

	afterSeq, ok, err := db.ThreadMessageSeq(ctx, threadID, afterID)
	if err != nil {
		return nil, false, err
	}
	if !ok {
		listOpts := store.ThreadMessageListOptions{Order: "desc"}
		if limit > 0 {
			listOpts.Limit = limit + 1
		}
		recs, err := db.ListThreadMessages(ctx, threadID, listOpts)
		if err != nil {
			return nil, false, err
		}
		hasMore := true
		if limit > 0 && len(recs) > limit {
			recs = recs[:limit]
		}
		out := reverseThreadRecordsToOldestFirst(recs)
		if err := populateThreadAgentNames(ctx, db, out); err != nil {
			return nil, false, err
		}
		return out, hasMore, nil
	}

	listOpts := store.ThreadMessageListOptions{
		SinceSeq: afterSeq,
		Order:    "desc",
	}
	if limit > 0 {
		listOpts.Limit = limit + 1
	}
	recs, err := db.ListThreadMessages(ctx, threadID, listOpts)
	if err != nil {
		return nil, false, err
	}
	hasMore := false
	if limit > 0 && len(recs) > limit {
		hasMore = true
		recs = recs[:limit]
	}
	out := reverseThreadRecordsToOldestFirst(recs)
	if err := populateThreadAgentNames(ctx, db, out); err != nil {
		return nil, false, err
	}
	return out, hasMore, nil
}

func loadThreadMessagesAfterSeq(threadID string, afterSeq int64, limit int) ([]*ThreadMessage, bool, error) {
	db := getGlobalStore()
	if db == nil {
		return nil, false, errStoreNotReady
	}
	ctx, cancel := transcriptCtx()
	defer cancel()

	listOpts := store.ThreadMessageListOptions{Order: "desc"}
	if afterSeq > 0 {
		listOpts.SinceSeq = afterSeq
	}
	if limit > 0 {
		listOpts.Limit = limit + 1
	}
	recs, err := db.ListThreadMessages(ctx, threadID, listOpts)
	if err != nil {
		return nil, false, err
	}
	hasMore := false
	if limit > 0 && len(recs) > limit {
		hasMore = true
		recs = recs[:limit]
	}
	out := reverseThreadRecordsToOldestFirst(recs)
	if err := populateThreadAgentNames(ctx, db, out); err != nil {
		return nil, false, err
	}
	return out, hasMore, nil
}

func reverseThreadRecordsToOldestFirst(recs []*store.ThreadMessageRecord) []*ThreadMessage {
	if len(recs) == 0 {
		return nil
	}
	out := make([]*ThreadMessage, len(recs))
	for i, rec := range recs {
		out[len(recs)-1-i] = threadRecordToMessage(rec)
	}
	return out
}

func threadRecordToMessage(rec *store.ThreadMessageRecord) *ThreadMessage {
	out := &ThreadMessage{
		ID:          rec.ID,
		AgentID:     rec.AgentID,
		Content:     rec.Content,
		Timestamp:   normalizeTimestamp(millisToRFC3339(rec.CreatedAt)),
		Thinking:    rec.Thinking,
		Model:       rec.Model,
		Effort:      rec.Effort,
		Interrupted: rec.Interrupted,
	}
	if len(rec.Attachments) > 0 && string(rec.Attachments) != "null" {
		var atts []MessageAttachment
		if err := json.Unmarshal(rec.Attachments, &atts); err == nil {
			out.Attachments = atts
		}
	}
	if len(rec.Usage) > 0 && string(rec.Usage) != "null" {
		var u Usage
		if err := json.Unmarshal(rec.Usage, &u); err == nil {
			out.Usage = &u
		}
	}
	if len(rec.ToolUses) > 0 && string(rec.ToolUses) != "null" {
		var tu []ToolUse
		if err := json.Unmarshal(rec.ToolUses, &tu); err == nil {
			out.ToolUses = tu
		}
	}
	return out
}

func populateThreadAgentNames(ctx context.Context, db *store.Store, msgs []*ThreadMessage) error {
	if len(msgs) == 0 {
		return nil
	}
	uniq := make(map[string]struct{}, len(msgs))
	for _, m := range msgs {
		if m.AgentID == "" || m.AgentID == store.UserSenderID {
			continue
		}
		uniq[m.AgentID] = struct{}{}
	}
	names := make(map[string]string, len(uniq))
	if len(uniq) > 0 {
		ids := make([]string, 0, len(uniq))
		for id := range uniq {
			ids = append(ids, id)
		}
		placeholders := strings.Repeat("?,", len(ids))
		placeholders = placeholders[:len(placeholders)-1]
		args := make([]any, len(ids))
		for i, id := range ids {
			args[i] = id
		}
		rows, err := db.DB().QueryContext(ctx,
			"SELECT id, name FROM agents WHERE id IN ("+placeholders+")",
			args...,
		)
		if err != nil {
			return err
		}
		defer rows.Close()
		for rows.Next() {
			var id, name string
			if err := rows.Scan(&id, &name); err != nil {
				return err
			}
			names[id] = name
		}
		if err := rows.Err(); err != nil {
			return err
		}
	}
	for _, m := range msgs {
		switch {
		case m.AgentID == "":
			m.AgentName = "system"
		case m.AgentID == store.UserSenderID:
			m.AgentName = UserSenderName
		default:
			if n, ok := names[m.AgentID]; ok {
				m.AgentName = n
			}
		}
	}
	return nil
}
