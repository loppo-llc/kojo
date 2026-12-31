package agent

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPiSessionTransferRoundTripRewritesCWD(t *testing.T) {
	srcHome := t.TempDir()
	t.Setenv("KOJO_DATA_DIR", srcHome)

	srcAgentID := "ag_pi_src"
	srcDir := agentDir(srcAgentID)
	if err := ensurePiHome(piHome(srcDir)); err != nil {
		t.Fatal(err)
	}
	mainFile := "2026-12-31T08-00-00-000Z_main.jsonl"
	threadFile := "2026-12-31T08-01-00-000Z_thread.jsonl"
	threadRefName := "key-11111111-2222-3333-4444-555555555555"

	writeSess := func(name string) {
		body := `{"type":"session","version":3,"id":"id1","timestamp":"2026-12-31T08:00:00.000Z","cwd":"/old/source/host/dir","parentSession":"/old/source/parent.jsonl"}` + "\n" +
			`{"type":"message","id":"m1","parentId":null,"timestamp":"2026-12-31T08:00:01.000Z","message":{"role":"user","content":"hello","timestamp":1735632001000}}` + "\n"
		if err := os.WriteFile(filepath.Join(piSessionsDir(piHome(srcDir)), name), []byte(body), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	writeSess(mainFile)
	writeSess(threadFile)
	if err := writePiSessionFileFor(srcDir, "", mainFile); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(piThreadRefDir(srcDir), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(piThreadRefDir(srcDir), threadRefName), []byte(threadFile+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	transfer, skipped, err := ReadPiSessionFiles(srcAgentID)
	if err != nil {
		t.Fatalf("ReadPiSessionFiles: %v", err)
	}
	if len(skipped) != 0 {
		t.Fatalf("unexpected skips: %+v", skipped)
	}
	if transfer == nil || len(transfer.Refs) != 2 || len(transfer.Files) != 2 {
		t.Fatalf("unexpected transfer: %+v", transfer)
	}

	// Stage onto a different target directory and commit.
	dstHome := t.TempDir()
	t.Setenv("KOJO_DATA_DIR", dstHome)
	dstAgentID := "ag_pi_dst"
	dstDir, _ := filepath.Abs(agentDir(dstAgentID))

	commit, rollback, err := StagePiSession(dstAgentID, transfer)
	if err != nil {
		t.Fatalf("StagePiSession: %v", err)
	}
	defer rollback()
	if err := commit(); err != nil {
		t.Fatalf("commit: %v", err)
	}

	gotMain := readPiSessionFileFor(dstDir, "")
	if filepath.Base(gotMain) != mainFile {
		t.Fatalf("main session file = %q, want %q", gotMain, mainFile)
	}
	data, err := os.ReadFile(gotMain)
	if err != nil {
		t.Fatal(err)
	}
	firstLine := strings.SplitN(string(data), "\n", 2)[0]
	var hdr map[string]any
	if err := json.Unmarshal([]byte(firstLine), &hdr); err != nil {
		t.Fatal(err)
	}
	if hdr["cwd"] != dstDir {
		t.Fatalf("rewritten cwd = %q, want %q", hdr["cwd"], dstDir)
	}
	if _, hasParent := hdr["parentSession"]; hasParent {
		t.Fatal("expected parentSession to be cleared on target")
	}
}
