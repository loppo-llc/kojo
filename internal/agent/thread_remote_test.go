package agent

import (
	"context"
	"errors"
	"testing"
	"time"
)

func seedRemoteHeldAgent(t *testing.T, mgr *Manager, id, name, holder string) {
	t.Helper()
	if err := mgr.store.Upsert(&Agent{ID: id, Name: name, Tool: "claude"}); err != nil {
		t.Fatalf("seed agent %s: %v", id, err)
	}
	if holder == "" {
		return
	}
	now := time.Now().UnixMilli()
	if _, err := mgr.Store().AcquireAgentLock(context.Background(), id, holder, now, int64(time.Hour/time.Millisecond)); err != nil {
		t.Fatalf("acquire lock for %s: %v", id, err)
	}
}

func TestCreateThread_RemoteHeldAgentRequiresHolderRouter(t *testing.T) {
	tm, mgr := setupThreadTest(t)
	seedRemoteHeldAgent(t, mgr, "ag_remote", "Remote", "peer-remote")

	stub := &threadStub{reply: "pong"}
	tm.SetOneShotForTesting(stub.fn)
	if _, err := tm.Create("ag_remote"); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("Create without router err = %v, want ErrAgentNotFound", err)
	}
}

func TestCreateThread_RemoteHeldAgentViaHolderRouter(t *testing.T) {
	tm, mgr := setupThreadTest(t)
	seedRemoteHeldAgent(t, mgr, "ag_remote", "Remote", "peer-remote")
	stub := &threadStub{reply: "pong from holder"}
	tm.SetOneShotRouter(stub.fn)

	th, err := tm.Create("ag_remote")
	if err != nil {
		t.Fatalf("Create: %v", err)
	}
	if th.AgentID != "ag_remote" || th.AgentName != "Remote" {
		t.Fatalf("thread = %+v", th)
	}

	if _, err := tm.PostUserMessage(context.Background(), th.ID, "ping", nil); err != nil {
		t.Fatalf("PostUserMessage: %v", err)
	}
	reply := waitForThreadMessage(t, tm, th.ID, "pong from holder")
	if reply.AgentID != "ag_remote" || reply.AgentName != "Remote" {
		t.Fatalf("reply author = %q/%q, want ag_remote/Remote", reply.AgentID, reply.AgentName)
	}
	if got := stub.lastOpts().SessionKey; got != th.SessionKey {
		t.Fatalf("SessionKey = %q, want %q", got, th.SessionKey)
	}
}

func TestCreateRoom_RemoteHeldAgentStillRejectedInGroupDMs(t *testing.T) {
	gdm, mgr := setupGroupDMTest(t)
	seedRemoteHeldAgent(t, mgr, "ag_remote", "Remote", "peer-remote")

	if _, err := gdm.Create("mixed", []string{"ag_alice", "ag_remote"}, 0, "", ""); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("Create group err = %v, want ErrAgentNotFound", err)
	}
	if _, _, err := gdm.FindOrCreateDM([]string{"ag_alice", "ag_remote"}); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("FindOrCreateDM pair err = %v, want ErrAgentNotFound", err)
	}
}

func TestCreateThread_UnheldOrMissingAgentRejected(t *testing.T) {
	tm, mgr := setupThreadTest(t)
	seedRemoteHeldAgent(t, mgr, "ag_orphan", "Orphan", "")
	tm.SetOneShotRouter((&threadStub{}).fn)

	if _, err := tm.Create("ag_orphan"); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("Create unheld err = %v, want ErrAgentNotFound", err)
	}
	if _, err := tm.Create("ag_missing"); !errors.Is(err, ErrAgentNotFound) {
		t.Fatalf("Create missing err = %v, want ErrAgentNotFound", err)
	}
}

func TestCreateThread_RemoteHeldArchivedAgentRejected(t *testing.T) {
	tm, mgr := setupThreadTest(t)
	if err := mgr.store.Upsert(&Agent{ID: "ag_arch", Name: "Arch", Tool: "claude", Archived: true}); err != nil {
		t.Fatal(err)
	}
	now := time.Now().UnixMilli()
	if _, err := mgr.Store().AcquireAgentLock(context.Background(), "ag_arch", "peer-remote", now, int64(time.Hour/time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	tm.SetOneShotRouter((&threadStub{}).fn)
	if _, err := tm.Create("ag_arch"); !errors.Is(err, ErrAgentArchived) {
		t.Fatalf("Create archived remote err = %v, want ErrAgentArchived", err)
	}
}
