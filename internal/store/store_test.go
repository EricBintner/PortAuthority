package store

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/EricBintner/PortAuthority/internal/model"
)

func TestStorePersistenceAndSlots(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "registry.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}

	now := time.Now().UTC().Format(time.RFC3339)
	lease := model.ProjectLease{
		ID:           "checkout-app:a1b2c3",
		Name:         "checkout-app",
		RepoRoot:     "/tmp/checkout-app",
		WorktreePath: "/tmp/checkout-app",
		Branch:       "main",
		LeaseType:    model.LeaseTypePrimary,
		RangeStart:   4100,
		RangeEnd:     4109,
		RangeSize:    10,
		Slots: []model.PortSlot{
			{Name: "web", Offset: 0, Port: 4100},
			{Name: "api", Offset: 1, Port: 4101},
		},
		Locked:       true,
		CreatedAt:    now,
		LastActiveAt: now,
	}
	if err := s.UpsertLease(lease); err != nil {
		t.Fatalf("UpsertLease: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	// Reopen and verify durability.
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen: %v", err)
	}
	defer s2.Close()

	got, err := s2.GetLease(lease.ID)
	if err != nil {
		t.Fatalf("GetLease: %v", err)
	}
	if got.RangeStart != 4100 || got.RangeEnd != 4109 || !got.Locked || len(got.Slots) != 2 {
		t.Fatalf("unexpected lease after reopen: %+v", got)
	}

	// Contested defaults seeded.
	pp, err := s2.ListProtectedPorts()
	if err != nil {
		t.Fatalf("ListProtectedPorts: %v", err)
	}
	if len(pp) == 0 {
		t.Fatalf("expected seeded protected_ports")
	}

	// Atomic slot update replaces old slots cleanly.
	got.Slots = append(got.Slots, model.PortSlot{Name: "db", Offset: 2, Port: 4102})
	if err := s2.UpsertLease(got); err != nil {
		t.Fatalf("UpsertLease update: %v", err)
	}
	updated, err := s2.GetLease(lease.ID)
	if err != nil {
		t.Fatalf("GetLease updated: %v", err)
	}
	if len(updated.Slots) != 3 || updated.Slots[2].Port != 4102 {
		t.Fatalf("expected 3 slots with db=4102, got %+v", updated.Slots)
	}
}

func TestStoreEventCap(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "events.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	for i := 0; i < maxEvents+25; i++ {
		err := s.AppendEvent(model.HandshakeEvent{
			ID:        fmt.Sprintf("ev-%d", i),
			Timestamp: time.Now().UTC().Format(time.RFC3339),
			Kind:      model.EventPortInspected,
			Actor:     "daemon",
			Summary:   fmt.Sprintf("event %d", i),
		})
		if err != nil {
			t.Fatalf("AppendEvent(%d): %v", i, err)
		}
	}
	var count int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM handshake_events`).Scan(&count); err != nil {
		t.Fatalf("count: %v", err)
	}
	if count != maxEvents {
		t.Fatalf("expected event table capped at %d, got %d", maxEvents, count)
	}
	latest, err := s.ListEvents(1)
	if err != nil || len(latest) != 1 || latest[0].ID != fmt.Sprintf("ev-%d", maxEvents+24) {
		t.Fatalf("unexpected latest event: %+v err=%v", latest, err)
	}
}

func TestStoreConfigUpdate(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "cfg.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	cfg, err := s.GetConfig()
	if err != nil {
		t.Fatalf("GetConfig: %v", err)
	}
	cfg.PoolStart = 5100
	cfg.AutoWriteContracts = true
	if err := s.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	got, err := s.GetConfig()
	if err != nil {
		t.Fatalf("GetConfig 2: %v", err)
	}
	if got.PoolStart != 5100 || !got.AutoWriteContracts {
		t.Fatalf("unexpected config: %+v", got)
	}
}

func TestStoreDataDirPermissions0700(t *testing.T) {
	base := t.TempDir()

	// Freshly created directory gets 0700.
	newDir := filepath.Join(base, "fresh-data")
	s1, err := Open(filepath.Join(newDir, "registry.db"))
	if err != nil {
		t.Fatalf("Open fresh dir: %v", err)
	}
	_ = s1.Close()

	info, err := os.Stat(newDir)
	if err != nil {
		t.Fatalf("stat fresh dir: %v", err)
	}
	if perm := info.Mode().Perm(); perm != 0o700 {
		t.Fatalf("expected fresh data dir mode 0700, got %04o", perm)
	}

	// Pre-existing directory with 0755 is tightened to 0700 on Open.
	existingDir := filepath.Join(base, "existing-data")
	if err := os.MkdirAll(existingDir, 0o755); err != nil {
		t.Fatalf("mkdir existing dir: %v", err)
	}
	s2, err := Open(filepath.Join(existingDir, "registry.db"))
	if err != nil {
		t.Fatalf("Open existing dir: %v", err)
	}
	_ = s2.Close()

	info2, err := os.Stat(existingDir)
	if err != nil {
		t.Fatalf("stat existing dir: %v", err)
	}
	if perm := info2.Mode().Perm(); perm != 0o700 {
		t.Fatalf("expected existing data dir tightened to 0700, got %04o", perm)
	}
}

func TestStoreMigrateFromV01(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "v01.db")

	// Construct a raw v0.1 database (user_version = 0, no v0.2 columns/table).
	rawDB, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatalf("open raw sqlite: %v", err)
	}
	rawSchema := `
CREATE TABLE projects (
	id TEXT PRIMARY KEY,
	name TEXT NOT NULL,
	repo_root TEXT NOT NULL,
	worktree_path TEXT NOT NULL,
	branch TEXT NOT NULL DEFAULT '',
	lease_type TEXT NOT NULL,
	parent_lease_id TEXT NOT NULL DEFAULT '',
	range_start INTEGER NOT NULL,
	range_end INTEGER NOT NULL,
	range_size INTEGER NOT NULL,
	locked INTEGER NOT NULL DEFAULT 0,
	created_at TEXT NOT NULL,
	last_active_at TEXT NOT NULL,
	expires_at TEXT NOT NULL DEFAULT ''
);
CREATE TABLE slots (
	lease_id TEXT NOT NULL,
	name TEXT NOT NULL,
	slot_offset INTEGER NOT NULL,
	port INTEGER NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	pinned INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (lease_id, name),
	FOREIGN KEY (lease_id) REFERENCES projects(id) ON DELETE CASCADE
);
CREATE TABLE protected_ports (
	port INTEGER PRIMARY KEY,
	policy TEXT NOT NULL,
	lease_id TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT ''
);
CREATE TABLE handshake_events (
	seq INTEGER PRIMARY KEY AUTOINCREMENT,
	id TEXT NOT NULL,
	timestamp TEXT NOT NULL,
	kind TEXT NOT NULL,
	actor TEXT NOT NULL,
	agent_name TEXT NOT NULL DEFAULT '',
	lease_id TEXT NOT NULL DEFAULT '',
	port INTEGER NOT NULL DEFAULT 0,
	summary TEXT NOT NULL,
	details_json TEXT NOT NULL DEFAULT '{}'
);
CREATE TABLE managed_runs (
	id TEXT PRIMARY KEY,
	lease_id TEXT NOT NULL,
	slot_name TEXT NOT NULL,
	port INTEGER NOT NULL,
	pid INTEGER NOT NULL,
	pgid INTEGER NOT NULL,
	command TEXT NOT NULL,
	started_at TEXT NOT NULL,
	FOREIGN KEY (lease_id) REFERENCES projects(id) ON DELETE CASCADE
);
CREATE TABLE config (
	key TEXT PRIMARY KEY,
	value_json TEXT NOT NULL
);
`
	if _, err := rawDB.Exec(rawSchema); err != nil {
		_ = rawDB.Close()
		t.Fatalf("exec raw v0.1 schema: %v", err)
	}
	if _, err := rawDB.Exec(`
INSERT INTO projects (
	id, name, repo_root, worktree_path, branch, lease_type, parent_lease_id,
	range_start, range_end, range_size, locked, created_at, last_active_at, expires_at
) VALUES (
	'legacy-app:112233', 'legacy-app', '/repo/legacy-app', '/repo/legacy-app', 'main', 'primary', '',
	4100, 4109, 10, 1, '2026-01-01T00:00:00Z', '2026-01-02T00:00:00Z', ''
)`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert v0.1 project: %v", err)
	}
	if _, err := rawDB.Exec(`
INSERT INTO slots (lease_id, name, slot_offset, port, description, pinned)
VALUES ('legacy-app:112233', 'web', 0, 4100, 'main web', 0)`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert v0.1 slot: %v", err)
	}
	if _, err := rawDB.Exec(`
INSERT INTO managed_runs (id, lease_id, slot_name, port, pid, pgid, command, started_at)
VALUES ('run-1', 'legacy-app:112233', 'web', 4100, 12345, 12345, 'npm run dev', '2026-01-02T00:00:00Z')`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert v0.1 run: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close raw db: %v", err)
	}

	// Open with current store (triggers migration to v2).
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open migrated db: %v", err)
	}
	defer s.Close()

	var version int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatalf("read user_version: %v", err)
	}
	if version != 2 {
		t.Fatalf("expected user_version 2, got %d", version)
	}

	projCols, err := s.tableColumns("projects")
	if err != nil {
		t.Fatalf("tableColumns projects: %v", err)
	}
	if !projCols["origin"] || !projCols["last_bound_at"] {
		t.Fatalf("missing migrated projects columns: %+v", projCols)
	}
	runCols, err := s.tableColumns("managed_runs")
	if err != nil {
		t.Fatalf("tableColumns managed_runs: %v", err)
	}
	if !runCols["proc_started_at"] {
		t.Fatalf("missing migrated managed_runs column proc_started_at: %+v", runCols)
	}

	var tableName string
	if err := s.db.QueryRow(`SELECT name FROM sqlite_master WHERE type='table' AND name='observed_projects'`).Scan(&tableName); err != nil {
		t.Fatalf("observed_projects table missing: %v", err)
	}

	// Existing rows survived intact.
	lease, err := s.GetLease("legacy-app:112233")
	if err != nil {
		t.Fatalf("GetLease legacy: %v", err)
	}
	if lease.Name != "legacy-app" || !lease.Locked || lease.RangeStart != 4100 || lease.Origin != model.LeaseOriginUser || lease.LastBoundAt != "" {
		t.Fatalf("unexpected migrated lease: %+v", lease)
	}
	if len(lease.Slots) != 1 || lease.Slots[0].Name != "web" || lease.Slots[0].Port != 4100 {
		t.Fatalf("unexpected migrated slots: %+v", lease.Slots)
	}

	runs, err := s.ListRuns("legacy-app:112233")
	if err != nil {
		t.Fatalf("ListRuns legacy: %v", err)
	}
	if len(runs) != 1 || runs[0].ID != "run-1" || runs[0].PID != 12345 || runs[0].ProcStartedAt != "" {
		t.Fatalf("unexpected migrated runs: %+v", runs)
	}

	// Idempotent reopen.
	if err := s.Close(); err != nil {
		t.Fatalf("close migrated db: %v", err)
	}
	s2, err := Open(dbPath)
	if err != nil {
		t.Fatalf("reopen migrated db: %v", err)
	}
	defer s2.Close()
	if _, err := s2.GetLease("legacy-app:112233"); err != nil {
		t.Fatalf("GetLease after reopen: %v", err)
	}
}

func TestStoreLeaseOriginTouchBoundAndObservedProjects(t *testing.T) {
	s, err := Open(filepath.Join(t.TempDir(), "v2.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer s.Close()

	now := time.Now().UTC().Truncate(time.Second)
	ts := now.Format(time.RFC3339)

	agentLease := model.ProjectLease{
		ID:           "api:aaaaaa",
		Name:         "api",
		RepoRoot:     "/repo/api",
		WorktreePath: "/repo/api",
		LeaseType:    model.LeaseTypePrimary,
		Origin:       model.LeaseOriginAgent,
		RangeStart:   4100,
		RangeEnd:     4109,
		RangeSize:    10,
		CreatedAt:    ts,
		LastActiveAt: ts,
	}
	if err := s.UpsertLease(agentLease); err != nil {
		t.Fatalf("UpsertLease agent: %v", err)
	}
	boundAt := now.Add(5 * time.Minute)
	if err := s.TouchLeaseBound(agentLease.ID, boundAt); err != nil {
		t.Fatalf("TouchLeaseBound: %v", err)
	}
	// Updating lease with empty LastBoundAt preserves existing last_bound_at.
	agentLease.LastActiveAt = now.Add(10 * time.Minute).Format(time.RFC3339)
	agentLease.LastBoundAt = ""
	if err := s.UpsertLease(agentLease); err != nil {
		t.Fatalf("UpsertLease update: %v", err)
	}
	gotAgent, err := s.GetLease(agentLease.ID)
	if err != nil {
		t.Fatalf("GetLease agent: %v", err)
	}
	if gotAgent.Origin != model.LeaseOriginAgent {
		t.Fatalf("expected origin %q, got %q", model.LeaseOriginAgent, gotAgent.Origin)
	}
	if gotAgent.LastBoundAt != boundAt.Format(time.RFC3339) {
		t.Fatalf("expected lastBoundAt %q, got %q", boundAt.Format(time.RFC3339), gotAgent.LastBoundAt)
	}

	// Empty origin defaults to "user".
	userLease := agentLease
	userLease.ID = "web:bbbbbb"
	userLease.WorktreePath = "/repo/web"
	userLease.Origin = ""
	userLease.RangeStart = 4110
	userLease.RangeEnd = 4119
	if err := s.UpsertLease(userLease); err != nil {
		t.Fatalf("UpsertLease default origin: %v", err)
	}
	gotUser, err := s.GetLease(userLease.ID)
	if err != nil {
		t.Fatalf("GetLease user: %v", err)
	}
	if gotUser.Origin != model.LeaseOriginUser {
		t.Fatalf("expected default origin %q, got %q", model.LeaseOriginUser, gotUser.Origin)
	}

	// RecordRun stores ProcStartedAt.
	run := model.ManagedRun{
		ID:            "run-proc-1",
		LeaseID:       agentLease.ID,
		SlotName:      "api",
		Port:          4100,
		PID:           9876,
		PGID:          9876,
		Command:       "go run .",
		StartedAt:     ts,
		ProcStartedAt: "Thu Dec 24 20:00:00 2026",
	}
	if err := s.RecordRun(run); err != nil {
		t.Fatalf("RecordRun: %v", err)
	}
	runs, err := s.ListRuns(agentLease.ID)
	if err != nil {
		t.Fatalf("ListRuns: %v", err)
	}
	if len(runs) != 1 || runs[0].ProcStartedAt != run.ProcStartedAt {
		t.Fatalf("unexpected run procStartedAt: %+v", runs)
	}

	// Observed projects CRUD.
	if _, err := s.GetObservedProject("/nonexistent"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("expected ErrNotFound for missing observed project, got %v", err)
	}

	op1 := model.ObservedProject{
		WorktreePath: "/repo/alpha",
		RepoRoot:     "/repo/alpha",
		Name:         "alpha",
		Branch:       "main",
		LastPorts:    map[string]int{"web": 5173},
		LastSeenAt:   "2026-12-24T10:00:00Z",
	}
	op2 := model.ObservedProject{
		WorktreePath: "/repo/beta",
		RepoRoot:     "/repo/beta",
		Name:         "beta",
		Branch:       "feat/ui",
		LastPorts:    map[string]int{"web": 5174, "api": 8000},
		LastSeenAt:   "2026-12-24T11:00:00Z",
	}
	if err := s.UpsertObservedProject(op1); err != nil {
		t.Fatalf("UpsertObservedProject op1: %v", err)
	}
	if err := s.UpsertObservedProject(op2); err != nil {
		t.Fatalf("UpsertObservedProject op2: %v", err)
	}
	gotOp, err := s.GetObservedProject("/repo/beta")
	if err != nil {
		t.Fatalf("GetObservedProject beta: %v", err)
	}
	if gotOp.Name != "beta" || gotOp.Branch != "feat/ui" || gotOp.LastPorts["api"] != 8000 {
		t.Fatalf("unexpected observed project: %+v", gotOp)
	}

	// Update op1 to newer timestamp and new port map.
	op1.LastPorts = map[string]int{"web": 5175}
	op1.LastSeenAt = "2026-12-24T12:00:00Z"
	if err := s.UpsertObservedProject(op1); err != nil {
		t.Fatalf("UpsertObservedProject op1 update: %v", err)
	}
	list, err := s.ListObservedProjects()
	if err != nil {
		t.Fatalf("ListObservedProjects: %v", err)
	}
	if len(list) != 2 {
		t.Fatalf("expected 2 observed projects, got %d", len(list))
	}
	if list[0].WorktreePath != "/repo/alpha" || list[0].LastPorts["web"] != 5175 {
		t.Fatalf("expected alpha first with port 5175, got %+v", list[0])
	}
	if list[1].WorktreePath != "/repo/beta" {
		t.Fatalf("expected beta second, got %+v", list[1])
	}
}

// A database written by a newer release may use columns or meanings this
// binary does not know; opening it read-write risks corrupting it.
func TestOpenRefusesDatabaseNewerThanBinary(t *testing.T) {
	dbPath := filepath.Join(t.TempDir(), "registry.db")
	s, err := Open(dbPath)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	newer := currentSchemaVersion + 1
	if _, err := s.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, newer)); err != nil {
		t.Fatalf("set user_version: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatalf("Close: %v", err)
	}

	s2, err := Open(dbPath)
	if err == nil {
		_ = s2.Close()
		t.Fatalf("expected Open to refuse schema v%d (binary supports v%d)", newer, currentSchemaVersion)
	}
	if !errors.Is(err, ErrSchemaTooNew) {
		t.Fatalf("expected ErrSchemaTooNew, got %v", err)
	}
}
