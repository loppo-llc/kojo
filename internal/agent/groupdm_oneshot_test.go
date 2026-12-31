package agent

import (
	"context"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestGroupDMSessionKey_NoCollisionWithWebUIThreads(t *testing.T) {
	kAlice := GroupDMSessionKey("ag_alice", "gd_123")
	kBob := GroupDMSessionKey("ag_bob", "gd_123")
	if kAlice != "ag_alice:groupdm:gd_123" {
		t.Fatalf("key = %q, want ag_alice:groupdm:gd_123", kAlice)
	}
	if kAlice == kBob {
		t.Fatal("distinct agents in the same group must not share a session key")
	}
	if IsWebUIThreadSessionKey(kAlice) {
		t.Fatalf("GroupDMSessionKey %q collided with WebUI thread key parser", kAlice)
	}
	agentID, groupID, ok := ParseGroupDMSessionKey(kAlice)
	if !ok || agentID != "ag_alice" || groupID != "gd_123" {
		t.Fatalf("ParseGroupDMSessionKey(%q) = (%q, %q, %v)", kAlice, agentID, groupID, ok)
	}
	if _, _, ok := ParseGroupDMSessionKey("groupdm:gd_legacy"); ok {
		t.Fatal("legacy WebUI thread key must not parse as GroupDMSessionKey")
	}
}

type groupDMIsolationBackend struct {
	name    string
	onChat  func(ctx context.Context, a *Agent, msg, sys string, opts ChatOptions) (<-chan ChatEvent, error)
}

func (b *groupDMIsolationBackend) Name() string        { return b.name }
func (b *groupDMIsolationBackend) Available() bool     { return true }
func (b *groupDMIsolationBackend) SupportsTools() bool { return true }
func (b *groupDMIsolationBackend) Chat(ctx context.Context, a *Agent, msg, sys string, opts ChatOptions) (<-chan ChatEvent, error) {
	return b.onChat(ctx, a, msg, sys, opts)
}

func TestGroupDMNotification_DoesNotBlockOrPolluteMainChat(t *testing.T) {
	gdm, mgr := setupGroupDMTest(t)
	markGuidesSynced(t)

	mainStarted := make(chan struct{})
	releaseMain := make(chan struct{})
	gdmStarted := make(chan ChatOptions, 2)
	releaseGDM := make(chan struct{})

	var callSeq atomic.Int32
	mgr.backends[ToolClaude] = &groupDMIsolationBackend{
		name: ToolClaude,
		onChat: func(ctx context.Context, a *Agent, msg, sys string, opts ChatOptions) (<-chan ChatEvent, error) {
			ch := make(chan ChatEvent, 4)
			seq := callSeq.Add(1)
			if opts.SessionKey == "" {
				// Main chat turn.
				if seq == 1 {
					go func() {
						close(mainStarted)
						<-releaseMain
						ch <- ChatEvent{Type: "text", Delta: "main-reply-1"}
						ch <- ChatEvent{Type: "done"}
						close(ch)
					}()
				} else {
					go func() {
						ch <- ChatEvent{Type: "text", Delta: "main-reply-2"}
						ch <- ChatEvent{Type: "done"}
						close(ch)
					}()
				}
				return ch, nil
			}
			// Group DM per-room turn.
			gdmStarted <- opts
			go func() {
				<-releaseGDM
				ch <- ChatEvent{Type: "text", Delta: "gdm-internal-thought"}
				ch <- ChatEvent{Type: "done"}
				close(ch)
			}()
			return ch, nil
		},
	}

	g, err := gdm.Create("DevRoom", []string{"ag_alice", "ag_bob"}, 1, "", "")
	if err != nil {
		t.Fatal(err)
	}

	// Part 1: Main chat is busy — Group DM notification must NOT be blocked by it.
	mainEvents, err := mgr.Chat(context.Background(), "ag_alice", "working on main", "user", nil)
	if err != nil {
		t.Fatalf("main Chat 1: %v", err)
	}
	<-mainStarted
	if !mgr.IsBusy("ag_alice") {
		t.Fatal("expected main chat to be busy")
	}

	if _, err := gdm.PostMessage(context.Background(), g.ID, "ag_bob", "hey @Alice check this", "", true); err != nil {
		t.Fatalf("PostMessage: %v", err)
	}

	var gotOpts ChatOptions
	select {
	case gotOpts = <-gdmStarted:
	case <-time.After(3 * time.Second):
		t.Fatal("group DM notification was blocked while main chat was busy")
	}
	wantKey := GroupDMSessionKey("ag_alice", g.ID)
	if gotOpts.SessionKey != wantKey {
		t.Errorf("SessionKey = %q, want %q", gotOpts.SessionKey, wantKey)
	}
	if gotOpts.OneShot {
		t.Errorf("expected OneShot=false for session-key-capable backend")
	}

	// Finish main chat #1 while Group DM turn is STILL running.
	close(releaseMain)
	for range mainEvents {
	}

	// Wait briefly for Manager.Chat's cleanup defer to release the main busy slot.
	busyDeadline := time.Now().Add(2 * time.Second)
	for mgr.IsBusy("ag_alice") && time.Now().Before(busyDeadline) {
		time.Sleep(5 * time.Millisecond)
	}

	// Part 2: Group DM turn is still running — main chat must NOT be busy and must accept a new turn immediately.
	if mgr.IsBusy("ag_alice") {
		t.Fatal("main chat should not report busy while only a group DM turn is in flight")
	}
	mainEvents2, err := mgr.Chat(context.Background(), "ag_alice", "second main message", "user", nil)
	if err != nil {
		t.Fatalf("main Chat 2 rejected while group DM turn running: %v", err)
	}
	for range mainEvents2 {
	}
	busyDeadline2 := time.Now().Add(2 * time.Second)
	for mgr.IsBusy("ag_alice") && time.Now().Before(busyDeadline2) {
		time.Sleep(5 * time.Millisecond)
	}

	// Release Group DM turn and wait for inFlight to clear.
	close(releaseGDM)
	deadline := time.Now().Add(3 * time.Second)
	for time.Now().Before(deadline) {
		gdm.notifyMu.Lock()
		ns := gdm.notify[g.ID+":ag_alice"]
		done := ns != nil && !ns.inFlight
		gdm.notifyMu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Part 3: Main chat transcript must contain ONLY the two user/assistant exchanges,
	// with zero group DM notification or reply content.
	msgs, err := mgr.Messages("ag_alice", 50)
	if err != nil {
		t.Fatalf("Messages: %v", err)
	}
	for _, m := range msgs {
		if strings.Contains(m.Content, "[Group DM:") || strings.Contains(m.Content, "gdm-internal-thought") {
			t.Errorf("main chat transcript polluted with group DM content: %+v", m)
		}
	}
	if len(msgs) != 4 {
		t.Errorf("main chat message count = %d, want 4 (2 user + 2 assistant)", len(msgs))
	}
}

func TestGroupDMNotification_OneShotOptsAndHistory(t *testing.T) {
	gdm, _ := setupGroupDMTest(t)
	g, err := gdm.Create("Design", []string{"ag_alice", "ag_bob"}, 1, "", "")
	if err != nil {
		t.Fatal(err)
	}

	// Seed two prior messages (without triggering notifications).
	if _, err := gdm.PostUserMessage(context.Background(), g.ID, "kickoff topic", nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := gdm.PostMessage(context.Background(), g.ID, "ag_alice", "my prior note", "", false); err != nil {
		t.Fatal(err)
	}

	type captured struct {
		agentID string
		msg     string
		opts    OneShotOpts
	}
	gotCh := make(chan captured, 1)
	gdm.SetOneShotForTesting(func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
		gotCh <- captured{agentID: agentID, msg: userMessage, opts: opts}
		ch := make(chan ChatEvent, 1)
		ch <- ChatEvent{Type: "done"}
		close(ch)
		return ch, nil
	})

	// Trigger notification with a 3rd message from Bob.
	if _, err := gdm.PostMessage(context.Background(), g.ID, "ag_bob", "latest question", "", true); err != nil {
		t.Fatal(err)
	}

	var got captured
	select {
	case got = <-gotCh:
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for notification")
	}

	if got.agentID != "ag_alice" {
		t.Fatalf("agentID = %q, want ag_alice", got.agentID)
	}
	if got.opts.SessionKey != GroupDMSessionKey("ag_alice", g.ID) {
		t.Errorf("SessionKey = %q, want %q", got.opts.SessionKey, GroupDMSessionKey("ag_alice", g.ID))
	}
	if !got.opts.DisableKojoAttachmentInstructions {
		t.Error("expected DisableKojoAttachmentInstructions=true")
	}
	if got.opts.HistorySelfUserID != "ag_alice" {
		t.Errorf("HistorySelfUserID = %q, want ag_alice", got.opts.HistorySelfUserID)
	}
	if !strings.Contains(got.opts.SystemPromptExtra, "isolated per-room session") || !strings.Contains(got.opts.SystemPromptExtra, g.ID) {
		t.Errorf("unexpected SystemPromptExtra: %q", got.opts.SystemPromptExtra)
	}
	if !strings.Contains(got.msg, "latest question") {
		t.Errorf("notification payload missing latest message: %q", got.msg)
	}
	// History must include the 2 prior messages and exclude the pending 3rd message.
	if len(got.opts.History) != 2 {
		t.Fatalf("History len = %d, want 2: %+v", len(got.opts.History), got.opts.History)
	}
	if got.opts.History[0].Text != "kickoff topic" || got.opts.History[1].Text != "my prior note" {
		t.Errorf("History texts = [%q, %q]", got.opts.History[0].Text, got.opts.History[1].Text)
	}
}

func TestGroupDMNotification_SerializesSameRoomAndFlushesMention(t *testing.T) {
	gdm, _ := setupGroupDMTest(t)
	g, err := gdm.Create("Room", []string{"ag_alice", "ag_bob"}, 3600, "", "")
	if err != nil {
		t.Fatal(err)
	}

	var active atomic.Int32
	var maxConcurrent atomic.Int32
	firstStarted := make(chan struct{})
	releaseFirst := make(chan struct{})
	secondDelivered := make(chan string, 1)

	var seq atomic.Int32
	gdm.SetOneShotForTesting(func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
		cur := active.Add(1)
		for {
			prev := maxConcurrent.Load()
			if cur <= prev || maxConcurrent.CompareAndSwap(prev, cur) {
				break
			}
		}
		n := seq.Add(1)
		ch := make(chan ChatEvent, 1)
		if n == 1 {
			close(firstStarted)
			go func() {
				defer active.Add(-1)
				<-releaseFirst
				ch <- ChatEvent{Type: "done"}
				close(ch)
			}()
		} else {
			go func() {
				defer active.Add(-1)
				secondDelivered <- userMessage
				ch <- ChatEvent{Type: "done"}
				close(ch)
			}()
		}
		return ch, nil
	})

	if _, err := gdm.PostMessage(context.Background(), g.ID, "ag_bob", "first msg", "", true); err != nil {
		t.Fatal(err)
	}
	<-firstStarted

	// While turn 1 is still streaming, send an @Alice mention.
	if _, err := gdm.PostMessage(context.Background(), g.ID, "ag_bob", "urgent @Alice follow-up", "", true); err != nil {
		t.Fatal(err)
	}

	// Turn 2 must NOT start while turn 1 is in flight.
	select {
	case msg := <-secondDelivered:
		t.Fatalf("second turn ran concurrently with first turn: %q", msg)
	case <-time.After(100 * time.Millisecond):
	}

	// Finish turn 1 — turn 2 must flush immediately despite 3600s cooldown because it was a mention.
	close(releaseFirst)
	select {
	case msg := <-secondDelivered:
		if !strings.Contains(msg, "urgent @Alice follow-up") {
			t.Errorf("second turn payload = %q", msg)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("mentioned message did not flush immediately after in-flight turn finished")
	}

	if mc := maxConcurrent.Load(); mc != 1 {
		t.Errorf("maxConcurrent for same (group, agent) = %d, want 1", mc)
	}
}

func TestGroupDMNotification_ParallelAcrossRoomsWithIsolatedTriggerHop(t *testing.T) {
	gdm, _ := setupGroupDMTest(t)
	gA, err := gdm.Create("RoomA", []string{"ag_alice", "ag_bob"}, 1, "", "")
	if err != nil {
		t.Fatal(err)
	}
	gB, err := gdm.Create("RoomB", []string{"ag_alice", "ag_bob"}, 1, "", "")
	if err != nil {
		t.Fatal(err)
	}
	gC, err := gdm.Create("RoomC", []string{"ag_alice", "ag_bob"}, 1, "", "")
	if err != nil {
		t.Fatal(err)
	}

	startedA := make(chan struct{})
	startedB := make(chan struct{})
	releaseBoth := make(chan struct{})
	gdm.SetOneShotForTesting(func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
		ch := make(chan ChatEvent, 1)
		switch opts.SessionKey {
		case GroupDMSessionKey("ag_alice", gA.ID):
			close(startedA)
		case GroupDMSessionKey("ag_alice", gB.ID):
			close(startedB)
		}
		go func() {
			<-releaseBoth
			ch <- ChatEvent{Type: "done"}
			close(ch)
		}()
		return ch, nil
	})

	// Seed Bob's post in RoomA at hop=2 (simulating a relayed post) and RoomB at hop=0.
	gdm.notifyMu.Lock()
	gdm.triggerHop[triggerHopKey(gA.ID, "ag_bob")] = triggerHopEntry{hop: 1}
	gdm.notifyMu.Unlock()
	if _, err := gdm.PostMessage(context.Background(), gA.ID, "ag_bob", "from A", "", true); err != nil {
		t.Fatal(err)
	}
	if _, err := gdm.PostMessage(context.Background(), gB.ID, "ag_bob", "from B", "", true); err != nil {
		t.Fatal(err)
	}

	// Both rooms must run concurrently for Alice.
	select {
	case <-startedA:
	case <-time.After(2 * time.Second):
		t.Fatal("RoomA turn did not start")
	}
	select {
	case <-startedB:
	case <-time.After(2 * time.Second):
		t.Fatal("RoomB turn did not run concurrently with RoomA")
	}

	// Wait briefly until both triggerHops are published (setTriggerHop runs right after runOneShot returns).
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		_, okA := gdm.currentTriggerHop(gA.ID, "ag_alice")
		_, okB := gdm.currentTriggerHop(gB.ID, "ag_alice")
		if okA && okB {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	// Alice posts to RoomA (expects hop=3), RoomB (expects hop=1), and unrelated RoomC (expects hop=0).
	msgA, err := gdm.PostMessage(context.Background(), gA.ID, "ag_alice", "reply A", "", false)
	if err != nil {
		t.Fatal(err)
	}
	msgB, err := gdm.PostMessage(context.Background(), gB.ID, "ag_alice", "reply B", "", false)
	if err != nil {
		t.Fatal(err)
	}
	msgC, err := gdm.PostMessage(context.Background(), gC.ID, "ag_alice", "fresh C", "", false)
	if err != nil {
		t.Fatal(err)
	}
	if msgA.Hop != 3 {
		t.Errorf("RoomA reply hop = %d, want 3", msgA.Hop)
	}
	if msgB.Hop != 1 {
		t.Errorf("RoomB reply hop = %d, want 1", msgB.Hop)
	}
	if msgC.Hop != 0 {
		t.Errorf("RoomC unrelated post hop = %d, want 0", msgC.Hop)
	}

	close(releaseBoth)
}

func TestGroupDMSystemNotifications_UseOneShotNotMainChat(t *testing.T) {
	gdm, mgr := setupGroupDMTest(t)

	// Mark Alice's main chat busy — system notifications must still go through ChatOneShot.
	mgr.busyMu.Lock()
	mgr.busy["ag_alice"] = busyEntry{source: BusySourceUser, cancel: func() {}, startedAt: time.Now()}
	mgr.busyMu.Unlock()
	defer func() {
		mgr.busyMu.Lock()
		delete(mgr.busy, "ag_alice")
		mgr.busyMu.Unlock()
	}()

	var mu sync.Mutex
	var events []string
	var keys []string
	doneCh := make(chan struct{}, 10)
	gdm.SetOneShotForTesting(func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
		if agentID == "ag_alice" {
			mu.Lock()
			events = append(events, userMessage)
			keys = append(keys, opts.SessionKey)
			mu.Unlock()
			doneCh <- struct{}{}
		}
		ch := make(chan ChatEvent, 1)
		ch <- ChatEvent{Type: "done"}
		close(ch)
		return ch, nil
	})

	g, err := gdm.CreateWithNotify("Initial", []string{"ag_alice", "ag_bob"}, 1, "", "", true)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gdm.Rename(g.ID, "Renamed", "ag_bob"); err != nil {
		t.Fatal(err)
	}
	if _, err := gdm.AddMember(g.ID, "ag_charlie", "ag_bob"); err != nil {
		t.Fatal(err)
	}
	if err := gdm.Delete(g.ID, true); err != nil {
		t.Fatal(err)
	}

	// Expect 4 notifications to Alice: created, renamed, member added, deleted.
	for i := 0; i < 4; i++ {
		select {
		case <-doneCh:
		case <-time.After(3 * time.Second):
			mu.Lock()
			got := append([]string(nil), events...)
			mu.Unlock()
			t.Fatalf("only received %d/4 system notifications: %v", len(got), got)
		}
	}

	wantKey := GroupDMSessionKey("ag_alice", g.ID)
	mu.Lock()
	defer mu.Unlock()
	for i, k := range keys {
		if k != wantKey {
			t.Errorf("notification %d sessionKey = %q, want %q", i, k, wantKey)
		}
	}
}

func TestGroupDMClearMessages_ForcesFreshSessionOnNextDelivery(t *testing.T) {
	gdm, _ := setupGroupDMTest(t)
	g, err := gdm.Create("Clearable", []string{"ag_alice", "ag_bob"}, 1, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := gdm.PostUserMessage(context.Background(), g.ID, "old message", nil, false); err != nil {
		t.Fatal(err)
	}
	if _, err := gdm.ClearMessages(context.Background(), g.ID); err != nil {
		t.Fatal(err)
	}

	freshCh := make(chan bool, 2)
	gdm.SetOneShotForTesting(func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
		if agentID == "ag_alice" {
			freshCh <- opts.ForceFreshSession
		}
		ch := make(chan ChatEvent, 1)
		ch <- ChatEvent{Type: "done"}
		close(ch)
		return ch, nil
	})

	if _, err := gdm.PostMessage(context.Background(), g.ID, "ag_bob", "fresh start @Alice", "", true); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-freshCh:
		if !got {
			t.Fatal("first notification after ClearMessages must set ForceFreshSession=true")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for first notification")
	}

	// Wait until first delivery clears inFlight, then send another mention.
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		gdm.notifyMu.Lock()
		ns := gdm.notify[g.ID+":ag_alice"]
		done := ns != nil && !ns.inFlight
		gdm.notifyMu.Unlock()
		if done {
			break
		}
		time.Sleep(10 * time.Millisecond)
	}

	if _, err := gdm.PostMessage(context.Background(), g.ID, "ag_bob", "follow up @Alice", "", true); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-freshCh:
		if got {
			t.Fatal("subsequent notification after fresh session succeeded must have ForceFreshSession=false")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for second notification")
	}
}

func TestGroupDMManager_ActiveAgents(t *testing.T) {
	gdm, _ := setupGroupDMTest(t)
	g, err := gdm.Create("ActiveRoom", []string{"ag_alice", "ag_bob"}, 1, "", "")
	if err != nil {
		t.Fatal(err)
	}
	if active := gdm.ActiveAgents(g.ID); len(active) != 0 {
		t.Fatalf("initial activeAgents = %+v, want empty", active)
	}

	started := make(chan struct{})
	release := make(chan struct{})
	gdm.SetOneShotForTesting(func(ctx context.Context, agentID, userMessage string, opts OneShotOpts) (<-chan ChatEvent, error) {
		ch := make(chan ChatEvent, 1)
		close(started)
		go func() {
			<-release
			ch <- ChatEvent{Type: "done"}
			close(ch)
		}()
		return ch, nil
	})

	if _, err := gdm.PostMessage(context.Background(), g.ID, "ag_bob", "ping @Alice", "", true); err != nil {
		t.Fatal(err)
	}
	select {
	case <-started:
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for Alice turn to start")
	}

	active := gdm.ActiveAgents(g.ID)
	if len(active) != 1 || active[0].AgentID != "ag_alice" || active[0].AgentName != "Alice" {
		t.Fatalf("activeAgents while running = %+v, want [Alice]", active)
	}

	close(release)
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if len(gdm.ActiveAgents(g.ID)) == 0 {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("activeAgents did not clear after turn ended: %+v", gdm.ActiveAgents(g.ID))
}
