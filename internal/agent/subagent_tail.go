package agent

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/loppo-llc/kojo/internal/backenddiag"
)

// Background-subagent activity visibility (Option A live tail + Option C backfill).
//
// A Task tool call launched with run_in_background keeps running after the
// parent turn's "result" event finalizes the turn accumulator — its later
// events can no longer attach to the parent ToolUse.Children via the normal
// stream path, so they go invisible. The Claude CLI writes each background
// subagent's own transcript to
//
//	<projectDir>/<sessionID>/subagents/agent-<agentID>.jsonl
//
// alongside agent-<agentID>.meta.json, whose toolUseId maps back to the Task
// tool_use kojo already renders. This file tails those child JSONLs while the
// persistent session is alive, converts appended lines into ChatEvents (tagged
// with ParentToolUseID = the Task tool_use id) and durable ToolUse children,
// and hands them to the Manager to (a) push live to chat watchers and (b)
// durably attach to the owning persisted message.

const (
	// subagentPollInterval is how often the tailer re-scans the subagents dir
	// for child-file growth. Polling (no fsnotify) keeps the dependency
	// surface flat; 1.5s is a good latency/overhead trade for a background
	// activity feed.
	subagentPollInterval = 1500 * time.Millisecond

	// subagentMaxChildren caps how many children a single background subagent
	// contributes, bounding both the persisted message row and live pushes.
	// Consistent with the flat, one-level-deep Children model the in-turn
	// subagent accumulator produces.
	subagentMaxChildren = 1000

	// subagentScanBytesPerTick bounds how much of a single child file is read
	// per poll so a fast-writing subagent can't force an unbounded read into
	// memory. Any remainder is picked up on the next tick (offset advances
	// only past fully-read lines).
	subagentScanBytesPerTick = 4 * 1024 * 1024

	// subagentMaxAttachRetries bounds how many ticks a batch of durable
	// children is retried when its owning message isn't in the store yet (the
	// turn-boundary race where the owning turn's message hasn't been persisted
	// when the backfill scan runs). ~20 ticks (30s) covers the persist window
	// with margin; past it the tool_use is treated as genuinely orphaned
	// (scrolled out / one-shot transcript) and dropped so it can't retry
	// forever.
	subagentMaxAttachRetries = 20

	// subagentStaleAge is how long before the tailer's start output must have
	// been written for its owning message to be past the persist window above.
	// Such output gets a single attach attempt: an old session can hold
	// hundreds of child files, most with owners long out of reach, and
	// retrying each on every tick keeps a core busy for as long as the window
	// lasts.
	subagentStaleAge = 10 * time.Minute
)

// subagentActivity is one batch of newly-observed background-subagent output
// for a single Task tool_use. Events are the live-push representation; Children
// is the durable representation merged onto the owning message's ToolUse.
type subagentActivity struct {
	ToolUseID string
	Events    []ChatEvent
	Children  []ToolUse
}

// subagentActivityFunc consumes a batch of background-subagent activity. Set by
// the Manager; nil disables surfacing (events are still parsed but dropped).
// It returns whether the durable attach of act.Children landed (true when there
// was no durable work, or the owning message was found and merged). A false
// return means the owning message wasn't in the store yet (or was transiently
// gone): the tailer keeps the children and retries the durable attach on a
// later tick WITHOUT re-pushing the live events (which already went out once).
type subagentActivityFunc func(agentID string, act subagentActivity) bool

// subagentTranscriptLine is one line of a subagent's own JSONL transcript. It
// reuses claudeContentBlock so tool_use / tool_result / text extraction matches
// the in-turn stream path exactly. isSidechain marks subagent (non-main) lines;
// uuid is the per-entry id used for idempotent de-duplication.
type subagentTranscriptLine struct {
	IsAPIErrorMessage       bool            `json:"isApiErrorMessage"`
	IsStreamAPIErrorMessage bool            `json:"is_api_error_message"`
	APIErrorCode            json.RawMessage `json:"error"`
	Type                    string          `json:"type"`
	UUID                    string          `json:"uuid"`
	Timestamp               string          `json:"timestamp"`
	IsSidechain             bool            `json:"isSidechain"`
	Message                 struct {
		Content []claudeContentBlock `json:"content"`
	} `json:"message"`
}

// readSubagentMeta returns the Task tool_use id a subagent transcript belongs
// to, read from its sibling agent-<id>.meta.json. Returns "" (no error surfaced
// beyond that) when the meta file is missing/unreadable/lacks the field — the
// caller then skips the child until its meta lands.
func readSubagentMeta(metaPath string) string {
	data, err := os.ReadFile(metaPath)
	if err != nil {
		return ""
	}
	var meta struct {
		ToolUseID string `json:"toolUseId"`
	}
	if err := json.Unmarshal(data, &meta); err != nil {
		return ""
	}
	return meta.ToolUseID
}

// subagentEventsFromLine converts one subagent transcript line into live
// ChatEvents (tagged with parentToolUseID) and durable ToolUse children.
// idx-derived stable ids let text bubbles de-dupe by id on re-scan, so the
// merge stays idempotent across a process restart that re-reads from offset 0.
//
// Returns no events or children for lines that carry no renderable content
// (summaries, bookkeeping, unparseable JSON). at is when the line was written,
// zero if it doesn't say.
func subagentEventsFromLine(line []byte, parentToolUseID string, loggers ...*slog.Logger) (events []ChatEvent, children []ToolUse, at time.Time) {
	var entry subagentTranscriptLine
	if err := json.Unmarshal(line, &entry); err != nil {
		return nil, nil, at
	}
	at, _ = time.Parse(time.RFC3339, entry.Timestamp)
	switch entry.Type {
	case "assistant":
		if entry.IsAPIErrorMessage || entry.IsStreamAPIErrorMessage {
			var text strings.Builder
			for _, block := range entry.Message.Content {
				if block.Type == "text" {
					text.WriteString(block.Text)
				}
			}
			d := backenddiag.Claude(text.String(), "")
			_ = json.Unmarshal(entry.APIErrorCode, &d.Code)
			if len(loggers) > 0 && loggers[0] != nil {
				loggers[0].Warn("claude child API failure", "code", d.Code, "category", d.Category,
					"request_id", d.RequestID, "message_id", d.MessageID,
					"detail", d.Detail, "parent_tool_use_id", parentToolUseID)
			}
			return nil, nil, at // original JSONL + diagnostic log, not child prose
		}
		for i, block := range entry.Message.Content {
			switch block.Type {
			case "text":
				if block.Text == "" {
					continue
				}
				events = append(events, ChatEvent{
					Type:            "text",
					Delta:           block.Text,
					ParentToolUseID: parentToolUseID,
				})
				children = append(children, ToolUse{
					ID:   textBubbleID(entry.UUID, i),
					Text: block.Text,
				})
			case "tool_use":
				input := string(block.Input)
				events = append(events, ChatEvent{
					Type:            "tool_use",
					ToolUseID:       block.ID,
					ToolName:        block.Name,
					ToolInput:       input,
					ParentToolUseID: parentToolUseID,
				})
				children = append(children, ToolUse{
					ID:    block.ID,
					Name:  block.Name,
					Input: input,
				})
			}
		}
	case "user":
		for _, block := range entry.Message.Content {
			if block.Type != "tool_result" || block.ToolUseID == "" {
				continue
			}
			output := block.contentText()
			events = append(events, ChatEvent{
				Type:            "tool_result",
				ToolUseID:       block.ToolUseID,
				ToolOutput:      output,
				ParentToolUseID: parentToolUseID,
			})
			// A tool_result mutates the matching tool_use child's Output
			// rather than adding a new child; carry it as an Output-only
			// entry that mergeSubagentChildren folds onto the existing id.
			children = append(children, ToolUse{ID: block.ToolUseID, Output: output})
		}
	}
	return events, children, at
}

// textBubbleID derives a stable child id for a subagent text block so re-scans
// (e.g. after a restart re-reads the file from the start) de-dupe idempotently.
func textBubbleID(uuid string, idx int) string {
	if uuid == "" {
		return ""
	}
	return "txt:" + uuid + ":" + fmt.Sprint(idx)
}

// mergeSubagentChildren folds incoming children into existing, idempotently:
//   - a tool_use / text child with a new id is appended (subject to the cap);
//   - a child whose id already exists updates the stored entry's newly-non-empty
//     fields (Output from a later tool_result, a late-arriving Name/Input);
//   - entries without an id (unattributable) are dropped to preserve idempotency.
//
// Returns the merged slice and whether anything changed (so callers can skip a
// durable write when a re-scan produced no net-new content).
func mergeSubagentChildren(existing, incoming []ToolUse) (merged []ToolUse, changed bool) {
	merged = existing
	idx := make(map[string]int, len(existing))
	for i, c := range existing {
		if c.ID != "" {
			idx[c.ID] = i
		}
	}
	for _, in := range incoming {
		if in.ID == "" {
			continue
		}
		if at, ok := idx[in.ID]; ok {
			cur := merged[at]
			if in.Output != "" && in.Output != cur.Output {
				cur.Output = in.Output
				changed = true
			}
			if cur.Name == "" && in.Name != "" {
				cur.Name = in.Name
				changed = true
			}
			if cur.Input == "" && in.Input != "" {
				cur.Input = in.Input
				changed = true
			}
			if cur.Text == "" && in.Text != "" {
				cur.Text = in.Text
				changed = true
			}
			merged[at] = cur
			continue
		}
		// An Output-only entry with no matching tool_use is a tool_result that
		// arrived before (or without) its tool_use line — skip rather than add a
		// nameless, inputless child.
		if in.Name == "" && in.Text == "" && in.Output != "" {
			continue
		}
		if len(merged) >= subagentMaxChildren {
			continue
		}
		idx[in.ID] = len(merged)
		merged = append(merged, in)
		changed = true
	}
	return merged, changed
}

// scanAppendedLines reads complete (newline-terminated) lines from f starting
// at fromOffset, up to maxBytes, and returns them along with the offset just
// past the last complete line. A trailing partial line (still being written) is
// left unconsumed so it is re-read whole on the next tick.
func scanAppendedLines(f io.ReaderAt, fromOffset, maxBytes int64) (lines [][]byte, newOffset int64) {
	sr := io.NewSectionReader(f, fromOffset, maxBytes)
	br := bufio.NewReader(sr)
	newOffset = fromOffset
	for {
		chunk, err := br.ReadBytes('\n')
		if err != nil {
			// A non-nil err means no terminating newline was found: this is a
			// partial trailing line still being written, or EOF / the maxBytes
			// boundary. Leave it unconsumed so it is re-read whole next tick;
			// offset stays at the end of the last complete line.
			break
		}
		newOffset += int64(len(chunk))
		trimmed := trimRightCR(chunk[:len(chunk)-1])
		if len(trimmed) > 0 {
			// Copy: bufio reuses its buffer across ReadBytes calls.
			cp := make([]byte, len(trimmed))
			copy(cp, trimmed)
			lines = append(lines, cp)
		}
	}
	return lines, newOffset
}

func trimRightCR(b []byte) []byte {
	if len(b) > 0 && b[len(b)-1] == '\r' {
		return b[:len(b)-1]
	}
	return b
}

// subagentFileState is the per-child-file tail cursor: the byte offset already
// consumed and the resolved Task tool_use id from meta.json (cached so we don't
// re-read the meta every tick once known).
type subagentFileState struct {
	offset    int64
	toolUseID string
	// pending holds durable children whose owning message wasn't in the store
	// on the tick they were first read (the turn-boundary persist race). They
	// are retried — durable-only, no live re-push — until the attach lands or
	// pendingTries hits subagentMaxAttachRetries. The file offset still
	// advances past their source lines, so live push happens at most once.
	pending      []ToolUse
	pendingTries int
}

// subagentTailer polls a persistent session's subagents directory and surfaces
// background-subagent output. One tailer is owned by one claudeSession and
// stops when that session's process context is cancelled (no goroutine leak).
type subagentTailer struct {
	agentID string
	dir     string // agent working dir (agentDir); project dir is derived from it
	logger  *slog.Logger

	// sessionIDFn returns the live session id (authoritative once a result
	// event lands, else the deterministic id). Called each tick so a session
	// that learns its id mid-life starts tailing the right directory.
	sessionIDFn func() string
	emit        subagentActivityFunc
	interval    time.Duration
	started     time.Time // lines written before this are history

	// scanMu serializes whole scans so the periodic poll and the turn-boundary
	// backfill kick can't run concurrently and double-read the same appended
	// bytes (which would double-emit live text bubbles).
	scanMu sync.Mutex

	mu    sync.Mutex
	files map[string]*subagentFileState // keyed by child file absolute path
}

func newSubagentTailer(agentID, dir string, logger *slog.Logger, sessionIDFn func() string, emit subagentActivityFunc) *subagentTailer {
	return &subagentTailer{
		agentID:     agentID,
		dir:         dir,
		logger:      logger,
		sessionIDFn: sessionIDFn,
		emit:        emit,
		interval:    subagentPollInterval,
		started:     time.Now(),
		files:       make(map[string]*subagentFileState),
	}
}

// run polls until ctx is cancelled. Tied to the session's procCtx so it dies
// with the process.
func (t *subagentTailer) run(ctx context.Context) {
	if t.emit == nil {
		return // nothing to surface to; skip the whole poll loop
	}
	ticker := time.NewTicker(t.interval)
	defer ticker.Stop()
	// One immediate scan so a subagent that already finished by the time the
	// session spawned (recovery/backfill) is picked up without a full interval
	// of latency.
	t.scanOnce()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			t.scanOnce()
		}
	}
}

// subagentsDir resolves the directory holding this session's child transcripts,
// tolerating both the per-session layout (<projectDir>/<sessionID>/subagents)
// and a flat one (<projectDir>/subagents), and the macOS symlink-resolved cwd
// the CLI actually encodes. Returns "" when none exists yet.
func (t *subagentTailer) subagentsDir() string {
	sid := ""
	if t.sessionIDFn != nil {
		sid = t.sessionIDFn()
	}
	var bases []string
	seen := map[string]bool{}
	addBase := func(d string) {
		if abs, err := filepath.Abs(d); err == nil {
			pd := claudeProjectDir(abs)
			if !seen[pd] {
				seen[pd] = true
				bases = append(bases, pd)
			}
		}
	}
	addBase(t.dir)
	if resolved, err := filepath.EvalSymlinks(t.dir); err == nil {
		addBase(resolved)
	}
	for _, pd := range bases {
		if sid != "" {
			if d := filepath.Join(pd, sid, "subagents"); dirExists(d) {
				return d
			}
		}
		if d := filepath.Join(pd, "subagents"); dirExists(d) {
			return d
		}
	}
	return ""
}

func dirExists(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// scanOnce walks the subagents dir once, tailing each agent-*.jsonl from its
// stored offset and emitting any new activity. Idempotent: an unchanged file
// with no pending durable retry produces no offset advance and no emit.
//
// Lines written before the tailer started are history: they are attached
// durably but never pushed live. On a respawn / session re-attach the child
// JSONLs hold events that live watchers saw during the previous process, and
// replaying those onto the current turn would double them in the UI (the
// durable merge dedupes storage, but live pushes have no dedup). Each line's
// own timestamp decides, because a file can hold both kinds, take several
// scans to read, or first be found well after the start, once the session id
// and with it the directory is known.
func (t *subagentTailer) scanOnce() {
	t.scanMu.Lock()
	defer t.scanMu.Unlock()
	dir := t.subagentsDir()
	if dir == "" {
		return
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return
	}
	// Deterministic order keeps emitted batches stable across ticks/tests.
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		n := e.Name()
		if e.IsDir() || !strings.HasPrefix(n, "agent-") || !strings.HasSuffix(n, ".jsonl") {
			continue
		}
		names = append(names, n)
	}
	sort.Strings(names)
	for _, name := range names {
		t.scanFile(dir, name)
	}
}

func (t *subagentTailer) scanFile(dir, name string) {
	path := filepath.Join(dir, name)

	t.mu.Lock()
	st := t.files[path]
	if st == nil {
		st = &subagentFileState{}
		t.files[path] = st
	}
	toolUseID := st.toolUseID
	offset := st.offset
	pending := st.pending
	pendingTries := st.pendingTries
	t.mu.Unlock()

	if toolUseID == "" {
		metaPath := filepath.Join(dir, strings.TrimSuffix(name, ".jsonl")+".meta.json")
		toolUseID = readSubagentMeta(metaPath)
		if toolUseID == "" {
			return // meta not ready yet; retry next tick
		}
	}

	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil {
		return
	}

	newOffset := offset
	var lines [][]byte
	if info.Size() < offset {
		// File was truncated/rotated — reset and re-read from the start.
		offset = 0
		newOffset = 0
	}
	if info.Size() > offset {
		lines, newOffset = scanAppendedLines(f, offset, subagentScanBytesPerTick)
	}

	var liveEvents []ChatEvent
	var children []ToolUse
	staleBefore := t.started.Add(-subagentStaleAge)
	stale := false // every child just read is older than staleBefore
	for _, line := range lines {
		evs, chs, at := subagentEventsFromLine(line, toolUseID, t.logger)
		if at.IsZero() || !at.Before(t.started) {
			liveEvents = append(liveEvents, evs...)
		}
		if len(chs) > 0 {
			old := !at.IsZero() && at.Before(staleBefore)
			stale = old && (stale || len(children) == 0)
			children = append(children, chs...)
		}
	}

	// Fold newly-read children into any pending (previously-unattached) set so
	// a single emit carries both. mergeSubagentChildren keeps it idempotent.
	durable := pending
	if len(children) > 0 {
		durable, _ = mergeSubagentChildren(durable, children)
	}

	// Nothing to surface: still persist the advanced offset (a suppressed or
	// content-less read consumed bytes) so those lines aren't re-read.
	if len(liveEvents) == 0 && len(durable) == 0 {
		t.mu.Lock()
		st.offset = newOffset
		st.toolUseID = toolUseID
		t.mu.Unlock()
		return
	}

	attached := t.emit(t.agentID, subagentActivity{
		ToolUseID: toolUseID,
		Events:    liveEvents,
		Children:  durable,
	})

	t.mu.Lock()
	fs := st
	fs.offset = newOffset
	fs.toolUseID = toolUseID
	switch {
	case len(durable) == 0 || attached:
		// Durable work landed (or there was none) — clear any retry state.
		fs.pending = nil
		fs.pendingTries = 0
	case stale || pendingTries+1 >= subagentMaxAttachRetries:
		// Owner never materialised within the retry window — treat the
		// tool_use as genuinely orphaned and stop retrying.
		t.logger.Debug("subagent tail: giving up durable attach after retries",
			"agent", t.agentID, "toolUseId", toolUseID)
		fs.pending = nil
		fs.pendingTries = 0
	default:
		// Owner not persisted yet — keep the children for a durable-only
		// retry next tick. The offset already advanced, so the live events
		// above are delivered at most once.
		fs.pending = durable
		fs.pendingTries = pendingTries + 1
	}
	t.mu.Unlock()
}
