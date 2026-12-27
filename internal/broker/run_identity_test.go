package broker

import (
	"context"
	"errors"
	"path/filepath"
	"testing"

	"github.com/EricBintner/PortAuthority/internal/model"
	"github.com/EricBintner/PortAuthority/internal/store"
)

func newLeasedTestProject(t *testing.T) (*Broker, *store.Store, model.ClaimResponse) {
	t.Helper()
	st, err := store.Open(filepath.Join(t.TempDir(), "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	repo := filepath.Join(t.TempDir(), "my-app")
	mustMkdirAll(t, filepath.Join(repo, ".git"))
	mustWrite(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	if real, err := filepath.EvalSymlinks(repo); err == nil {
		repo = real
	}

	b := New(st, &fakeScanner{})
	claim, err := b.Claim(context.Background(), model.ClaimRequest{ProjectPath: repo, Services: []string{"web"}})
	if err != nil {
		t.Fatalf("Claim: %v", err)
	}
	return b, st, claim
}

// A managed_runs row carried over from a v0.1 database has no recorded process
// start time, so nothing proves its PID is still the process `run` started.
func TestStopProjectNeverSignalsRunWithoutRecordedStartTime(t *testing.T) {
	b, st, claim := newLeasedTestProject(t)
	recycled := startSleepProc(t)

	if err := st.RecordRun(model.ManagedRun{
		ID:        "legacy-run",
		LeaseID:   claim.LeaseID,
		SlotName:  "web",
		Port:      claim.Slots["web"],
		PID:       recycled.Process.Pid,
		PGID:      recycled.Process.Pid,
		Command:   "old-server",
		StartedAt: "2026-12-24T00:00:00Z",
	}); err != nil {
		t.Fatalf("RecordRun: %v", err)
	}

	resp, err := b.StopProject(context.Background(), model.StopRequest{LeaseID: claim.LeaseID, Signal: "SIGKILL"})
	if err != nil {
		t.Fatalf("StopProject: %v", err)
	}
	if len(resp.Stopped) != 0 {
		t.Fatalf("expected nothing stopped, got %+v", resp.Stopped)
	}
	if !isProcessAlive(recycled.Process.Pid) {
		t.Fatalf("process behind an unverifiable run row MUST NOT be signaled")
	}
	runs, err := st.ListRuns(claim.LeaseID)
	if err != nil || len(runs) != 0 {
		t.Fatalf("expected unverifiable run row purged, got err=%v runs=%+v", err, runs)
	}
}

// If the OS lookup itself fails (ps timing out under load), the run may well be
// alive: keep the row, but do not signal on an unverified identity.
func TestRunRowSurvivesTransientStartTimeLookupFailure(t *testing.T) {
	b, st, claim := newLeasedTestProject(t)
	proc := startSleepProc(t)

	if err := b.RegisterRun(model.ManagedRun{
		ID:       "live-run",
		LeaseID:  claim.LeaseID,
		SlotName: "web",
		Port:     claim.Slots["web"],
		PID:      proc.Process.Pid,
		PGID:     proc.Process.Pid,
		Command:  "server",
	}); err != nil {
		t.Fatalf("RegisterRun: %v", err)
	}

	orig := procStartTime
	procStartTime = func(int) (string, error) { return "", errors.New("ps timed out") }
	t.Cleanup(func() { procStartTime = orig })

	if purged := b.PurgeStaleRuns(); purged != 0 {
		t.Fatalf("expected no rows purged on a transient lookup failure, got %d", purged)
	}
	resp, err := b.StopProject(context.Background(), model.StopRequest{LeaseID: claim.LeaseID, Signal: "SIGKILL"})
	if err != nil {
		t.Fatalf("StopProject: %v", err)
	}
	if len(resp.Stopped) != 0 {
		t.Fatalf("expected nothing stopped while identity is unverified, got %+v", resp.Stopped)
	}
	if !isProcessAlive(proc.Process.Pid) {
		t.Fatalf("process MUST NOT be signaled while its identity cannot be verified")
	}
	runs, err := st.ListRuns(claim.LeaseID)
	if err != nil || len(runs) != 1 {
		t.Fatalf("expected run row kept, got err=%v runs=%+v", err, runs)
	}
}

// A lease created by v0.1 can hold a slot on a port the allocator now denies
// (4190 is browser-blocked). Claiming again must move it inside the block.
func TestAssignSlotsRehomesLegacySlotOnDeniedPort(t *testing.T) {
	legacy := []model.PortSlot{
		{Name: "web", Offset: 0, Port: 4190},
		{Name: "api", Offset: 1, Port: 4191},
	}
	slots := assignSlots(4190, 10, legacy, []string{"web", "api"})

	got := map[string]int{}
	for _, sl := range slots {
		got[sl.Name] = sl.Port
		if sl.Port != 4190+sl.Offset {
			t.Fatalf("slot %s has port %d inconsistent with offset %d", sl.Name, sl.Port, sl.Offset)
		}
	}
	if len(slots) != 2 {
		t.Fatalf("expected 2 slots, got %+v", slots)
	}
	if got["web"] == 4190 || IsDeniedPort(got["web"]) {
		t.Fatalf("web slot still on denied port: %+v", slots)
	}
	if got["web"] < 4190 || got["web"] > 4199 || got["web"] == got["api"] {
		t.Fatalf("web slot must move to a free port inside the block, got %+v", slots)
	}
	if got["api"] != 4191 {
		t.Fatalf("api slot must not move, got %+v", slots)
	}
}

func TestAssignSlotsKeepsPinnedSlotOnDeniedPort(t *testing.T) {
	legacy := []model.PortSlot{{Name: "web", Offset: 0, Port: 4200, Pinned: true}}
	slots := assignSlots(4200, 10, legacy, []string{"web"})
	if len(slots) != 1 || slots[0].Port != 4200 || !slots[0].Pinned {
		t.Fatalf("a slot the user pinned must stay where it is, got %+v", slots)
	}
}
