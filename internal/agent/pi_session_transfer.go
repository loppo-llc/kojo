package agent

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"github.com/loppo-llc/kojo/internal/atomicfile"
)

// Pi session transfer for §3.7 device switch.
//
// Pi stores each session as a single JSONL file under
// <agentDir>/.pi-home/sessions/<filename>.jsonl. kojo's resume refs live next
// to it under <agentDir>/.pi-home/kojo/ (session_id for the main conversation,
// threads/key-<uuid> per SessionKey), each containing the .jsonl basename.
//
// Because Pi validates that the first line's SessionHeader.cwd exists on disk
// when resuming (`--session <path>`), StagePiSession rewrites line 1's `cwd`
// to the target machine's absAgentDir (and clears any host-specific
// parentSession path) before committing.

// PiSessionRef is one kojo resume ref. Name is "" for the main conversation
// (kojo/session_id) or the threads/ filename ("key-<uuid>") for a SessionKey.
type PiSessionRef struct {
	Name        string
	SessionFile string
}

// PiSessionFile is one Pi JSONL session file. RelPath is the filename
// ("<ts>_<id>.jsonl") under .pi-home/sessions/.
type PiSessionFile struct {
	RelPath string
	Content []byte
}

// PiSessionTransfer is the complete Pi handoff payload.
type PiSessionTransfer struct {
	Refs  []PiSessionRef
	Files []PiSessionFile
}

var (
	piSessionFileMaxBytes          int64 = 128 << 20
	piSessionTransferMaxTotalBytes int64 = 256 << 20
)

const piSessionTransferMaxFiles = 1024

var piThreadRefNamePattern = regexp.MustCompile(`^key-[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

var piSessionTransferLocks keyedMutex

func lockPiSessionTransfer(agentID string) func() {
	return piSessionTransferLocks.Lock(agentID)
}

var (
	errStateSymlinkRefused = errors.New("not a real directory")
	errMainRefRemoveFailed = errors.New("failed to remove main session ref")
)

func piRefuseSymlinks(paths ...string) error {
	for _, p := range paths {
		fi, err := os.Lstat(p)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			return err
		}
		if fi.Mode()&os.ModeSymlink != 0 || !fi.IsDir() {
			return fmt.Errorf("%s is %w", p, errStateSymlinkRefused)
		}
	}
	return nil
}

// geminiRefuseSymlinks is kept as a shared helper alias for agy/codex callers.
func geminiRefuseSymlinks(paths ...string) error {
	return piRefuseSymlinks(paths...)
}

func refusePiHomeLinks(home string) error {
	if _, err := os.Lstat(home); os.IsNotExist(err) {
		return nil
	}
	return filepath.WalkDir(home, func(p string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if d.Type()&os.ModeSymlink != 0 {
			return fmt.Errorf("%s is %w", p, errStateSymlinkRefused)
		}
		return nil
	})
}

func piCheckRealDirs(absAgentDir string) error {
	home := piHome(absAgentDir)
	if err := piRefuseSymlinks(home, piSessionsDir(home), piKojoDir(home), piThreadRefDir(absAgentDir)); err != nil {
		return err
	}
	return refusePiHomeLinks(home)
}

func readPiRefRaw(path string) string {
	data, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	name := strings.TrimSpace(string(data))
	if !isValidPiSessionFileName(name) {
		return ""
	}
	return name
}

func listPiRefs(absAgentDir string) []PiSessionRef {
	var refs []PiSessionRef
	if name := readPiRefRaw(piSessionIDFile(absAgentDir)); name != "" {
		refs = append(refs, PiSessionRef{SessionFile: name})
	}
	entries, err := os.ReadDir(piThreadRefDir(absAgentDir))
	if err != nil {
		return refs
	}
	names := make([]string, 0, len(entries))
	for _, e := range entries {
		if e.Type().IsRegular() && piThreadRefNamePattern.MatchString(e.Name()) {
			names = append(names, e.Name())
		}
	}
	sort.Strings(names)
	for _, n := range names {
		if sf := readPiRefRaw(filepath.Join(piThreadRefDir(absAgentDir), n)); sf != "" {
			refs = append(refs, PiSessionRef{Name: n, SessionFile: sf})
		}
	}
	return refs
}

// rewritePiSessionHeaderCWD validates that body starts with a Pi JSONL session
// header and rewrites its `cwd` to targetCWD (clearing any source-host
// parentSession path so Pi won't fail resolving it on the target machine).
func rewritePiSessionHeaderCWD(body []byte, targetCWD string) ([]byte, error) {
	idx := bytes.IndexByte(body, '\n')
	var firstLine, rest []byte
	if idx >= 0 {
		firstLine = body[:idx]
		rest = body[idx:]
	} else {
		firstLine = body
	}
	var hdr map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(firstLine), &hdr); err != nil {
		return nil, fmt.Errorf("pi session header is not JSON: %w", err)
	}
	if hdr["type"] != "session" {
		return nil, fmt.Errorf("pi session header missing type=session")
	}
	hdr["cwd"] = targetCWD
	delete(hdr, "parentSession")
	encoded, err := json.Marshal(hdr)
	if err != nil {
		return nil, err
	}
	out := make([]byte, 0, len(encoded)+len(rest)+1)
	out = append(out, encoded...)
	if len(rest) == 0 {
		out = append(out, '\n')
	} else {
		out = append(out, rest...)
	}
	return out, nil
}

// ReadPiSessionFiles collects every kojo resume ref and its referenced Pi
// JSONL session file for agentID, respecting per-file and total byte caps.
func ReadPiSessionFiles(agentID string) (*PiSessionTransfer, []SkippedSessionFile, error) {
	unlock := lockPiSessionTransfer(agentID)
	defer unlock()

	absDir, err := filepath.Abs(agentDir(agentID))
	if err != nil {
		return nil, nil, err
	}
	if err := piCheckRealDirs(absDir); err != nil {
		return nil, nil, err
	}

	refs := listPiRefs(absDir)
	if len(refs) == 0 {
		return nil, nil, nil
	}

	sessionsRoot := piSessionsDir(piHome(absDir))
	seen := make(map[string]bool)
	keptFiles := make(map[string]bool)
	var files []PiSessionFile
	var skipped []SkippedSessionFile
	var totalBytes int64

	for _, r := range refs {
		if seen[r.SessionFile] {
			continue
		}
		seen[r.SessionFile] = true
		if len(files) >= piSessionTransferMaxFiles {
			skipped = append(skipped, SkippedSessionFile{
				Path:   r.SessionFile,
				Reason: "transfer_file_limit",
			})
			continue
		}
		full := filepath.Join(sessionsRoot, r.SessionFile)
		fi, serr := os.Lstat(full)
		if serr != nil {
			continue
		}
		if !fi.Mode().IsRegular() {
			skipped = append(skipped, SkippedSessionFile{
				Path:   r.SessionFile,
				Reason: "not_regular_file",
			})
			continue
		}
		if fi.Size() > piSessionFileMaxBytes {
			skipped = append(skipped, SkippedSessionFile{
				Path:      r.SessionFile,
				Reason:    "exceeds_file_size_limit",
				SizeBytes: fi.Size(),
			})
			continue
		}
		if totalBytes+fi.Size() > piSessionTransferMaxTotalBytes {
			skipped = append(skipped, SkippedSessionFile{
				Path:      r.SessionFile,
				Reason:    "exceeds_transfer_budget",
				SizeBytes: fi.Size(),
			})
			continue
		}
		body, rerr := os.ReadFile(full)
		if rerr != nil {
			skipped = append(skipped, SkippedSessionFile{
				Path:   r.SessionFile,
				Reason: "read_failed",
			})
			continue
		}
		files = append(files, PiSessionFile{
			RelPath: r.SessionFile,
			Content: body,
		})
		keptFiles[r.SessionFile] = true
		totalBytes += int64(len(body))
	}

	var keptRefs []PiSessionRef
	for _, r := range refs {
		if keptFiles[r.SessionFile] {
			keptRefs = append(keptRefs, r)
		}
	}
	if len(keptRefs) == 0 || len(files) == 0 {
		return nil, skipped, nil
	}
	return &PiSessionTransfer{Refs: keptRefs, Files: files}, skipped, nil
}

// StagePiSession validates and stages an inbound PiSessionTransfer for agentID
// on the target device, rewriting each session's header cwd to target's
// absAgentDir. Returns commit and rollback closures.
func StagePiSession(agentID string, transfer *PiSessionTransfer) (commit func() error, rollback func(), err error) {
	if transfer == nil {
		return StagePiSessionCleanup(agentID)
	}
	unlock := lockPiSessionTransfer(agentID)
	defer unlock()

	absDir, err := filepath.Abs(agentDir(agentID))
	if err != nil {
		return nil, nil, err
	}
	if err := piCheckRealDirs(absDir); err != nil {
		return nil, nil, err
	}

	if len(transfer.Files) > piSessionTransferMaxFiles {
		return nil, nil, fmt.Errorf("pi session transfer exceeds max file count (%d)", piSessionTransferMaxFiles)
	}

	fileMap := make(map[string][]byte, len(transfer.Files))
	var total int64
	for _, f := range transfer.Files {
		if !isValidPiSessionFileName(f.RelPath) {
			return nil, nil, fmt.Errorf("pi session transfer: invalid filename %q", f.RelPath)
		}
		if int64(len(f.Content)) > piSessionFileMaxBytes {
			return nil, nil, fmt.Errorf("pi session transfer: file %q exceeds size limit", f.RelPath)
		}
		total += int64(len(f.Content))
		if total > piSessionTransferMaxTotalBytes {
			return nil, nil, fmt.Errorf("pi session transfer exceeds total size limit")
		}
		rewritten, rerr := rewritePiSessionHeaderCWD(f.Content, absDir)
		if rerr != nil {
			return nil, nil, fmt.Errorf("pi session transfer %q: %w", f.RelPath, rerr)
		}
		fileMap[f.RelPath] = rewritten
	}

	for _, r := range transfer.Refs {
		if r.Name != "" && !piThreadRefNamePattern.MatchString(r.Name) {
			return nil, nil, fmt.Errorf("pi session transfer: invalid thread ref name %q", r.Name)
		}
		if !isValidPiSessionFileName(r.SessionFile) {
			return nil, nil, fmt.Errorf("pi session transfer: invalid session file ref %q", r.SessionFile)
		}
		if _, ok := fileMap[r.SessionFile]; !ok {
			return nil, nil, fmt.Errorf("pi session transfer: ref points to missing file %q", r.SessionFile)
		}
	}

	home := piHome(absDir)
	if err := ensurePiHome(home); err != nil {
		return nil, nil, err
	}
	stageRoot, err := os.MkdirTemp(piKojoDir(home), "stage-*")
	if err != nil {
		return nil, nil, err
	}
	cleanupStage := func() { _ = os.RemoveAll(stageRoot) }

	for name, body := range fileMap {
		if err := atomicfile.WriteBytes(filepath.Join(stageRoot, name), body, 0o600); err != nil {
			cleanupStage()
			return nil, nil, err
		}
	}

	commit = func() error {
		unlock := lockPiSessionTransfer(agentID)
		defer unlock()
		defer cleanupStage()

		if err := piCheckRealDirs(absDir); err != nil {
			return err
		}
		if err := ensurePiHome(home); err != nil {
			return err
		}
		sessDir := piSessionsDir(home)
		for name := range fileMap {
			src := filepath.Join(stageRoot, name)
			dst := filepath.Join(sessDir, name)
			if err := os.Rename(src, dst); err != nil {
				return err
			}
		}

		// Replace refs atomically: remove stale refs not in transfer, write shipped refs.
		wantThreads := make(map[string]string)
		mainFile := ""
		for _, r := range transfer.Refs {
			if r.Name == "" {
				mainFile = r.SessionFile
			} else {
				wantThreads[r.Name] = r.SessionFile
			}
		}
		if mainFile != "" {
			if err := atomicfile.WriteBytes(piSessionIDFile(absDir), []byte(mainFile+"\n"), 0o600); err != nil {
				return err
			}
		} else {
			_ = os.Remove(piSessionIDFile(absDir))
		}

		threadDir := piThreadRefDir(absDir)
		if err := os.MkdirAll(threadDir, 0o700); err != nil {
			return err
		}
		if entries, err := os.ReadDir(threadDir); err == nil {
			for _, e := range entries {
				if _, keep := wantThreads[e.Name()]; !keep {
					_ = os.Remove(filepath.Join(threadDir, e.Name()))
				}
			}
		}
		for name, sf := range wantThreads {
			if err := atomicfile.WriteBytes(filepath.Join(threadDir, name), []byte(sf+"\n"), 0o600); err != nil {
				return err
			}
		}
		return nil
	}

	return commit, cleanupStage, nil
}

// StagePiSessionCleanup prepares a commit closure that clears stale Pi resume
// refs on the target when a source device transfers an agent with no Pi
// session state (e.g., after a reset or obsolete OpenCode skip).
func StagePiSessionCleanup(agentID string) (commit func() error, rollback func(), err error) {
	commit = func() error {
		unlock := lockPiSessionTransfer(agentID)
		defer unlock()
		_, cerr := clearPiSessionCounted(agentID)
		return cerr
	}
	return commit, func() {}, nil
}
