package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	_ "modernc.org/sqlite"

	"github.com/EricBintner/PortAuthority/internal/model"
)

const (
	maxEvents            = 1000
	currentSchemaVersion = 2
)

var ErrNotFound = errors.New("not found")

type Store struct {
	db   *sql.DB
	path string
}

// DefaultDataDir returns the default persistent data directory for Port Authority.
func DefaultDataDir() (string, error) {
	if env := os.Getenv("PA_DATA_DIR"); env != "" {
		return env, nil
	}
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "port-authority"), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(home, ".local", "share", "port-authority"), nil
}

// ErrSchemaTooNew reports a database written by a newer release than this binary.
var ErrSchemaTooNew = errors.New("database schema is newer than this binary supports")

// Open opens (and migrates/seeds) the SQLite lease registry at dbPath.
func Open(dbPath string) (*Store, error) {
	dir := filepath.Dir(dbPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("create db dir: %w", err)
	}
	if err := os.Chmod(dir, 0o700); err != nil && !errors.Is(err, os.ErrPermission) {
		return nil, fmt.Errorf("chmod db dir: %w", err)
	}
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		return nil, fmt.Errorf("open sqlite: %w", err)
	}
	// Avoid SQLite lock contention under concurrent goroutines.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &Store{db: db, path: dbPath}
	if err := s.init(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Path() string {
	return s.path
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) init() error {
	pragmas := []string{
		`PRAGMA journal_mode=WAL;`,
		`PRAGMA busy_timeout=5000;`,
		`PRAGMA foreign_keys=ON;`,
	}
	for _, p := range pragmas {
		if _, err := s.db.Exec(p); err != nil {
			return fmt.Errorf("pragma %s: %w", p, err)
		}
	}

	// Check before creating or altering anything: a newer release may have
	// renamed or dropped tables this binary would otherwise recreate.
	var userVersion int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&userVersion); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if userVersion > currentSchemaVersion {
		return fmt.Errorf("%w: %s is schema v%d, this binary supports up to v%d; update Port Authority, or move the file aside to start fresh",
			ErrSchemaTooNew, s.path, userVersion, currentSchemaVersion)
	}

	schema := `
CREATE TABLE IF NOT EXISTS projects (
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
	origin TEXT NOT NULL DEFAULT 'user',
	last_bound_at TEXT NOT NULL DEFAULT '',
	created_at TEXT NOT NULL,
	last_active_at TEXT NOT NULL,
	expires_at TEXT NOT NULL DEFAULT ''
);

CREATE INDEX IF NOT EXISTS idx_projects_worktree ON projects(worktree_path);
CREATE INDEX IF NOT EXISTS idx_projects_repo_root ON projects(repo_root);

CREATE TABLE IF NOT EXISTS slots (
	lease_id TEXT NOT NULL,
	name TEXT NOT NULL,
	slot_offset INTEGER NOT NULL,
	port INTEGER NOT NULL,
	description TEXT NOT NULL DEFAULT '',
	pinned INTEGER NOT NULL DEFAULT 0,
	PRIMARY KEY (lease_id, name),
	FOREIGN KEY (lease_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE INDEX IF NOT EXISTS idx_slots_port ON slots(port);

CREATE TABLE IF NOT EXISTS protected_ports (
	port INTEGER PRIMARY KEY,
	policy TEXT NOT NULL,
	lease_id TEXT NOT NULL DEFAULT '',
	reason TEXT NOT NULL DEFAULT ''
);

CREATE TABLE IF NOT EXISTS handshake_events (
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

CREATE TABLE IF NOT EXISTS managed_runs (
	id TEXT PRIMARY KEY,
	lease_id TEXT NOT NULL,
	slot_name TEXT NOT NULL,
	port INTEGER NOT NULL,
	pid INTEGER NOT NULL,
	pgid INTEGER NOT NULL,
	command TEXT NOT NULL,
	started_at TEXT NOT NULL,
	proc_started_at TEXT NOT NULL DEFAULT '',
	FOREIGN KEY (lease_id) REFERENCES projects(id) ON DELETE CASCADE
);

CREATE TABLE IF NOT EXISTS observed_projects (
	worktree_path TEXT PRIMARY KEY,
	repo_root TEXT NOT NULL,
	name TEXT NOT NULL,
	branch TEXT NOT NULL DEFAULT '',
	last_ports_json TEXT NOT NULL DEFAULT '{}',
	last_seen_at TEXT NOT NULL
);

CREATE TABLE IF NOT EXISTS config (
	key TEXT PRIMARY KEY,
	value_json TEXT NOT NULL
);
`
	if _, err := s.db.Exec(schema); err != nil {
		return fmt.Errorf("create schema: %w", err)
	}

	if err := s.migrate(); err != nil {
		return fmt.Errorf("migrate schema: %w", err)
	}

	// Seed default config if missing.
	var cfgCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM config WHERE key = 'authority'`).Scan(&cfgCount); err != nil {
		return err
	}
	def := model.DefaultConfig()
	if cfgCount == 0 {
		if err := s.SaveConfig(def); err != nil {
			return err
		}
	}

	// Seed contested default ports if table is empty.
	var ppCount int
	if err := s.db.QueryRow(`SELECT COUNT(*) FROM protected_ports`).Scan(&ppCount); err != nil {
		return err
	}
	if ppCount == 0 {
		tx, err := s.db.Begin()
		if err != nil {
			return err
		}
		stmt, err := tx.Prepare(`INSERT OR IGNORE INTO protected_ports (port, policy, lease_id, reason) VALUES (?, ?, '', ?)`)
		if err != nil {
			_ = tx.Rollback()
			return err
		}
		defer stmt.Close()
		for _, p := range def.ContestedDefaults {
			if _, err := stmt.Exec(p, string(model.PortPolicyContested), "Default contested dev port"); err != nil {
				_ = tx.Rollback()
				return err
			}
		}
		if err := tx.Commit(); err != nil {
			return err
		}
	}
	return nil
}

func (s *Store) migrate() error {
	var userVersion int
	if err := s.db.QueryRow(`PRAGMA user_version`).Scan(&userVersion); err != nil {
		return fmt.Errorf("read user_version: %w", err)
	}
	if userVersion >= currentSchemaVersion {
		return nil
	}

	if userVersion < 2 {
		projCols, err := s.tableColumns("projects")
		if err != nil {
			return err
		}
		if !projCols["origin"] {
			if _, err := s.db.Exec(`ALTER TABLE projects ADD COLUMN origin TEXT NOT NULL DEFAULT 'user'`); err != nil {
				return fmt.Errorf("add projects.origin: %w", err)
			}
		}
		if !projCols["last_bound_at"] {
			if _, err := s.db.Exec(`ALTER TABLE projects ADD COLUMN last_bound_at TEXT NOT NULL DEFAULT ''`); err != nil {
				return fmt.Errorf("add projects.last_bound_at: %w", err)
			}
		}

		runCols, err := s.tableColumns("managed_runs")
		if err != nil {
			return err
		}
		if !runCols["proc_started_at"] {
			if _, err := s.db.Exec(`ALTER TABLE managed_runs ADD COLUMN proc_started_at TEXT NOT NULL DEFAULT ''`); err != nil {
				return fmt.Errorf("add managed_runs.proc_started_at: %w", err)
			}
		}

		if _, err := s.db.Exec(`
CREATE TABLE IF NOT EXISTS observed_projects (
	worktree_path TEXT PRIMARY KEY,
	repo_root TEXT NOT NULL,
	name TEXT NOT NULL,
	branch TEXT NOT NULL DEFAULT '',
	last_ports_json TEXT NOT NULL DEFAULT '{}',
	last_seen_at TEXT NOT NULL
)`); err != nil {
			return fmt.Errorf("create observed_projects: %w", err)
		}

		if _, err := s.db.Exec(fmt.Sprintf(`PRAGMA user_version = %d`, currentSchemaVersion)); err != nil {
			return fmt.Errorf("set user_version: %w", err)
		}
	}
	return nil
}

func (s *Store) tableColumns(table string) (map[string]bool, error) {
	rows, err := s.db.Query(fmt.Sprintf(`PRAGMA table_info(%s)`, table))
	if err != nil {
		return nil, fmt.Errorf("table_info %s: %w", table, err)
	}
	defer rows.Close()

	cols := map[string]bool{}
	for rows.Next() {
		var cid int
		var name, colType string
		var notNull int
		var dflt sql.NullString
		var pk int
		if err := rows.Scan(&cid, &name, &colType, &notNull, &dflt, &pk); err != nil {
			return nil, fmt.Errorf("scan table_info %s: %w", table, err)
		}
		cols[name] = true
	}
	return cols, rows.Err()
}

func (s *Store) GetConfig() (model.AuthorityConfig, error) {
	def := model.DefaultConfig()
	var raw string
	err := s.db.QueryRow(`SELECT value_json FROM config WHERE key = 'authority'`).Scan(&raw)
	if errors.Is(err, sql.ErrNoRows) {
		return def, nil
	}
	if err != nil {
		return def, err
	}
	if err := json.Unmarshal([]byte(raw), &def); err != nil {
		return model.DefaultConfig(), err
	}
	return def, nil
}

func (s *Store) SaveConfig(cfg model.AuthorityConfig) error {
	b, err := json.Marshal(cfg)
	if err != nil {
		return err
	}
	_, err = s.db.Exec(
		`INSERT INTO config (key, value_json) VALUES ('authority', ?)
		 ON CONFLICT(key) DO UPDATE SET value_json = excluded.value_json`,
		string(b),
	)
	return err
}

func (s *Store) UpsertLease(lease model.ProjectLease) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	locked := 0
	if lease.Locked {
		locked = 1
	}
	origin := lease.Origin
	if origin == "" {
		origin = model.LeaseOriginUser
	}
	_, err = tx.Exec(`
INSERT INTO projects (
	id, name, repo_root, worktree_path, branch, lease_type, parent_lease_id,
	range_start, range_end, range_size, locked, origin, last_bound_at,
	created_at, last_active_at, expires_at
) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	name = excluded.name,
	repo_root = excluded.repo_root,
	worktree_path = excluded.worktree_path,
	branch = excluded.branch,
	lease_type = excluded.lease_type,
	parent_lease_id = excluded.parent_lease_id,
	range_start = excluded.range_start,
	range_end = excluded.range_end,
	range_size = excluded.range_size,
	locked = excluded.locked,
	origin = excluded.origin,
	last_bound_at = CASE WHEN excluded.last_bound_at != '' THEN excluded.last_bound_at ELSE projects.last_bound_at END,
	last_active_at = excluded.last_active_at,
	expires_at = excluded.expires_at
`,
		lease.ID, lease.Name, lease.RepoRoot, lease.WorktreePath, lease.Branch,
		string(lease.LeaseType), lease.ParentLeaseID, lease.RangeStart, lease.RangeEnd,
		lease.RangeSize, locked, origin, lease.LastBoundAt,
		lease.CreatedAt, lease.LastActiveAt, lease.ExpiresAt,
	)
	if err != nil {
		_ = tx.Rollback()
		return err
	}

	if _, err := tx.Exec(`DELETE FROM slots WHERE lease_id = ?`, lease.ID); err != nil {
		_ = tx.Rollback()
		return err
	}

	stmt, err := tx.Prepare(`INSERT INTO slots (lease_id, name, slot_offset, port, description, pinned) VALUES (?, ?, ?, ?, ?, ?)`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer stmt.Close()

	for _, slot := range lease.Slots {
		pinned := 0
		if slot.Pinned {
			pinned = 1
		}
		if _, err := stmt.Exec(lease.ID, slot.Name, slot.Offset, slot.Port, slot.Description, pinned); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) ListLeases() ([]model.ProjectLease, error) {
	rows, err := s.db.Query(`
SELECT id, name, repo_root, worktree_path, branch, lease_type, parent_lease_id,
       range_start, range_end, range_size, locked, origin, last_bound_at,
       created_at, last_active_at, expires_at
FROM projects
ORDER BY range_start ASC
`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	leases := []model.ProjectLease{}
	byID := map[string]int{}
	for rows.Next() {
		var l model.ProjectLease
		var lt string
		var locked int
		if err := rows.Scan(
			&l.ID, &l.Name, &l.RepoRoot, &l.WorktreePath, &l.Branch, &lt, &l.ParentLeaseID,
			&l.RangeStart, &l.RangeEnd, &l.RangeSize, &locked, &l.Origin, &l.LastBoundAt,
			&l.CreatedAt, &l.LastActiveAt, &l.ExpiresAt,
		); err != nil {
			return nil, err
		}
		l.LeaseType = model.LeaseType(lt)
		l.Locked = locked != 0
		l.Slots = []model.PortSlot{}
		byID[l.ID] = len(leases)
		leases = append(leases, l)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(leases) == 0 {
		return leases, nil
	}

	srows, err := s.db.Query(`
SELECT lease_id, name, slot_offset, port, description, pinned
FROM slots
ORDER BY slot_offset ASC, port ASC
`)
	if err != nil {
		return nil, err
	}
	defer srows.Close()
	for srows.Next() {
		var leaseID string
		var sl model.PortSlot
		var pinned int
		if err := srows.Scan(&leaseID, &sl.Name, &sl.Offset, &sl.Port, &sl.Description, &pinned); err != nil {
			return nil, err
		}
		sl.Pinned = pinned != 0
		if idx, ok := byID[leaseID]; ok {
			leases[idx].Slots = append(leases[idx].Slots, sl)
		}
	}
	return leases, srows.Err()
}

func (s *Store) GetLease(id string) (model.ProjectLease, error) {
	leases, err := s.ListLeases()
	if err != nil {
		return model.ProjectLease{}, err
	}
	for _, l := range leases {
		if l.ID == id {
			return l, nil
		}
	}
	return model.ProjectLease{}, ErrNotFound
}

func (s *Store) GetLeaseByWorktree(worktreePath string) (model.ProjectLease, error) {
	leases, err := s.ListLeases()
	if err != nil {
		return model.ProjectLease{}, err
	}
	for _, l := range leases {
		if l.WorktreePath == worktreePath {
			return l, nil
		}
	}
	return model.ProjectLease{}, ErrNotFound
}

func (s *Store) DeleteLease(id string) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	res, err := tx.Exec(`DELETE FROM projects WHERE id = ?`, id)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		_ = tx.Rollback()
		return ErrNotFound
	}
	if _, err := tx.Exec(`DELETE FROM protected_ports WHERE lease_id = ? AND policy = ?`, id, string(model.PortPolicyPinned)); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) SetLeaseLocked(id string, locked bool) error {
	v := 0
	if locked {
		v = 1
	}
	res, err := s.db.Exec(`UPDATE projects SET locked = ? WHERE id = ?`, v, id)
	if err != nil {
		return err
	}
	n, _ := res.RowsAffected()
	if n == 0 {
		return ErrNotFound
	}
	return nil
}

func (s *Store) TouchLeaseActive(id string, ts time.Time) error {
	_, err := s.db.Exec(`UPDATE projects SET last_active_at = ? WHERE id = ?`, ts.UTC().Format(time.RFC3339), id)
	return err
}

func (s *Store) TouchLeaseBound(id string, ts time.Time) error {
	_, err := s.db.Exec(`UPDATE projects SET last_bound_at = ? WHERE id = ?`, ts.UTC().Format(time.RFC3339), id)
	return err
}

func (s *Store) UpsertObservedProject(op model.ObservedProject) error {
	portsJSON := "{}"
	if len(op.LastPorts) > 0 {
		b, err := json.Marshal(op.LastPorts)
		if err != nil {
			return err
		}
		portsJSON = string(b)
	}
	_, err := s.db.Exec(`
INSERT INTO observed_projects (worktree_path, repo_root, name, branch, last_ports_json, last_seen_at)
VALUES (?, ?, ?, ?, ?, ?)
ON CONFLICT(worktree_path) DO UPDATE SET
	repo_root = excluded.repo_root,
	name = excluded.name,
	branch = excluded.branch,
	last_ports_json = excluded.last_ports_json,
	last_seen_at = excluded.last_seen_at
`, op.WorktreePath, op.RepoRoot, op.Name, op.Branch, portsJSON, op.LastSeenAt)
	return err
}

func (s *Store) GetObservedProject(worktreePath string) (model.ObservedProject, error) {
	var op model.ObservedProject
	var portsJSON string
	err := s.db.QueryRow(`
SELECT worktree_path, repo_root, name, branch, last_ports_json, last_seen_at
FROM observed_projects
WHERE worktree_path = ?
`, worktreePath).Scan(&op.WorktreePath, &op.RepoRoot, &op.Name, &op.Branch, &portsJSON, &op.LastSeenAt)
	if errors.Is(err, sql.ErrNoRows) {
		return model.ObservedProject{}, ErrNotFound
	}
	if err != nil {
		return model.ObservedProject{}, err
	}
	op.LastPorts = map[string]int{}
	if portsJSON != "" && portsJSON != "{}" {
		if err := json.Unmarshal([]byte(portsJSON), &op.LastPorts); err != nil {
			return model.ObservedProject{}, fmt.Errorf("unmarshal last_ports_json: %w", err)
		}
	}
	return op, nil
}

func (s *Store) ListObservedProjects() ([]model.ObservedProject, error) {
	rows, err := s.db.Query(`
SELECT worktree_path, repo_root, name, branch, last_ports_json, last_seen_at
FROM observed_projects
ORDER BY last_seen_at DESC, worktree_path ASC
`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []model.ObservedProject{}
	for rows.Next() {
		var op model.ObservedProject
		var portsJSON string
		if err := rows.Scan(&op.WorktreePath, &op.RepoRoot, &op.Name, &op.Branch, &portsJSON, &op.LastSeenAt); err != nil {
			return nil, err
		}
		op.LastPorts = map[string]int{}
		if portsJSON != "" && portsJSON != "{}" {
			if err := json.Unmarshal([]byte(portsJSON), &op.LastPorts); err != nil {
				return nil, fmt.Errorf("unmarshal last_ports_json: %w", err)
			}
		}
		out = append(out, op)
	}
	return out, rows.Err()
}

func (s *Store) ListProtectedPorts() ([]model.ProtectedPort, error) {
	rows, err := s.db.Query(`SELECT port, policy, lease_id, reason FROM protected_ports ORDER BY port ASC`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	out := []model.ProtectedPort{}
	for rows.Next() {
		var pp model.ProtectedPort
		var pol string
		if err := rows.Scan(&pp.Port, &pol, &pp.LeaseID, &pp.Reason); err != nil {
			return nil, err
		}
		pp.Policy = model.PortPolicy(pol)
		out = append(out, pp)
	}
	return out, rows.Err()
}

func (s *Store) SetProtectedPort(pp model.ProtectedPort) error {
	_, err := s.db.Exec(`
INSERT INTO protected_ports (port, policy, lease_id, reason) VALUES (?, ?, ?, ?)
ON CONFLICT(port) DO UPDATE SET
	policy = excluded.policy,
	lease_id = excluded.lease_id,
	reason = excluded.reason
`, pp.Port, string(pp.Policy), pp.LeaseID, pp.Reason)
	return err
}

func (s *Store) SyncContestedDefaults(ports []int) error {
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM protected_ports WHERE policy = ?`, string(model.PortPolicyContested)); err != nil {
		_ = tx.Rollback()
		return err
	}
	stmt, err := tx.Prepare(`INSERT OR IGNORE INTO protected_ports (port, policy, lease_id, reason) VALUES (?, ?, '', ?)`)
	if err != nil {
		_ = tx.Rollback()
		return err
	}
	defer stmt.Close()
	for _, p := range ports {
		if _, err := stmt.Exec(p, string(model.PortPolicyContested), "Default contested dev port"); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (s *Store) AppendEvent(ev model.HandshakeEvent) error {
	detailsJSON := "{}"
	if len(ev.Details) > 0 {
		b, err := json.Marshal(ev.Details)
		if err == nil {
			detailsJSON = string(b)
		}
	}
	tx, err := s.db.Begin()
	if err != nil {
		return err
	}
	if _, err := tx.Exec(`
INSERT INTO handshake_events (id, timestamp, kind, actor, agent_name, lease_id, port, summary, details_json)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
`, ev.ID, ev.Timestamp, string(ev.Kind), ev.Actor, ev.AgentName, ev.LeaseID, ev.Port, ev.Summary, detailsJSON); err != nil {
		_ = tx.Rollback()
		return err
	}
	// Cap rolling event log to last maxEvents rows.
	if _, err := tx.Exec(`
DELETE FROM handshake_events
WHERE seq NOT IN (
	SELECT seq FROM handshake_events ORDER BY seq DESC LIMIT ?
)
`, maxEvents); err != nil {
		_ = tx.Rollback()
		return err
	}
	return tx.Commit()
}

func (s *Store) ListEvents(limit int) ([]model.HandshakeEvent, error) {
	if limit <= 0 || limit > maxEvents {
		limit = 200
	}
	rows, err := s.db.Query(`
SELECT id, timestamp, kind, actor, agent_name, lease_id, port, summary, details_json
FROM handshake_events
ORDER BY seq DESC
LIMIT ?
`, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	events := []model.HandshakeEvent{}
	for rows.Next() {
		var ev model.HandshakeEvent
		var kind, detailsJSON string
		if err := rows.Scan(&ev.ID, &ev.Timestamp, &kind, &ev.Actor, &ev.AgentName, &ev.LeaseID, &ev.Port, &ev.Summary, &detailsJSON); err != nil {
			return nil, err
		}
		ev.Kind = model.HandshakeEventKind(kind)
		if detailsJSON != "" && detailsJSON != "{}" {
			var d map[string]any
			if json.Unmarshal([]byte(detailsJSON), &d) == nil {
				ev.Details = d
			}
		}
		events = append(events, ev)
	}
	return events, rows.Err()
}

func (s *Store) RecordRun(run model.ManagedRun) error {
	_, err := s.db.Exec(`
INSERT INTO managed_runs (id, lease_id, slot_name, port, pid, pgid, command, started_at, proc_started_at)
VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	pid = excluded.pid,
	pgid = excluded.pgid,
	command = excluded.command,
	started_at = excluded.started_at,
	proc_started_at = excluded.proc_started_at
`, run.ID, run.LeaseID, run.SlotName, run.Port, run.PID, run.PGID, run.Command, run.StartedAt, run.ProcStartedAt)
	return err
}

func (s *Store) ListRuns(leaseID string) ([]model.ManagedRun, error) {
	var rows *sql.Rows
	var err error
	if leaseID == "" {
		rows, err = s.db.Query(`SELECT id, lease_id, slot_name, port, pid, pgid, command, started_at, proc_started_at FROM managed_runs ORDER BY started_at DESC`)
	} else {
		rows, err = s.db.Query(`SELECT id, lease_id, slot_name, port, pid, pgid, command, started_at, proc_started_at FROM managed_runs WHERE lease_id = ? ORDER BY started_at DESC`, leaseID)
	}
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []model.ManagedRun{}
	for rows.Next() {
		var r model.ManagedRun
		if err := rows.Scan(&r.ID, &r.LeaseID, &r.SlotName, &r.Port, &r.PID, &r.PGID, &r.Command, &r.StartedAt, &r.ProcStartedAt); err != nil {
			return nil, err
		}
		out = append(out, r)
	}
	return out, rows.Err()
}

func (s *Store) DeleteRun(id string) error {
	_, err := s.db.Exec(`DELETE FROM managed_runs WHERE id = ?`, id)
	return err
}

type ExportSnapshot struct {
	ExportedAt     string                 `json:"exportedAt"`
	Config         model.AuthorityConfig  `json:"config"`
	Projects       []model.ProjectLease   `json:"projects"`
	ProtectedPorts []model.ProtectedPort  `json:"protectedPorts"`
	Events         []model.HandshakeEvent `json:"events"`
}

func (s *Store) ExportJSON() ([]byte, error) {
	cfg, err := s.GetConfig()
	if err != nil {
		return nil, err
	}
	leases, err := s.ListLeases()
	if err != nil {
		return nil, err
	}
	pp, err := s.ListProtectedPorts()
	if err != nil {
		return nil, err
	}
	events, err := s.ListEvents(200)
	if err != nil {
		return nil, err
	}
	snap := ExportSnapshot{
		ExportedAt:     time.Now().UTC().Format(time.RFC3339),
		Config:         cfg,
		Projects:       leases,
		ProtectedPorts: pp,
		Events:         events,
	}
	return json.MarshalIndent(snap, "", "  ")
}
