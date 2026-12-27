package model

type LeaseType string

const (
	LeaseTypePrimary  LeaseType = "primary"
	LeaseTypeWorktree LeaseType = "worktree"
)

const (
	LeaseOriginUser     = "user"
	LeaseOriginAgent    = "agent"
	LeaseOriginObserved = "observed"
)

type GuardMode string

const (
	GuardModeOff   GuardMode = "off"
	GuardModeWarn  GuardMode = "warn"
	GuardModeBlock GuardMode = "block"
)

type PortPolicy string

const (
	PortPolicyLeased    PortPolicy = "leased"
	PortPolicyContested PortPolicy = "contested"
	PortPolicyPinned    PortPolicy = "pinned"
	PortPolicySystem    PortPolicy = "system"
)

type DriftAlertKind string

const (
	DriftPortDrift              DriftAlertKind = "PORT_DRIFT"
	DriftContestedDefault       DriftAlertKind = "CONTESTED_DEFAULT"
	DriftCrossProjectSquat      DriftAlertKind = "CROSS_PROJECT_SQUAT"
	DriftAutoIncrementSuspected DriftAlertKind = "AUTO_INCREMENT_SUSPECTED"
	DriftSplitBindConflict      DriftAlertKind = "SPLIT_BIND_CONFLICT"
)

type HandshakeEventKind string

const (
	EventLeaseGranted   HandshakeEventKind = "LEASE_GRANTED"
	EventLeaseReturned  HandshakeEventKind = "LEASE_RETURNED"
	EventLeaseReleased  HandshakeEventKind = "LEASE_RELEASED"
	EventPortInspected  HandshakeEventKind = "PORT_INSPECTED"
	EventGuardWarned    HandshakeEventKind = "GUARD_WARNED"
	EventGuardBlocked   HandshakeEventKind = "GUARD_BLOCKED"
	EventGuardFailOpen  HandshakeEventKind = "GUARD_FAIL_OPEN"
	EventProjectStopped HandshakeEventKind = "PROJECT_STOPPED"
	EventDriftDetected  HandshakeEventKind = "DRIFT_DETECTED"
	EventPortAdopted    HandshakeEventKind = "PORT_ADOPTED"
)

type PortSlot struct {
	Name        string `json:"name"`
	Offset      int    `json:"offset"`
	Port        int    `json:"port"`
	Description string `json:"description,omitempty"`
	Pinned      bool   `json:"pinned,omitempty"`
}

type ProjectLease struct {
	ID            string     `json:"id"`
	Name          string     `json:"name"`
	RepoRoot      string     `json:"repoRoot"`
	WorktreePath  string     `json:"worktreePath"`
	Branch        string     `json:"branch,omitempty"`
	LeaseType     LeaseType  `json:"leaseType"`
	ParentLeaseID string     `json:"parentLeaseId,omitempty"`
	RangeStart    int        `json:"rangeStart"`
	RangeEnd      int        `json:"rangeEnd"`
	RangeSize     int        `json:"rangeSize"`
	Slots         []PortSlot `json:"slots"`
	Locked        bool       `json:"locked"`
	Origin        string     `json:"origin,omitempty"`
	LastBoundAt   string     `json:"lastBoundAt,omitempty"`
	CreatedAt     string     `json:"createdAt"`
	LastActiveAt  string     `json:"lastActiveAt"`
	ExpiresAt     string     `json:"expiresAt,omitempty"`
}

type ProtectedPort struct {
	Port    int        `json:"port"`
	Policy  PortPolicy `json:"policy"`
	LeaseID string     `json:"leaseId,omitempty"`
	Reason  string     `json:"reason,omitempty"`
}

type LiveListener struct {
	Port                int        `json:"port"`
	Protocol            string     `json:"protocol"`
	BindAddress         string     `json:"bindAddress"`
	BindAddresses       []string   `json:"bindAddresses,omitempty"`
	PID                 int        `json:"pid"`
	PGID                int        `json:"pgid,omitempty"`
	Command             string     `json:"command"`
	Args                string     `json:"args"`
	Framework           string     `json:"framework,omitempty"`
	CWD                 string     `json:"cwd,omitempty"`
	InferredProjectPath string     `json:"inferredProjectPath,omitempty"`
	InferredProjectName string     `json:"inferredProjectName,omitempty"`
	OwnerLeaseID        string     `json:"ownerLeaseId,omitempty"`
	SlotName            string     `json:"slotName,omitempty"`
	Policy              PortPolicy `json:"policy"`
	StartedAt           string     `json:"startedAt,omitempty"`
}

type DriftAlert struct {
	ID                  string         `json:"id"`
	Kind                DriftAlertKind `json:"kind"`
	Severity            string         `json:"severity"`
	Port                int            `json:"port"`
	PID                 int            `json:"pid"`
	DetectedProjectPath string         `json:"detectedProjectPath,omitempty"`
	DetectedProjectName string         `json:"detectedProjectName,omitempty"`
	ExpectedLeaseID     string         `json:"expectedLeaseId,omitempty"`
	ExpectedRange       string         `json:"expectedRange,omitempty"`
	Message             string         `json:"message"`
	DetectedAt          string         `json:"detectedAt"`
}

type HandshakeEvent struct {
	ID        string             `json:"id"`
	Timestamp string             `json:"timestamp"`
	Kind      HandshakeEventKind `json:"kind"`
	Actor     string             `json:"actor"`
	AgentName string             `json:"agentName,omitempty"`
	LeaseID   string             `json:"leaseId,omitempty"`
	Port      int                `json:"port,omitempty"`
	Summary   string             `json:"summary"`
	Details   map[string]any     `json:"details,omitempty"`
}

type ManagedRun struct {
	ID            string `json:"id"`
	LeaseID       string `json:"leaseId"`
	SlotName      string `json:"slotName"`
	Port          int    `json:"port"`
	PID           int    `json:"pid"`
	PGID          int    `json:"pgid"`
	Command       string `json:"command"`
	StartedAt     string `json:"startedAt"`
	ProcStartedAt string `json:"procStartedAt,omitempty"`
}

type AuthorityConfig struct {
	DaemonHost         string    `json:"daemonHost"`
	DaemonPort         int       `json:"daemonPort"`
	PoolStart          int       `json:"poolStart"`
	PoolEnd            int       `json:"poolEnd"`
	DefaultBlockSize   int       `json:"defaultBlockSize"`
	GuardMode          GuardMode `json:"guardMode"`
	LaunchGuardMode    GuardMode `json:"launchGuardMode"`
	AutoWriteContracts bool      `json:"autoWriteContracts"`
	ContestedDefaults  []int     `json:"contestedDefaults"`
	IgnoredProcesses   []string  `json:"ignoredProcesses"`
	PollIntervalMs     int       `json:"pollIntervalMs"`
	WorktreeTTLHours   int       `json:"worktreeTtlHours"`
}

func DefaultConfig() AuthorityConfig {
	return AuthorityConfig{
		DaemonHost:         "127.0.0.1",
		DaemonPort:         4040,
		PoolStart:          4100,
		PoolEnd:            4999,
		DefaultBlockSize:   10,
		GuardMode:          GuardModeBlock,
		LaunchGuardMode:    GuardModeWarn,
		AutoWriteContracts: false,
		ContestedDefaults:  []int{3000, 3001, 4000, 5173, 5174, 8000, 8080, 8888, 9000},
		IgnoredProcesses: []string{
			"ControlCenter", "rapportd", "mDNSResponder", "AirPlayXPCHelper",
			"sharingd", "identityservicesd", "ARDAgent", "siriactionsd",
			"ASOctaneSupportXPCService", "Adobe Desktop Service", "AdobeResourceSynchronizer",
			"IPNExtension", "Antigravity", "Antigravity Helper", "Devin Helper (Plugin)",
			"language_server", "claude",
		},
		PollIntervalMs:   3000,
		WorktreeTTLHours: 24,
	}
}

type SlotView struct {
	Name        string        `json:"name"`
	Offset      int           `json:"offset"`
	Port        int           `json:"port"`
	Status      string        `json:"status"` // "live" or "reserved"
	URL         string        `json:"url"`
	Listener    *LiveListener `json:"listener,omitempty"`
	SquattedBy  string        `json:"squattedBy,omitempty"`
	DriftNote   string        `json:"driftNote,omitempty"`
	Description string        `json:"description,omitempty"`
	Pinned      bool          `json:"pinned,omitempty"`
}

type ProjectGroup struct {
	Lease    ProjectLease   `json:"lease"`
	Status   string         `json:"status"` // "active" or "idle"
	Origin   string         `json:"origin,omitempty"`
	Live     int            `json:"liveCount"`
	Slots    []SlotView     `json:"slots"`
	Children []ProjectGroup `json:"children,omitempty"`
}

type ServiceGroup struct {
	Key       string         `json:"key"`
	Name      string         `json:"name"`
	Category  string         `json:"category"`
	Listeners []LiveListener `json:"listeners"`
}

type ObservedProject struct {
	WorktreePath string         `json:"worktreePath"`
	RepoRoot     string         `json:"repoRoot"`
	Name         string         `json:"name"`
	Branch       string         `json:"branch,omitempty"`
	LastPorts    map[string]int `json:"lastPorts,omitempty"`
	LastSeenAt   string         `json:"lastSeenAt"`
}

type AgentInstallStatus struct {
	Agent           string `json:"agent"`
	Installed       bool   `json:"installed"`
	MCPConfigured   bool   `json:"mcpConfigured"`
	HooksConfigured bool   `json:"hooksConfigured"`
	BinaryPath      string `json:"binaryPath,omitempty"`
	Details         string `json:"details,omitempty"`
}

type UnmanagedGroup struct {
	Key             string         `json:"key"`
	ProjectName     string         `json:"projectName"`
	ProjectPath     string         `json:"projectPath"`
	ExpectedLeaseID string         `json:"expectedLeaseId,omitempty"`
	ExpectedRange   string         `json:"expectedRange,omitempty"`
	Listeners       []LiveListener `json:"listeners"`
	Alerts          []DriftAlert   `json:"alerts"`
}

type PoolStats struct {
	Start       int `json:"start"`
	End         int `json:"end"`
	BlockSize   int `json:"blockSize"`
	UsedBlocks  int `json:"usedBlocks"`
	TotalBlocks int `json:"totalBlocks"`
}

type HealthResponse struct {
	OK            bool   `json:"ok"`
	Version       string `json:"version"`
	UptimeSeconds int64  `json:"uptimeSeconds"`
	StorePath     string `json:"storePath"`
	ListenerCount int    `json:"listenerCount"`
	LeaseCount    int    `json:"leaseCount"`
	ActiveCount   int    `json:"activeCount"`
	WarningCount  int    `json:"warningCount"`
	DaemonPID     int    `json:"daemonPid"`
}

type StateSnapshot struct {
	UpdatedAt      string               `json:"updatedAt"`
	Health         HealthResponse       `json:"health"`
	Pool           PoolStats            `json:"pool"`
	ActiveProjects []ProjectGroup       `json:"activeProjects"`
	IdleProjects   []ProjectGroup       `json:"idleProjects"`
	Unmanaged      []UnmanagedGroup     `json:"unmanaged"`
	Alerts         []DriftAlert         `json:"alerts"`
	Conflicts      []DriftAlert         `json:"conflicts"`
	Services       []ServiceGroup       `json:"services"`
	OtherListeners []LiveListener       `json:"otherListeners"`
	GuardActive    bool                 `json:"guardActive"`
	Agents         []AgentInstallStatus `json:"agents,omitempty"`
	Events         []HandshakeEvent     `json:"events"`
	Config         AuthorityConfig      `json:"config"`
	ProtectedPorts []ProtectedPort      `json:"protectedPorts"`
	SystemPorts    []LiveListener       `json:"systemPorts,omitempty"`
}

type ClaimPortEntry struct {
	Port  int    `json:"port"`
	State string `json:"state"`
	URL   string `json:"url,omitempty"`
}

type ClaimV2Response struct {
	Project string                    `json:"project"`
	LeaseID string                    `json:"leaseId,omitempty"`
	Ports   map[string]ClaimPortEntry `json:"ports"`
	Note    string                    `json:"note"`
}

type StopV2Response struct {
	Project        string           `json:"project"`
	Stopped        []StoppedTarget  `json:"stopped"`
	SkippedForeign []SkippedForeign `json:"skippedForeign"`
	Note           string           `json:"note"`
}

type ClaimRequest struct {
	ProjectPath    string   `json:"project_path"`
	Services       []string `json:"services,omitempty"`
	Worktree       *bool    `json:"worktree,omitempty"`
	RangeSize      int      `json:"range_size,omitempty"`
	AgentName      string   `json:"agent_name,omitempty"`
	Actor          string   `json:"actor,omitempty"`
	WriteContracts *bool    `json:"write_contracts,omitempty"`
}

type ClaimResponse struct {
	Status               string            `json:"status"` // "granted" or "existing"
	LeaseID              string            `json:"lease_id"`
	ProjectName          string            `json:"project_name"`
	LeaseType            LeaseType         `json:"lease_type"`
	ParentLeaseID        string            `json:"parent_lease_id,omitempty"`
	Branch               string            `json:"branch,omitempty"`
	RepoRoot             string            `json:"repo_root"`
	WorktreePath         string            `json:"worktree_path"`
	RangeStart           int               `json:"range_start"`
	RangeEnd             int               `json:"range_end"`
	Slots                map[string]int    `json:"slots"`
	URLs                 map[string]string `json:"urls"`
	ContestedPortsAvoid  []int             `json:"contested_ports_avoid"`
	ContractFilesWritten []string          `json:"contract_files_written,omitempty"`
	Terms                string            `json:"terms"`
}

type InspectOwner struct {
	LeaseID      string `json:"lease_id"`
	ProjectName  string `json:"project_name"`
	WorktreePath string `json:"worktree_path"`
	Branch       string `json:"branch,omitempty"`
	Slot         string `json:"slot,omitempty"`
	Range        string `json:"range"`
}

type InspectProcess struct {
	PID       int    `json:"pid"`
	Command   string `json:"command"`
	Framework string `json:"framework,omitempty"`
	Args      string `json:"args,omitempty"`
	CWD       string `json:"cwd,omitempty"`
}

type InspectResponse struct {
	Port    int             `json:"port"`
	Policy  PortPolicy      `json:"policy"`
	Status  string          `json:"status"` // "live", "reserved", "contested", "free"
	Owner   *InspectOwner   `json:"owner,omitempty"`
	Process *InspectProcess `json:"process,omitempty"`
	Summary string          `json:"summary"`
}

type StopRequest struct {
	ProjectPath string `json:"project_path,omitempty"`
	LeaseID     string `json:"lease_id,omitempty"`
	Slot        string `json:"slot,omitempty"`
	Signal      string `json:"signal,omitempty"`
	Actor       string `json:"actor,omitempty"`
	AgentName   string `json:"agent_name,omitempty"`
}

type StoppedTarget struct {
	Slot string `json:"slot,omitempty"`
	Port int    `json:"port"`
	PID  int    `json:"pid"`
	PGID int    `json:"pgid,omitempty"`
}

type SkippedForeign struct {
	Port        int    `json:"port"`
	PID         int    `json:"pid"`
	Reason      string `json:"reason"`
	OwnerLease  string `json:"owner_lease,omitempty"`
	ProjectName string `json:"project_name,omitempty"`
}

type StopResponse struct {
	LeaseID        string           `json:"lease_id"`
	ProjectName    string           `json:"project_name"`
	Stopped        []StoppedTarget  `json:"stopped"`
	AlreadyStopped []string         `json:"already_stopped"`
	SkippedForeign []SkippedForeign `json:"skipped_foreign"`
	Summary        string           `json:"summary"`
}

type ReleaseRequest struct {
	ProjectPath string `json:"project_path,omitempty"`
	LeaseID     string `json:"lease_id,omitempty"`
	Force       bool   `json:"force,omitempty"`
	Actor       string `json:"actor,omitempty"`
	AgentName   string `json:"agent_name,omitempty"`
}

type ReleaseResponse struct {
	Released    bool   `json:"released"`
	LeaseID     string `json:"lease_id"`
	ProjectName string `json:"project_name"`
	RangeStart  int    `json:"range_start"`
	RangeEnd    int    `json:"range_end"`
	Summary     string `json:"summary"`
}

type LockRequest struct {
	Locked bool `json:"locked"`
}

type AdoptRequest struct {
	Actor     string `json:"actor,omitempty"`
	AgentName string `json:"agent_name,omitempty"`
}

type KillRequest struct {
	PID    int    `json:"pid"`
	Signal string `json:"signal,omitempty"`
	Actor  string `json:"actor,omitempty"`
}

type GuardCheckRequest struct {
	CWD       string `json:"cwd"`
	Command   string `json:"command"`
	AgentName string `json:"agentName,omitempty"`
}

type GuardCheckResponse struct {
	Decision         string `json:"decision"` // "allow", "warn", "block"
	Reason           string `json:"reason,omitempty"`
	SuggestedCommand string `json:"suggestedCommand,omitempty"`
	OwnerLeaseID     string `json:"ownerLeaseId,omitempty"`
	OwnerProjectName string `json:"ownerProjectName,omitempty"`
	TargetPort       int    `json:"targetPort,omitempty"`
	TargetPID        int    `json:"targetPid,omitempty"`
}

type ConfigPatch struct {
	PoolStart          *int       `json:"poolStart,omitempty"`
	PoolEnd            *int       `json:"poolEnd,omitempty"`
	DefaultBlockSize   *int       `json:"defaultBlockSize,omitempty"`
	GuardMode          *GuardMode `json:"guardMode,omitempty"`
	LaunchGuardMode    *GuardMode `json:"launchGuardMode,omitempty"`
	AutoWriteContracts *bool      `json:"autoWriteContracts,omitempty"`
	ContestedDefaults  *[]int     `json:"contestedDefaults,omitempty"`
	IgnoredProcesses   *[]string  `json:"ignoredProcesses,omitempty"`
	PollIntervalMs     *int       `json:"pollIntervalMs,omitempty"`
	WorktreeTTLHours   *int       `json:"worktreeTtlHours,omitempty"`
}
