package agent

import (
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/loppo-llc/kojo/internal/proctree"
)

// Pi runs every bash-tool command detached (setsid: the shell leads its own
// process group). A command that backgrounds a job (`server &`) leaves that
// job in the group after the shell exits; the job is reparented to init and
// no longer found by walking Pi's process tree, so Stop / an aborted turn
// would orphan it. kojo therefore points Pi's `shellPath` setting at a tiny
// wrapper that appends "<pid> <unix seconds>" (its pid is the group id, exec
// keeps it) to a log and execs the real shell; the reaper kills the logged
// groups that still verify (proctree.KillGroups).
//
// In PTY launches where the API key enters Pi's environment via FIFO, the
// wrapper can also unset provider key environment variables so LLM-invoked
// bash commands do not see them.

const (
	piShellLog          = "pgids"
	piShellLogMaxBytes  = 1 << 20
	piShellReapGrace    = 3 * time.Second
	piShellDirMaxAge    = 30 * 24 * time.Hour
	piShellChatDirStart = "chat-"
)

func piShellRoot(home string) string { return filepath.Join(piKojoDir(home), "shell") }

// piRealShell matches Pi's Unix shell discovery (/bin/bash, bash on PATH, /bin/sh).
func piRealShell() string {
	if fi, err := os.Stat("/bin/bash"); err == nil && fi.Mode().IsRegular() {
		return "/bin/bash"
	}
	if p, err := exec.LookPath("bash"); err == nil {
		return p
	}
	return "/bin/sh"
}

// piShellWrapperBody renders the shellPath wrapper script. It holds no secret.
func piShellWrapperBody(realShell, logPath string, unsetVars []string) string {
	date := "date"
	if fi, err := os.Stat("/bin/date"); err == nil && fi.Mode().IsRegular() {
		date = "/bin/date"
	}
	var b strings.Builder
	b.WriteString("#!/bin/sh\n")
	b.WriteString("# Managed by kojo: logs this shell's process group for reaping, then runs the real shell.\n")
	b.WriteString("printf '%s %s\\n' \"$$\" \"$(" + date + " +%s 2>/dev/null)\" >> " + shSingleQuote(logPath) + " 2>/dev/null\n")
	if len(unsetVars) > 0 {
		b.WriteString("unset " + strings.Join(unsetVars, " ") + "\n")
	}
	b.WriteString("exec " + shSingleQuote(realShell) + " \"$@\"\n")
	return b.String()
}

// writePiShellWrapper creates dir (0700 under <home>/kojo/shell/) with the
// wrapper script and returns its path. Unsupported on Windows (Pi uses Git
// Bash discovery and kojo uses Job Object / procgroup termination).
func writePiShellWrapper(home, dir string, unsetVars []string) (string, error) {
	if runtime.GOOS == "windows" {
		return "", errors.New("shell wrapper: not supported on Windows")
	}
	root := piShellRoot(home)
	if err := piRefuseSymlinks(home, piKojoDir(home), root, dir); err != nil {
		return "", err
	}
	if filepath.Dir(dir) != root {
		return "", fmt.Errorf("shell wrapper dir %s is not under %s", dir, root)
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	_ = os.Chmod(dir, 0o700)
	now := time.Now()
	_ = os.Chtimes(dir, now, now)
	real := piRealShell()
	path := filepath.Join(dir, filepath.Base(real))
	if fi, err := os.Lstat(path); err == nil && !fi.Mode().IsRegular() {
		return "", fmt.Errorf("refusing to write the shell wrapper: %s is not a regular file", path)
	}
	body := piShellWrapperBody(real, filepath.Join(dir, piShellLog), unsetVars)
	if err := writeFileIfChanged(path, []byte(body)); err != nil {
		return "", err
	}
	if err := os.Chmod(path, 0o700); err != nil {
		return "", err
	}
	return path, nil
}

func piPTYShellDir(home, sessionID string) string {
	return filepath.Join(piShellRoot(home), sessionID)
}

func newPiChatShellDir(home string) string {
	var rnd [8]byte
	_, _ = rand.Read(rnd[:])
	return filepath.Join(piShellRoot(home), piShellChatDirStart+hex.EncodeToString(rnd[:]))
}

func reapPiShellDir(home, dir string, logger *slog.Logger) {
	if dir == "" || filepath.Dir(dir) != piShellRoot(home) {
		return
	}
	if err := piRefuseSymlinks(home, piKojoDir(home), piShellRoot(home), dir); err != nil {
		if logger != nil {
			logger.Warn("pi: not reaping shell groups", "dir", dir, "err", err)
		}
		return
	}
	if b := readPiShellLog(filepath.Join(dir, piShellLog)); len(b) > 0 {
		proctree.KillGroups(proctree.ParseGroupLog(b), piShellReapGrace)
	}
	_ = os.RemoveAll(dir)
}

func readPiShellLog(path string) []byte {
	fi, err := os.Lstat(path)
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	f, err := os.Open(path)
	if err != nil {
		return nil
	}
	defer f.Close()
	if fi.Size() > piShellLogMaxBytes {
		if _, err := f.Seek(fi.Size()-piShellLogMaxBytes, io.SeekStart); err != nil {
			return nil
		}
	}
	b, _ := io.ReadAll(io.LimitReader(f, piShellLogMaxBytes))
	return b
}

func sweepPiShellDirs(home string, cutoff time.Time) {
	root := piShellRoot(home)
	if piRefuseSymlinks(home, piKojoDir(home), root) != nil {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	for _, e := range entries {
		dir := filepath.Join(root, e.Name())
		fi, err := os.Lstat(dir)
		if err != nil || !fi.IsDir() || fi.Mode()&os.ModeSymlink != 0 || !fi.ModTime().Before(cutoff) {
			continue
		}
		if li, err := os.Lstat(filepath.Join(dir, piShellLog)); err == nil && !li.ModTime().Before(cutoff) {
			continue
		}
		_ = os.RemoveAll(dir)
	}
}

// shSingleQuote wraps s in POSIX single quotes, escaping embedded single quotes.
func shSingleQuote(s string) string {
	return "'" + strings.ReplaceAll(s, "'", `'\''`) + "'"
}

func writeFileIfChanged(path string, body []byte) error {
	if cur, err := os.ReadFile(path); err == nil && string(cur) == string(body) {
		return nil
	}
	return os.WriteFile(path, body, 0o600)
}
