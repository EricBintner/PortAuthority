package broker

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EricBintner/PortAuthority/internal/model"
	"github.com/EricBintner/PortAuthority/internal/procstart"
	"github.com/EricBintner/PortAuthority/internal/store"
)

type fakeScanner struct {
	mu        sync.Mutex
	listeners []model.LiveListener
	calls     atomic.Int64
}

func (f *fakeScanner) Scan(ctx context.Context) ([]model.LiveListener, error) {
	f.calls.Add(1)
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]model.LiveListener, len(f.listeners))
	copy(out, f.listeners)
	return out, nil
}

func (f *fakeScanner) setListeners(listeners []model.LiveListener) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.listeners = listeners
}

func setupGitRepoAndWorktree(t *testing.T) (repoA, wtA, repoB string) {
	t.Helper()
	root := t.TempDir()
	repoA = filepath.Join(root, "checkout-app")
	wtA = filepath.Join(root, "checkout-app-stripe")
	repoB = filepath.Join(root, "billing-api")

	// Repo A primary
	wtGitDir := filepath.Join(repoA, ".git", "worktrees", "checkout-app-stripe")
	mustMkdirAll(t, wtGitDir)
	mustWrite(t, filepath.Join(repoA, ".git", "HEAD"), "ref: refs/heads/main\n")
	mustWrite(t, filepath.Join(wtGitDir, "commondir"), "../..\n")
	mustWrite(t, filepath.Join(wtGitDir, "HEAD"), "ref: refs/heads/feat/stripe\n")

	// Linked worktree A
	mustMkdirAll(t, wtA)
	mustWrite(t, filepath.Join(wtA, ".git"), "gitdir: "+wtGitDir+"\n")

	// Repo B primary
	mustMkdirAll(t, filepath.Join(repoB, ".git"))
	mustWrite(t, filepath.Join(repoB, ".git", "HEAD"), "ref: refs/heads/main\n")
	return repoA, wtA, repoB
}

func createLinkedWorktree(t *testing.T, repoDir, wtDir, wtName, branch string) {
	t.Helper()
	wtGitDir := filepath.Join(repoDir, ".git", "worktrees", wtName)
	mustMkdirAll(t, wtGitDir)
	mustWrite(t, filepath.Join(wtGitDir, "commondir"), "../..\n")
	mustWrite(t, filepath.Join(wtGitDir, "HEAD"), "ref: refs/heads/"+branch+"\n")
	mustMkdirAll(t, wtDir)
	mustWrite(t, filepath.Join(wtDir, ".git"), "gitdir: "+wtGitDir+"\n")
}

func TestBrokerContiguousAllocationAndPersistence(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "registry.db")
	st, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	sc := &fakeScanner{}
	b := New(st, sc)
	ctx := context.Background()

	repoA, wtA, repoB := setupGitRepoAndWorktree(t)

	writeTrue := true
	claimA, err := b.Claim(ctx, model.ClaimRequest{
		ProjectPath:    repoA,
		Services:       []string{"web", "api", "db"},
		AgentName:      "claude-code",
		WriteContracts: &writeTrue,
	})
	if err != nil {
		t.Fatalf("Claim repoA: %v", err)
	}
	if claimA.RangeStart != 4100 || claimA.RangeEnd != 4109 {
		t.Fatalf("expected 4100-4109 for repoA, got %d-%d", claimA.RangeStart, claimA.RangeEnd)
	}
	if claimA.Slots["web"] != 4100 || claimA.Slots["api"] != 4101 || claimA.Slots["db"] != 4102 {
		t.Fatalf("unexpected slots for repoA: %+v", claimA.Slots)
	}
	if len(claimA.ContractFilesWritten) != 2 {
		t.Fatalf("expected 2 contract files written, got %+v", claimA.ContractFilesWritten)
	}
	envBytes, err := os.ReadFile(filepath.Join(repoA, ".env.ports"))
	if err != nil || !strings.Contains(string(envBytes), "PORT=4100") {
		t.Fatalf("expected .env.ports with PORT=4100, got err=%v content=%q", err, string(envBytes))
	}

	claimWT, err := b.Claim(ctx, model.ClaimRequest{
		ProjectPath: wtA,
		Services:    []string{"web", "api"},
	})
	if err != nil {
		t.Fatalf("Claim wtA: %v", err)
	}
	if claimWT.LeaseType != model.LeaseTypeWorktree || claimWT.ParentLeaseID != claimA.LeaseID {
		t.Fatalf("expected linked worktree lease, got %+v", claimWT)
	}
	if claimWT.RangeStart != 4110 || claimWT.RangeEnd != 4119 {
		t.Fatalf("expected 4110-4119 for wtA, got %d-%d", claimWT.RangeStart, claimWT.RangeEnd)
	}

	claimB, err := b.Claim(ctx, model.ClaimRequest{
		ProjectPath: repoB,
		Services:    []string{"api", "test"},
	})
	if err != nil {
		t.Fatalf("Claim repoB: %v", err)
	}
	if claimB.RangeStart != 4120 || claimB.RangeEnd != 4129 {
		t.Fatalf("expected 4120-4129 for repoB, got %d-%d", claimB.RangeStart, claimB.RangeEnd)
	}
	if claimB.Slots["api"] != 4121 || claimB.Slots["test"] != 4129 {
		t.Fatalf("expected deterministic offsets api=4121 test=4129, got %+v", claimB.Slots)
	}

	// Idempotent re-claim returns exact same range.
	againA, err := b.Claim(ctx, model.ClaimRequest{ProjectPath: repoA, Services: []string{"web", "worker"}})
	if err != nil {
		t.Fatalf("re-claim repoA: %v", err)
	}
	if againA.Status != "existing" || againA.RangeStart != 4100 || againA.Slots["worker"] != 4104 {
		t.Fatalf("unexpected re-claim result: %+v", againA)
	}

	// Close & reopen DB -> reservations survive restart.
	_ = st.Close()
	st2, err := store.Open(dbPath)
	if err != nil {
		t.Fatalf("reopen store: %v", err)
	}
	defer st2.Close()
	b2 := New(st2, sc)
	inspect, err := b2.InspectPort(ctx, 4100)
	if err != nil {
		t.Fatalf("InspectPort(4100): %v", err)
	}
	if inspect.Status != "reserved" || inspect.Owner == nil || inspect.Owner.LeaseID != claimA.LeaseID {
		t.Fatalf("expected offline reservation for 4100 owned by repoA, got %+v", inspect)
	}
	contested, err := b2.InspectPort(ctx, 3000)
	if err != nil {
		t.Fatalf("InspectPort(3000): %v", err)
	}
	if contested.Policy != model.PortPolicyContested || contested.Status != "contested" {
		t.Fatalf("expected contested policy for 3000, got %+v", contested)
	}
}

func TestBrokerSkipsLiveListenersOnAllocate(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sc := &fakeScanner{
		listeners: []model.LiveListener{
			{Port: 4103, PID: 9999, Command: "mystery"},
		},
	}
	b := New(st, sc)
	repo := filepath.Join(t.TempDir(), "app")
	mustMkdirAll(t, filepath.Join(repo, ".git"))

	res, err := b.Claim(context.Background(), model.ClaimRequest{ProjectPath: repo})
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if res.RangeStart != 4110 {
		t.Fatalf("expected allocator to skip occupied block 4100-4109 and assign 4110, got %d", res.RangeStart)
	}
}

func TestConcurrentClaimsNeverOverlap(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	b := New(st, &fakeScanner{})

	root := t.TempDir()
	const count = 16
	repos := make([]string, count)
	for i := 0; i < count; i++ {
		repos[i] = filepath.Join(root, fmt.Sprintf("proj-%02d", i))
		mustMkdirAll(t, filepath.Join(repos[i], ".git"))
	}

	var wg sync.WaitGroup
	results := make([]model.ClaimResponse, count)
	errs := make([]error, count)
	for i := 0; i < count; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = b.Claim(context.Background(), model.ClaimRequest{ProjectPath: repos[idx]})
		}(i)
	}
	wg.Wait()

	seenStarts := map[int]string{}
	for i := 0; i < count; i++ {
		if errs[i] != nil {
			t.Fatalf("concurrent Claim(%d) failed: %v", i, errs[i])
		}
		if prev, dup := seenStarts[results[i].RangeStart]; dup {
			t.Fatalf("range collision on %d between %s and %s", results[i].RangeStart, prev, results[i].LeaseID)
		}
		seenStarts[results[i].RangeStart] = results[i].LeaseID
	}
	if len(seenStarts) != count {
		t.Fatalf("expected %d unique ranges, got %d", count, len(seenStarts))
	}
}

func TestClaimNonExistentPathFails(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	b := New(st, &fakeScanner{})

	missing := filepath.Join(t.TempDir(), "does-not-exist")
	if _, err := b.Claim(context.Background(), model.ClaimRequest{ProjectPath: missing}); err == nil {
		t.Fatalf("expected error for non-existent project_path")
	}
}

func TestClaimV2Q2LiveAndReserved(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	root := t.TempDir()
	repo := filepath.Join(root, "demo-app")
	mustMkdirAll(t, filepath.Join(repo, ".git"))
	mustWrite(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		realRepo = repo
	}

	sc := &fakeScanner{
		listeners: []model.LiveListener{
			{
				Port:                5174,
				PID:                 4242,
				Command:             "node",
				Framework:           "vite",
				CWD:                 realRepo,
				InferredProjectPath: realRepo,
				InferredProjectName: "demo-app",
			},
		},
	}
	b := New(st, sc)
	ctx := context.Background()

	// Scenario 1: requesting ONLY "web" while Vite is already live on :5174 -> NO lease created!
	respOnlyLive, err := b.ClaimV2(ctx, model.ClaimRequest{
		ProjectPath: realRepo,
		Services:    []string{"web"},
		AgentName:   "claude-code",
	})
	if err != nil {
		t.Fatalf("ClaimV2 web only: %v", err)
	}
	if respOnlyLive.LeaseID != "" {
		t.Fatalf("expected no lease ID when all requested slots are live, got %q", respOnlyLive.LeaseID)
	}
	if respOnlyLive.Ports["web"].Port != 5174 || respOnlyLive.Ports["web"].State != "running" || respOnlyLive.Ports["web"].URL != "http://localhost:5174" {
		t.Fatalf("unexpected web slot entry: %+v", respOnlyLive.Ports["web"])
	}
	leases, err := st.ListLeases()
	if err != nil || len(leases) != 0 {
		t.Fatalf("expected ZERO rows in projects table, got err=%v len=%d", err, len(leases))
	}

	// Scenario 2: requesting "web,api" while Vite is live on :5174 -> allocates block, merges live web + reserved api.
	respMixed, err := b.ClaimV2(ctx, model.ClaimRequest{
		ProjectPath: realRepo,
		Services:    []string{"web", "api"},
		AgentName:   "claude-code",
	})
	if err != nil {
		t.Fatalf("ClaimV2 web,api: %v", err)
	}
	if respMixed.LeaseID == "" {
		t.Fatalf("expected lease ID when api is not yet live")
	}
	if respMixed.Ports["web"].Port != 5174 || respMixed.Ports["web"].State != "running" {
		t.Fatalf("expected web running on 5174, got %+v", respMixed.Ports["web"])
	}
	if respMixed.Ports["api"].State != "reserved" || respMixed.Ports["api"].Port < 4100 || respMixed.Ports["api"].Port > 4999 {
		t.Fatalf("expected api reserved inside pool, got %+v", respMixed.Ports["api"])
	}
	if !strings.Contains(respMixed.Note, "5174") || !strings.Contains(respMixed.Note, "api") {
		t.Fatalf("expected concise note mentioning live 5174 and api, got %q", respMixed.Note)
	}

	// Verify origin is "agent".
	lease, err := st.GetLease(respMixed.LeaseID)
	if err != nil || lease.Origin != model.LeaseOriginAgent {
		t.Fatalf("expected agent origin on ClaimV2 lease, got err=%v origin=%q", err, lease.Origin)
	}
}

func TestEagerReclaim200WorktreeChurnAndRetentionRules(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sc := &fakeScanner{}
	b := New(st, sc)
	ctx := context.Background()

	root := t.TempDir()
	primary := filepath.Join(root, "mono")
	mustMkdirAll(t, filepath.Join(primary, ".git"))
	mustWrite(t, filepath.Join(primary, ".git", "HEAD"), "ref: refs/heads/main\n")

	// Churn 200 linked worktrees in batches of 50 (well within the 82 clean blocks of 4100-4999).
	total := 0
	for batch := 0; batch < 4; batch++ {
		var wtPaths []string
		for i := 0; i < 50; i++ {
			idx := batch*50 + i
			wtName := fmt.Sprintf("wt-%03d", idx)
			wtDir := filepath.Join(root, wtName)
			createLinkedWorktree(t, primary, wtDir, wtName, fmt.Sprintf("feat/%03d", idx))
			wtPaths = append(wtPaths, wtDir)
			if _, err := b.Claim(ctx, model.ClaimRequest{ProjectPath: wtDir, Actor: "agent"}); err != nil {
				t.Fatalf("Claim %s failed: %v", wtName, err)
			}
			total++
		}
		for _, p := range wtPaths {
			if err := os.RemoveAll(p); err != nil {
				t.Fatalf("RemoveAll %s: %v", p, err)
			}
		}
		if err := b.RefreshListeners(ctx); err != nil {
			t.Fatalf("RefreshListeners batch %d: %v", batch, err)
		}
		snap, err := b.Snapshot(ctx, false, false)
		if err != nil {
			t.Fatalf("Snapshot batch %d: %v", batch, err)
		}
		if snap.Pool.UsedBlocks != 0 {
			t.Fatalf("batch %d: expected pool UsedBlocks=0 after eager reclaim, got %d", batch, snap.Pool.UsedBlocks)
		}
	}
	if total != 200 {
		t.Fatalf("expected 200 churned worktrees, got %d", total)
	}

	// Verify 14-day idle TTL rules: agent reclaimed, user preserved, locked preserved.
	oldTS := time.Now().UTC().Add(-15 * 24 * time.Hour).Format(time.RFC3339)
	agentRepo := filepath.Join(root, "agent-old")
	userRepo := filepath.Join(root, "user-old")
	lockedRepo := filepath.Join(root, "agent-locked-old")
	for _, r := range []string{agentRepo, userRepo, lockedRepo} {
		mustMkdirAll(t, filepath.Join(r, ".git"))
		mustWrite(t, filepath.Join(r, ".git", "HEAD"), "ref: refs/heads/main\n")
	}

	agentClaim, _ := b.Claim(ctx, model.ClaimRequest{ProjectPath: agentRepo, Actor: "agent"})
	userClaim, _ := b.Claim(ctx, model.ClaimRequest{ProjectPath: userRepo, Actor: "cli"})
	lockedClaim, _ := b.Claim(ctx, model.ClaimRequest{ProjectPath: lockedRepo, Actor: "agent"})
	_, _ = b.SetLocked(lockedClaim.LeaseID, true)

	for _, id := range []string{agentClaim.LeaseID, userClaim.LeaseID, lockedClaim.LeaseID} {
		l, err := st.GetLease(id)
		if err != nil {
			t.Fatalf("GetLease %s: %v", id, err)
		}
		l.LastActiveAt = oldTS
		l.LastBoundAt = oldTS
		if err := st.UpsertLease(l); err != nil {
			t.Fatalf("UpsertLease %s: %v", id, err)
		}
	}

	if err := b.RefreshListeners(ctx); err != nil {
		t.Fatalf("RefreshListeners TTL: %v", err)
	}
	if _, err := st.GetLease(agentClaim.LeaseID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("expected stale agent lease to be reclaimed, got err=%v", err)
	}
	if _, err := st.GetLease(userClaim.LeaseID); err != nil {
		t.Fatalf("expected user lease to be preserved, got err=%v", err)
	}
	if _, err := st.GetLease(lockedClaim.LeaseID); err != nil {
		t.Fatalf("expected locked agent lease to be preserved, got err=%v", err)
	}
}

func startSleepProc(t *testing.T) *exec.Cmd {
	t.Helper()
	cmd := exec.Command("sleep", "60")
	if err := cmd.Start(); err != nil {
		t.Fatalf("start sleep: %v", err)
	}
	t.Cleanup(func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
			_, _ = cmd.Process.Wait()
		}
	})
	return cmd
}

func isProcessAlive(pid int) bool {
	_, err := procstart.StartTime(pid)
	return err == nil
}

func TestStopProjectOwnershipScopedAndVerifiedRuns(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	root := t.TempDir()
	repo := filepath.Join(root, "my-app")
	mustMkdirAll(t, filepath.Join(repo, ".git"))
	mustWrite(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		realRepo = repo
	}

	procOwned := startSleepProc(t)
	procUnknown := startSleepProc(t)
	procRecycled := startSleepProc(t)

	sc := &fakeScanner{}
	b := New(st, sc)
	ctx := context.Background()

	claim, err := b.Claim(ctx, model.ClaimRequest{ProjectPath: realRepo, Services: []string{"web", "api"}})
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	if claim.RangeStart != 4100 || claim.RangeEnd != 4109 {
		t.Fatalf("expected 4100-4109, got %d-%d", claim.RangeStart, claim.RangeEnd)
	}

	// Now simulate an owned Vite listener outside the block (:5174) and an
	// unrelated unknown-cwd listener inside the leased block (:4100).
	sc.setListeners([]model.LiveListener{
		{
			Port:                5174,
			PID:                 procOwned.Process.Pid,
			Command:             "node",
			Framework:           "vite",
			CWD:                 realRepo,
			InferredProjectPath: realRepo,
			InferredProjectName: "my-app",
		},
		{
			Port:    4100,
			PID:     procUnknown.Process.Pid,
			Command: "launchd-helper",
			CWD:     "/",
		},
	})

	// Register a stale managed_run pointing at procRecycled with mismatched ProcStartedAt.
	if err := b.RegisterRun(model.ManagedRun{
		ID:            "stale-run-1",
		LeaseID:       claim.LeaseID,
		SlotName:      "api",
		Port:          4101,
		PID:           procRecycled.Process.Pid,
		PGID:          0,
		Command:       "old-server",
		ProcStartedAt: "Mon Jan  1 00:00:00 2024",
	}); err != nil {
		t.Fatalf("RegisterRun: %v", err)
	}

	stopResp, err := b.StopProject(ctx, model.StopRequest{ProjectPath: realRepo, Signal: "SIGKILL"})
	if err != nil {
		t.Fatalf("StopProject: %v", err)
	}

	// procOwned (:5174) must have been stopped.
	if len(stopResp.Stopped) != 1 || stopResp.Stopped[0].Port != 5174 || stopResp.Stopped[0].PID != procOwned.Process.Pid {
		t.Fatalf("expected only owned :5174 stopped, got %+v", stopResp.Stopped)
	}
	// procUnknown (:4100) must be skipped and NOT signaled.
	if len(stopResp.SkippedForeign) != 1 || stopResp.SkippedForeign[0].Port != 4100 || !strings.Contains(stopResp.SkippedForeign[0].Reason, "unknown cwd") {
		t.Fatalf("expected :4100 in SkippedForeign with unknown cwd reason, got %+v", stopResp.SkippedForeign)
	}
	if !isProcessAlive(procUnknown.Process.Pid) {
		t.Fatalf("procUnknown MUST NOT be signaled")
	}
	// procRecycled must NOT be signaled and its stale row must be purged.
	if !isProcessAlive(procRecycled.Process.Pid) {
		t.Fatalf("procRecycled MUST NOT be signaled when ProcStartedAt mismatches")
	}
	runs, err := st.ListRuns(claim.LeaseID)
	if err != nil || len(runs) != 0 {
		t.Fatalf("expected stale run row purged, got err=%v runs=%+v", err, runs)
	}

	// Also verify StopProject works on an observed-only project (no lease row).
	obsRepo := filepath.Join(root, "obs-only")
	mustMkdirAll(t, filepath.Join(obsRepo, ".git"))
	mustWrite(t, filepath.Join(obsRepo, ".git", "HEAD"), "ref: refs/heads/main\n")
	realObs, _ := filepath.EvalSymlinks(obsRepo)
	if realObs == "" {
		realObs = obsRepo
	}
	procObs := startSleepProc(t)
	sc.setListeners([]model.LiveListener{
		{
			Port:                5180,
			PID:                 procObs.Process.Pid,
			Command:             "node",
			Framework:           "vite",
			CWD:                 realObs,
			InferredProjectPath: realObs,
			InferredProjectName: "obs-only",
		},
	})
	obsStop, err := b.StopProject(ctx, model.StopRequest{ProjectPath: realObs, Signal: "SIGKILL"})
	if err != nil {
		t.Fatalf("StopProject observed-only: %v", err)
	}
	if len(obsStop.Stopped) != 1 || obsStop.Stopped[0].Port != 5180 {
		t.Fatalf("expected observed-only :5180 stopped, got %+v", obsStop.Stopped)
	}
}

func TestObservedStopProjectEphemeralPortGuard(t *testing.T) {
	if Version != "0.2.0" {
		t.Fatalf("broker.Version = %q, want 0.2.0", Version)
	}

	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	root := t.TempDir()
	repo := filepath.Join(root, "obs-ephem")
	mustMkdirAll(t, filepath.Join(repo, ".git"))
	mustWrite(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	realRepo, err := filepath.EvalSymlinks(repo)
	if err != nil {
		realRepo = repo
	}

	procWeb := startSleepProc(t)
	procLowGeneric := startSleepProc(t)
	procEphemeral := startSleepProc(t)

	sc := &fakeScanner{
		listeners: []model.LiveListener{
			{
				Port:                5181,
				PID:                 procWeb.Process.Pid,
				Command:             "node",
				Framework:           "vite",
				CWD:                 realRepo,
				InferredProjectPath: realRepo,
				InferredProjectName: "obs-ephem",
			},
			{
				Port:                48000,
				PID:                 procLowGeneric.Process.Pid,
				Command:             "helper",
				Framework:           "helper",
				CWD:                 realRepo,
				InferredProjectPath: realRepo,
				InferredProjectName: "obs-ephem",
			},
			{
				Port:                57581,
				PID:                 procEphemeral.Process.Pid,
				Command:             "node",
				Framework:           "node",
				CWD:                 realRepo,
				InferredProjectPath: realRepo,
				InferredProjectName: "obs-ephem",
			},
		},
	}
	b := New(st, sc)
	ctx := context.Background()

	// Project-wide stop on observed repo must skip ephemeral port-57581 (>=49152),
	// while stopping :5181 (web) and :48000 (<49152).
	resp, err := b.StopProject(ctx, model.StopRequest{ProjectPath: realRepo, Signal: "SIGKILL"})
	if err != nil {
		t.Fatalf("StopProject project-wide: %v", err)
	}
	stoppedPorts := map[int]bool{}
	for _, s := range resp.Stopped {
		stoppedPorts[s.Port] = true
	}
	if !stoppedPorts[5181] || !stoppedPorts[48000] || stoppedPorts[57581] {
		t.Fatalf("unexpected stopped targets on observed project-wide stop: %+v", resp.Stopped)
	}
	if !isProcessAlive(procEphemeral.Process.Pid) {
		t.Fatalf("ephemeral listener :57581 MUST remain alive on project-wide observed stop")
	}

	// Explicit --slot port-57581 MUST stop it.
	explicitResp, err := b.StopProject(ctx, model.StopRequest{
		ProjectPath: realRepo,
		Slot:        "port-57581",
		Signal:      "SIGKILL",
	})
	if err != nil {
		t.Fatalf("StopProject explicit slot port-57581: %v", err)
	}
	if len(explicitResp.Stopped) != 1 || explicitResp.Stopped[0].Port != 57581 {
		t.Fatalf("expected explicit port-57581 stopped, got %+v", explicitResp.Stopped)
	}
}

func TestDenylistNeverAllocated(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	b := New(st, &fakeScanner{})
	ctx := context.Background()

	denied := map[int]bool{
		4173: true, 4190: true, 4200: true, 4222: true,
		4317: true, 4318: true, 4321: true, 4444: true, 4566: true,
	}

	root := t.TempDir()
	allocated := 0
	for i := 0; i < 100; i++ {
		repo := filepath.Join(root, fmt.Sprintf("p-%03d", i))
		mustMkdirAll(t, filepath.Join(repo, ".git"))
		resp, err := b.Claim(ctx, model.ClaimRequest{
			ProjectPath: repo,
			Services:    []string{"web", "api", "db", "cache", "worker", "debug", "test"},
		})
		if errors.Is(err, ErrPoolExhausted) {
			break
		}
		if err != nil {
			t.Fatalf("Claim %d: %v", i, err)
		}
		allocated++
		for p := resp.RangeStart; p <= resp.RangeEnd; p++ {
			if IsDeniedPort(p) || denied[p] {
				t.Fatalf("allocated block %d-%d contains denied port %d", resp.RangeStart, resp.RangeEnd, p)
			}
		}
		for name, p := range resp.Slots {
			if IsDeniedPort(p) || denied[p] {
				t.Fatalf("allocated slot %s=%d is denied", name, p)
			}
		}
	}
	if allocated != 82 {
		t.Fatalf("expected 82 clean blocks in 4100-4999 (90 minus 8 denied blocks), got %d", allocated)
	}

	// Verify assignSlots also skips denied ports defensively.
	slots := assignSlots(4190, 10, nil, []string{"web", "api"})
	for _, sl := range slots {
		if sl.Port == 4190 || IsDeniedPort(sl.Port) {
			t.Fatalf("assignSlots assigned denied port %d for slot %s", sl.Port, sl.Name)
		}
	}
}

func TestFreshListenersWarmCacheAndFailOpenEvent(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()
	sc := &fakeScanner{
		listeners: []model.LiveListener{{Port: 5173, PID: 1234, Command: "node"}},
	}
	b := New(st, sc)
	ctx := context.Background()

	if _, err := b.FreshListeners(ctx, 2*time.Second); err != nil {
		t.Fatalf("first FreshListeners: %v", err)
	}
	if got := sc.calls.Load(); got != 1 {
		t.Fatalf("expected 1 scan call, got %d", got)
	}
	// Second call within maxAge must hit cache without calling Scan again.
	listeners, err := b.FreshListeners(ctx, 2*time.Second)
	if err != nil {
		t.Fatalf("second FreshListeners: %v", err)
	}
	if got := sc.calls.Load(); got != 1 {
		t.Fatalf("expected cached FreshListeners not to re-scan, got %d calls", got)
	}
	if len(listeners) != 1 || listeners[0].Port != 5173 {
		t.Fatalf("unexpected cached listeners: %+v", listeners)
	}
	// Zero maxAge forces a fresh scan.
	if _, err := b.FreshListeners(ctx, 0); err != nil {
		t.Fatalf("third FreshListeners: %v", err)
	}
	if got := sc.calls.Load(); got != 2 {
		t.Fatalf("expected 2 scan calls after expired maxAge, got %d", got)
	}

	b.RecordGuardFailOpen("claude-code", "kill 123", "timeout")
	events, err := st.ListEvents(10)
	if err != nil || len(events) == 0 || events[0].Kind != model.EventGuardFailOpen {
		t.Fatalf("expected GUARD_FAIL_OPEN event, got err=%v events=%+v", err, events)
	}
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
}

func mustWrite(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
