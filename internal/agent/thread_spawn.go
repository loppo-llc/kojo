package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/loppo-llc/kojo/internal/atomicfile"
	"github.com/loppo-llc/kojo/internal/chathistory"
)

// Thread spawn lets an agent, when a person asks for it, move a piece of
// work out of the conversation it is in and into a new conversation on the
// same surface. The source conversation stays free for other requests and
// the new one runs the work from a brief the agent wrote.
//
// A spawned conversation may not spawn again. kojo remembers the session
// key of every conversation it spawned for that, in a small registry in the
// agent's data directory.

const (
	// ThreadSpawnTitleLimit and ThreadSpawnBriefLimit bound the request, in
	// runes.
	ThreadSpawnTitleLimit = 80
	ThreadSpawnBriefLimit = 8000

	threadSpawnDirName = "thread-spawn"
	// threadSpawnRegistryLimit caps the remembered spawned sessions. The
	// oldest are forgotten first; by then their work is long finished.
	threadSpawnRegistryLimit = 1000
	// threadSpawnSnapshotLimit caps the source-history files kept.
	threadSpawnSnapshotLimit = 50
	// threadSpawnSnapshotMessages and threadSpawnSnapshotTextLimit bound one
	// source-history file: the most recent messages, each cut to a size a
	// model can still read through.
	threadSpawnSnapshotMessages  = 60
	threadSpawnSnapshotTextLimit = 4000
)

var (
	ErrThreadSpawnNested         = errors.New("this conversation was spawned from another one and cannot spawn again")
	ErrThreadSpawnUnsupported    = errors.New("spawning a thread is not supported from this conversation")
	ErrThreadSpawnCallerInactive = errors.New("the calling conversation has no turn in flight")
	ErrThreadSpawnRateLimited    = errors.New("too many threads spawned recently; try again later")
)

// threadSpawnRegistryMu serializes registry updates within this process.
var threadSpawnRegistryMu sync.Mutex

type threadSpawnRegistry struct {
	Sessions []threadSpawnRecord `json:"sessions"`
}

type threadSpawnRecord struct {
	SessionKey string `json:"sessionKey"`
	SourceKey  string `json:"sourceKey"`
	CreatedAt  string `json:"createdAt"`
}

func threadSpawnDir(agentID string) string {
	return filepath.Join(agentDir(agentID), ".kojo", threadSpawnDirName)
}

func threadSpawnRegistryPath(agentID string) string {
	return filepath.Join(threadSpawnDir(agentID), "spawned.json")
}

func loadThreadSpawnRegistry(agentID string) (threadSpawnRegistry, error) {
	var reg threadSpawnRegistry
	data, err := os.ReadFile(threadSpawnRegistryPath(agentID))
	if errors.Is(err, os.ErrNotExist) {
		return reg, nil
	}
	if err != nil {
		return reg, err
	}
	if err := json.Unmarshal(data, &reg); err != nil {
		return threadSpawnRegistry{}, fmt.Errorf("decode thread spawn registry: %w", err)
	}
	return reg, nil
}

// IsSpawnedThreadSession reports whether sessionKey names a conversation
// kojo spawned. The main conversation (empty key) never is. A registry that
// cannot be read counts as "spawned": refusing one legitimate spawn is
// cheaper than letting spawns chain.
func IsSpawnedThreadSession(agentID, sessionKey string) bool {
	if sessionKey == "" {
		return false
	}
	threadSpawnRegistryMu.Lock()
	defer threadSpawnRegistryMu.Unlock()
	reg, err := loadThreadSpawnRegistry(agentID)
	if err != nil {
		return true
	}
	for _, rec := range reg.Sessions {
		if rec.SessionKey == sessionKey {
			return true
		}
	}
	return false
}

// RecordSpawnedThreadSession remembers that sessionKey was spawned from
// sourceKey.
func RecordSpawnedThreadSession(agentID, sessionKey, sourceKey string) error {
	if sessionKey == "" {
		return errors.New("spawned session key is empty")
	}
	threadSpawnRegistryMu.Lock()
	defer threadSpawnRegistryMu.Unlock()
	reg, err := loadThreadSpawnRegistry(agentID)
	if err != nil {
		// An unreadable registry would otherwise block every later spawn
		// for good (see IsSpawnedThreadSession); start it over.
		reg = threadSpawnRegistry{}
	}
	reg.Sessions = append(reg.Sessions, threadSpawnRecord{
		SessionKey: sessionKey, SourceKey: sourceKey, CreatedAt: time.Now().UTC().Format(time.RFC3339),
	})
	if over := len(reg.Sessions) - threadSpawnRegistryLimit; over > 0 {
		reg.Sessions = append([]threadSpawnRecord(nil), reg.Sessions[over:]...)
	}
	data, err := json.MarshalIndent(reg, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(threadSpawnDir(agentID), 0o755); err != nil {
		return err
	}
	return atomicfile.WriteBytes(threadSpawnRegistryPath(agentID), data, 0o644)
}

// ThreadSpawnSourceMessage is one message of a source-history snapshot.
type ThreadSpawnSourceMessage struct {
	Speaker   string
	Timestamp string
	Text      string
}

// WriteThreadSpawnSourceSnapshot saves the source conversation's recent
// history as a Markdown file in the agent's data directory and returns its
// path. The spawned conversation reads it only when the brief is not enough.
func WriteThreadSpawnSourceSnapshot(agentID, name, sourceLabel string, msgs []ThreadSpawnSourceMessage) (string, error) {
	dir := threadSpawnDir(agentID)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	if over := len(msgs) - threadSpawnSnapshotMessages; over > 0 {
		msgs = msgs[over:]
	}
	var sb strings.Builder
	fmt.Fprintf(&sb, "# Source conversation: %s\n\n", sourceLabel)
	fmt.Fprintf(&sb, "Snapshot taken %s when a thread was spawned from it. The %d most recent messages, oldest first; long messages are cut.\n\n",
		time.Now().Format(time.RFC3339), len(msgs))
	for _, msg := range msgs {
		text := strings.TrimSpace(msg.Text)
		if text == "" {
			continue
		}
		if utf8.RuneCountInString(text) > threadSpawnSnapshotTextLimit {
			text = string([]rune(text)[:threadSpawnSnapshotTextLimit]) + "\n…(truncated)"
		}
		fmt.Fprintf(&sb, "## %s — %s\n\n%s\n\n", msg.Speaker, msg.Timestamp, text)
	}
	path := filepath.Join(dir, name+"-source.md")
	if err := atomicfile.WriteBytes(path, []byte(sb.String()), 0o644); err != nil {
		return "", err
	}
	pruneThreadSpawnSnapshots(dir)
	return path, nil
}

// pruneThreadSpawnSnapshots keeps the newest snapshot files.
func pruneThreadSpawnSnapshots(dir string) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	type snap struct {
		path string
		mod  time.Time
	}
	var snaps []snap
	for _, e := range entries {
		if e.IsDir() || !strings.HasSuffix(e.Name(), "-source.md") {
			continue
		}
		info, err := e.Info()
		if err != nil {
			continue
		}
		snaps = append(snaps, snap{filepath.Join(dir, e.Name()), info.ModTime()})
	}
	if len(snaps) <= threadSpawnSnapshotLimit {
		return
	}
	sort.Slice(snaps, func(i, j int) bool { return snaps[i].mod.After(snaps[j].mod) })
	for _, s := range snaps[threadSpawnSnapshotLimit:] {
		_ = os.Remove(s.path)
	}
}

// MainChatSpawnSource returns the main conversation's recent messages for a
// source-history snapshot.
func (m *Manager) MainChatSpawnSource(agentID string) ([]ThreadSpawnSourceMessage, error) {
	msgs, err := m.Messages(agentID, threadSpawnSnapshotMessages)
	if err != nil {
		return nil, err
	}
	out := make([]ThreadSpawnSourceMessage, 0, len(msgs))
	for _, msg := range msgs {
		out = append(out, ThreadSpawnSourceMessage{Speaker: msg.Role, Timestamp: msg.Timestamp, Text: msg.Content})
	}
	return out, nil
}

// ThreadSpawnPrompt is what the spawned conversation's first turn is told.
type ThreadSpawnPrompt struct {
	// SourceLabel names the conversation the work came from.
	SourceLabel string
	Title       string
	Brief       string
	// SourceHistory, when set, is a file holding the source conversation's
	// recent history.
	SourceHistory string
}

// BuildThreadSpawnPrompt renders the first turn of a spawned conversation.
// A surface may append its own "how to reach the source" lines.
func BuildThreadSpawnPrompt(p ThreadSpawnPrompt) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "This conversation was branched off from another conversation (%s). The user asked for this piece of work to continue here, in a separate thread, so the original conversation stays free for other requests.\n\n", p.SourceLabel)
	fmt.Fprintf(&sb, "Title: %s\n\n", p.Title)
	sb.WriteString("## Brief written in the original conversation\n\n")
	sb.WriteString(strings.TrimSpace(p.Brief))
	sb.WriteString("\n\n## Context\n\n")
	sb.WriteString("The brief is meant to be enough to start. If it is not, consult the original conversation")
	if p.SourceHistory != "" {
		fmt.Fprintf(&sb, ":\n- Its recent history is saved at `%s`. Read it only as far as you need.\n", p.SourceHistory)
	} else {
		sb.WriteString(" (how to reach it is given below).\n")
	}
	sb.WriteString("\n## Rules for this thread\n\n")
	sb.WriteString("- Do the work in the brief here, and report progress and results in this conversation. The user reads it here.\n")
	sb.WriteString("- The original conversation keeps running in parallel and shares your working directory and files. Do not edit files it is likely to be working on; use a separate worktree or directory for this work where that applies.\n")
	sb.WriteString("- This conversation cannot spawn another thread. Do not call kojo-spawn-thread from here.\n")
	sb.WriteString("- Start by briefly acknowledging what you are going to do, then do it.\n")
	return sb.String()
}

// ThreadSpawnMarker is the first, visible message of a spawned WebUI thread:
// it shows where the thread came from and what it was asked to do.
func ThreadSpawnMarker(sourceLabel, brief string) string {
	return "🧵 " + sourceLabel + " から分岐したスレッドです。\n\n" + strings.TrimSpace(brief)
}

// SpawnThread creates a WebUI thread named title, posts marker as its first
// message, and starts a turn there. prepare runs once the thread exists and
// before its turn is queued, and returns the turn's prompt; an error from it
// removes the thread again.
func (m *ThreadManager) SpawnThread(ctx context.Context, agentID, title, marker string, prepare func(*Thread) (string, error)) (*Thread, error) {
	th, err := m.Create(agentID)
	if err != nil {
		return nil, err
	}
	fail := func(err error) (*Thread, error) {
		if derr := m.Delete(th.ID); derr != nil {
			m.logger.Warn("thread spawn: failed to remove half-made thread", "thread", th.ID, "err", derr)
		}
		return nil, err
	}
	renamed, _, err := m.Rename(ctx, th.ID, title, "")
	if err != nil {
		return fail(fmt.Errorf("name spawned thread: %w", err))
	}
	th = renamed
	if _, err := m.postThreadReply(th.ID, agentID, marker, "", "", nil, "", nil, false); err != nil {
		return fail(fmt.Errorf("post spawned thread marker: %w", err))
	}
	prompt, err := prepare(th)
	if err != nil {
		return fail(err)
	}
	m.mu.Lock()
	if _, err := m.liveThreadLocked(th.ID); err != nil {
		m.mu.Unlock()
		return nil, err
	}
	turn, arrival := m.threadTurns.ReservePair(th.ID)
	m.mu.Unlock()
	go m.runThreadTurnPayloadLocked(agentID, th.ID, th.SessionKey, th.Name,
		"[system message]\n"+prompt, "", "", nil, false, "", turn, arrival, nil, false, nil)
	return th, nil
}

// ThreadSpawnSource returns a WebUI thread's name and its recent messages
// for a source-history snapshot.
func (m *ThreadManager) ThreadSpawnSource(ctx context.Context, threadID, agentID string) (string, []ThreadSpawnSourceMessage, error) {
	m.mu.Lock()
	th, err := m.liveThreadLocked(threadID)
	var name, owner string
	if err == nil {
		name, owner = th.Name, th.AgentID
	}
	m.mu.Unlock()
	if err != nil {
		return "", nil, err
	}
	if owner != agentID {
		return "", nil, ErrThreadNotFound
	}
	history, err := m.threadConversationSnapshot(ctx, threadID, "", agentID)
	if err != nil {
		return "", nil, err
	}
	return name, threadHistoryToSpawnSource(history), nil
}

func threadHistoryToSpawnSource(history []chathistory.HistoryMessage) []ThreadSpawnSourceMessage {
	out := make([]ThreadSpawnSourceMessage, 0, len(history))
	for _, msg := range history {
		speaker := msg.UserName
		if speaker == "" {
			speaker = msg.UserID
		}
		if !msg.IsBot {
			speaker = "user"
		}
		out = append(out, ThreadSpawnSourceMessage{Speaker: speaker, Timestamp: msg.Timestamp, Text: msg.Text})
	}
	return out
}
