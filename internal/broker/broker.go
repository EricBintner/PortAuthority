package broker

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/EricBintner/PortAuthority/internal/discovery"
	"github.com/EricBintner/PortAuthority/internal/identity"
	"github.com/EricBintner/PortAuthority/internal/model"
	"github.com/EricBintner/PortAuthority/internal/procstart"
	"github.com/EricBintner/PortAuthority/internal/store"
)

const (
	Version           = "0.2.0"
	agentLeaseIdleTTL = 14 * 24 * time.Hour
)

var (
	ErrPoolExhausted = errors.New("port pool exhausted")
	ErrLeaseNotFound = errors.New("lease not found")
	ErrLeaseLocked   = errors.New("lease is locked")
	ErrLeaseHasLive  = errors.New("lease has live listening processes")
	ErrPortNotLive   = errors.New("port has no live listener")
	ErrPIDMismatch   = errors.New("live PID on port does not match requested PID")
)

type SSEEvent struct {
	Type string `json:"type"`
	Data any    `json:"data"`
}

type Broker struct {
	store     *store.Store
	scanner   discovery.Scanner
	daemonPID int
	startedAt time.Time

	mu            sync.RWMutex
	claimMu       sync.Mutex
	lastListeners []model.LiveListener
	lastAlerts    map[string]bool
	lastUpdated   time.Time

	subMu sync.Mutex
	subs  map[chan SSEEvent]struct{}
}

func New(st *store.Store, scanner discovery.Scanner) *Broker {
	if scanner == nil {
		scanner = discovery.NewScanner()
	}
	return &Broker{
		store:      st,
		scanner:    scanner,
		daemonPID:  os.Getpid(),
		startedAt:  time.Now(),
		lastAlerts: map[string]bool{},
		subs:       map[chan SSEEvent]struct{}{},
	}
}

func (b *Broker) Store() *store.Store {
	return b.store
}

func (b *Broker) Subscribe() (chan SSEEvent, func()) {
	ch := make(chan SSEEvent, 16)
	b.subMu.Lock()
	b.subs[ch] = struct{}{}
	b.subMu.Unlock()
	unsubscribe := func() {
		b.subMu.Lock()
		if _, ok := b.subs[ch]; ok {
			delete(b.subs, ch)
			close(ch)
		}
		b.subMu.Unlock()
	}
	return ch, unsubscribe
}

func (b *Broker) SubscriberCount() int {
	b.subMu.Lock()
	defer b.subMu.Unlock()
	return len(b.subs)
}

func (b *Broker) broadcast(ev SSEEvent) {
	b.subMu.Lock()
	defer b.subMu.Unlock()
	for ch := range b.subs {
		select {
		case ch <- ev:
		default:
			// Slow subscriber; drop oldest notification trigger rather than blocking daemon.
		}
	}
}

// StartReconciler runs the background OS discovery polling loop until ctx is canceled.
func (b *Broker) StartReconciler(ctx context.Context) {
	go func() {
		b.PurgeStaleRuns()
		// Initial scan on startup.
		_ = b.RefreshListeners(ctx)
		for {
			interval := 3 * time.Second
			if cfg, err := b.store.GetConfig(); err == nil && cfg.PollIntervalMs >= 500 {
				interval = time.Duration(cfg.PollIntervalMs) * time.Millisecond
			}
			if b.SubscriberCount() == 0 {
				// Relax polling when no UI/SSE client is attached.
				if interval < 10*time.Second {
					interval = 10 * time.Second
				}
			}
			timer := time.NewTimer(interval)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
				_ = b.RefreshListeners(ctx)
			}
		}
	}()
}

// FreshListeners returns cached listeners when younger than maxAge, or triggers a fresh OS scan.
func (b *Broker) FreshListeners(ctx context.Context, maxAge time.Duration) ([]model.LiveListener, error) {
	b.mu.RLock()
	if !b.lastUpdated.IsZero() && time.Since(b.lastUpdated) <= maxAge {
		out := make([]model.LiveListener, len(b.lastListeners))
		copy(out, b.lastListeners)
		b.mu.RUnlock()
		return out, nil
	}
	b.mu.RUnlock()

	if err := b.RefreshListeners(ctx); err != nil {
		return nil, err
	}
	return b.CachedListeners(), nil
}

// RefreshListeners performs a fresh OS scan, updates observed/bound timestamps,
// eagerly reclaims eligible leases, and broadcasts changes.
func (b *Broker) RefreshListeners(ctx context.Context) error {
	scanCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	defer cancel()

	listeners, err := b.scanner.Scan(scanCtx)
	if err != nil {
		return err
	}

	cfg, err := b.store.GetConfig()
	if err != nil {
		return err
	}
	leases, err := b.store.ListLeases()
	if err != nil {
		return err
	}
	protected, err := b.store.ListProtectedPorts()
	if err != nil {
		return err
	}

	res := discovery.Reconcile(leases, listeners, protected, cfg, false, b.daemonPID)

	// Record newly discovered drift alerts.
	newAlertSet := map[string]bool{}
	var newAlerts []model.DriftAlert
	now := time.Now().UTC()
	b.mu.Lock()
	b.lastListeners = listeners
	b.lastUpdated = now
	for _, a := range res.Alerts {
		newAlertSet[a.ID] = true
		if !b.lastAlerts[a.ID] {
			newAlerts = append(newAlerts, a)
		}
	}
	b.lastAlerts = newAlertSet
	b.mu.Unlock()

	nowStr := now.Format(time.RFC3339)

	// Touch last_active_at/last_bound_at for live leases and record observed project port hints.
	var recordProjectGroup func(pg model.ProjectGroup)
	recordProjectGroup = func(pg model.ProjectGroup) {
		isObserved := pg.Origin == model.LeaseOriginObserved || pg.Lease.Origin == model.LeaseOriginObserved || pg.Lease.RangeStart == 0
		if isObserved {
			lastPorts := make(map[string]int, len(pg.Slots))
			for _, sl := range pg.Slots {
				lastPorts[sl.Name] = sl.Port
			}
			_ = b.store.UpsertObservedProject(model.ObservedProject{
				WorktreePath: pg.Lease.WorktreePath,
				RepoRoot:     pg.Lease.RepoRoot,
				Name:         pg.Lease.Name,
				Branch:       pg.Lease.Branch,
				LastPorts:    lastPorts,
				LastSeenAt:   nowStr,
			})
		} else if pg.Live > 0 {
			_ = b.store.TouchLeaseActive(pg.Lease.ID, now)
			_ = b.store.TouchLeaseBound(pg.Lease.ID, now)
		}
		for _, ch := range pg.Children {
			recordProjectGroup(ch)
		}
	}
	for _, pg := range res.ActiveProjects {
		recordProjectGroup(pg)
	}

	// Eagerly reclaim deleted worktrees and expired agent-originated idle leases.
	b.reclaimEligibleLeases(listeners, now)

	for _, a := range newAlerts {
		ev := b.emitEvent(model.EventDriftDetected, "daemon", "", a.ExpectedLeaseID, a.Port, a.Message, map[string]any{
			"kind": a.Kind,
			"pid":  a.PID,
		})
		b.broadcast(SSEEvent{Type: "drift_alert", Data: a})
		b.broadcast(SSEEvent{Type: "handshake_event", Data: ev})
	}

	b.broadcast(SSEEvent{Type: "state_updated", Data: map[string]any{"updatedAt": nowStr}})
	return nil
}

func (b *Broker) CachedListeners() []model.LiveListener {
	b.mu.RLock()
	defer b.mu.RUnlock()
	out := make([]model.LiveListener, len(b.lastListeners))
	copy(out, b.lastListeners)
	return out
}

func (b *Broker) Health(ctx context.Context) model.HealthResponse {
	snap, err := b.Snapshot(ctx, false, false)
	if err != nil {
		return model.HealthResponse{
			OK:            false,
			Version:       Version,
			UptimeSeconds: int64(time.Since(b.startedAt).Seconds()),
			StorePath:     b.store.Path(),
			DaemonPID:     b.daemonPID,
		}
	}
	return snap.Health
}

func (b *Broker) Snapshot(ctx context.Context, showSystem, forceRefresh bool) (model.StateSnapshot, error) {
	if forceRefresh {
		_ = b.RefreshListeners(ctx)
	}
	cfg, err := b.store.GetConfig()
	if err != nil {
		return model.StateSnapshot{}, err
	}
	leases, err := b.store.ListLeases()
	if err != nil {
		return model.StateSnapshot{}, err
	}
	protected, err := b.store.ListProtectedPorts()
	if err != nil {
		return model.StateSnapshot{}, err
	}
	events, err := b.store.ListEvents(150)
	if err != nil {
		return model.StateSnapshot{}, err
	}

	listeners := b.CachedListeners()
	res := discovery.Reconcile(leases, listeners, protected, cfg, showSystem, b.daemonPID)

	blockSize := cfg.DefaultBlockSize
	if blockSize <= 0 {
		blockSize = 10
	}
	totalBlocks := 0
	if cfg.PoolEnd >= cfg.PoolStart {
		totalBlocks = ((cfg.PoolEnd - cfg.PoolStart + 1) / blockSize)
	}
	usedBlocks := 0
	for _, l := range leases {
		if l.RangeEnd >= cfg.PoolStart && l.RangeStart <= cfg.PoolEnd {
			span := l.RangeEnd - l.RangeStart + 1
			blocks := (span + blockSize - 1) / blockSize
			usedBlocks += blocks
		}
	}

	guardActive := cfg.GuardMode != model.GuardModeOff
	warningCount := len(res.Conflicts)
	if !guardActive {
		warningCount++
	}

	b.mu.RLock()
	updatedAt := b.lastUpdated
	b.mu.RUnlock()
	if updatedAt.IsZero() {
		updatedAt = time.Now().UTC()
	}

	health := model.HealthResponse{
		OK:            true,
		Version:       Version,
		UptimeSeconds: int64(time.Since(b.startedAt).Seconds()),
		StorePath:     b.store.Path(),
		ListenerCount: len(res.Listeners),
		LeaseCount:    len(leases),
		ActiveCount:   len(res.ActiveProjects),
		WarningCount:  warningCount,
		DaemonPID:     b.daemonPID,
	}

	return model.StateSnapshot{
		UpdatedAt: updatedAt.Format(time.RFC3339),
		Health:    health,
		Pool: model.PoolStats{
			Start:       cfg.PoolStart,
			End:         cfg.PoolEnd,
			BlockSize:   blockSize,
			UsedBlocks:  usedBlocks,
			TotalBlocks: totalBlocks,
		},
		ActiveProjects: res.ActiveProjects,
		IdleProjects:   res.IdleProjects,
		Unmanaged:      res.Unmanaged,
		Alerts:         res.Alerts,
		Conflicts:      res.Conflicts,
		Services:       res.Services,
		OtherListeners: res.OtherListeners,
		GuardActive:    guardActive,
		Events:         events,
		Config:         cfg,
		ProtectedPorts: protected,
		SystemPorts:    res.SystemPorts,
	}, nil
}

// Claim idempotently returns an existing lease or allocates a new contiguous port block.
func (b *Broker) Claim(ctx context.Context, req model.ClaimRequest) (model.ClaimResponse, error) {
	if strings.TrimSpace(req.ProjectPath) == "" {
		return model.ClaimResponse{}, errors.New("project_path is required")
	}
	_ = b.RefreshListeners(ctx)

	if _, err := os.Stat(req.ProjectPath); err != nil {
		return model.ClaimResponse{}, fmt.Errorf("project_path does not exist or is inaccessible: %s", req.ProjectPath)
	}

	b.claimMu.Lock()
	defer b.claimMu.Unlock()

	id, err := identity.Resolve(req.ProjectPath, req.Worktree)
	if err != nil {
		return model.ClaimResponse{}, err
	}
	cfg, err := b.store.GetConfig()
	if err != nil {
		return model.ClaimResponse{}, err
	}
	leases, err := b.store.ListLeases()
	if err != nil {
		return model.ClaimResponse{}, err
	}

	actor := req.Actor
	if actor == "" {
		if req.AgentName != "" {
			actor = "agent"
		} else {
			actor = "cli"
		}
	}

	services := normalizeServices(req.Services)
	nowStr := time.Now().UTC().Format(time.RFC3339)

	lease, status, written, err := b.claimLocked(id, cfg, leases, b.CachedListeners(), services, req, actor, nowStr)
	if err != nil {
		return model.ClaimResponse{}, err
	}

	// Mark the listener cache stale after lease mutations so the next guard check
	// observes listeners started right after claiming.
	b.mu.Lock()
	b.lastUpdated = time.Time{}
	b.mu.Unlock()

	slots := slotMap(lease.Slots)
	urls := map[string]string{}
	for name, port := range slots {
		urls[name] = fmt.Sprintf("http://localhost:%d", port)
	}

	terms := formatClaimTerms(status, lease, cfg.ContestedDefaults)

	return model.ClaimResponse{
		Status:               status,
		LeaseID:              lease.ID,
		ProjectName:          lease.Name,
		LeaseType:            lease.LeaseType,
		ParentLeaseID:        lease.ParentLeaseID,
		Branch:               lease.Branch,
		RepoRoot:             lease.RepoRoot,
		WorktreePath:         lease.WorktreePath,
		RangeStart:           lease.RangeStart,
		RangeEnd:             lease.RangeEnd,
		Slots:                slots,
		URLs:                 urls,
		ContestedPortsAvoid:  cfg.ContestedDefaults,
		ContractFilesWritten: written,
		Terms:                terms,
	}, nil
}

// ClaimV2 implements lease-on-demand for agents: if all requested slots are already live on the
// project's worktree and no lease exists, no block is allocated. Otherwise a lease is created or
// updated and merged with live slots so each slot name maps to exactly one port.
func (b *Broker) ClaimV2(ctx context.Context, req model.ClaimRequest) (model.ClaimV2Response, error) {
	if strings.TrimSpace(req.ProjectPath) == "" {
		return model.ClaimV2Response{}, errors.New("project_path is required")
	}
	if _, err := os.Stat(req.ProjectPath); err != nil {
		return model.ClaimV2Response{}, fmt.Errorf("project_path does not exist or is inaccessible: %s", req.ProjectPath)
	}

	listeners, err := b.FreshListeners(ctx, 2*time.Second)
	if err != nil {
		listeners = b.CachedListeners()
	}

	b.claimMu.Lock()
	defer b.claimMu.Unlock()

	id, err := identity.Resolve(req.ProjectPath, req.Worktree)
	if err != nil {
		return model.ClaimV2Response{}, err
	}
	cfg, err := b.store.GetConfig()
	if err != nil {
		return model.ClaimV2Response{}, err
	}
	leases, err := b.store.ListLeases()
	if err != nil {
		return model.ClaimV2Response{}, err
	}

	actor := req.Actor
	if actor == "" {
		actor = "agent"
	}
	services := normalizeServices(req.Services)
	nowStr := time.Now().UTC().Format(time.RFC3339)

	// Collect unique live listeners (by port) owned by this worktree.
	projListeners := listenersForWorktree(listeners, id.WorktreePath)
	liveBySlot := mapLiveListenersToSlots(projListeners)

	var existing *model.ProjectLease
	for i := range leases {
		if leases[i].ID == id.LeaseID || leases[i].WorktreePath == id.WorktreePath {
			cp := leases[i]
			existing = &cp
			break
		}
	}

	allRequestedLive := true
	for _, svc := range services {
		if _, ok := liveBySlot[svc]; !ok {
			allRequestedLive = false
			break
		}
	}

	ports := map[string]model.ClaimPortEntry{}

	// Observe-without-lease: every requested slot is already live and no lease exists yet.
	if existing == nil && allRequestedLive {
		for slotName, li := range liveBySlot {
			ports[slotName] = model.ClaimPortEntry{
				Port:  li.Port,
				State: "running",
				URL:   fmt.Sprintf("http://localhost:%d", li.Port),
			}
		}
		note := buildClaimV2Note(ports)
		return model.ClaimV2Response{
			Project: id.Name,
			Ports:   ports,
			Note:    note,
		}, nil
	}

	// Allocate or update lease (origin="agent" for agent requests when newly created).
	lease, _, _, err := b.claimLocked(id, cfg, leases, listeners, services, req, actor, nowStr)
	if err != nil {
		return model.ClaimV2Response{}, err
	}

	// Merge leased slots with live slots: one port per slot name, live wins.
	for _, sl := range lease.Slots {
		if li, ok := liveBySlot[sl.Name]; ok {
			ports[sl.Name] = model.ClaimPortEntry{
				Port:  li.Port,
				State: "running",
				URL:   fmt.Sprintf("http://localhost:%d", li.Port),
			}
			continue
		}
		// Check if a live listener on this worktree is bound directly to the leased slot port.
		var matchedByPort *model.LiveListener
		for i := range projListeners {
			if projListeners[i].Port == sl.Port {
				matchedByPort = &projListeners[i]
				break
			}
		}
		if matchedByPort != nil {
			ports[sl.Name] = model.ClaimPortEntry{
				Port:  matchedByPort.Port,
				State: "running",
				URL:   fmt.Sprintf("http://localhost:%d", matchedByPort.Port),
			}
			continue
		}
		ports[sl.Name] = model.ClaimPortEntry{
			Port:  sl.Port,
			State: "reserved",
		}
	}
	// Include any extra live slots on this worktree that aren't already represented.
	usedPorts := map[int]bool{}
	for _, entry := range ports {
		usedPorts[entry.Port] = true
	}
	for slotName, li := range liveBySlot {
		if _, exists := ports[slotName]; exists || usedPorts[li.Port] {
			continue
		}
		ports[slotName] = model.ClaimPortEntry{
			Port:  li.Port,
			State: "running",
			URL:   fmt.Sprintf("http://localhost:%d", li.Port),
		}
		usedPorts[li.Port] = true
	}

	return model.ClaimV2Response{
		Project: lease.Name,
		LeaseID: lease.ID,
		Ports:   ports,
		Note:    buildClaimV2Note(ports),
	}, nil
}

func (b *Broker) claimLocked(
	id identity.Identity,
	cfg model.AuthorityConfig,
	leases []model.ProjectLease,
	listeners []model.LiveListener,
	services []string,
	req model.ClaimRequest,
	actor string,
	nowStr string,
) (model.ProjectLease, string, []string, error) {
	var existing *model.ProjectLease
	for i := range leases {
		if leases[i].ID == id.LeaseID || leases[i].WorktreePath == id.WorktreePath {
			cp := leases[i]
			existing = &cp
			break
		}
	}

	var lease model.ProjectLease
	status := "granted"
	if existing != nil {
		status = "existing"
		lease = *existing
		if id.Branch != "" {
			lease.Branch = id.Branch
		}
		if lease.Origin == "" {
			lease.Origin = model.LeaseOriginUser
		}
		lease.LastActiveAt = nowStr
		lease.Slots = assignSlots(lease.RangeStart, lease.RangeSize, lease.Slots, services)
	} else {
		rangeSize := req.RangeSize
		if rangeSize <= 0 {
			rangeSize = cfg.DefaultBlockSize
		}
		if rangeSize < 4 {
			rangeSize = 4
		}
		if rangeSize > 50 {
			rangeSize = 50
		}

		protected, _ := b.store.ListProtectedPorts()

		rangeStart, allocErr := b.findFreeBlock(cfg, leases, protected, listeners, rangeSize)
		if errors.Is(allocErr, ErrPoolExhausted) {
			if reclaimed := b.reclaimEligibleLeasesLocked(leases, listeners, time.Now().UTC()); reclaimed > 0 {
				leases, _ = b.store.ListLeases()
				rangeStart, allocErr = b.findFreeBlock(cfg, leases, protected, listeners, rangeSize)
			}
		}
		if allocErr != nil {
			return model.ProjectLease{}, "", nil, allocErr
		}

		origin := model.LeaseOriginUser
		if actor == "agent" {
			origin = model.LeaseOriginAgent
		}

		lease = model.ProjectLease{
			ID:            id.LeaseID,
			Name:          id.Name,
			RepoRoot:      id.RepoRoot,
			WorktreePath:  id.WorktreePath,
			Branch:        id.Branch,
			LeaseType:     id.LeaseType,
			ParentLeaseID: id.ParentLeaseID,
			RangeStart:    rangeStart,
			RangeEnd:      rangeStart + rangeSize - 1,
			RangeSize:     rangeSize,
			Slots:         assignSlots(rangeStart, rangeSize, nil, services),
			Locked:        false,
			Origin:        origin,
			CreatedAt:     nowStr,
			LastActiveAt:  nowStr,
		}
	}

	if err := b.store.UpsertLease(lease); err != nil {
		return model.ProjectLease{}, "", nil, err
	}

	writeContracts := cfg.AutoWriteContracts
	if req.WriteContracts != nil {
		writeContracts = *req.WriteContracts
	}
	var written []string
	if writeContracts {
		written = writeContractFiles(lease, cfg)
	}

	evKind := model.EventLeaseGranted
	summary := fmt.Sprintf("Assigned %d–%d to %s", lease.RangeStart, lease.RangeEnd, formatProjectLabel(lease))
	if status == "existing" {
		evKind = model.EventLeaseReturned
		summary = fmt.Sprintf("Returned existing %d–%d for %s", lease.RangeStart, lease.RangeEnd, formatProjectLabel(lease))
	}
	ev := b.emitEvent(evKind, actor, req.AgentName, lease.ID, lease.RangeStart, summary, map[string]any{
		"status": status,
		"slots":  slotMap(lease.Slots),
		"branch": lease.Branch,
	})
	b.broadcast(SSEEvent{Type: "handshake_event", Data: ev})
	b.broadcast(SSEEvent{Type: "state_updated", Data: map[string]any{"leaseId": lease.ID}})

	return lease, status, written, nil
}

func (b *Broker) InspectPort(ctx context.Context, port int) (model.InspectResponse, error) {
	_ = b.RefreshListeners(ctx)
	cfg, err := b.store.GetConfig()
	if err != nil {
		return model.InspectResponse{}, err
	}
	leases, err := b.store.ListLeases()
	if err != nil {
		return model.InspectResponse{}, err
	}
	protected, err := b.store.ListProtectedPorts()
	if err != nil {
		return model.InspectResponse{}, err
	}

	var matchedListener *model.LiveListener
	for _, li := range b.CachedListeners() {
		if li.Port == port {
			cp := li
			matchedListener = &cp
			break
		}
	}

	var ownerLease *model.ProjectLease
	var slotName string
	for i := range leases {
		l := leases[i]
		if port >= l.RangeStart && port <= l.RangeEnd {
			cp := l
			ownerLease = &cp
			for _, sl := range l.Slots {
				if sl.Port == port {
					slotName = sl.Name
					break
				}
			}
			break
		}
		for _, sl := range l.Slots {
			if sl.Pinned && sl.Port == port {
				cp := l
				ownerLease = &cp
				slotName = sl.Name
				break
			}
		}
	}

	policy := model.PortPolicySystem
	for _, pp := range protected {
		if pp.Port == port {
			policy = pp.Policy
			if pp.Policy == model.PortPolicyPinned && pp.LeaseID != "" && ownerLease == nil {
				for i := range leases {
					if leases[i].ID == pp.LeaseID {
						cp := leases[i]
						ownerLease = &cp
						break
					}
				}
			}
			break
		}
	}
	if ownerLease != nil && policy != model.PortPolicyPinned {
		policy = model.PortPolicyLeased
	}

	status := "free"
	if matchedListener != nil {
		status = "live"
	} else if ownerLease != nil {
		status = "reserved"
	} else if policy == model.PortPolicyContested {
		status = "contested"
	}

	resp := model.InspectResponse{
		Port:   port,
		Policy: policy,
		Status: status,
	}
	if ownerLease != nil {
		resp.Owner = &model.InspectOwner{
			LeaseID:      ownerLease.ID,
			ProjectName:  ownerLease.Name,
			WorktreePath: ownerLease.WorktreePath,
			Branch:       ownerLease.Branch,
			Slot:         slotName,
			Range:        fmt.Sprintf("%d-%d", ownerLease.RangeStart, ownerLease.RangeEnd),
		}
	}
	if matchedListener != nil {
		resp.Process = &model.InspectProcess{
			PID:       matchedListener.PID,
			Command:   matchedListener.Command,
			Framework: matchedListener.Framework,
			Args:      matchedListener.Args,
			CWD:       matchedListener.CWD,
		}
	}

	switch {
	case ownerLease != nil && matchedListener != nil:
		resp.Summary = fmt.Sprintf(
			"Port %d is LEASED and LIVE for '%s' (%s, slot '%s', PID %d, %s). Do NOT terminate or bind this port from another project. Call claim_ports for your own project to receive an isolated block.",
			port, ownerLease.Name, orDefault(ownerLease.Branch, "primary"), orDefault(slotName, "range"),
			matchedListener.PID, orDefault(matchedListener.Framework, matchedListener.Command),
		)
	case ownerLease != nil:
		resp.Summary = fmt.Sprintf(
			"Port %d is RESERVED (offline) for '%s' (%s, range %d-%d). Do NOT claim or bind this port from another project.",
			port, ownerLease.Name, orDefault(ownerLease.Branch, "primary"),
			ownerLease.RangeStart, ownerLease.RangeEnd,
		)
	case policy == model.PortPolicyContested && matchedListener != nil:
		resp.Summary = fmt.Sprintf(
			"Port %d is a CONTESTED DEFAULT currently occupied by PID %d (%s). Do NOT kill it blindly; call claim_ports for your project to get an isolated block in %d-%d.",
			port, matchedListener.PID, orDefault(matchedListener.Framework, matchedListener.Command),
			cfg.PoolStart, cfg.PoolEnd,
		)
	case policy == model.PortPolicyContested:
		resp.Summary = fmt.Sprintf(
			"Port %d is a CONTESTED DEFAULT reserved away from new leases. Call claim_ports for your project to receive an isolated block in %d-%d.",
			port, cfg.PoolStart, cfg.PoolEnd,
		)
	case matchedListener != nil:
		resp.Summary = fmt.Sprintf(
			"Port %d is LIVE (unmanaged) by PID %d (%s). Inspect ownership before touching.",
			port, matchedListener.PID, orDefault(matchedListener.Framework, matchedListener.Command),
		)
	default:
		resp.Summary = fmt.Sprintf("Port %d is currently free and unmanaged.", port)
	}

	return resp, nil
}

// StopProject stops only listeners/runs strictly owned by the target leased or observed project.
func (b *Broker) StopProject(ctx context.Context, req model.StopRequest) (model.StopResponse, error) {
	_ = b.RefreshListeners(ctx)
	b.PurgeStaleRuns()

	listeners := b.CachedListeners()

	lease, err := b.resolveLease(req.LeaseID, req.ProjectPath)
	isObserved := false
	if err != nil {
		if errors.Is(err, ErrLeaseNotFound) && req.ProjectPath != "" {
			if id, idErr := identity.Resolve(req.ProjectPath, nil); idErr == nil {
				obsListeners := listenersForWorktree(listeners, id.WorktreePath)
				if len(obsListeners) > 0 {
					isObserved = true
					lease = model.ProjectLease{
						ID:            id.LeaseID,
						Name:          id.Name,
						RepoRoot:      id.RepoRoot,
						WorktreePath:  id.WorktreePath,
						Branch:        id.Branch,
						LeaseType:     id.LeaseType,
						ParentLeaseID: id.ParentLeaseID,
						Origin:        model.LeaseOriginObserved,
					}
					err = nil
				}
			}
		}
		if err != nil {
			return model.StopResponse{}, err
		}
	}

	sig := strings.ToUpper(strings.TrimSpace(req.Signal))
	if sig == "" {
		sig = "SIGTERM"
	}

	obsSlotByPort := map[int]string{}
	if isObserved {
		obsListeners := listenersForWorktree(listeners, lease.WorktreePath)
		obsNames := discovery.AssignObservedSlotNames(obsListeners)
		for i, li := range obsListeners {
			obsSlotByPort[li.Port] = obsNames[i]
		}
	}

	var targetPort int
	if req.Slot != "" {
		found := false
		for _, sl := range lease.Slots {
			if sl.Name == req.Slot {
				targetPort = sl.Port
				found = true
				break
			}
		}
		if !found && isObserved {
			for port, name := range obsSlotByPort {
				if name == req.Slot {
					targetPort = port
					found = true
					break
				}
			}
		}
		if !found {
			// Also allow matching a live owned listener by framework-derived slot name.
			for _, li := range listeners {
				if li.InferredProjectPath == lease.WorktreePath && discovery.SlotNameForListener(li) == req.Slot {
					targetPort = li.Port
					found = true
					break
				}
			}
		}
		if !found {
			return model.StopResponse{}, fmt.Errorf("slot %q not found on project %s", req.Slot, lease.ID)
		}
	}

	// Only verified runs remain after PurgeStaleRuns; re-verify before signaling.
	rawRuns, _ := b.store.ListRuns(lease.ID)
	var runs []model.ManagedRun
	runByPID := map[int]model.ManagedRun{}
	runPGIDByPID := map[int]int{}
	runPGIDByPort := map[int]int{}
	managedPGIDs := map[int]bool{}
	for _, r := range rawRuns {
		switch checkRun(r) {
		case runGone:
			_ = b.store.DeleteRun(r.ID)
			continue
		case runUnknown:
			continue
		}
		runs = append(runs, r)
		if r.PID > 0 {
			runByPID[r.PID] = r
		}
		if r.PGID > 1 {
			managedPGIDs[r.PGID] = true
			if r.PID > 0 {
				runPGIDByPID[r.PID] = r.PGID
			}
			if r.Port > 0 {
				runPGIDByPort[r.Port] = r.PGID
			}
		}
	}

	stopped := []model.StoppedTarget{}
	alreadyStopped := []string{}
	skippedForeign := []model.SkippedForeign{}
	signaledPIDs := map[int]bool{}
	signaledPGIDs := map[int]bool{}

	homeDir, _ := os.UserHomeDir()
	cleanHome := ""
	if homeDir != "" {
		cleanHome = filepath.Clean(homeDir)
	}
	isUnknownCWD := func(li model.LiveListener) bool {
		if li.InferredProjectPath != "" {
			return false
		}
		if li.CWD == "" || li.CWD == "/" || li.CWD == string(filepath.Separator) {
			return true
		}
		if cleanHome != "" && filepath.Clean(li.CWD) == cleanHome {
			return true
		}
		return true
	}

	for _, li := range listeners {
		inRange := lease.RangeStart > 0 && li.Port >= lease.RangeStart && li.Port <= lease.RangeEnd
		pinnedOnLease := false
		slotName := ""
		for _, sl := range lease.Slots {
			if sl.Port == li.Port {
				slotName = sl.Name
				if sl.Pinned {
					pinnedOnLease = true
				}
				break
			}
		}
		if slotName == "" {
			if n, ok := obsSlotByPort[li.Port]; ok {
				slotName = n
			} else if li.InferredProjectPath == lease.WorktreePath {
				slotName = discovery.SlotNameForListener(li)
			}
		}

		// Strict ownership check: cwd must resolve to targetWorktreePath OR match a verified managed run.
		cwdOwned := li.InferredProjectPath != "" && li.InferredProjectPath == lease.WorktreePath
		_, verifiedRunPID := runByPID[li.PID]
		verifiedRunPGID := li.PGID > 1 && managedPGIDs[li.PGID]
		isOwned := cwdOwned || verifiedRunPID || verifiedRunPGID

		if !isOwned {
			if (inRange || pinnedOnLease) && (targetPort == 0 || li.Port == targetPort) {
				reason := fmt.Sprintf("process cwd belongs to %s", li.InferredProjectPath)
				if isUnknownCWD(li) {
					reason = "unknown cwd (cannot verify ownership)"
				}
				skippedForeign = append(skippedForeign, model.SkippedForeign{
					Port:        li.Port,
					PID:         li.PID,
					Reason:      reason,
					ProjectName: li.InferredProjectName,
				})
			}
			continue
		}

		if req.Slot != "" && targetPort > 0 && li.Port != targetPort && slotName != req.Slot {
			continue
		}

		// Skip ephemeral helper ports (>=49152) on project-wide observed stops unless verified by a managed run.
		if isObserved && req.Slot == "" && li.Port >= 49152 && !verifiedRunPID && !verifiedRunPGID && strings.HasPrefix(discovery.SlotNameForListener(li), "port-") {
			continue
		}

		if !signaledPIDs[li.PID] {
			pgid := li.PGID
			if rg, ok := runPGIDByPID[li.PID]; ok && rg > 1 {
				pgid = rg
			} else if rg, ok := runPGIDByPort[li.Port]; ok && rg > 1 {
				pgid = rg
			}
			killGroup := managedPGIDs[pgid]
			if err := sendProcessSignal(li.PID, pgid, sig, killGroup); err == nil {
				signaledPIDs[li.PID] = true
				if killGroup && pgid > 1 {
					signaledPGIDs[pgid] = true
				}
				stopped = append(stopped, model.StoppedTarget{
					Slot: slotName,
					Port: li.Port,
					PID:  li.PID,
					PGID: pgid,
				})
			}
		}
	}

	// Signal any remaining verified `pa run` process groups for this lease/slot.
	for _, r := range runs {
		if req.Slot != "" && r.SlotName != req.Slot {
			continue
		}
		if signaledPIDs[r.PID] || (r.PGID > 1 && signaledPGIDs[r.PGID]) {
			continue
		}
		// Re-check immediately before signalling: the listener loop above took time.
		if state := checkRun(r); state != runVerified {
			if state == runGone {
				_ = b.store.DeleteRun(r.ID)
			}
			continue
		}
		if err := sendProcessSignal(r.PID, r.PGID, sig, r.PGID > 1); err == nil {
			signaledPIDs[r.PID] = true
			if r.PGID > 1 {
				signaledPGIDs[r.PGID] = true
			}
			stopped = append(stopped, model.StoppedTarget{
				Slot: r.SlotName,
				Port: r.Port,
				PID:  r.PID,
				PGID: r.PGID,
			})
		}
	}

	if req.Slot != "" && len(stopped) == 0 {
		alreadyStopped = append(alreadyStopped, req.Slot)
	} else if len(stopped) == 0 {
		for _, sl := range lease.Slots {
			alreadyStopped = append(alreadyStopped, sl.Name)
		}
	}

	// Clean up matching managed_runs rows for stopped PIDs/PGIDs or targeted slot.
	for _, r := range runs {
		if signaledPIDs[r.PID] || (r.PGID > 1 && signaledPGIDs[r.PGID]) || req.Slot == "" || r.SlotName == req.Slot {
			_ = b.store.DeleteRun(r.ID)
		}
	}

	actor := orDefault(req.Actor, "cli")
	if req.AgentName != "" && req.Actor == "" {
		actor = "agent"
	}
	var summary string
	if isObserved {
		summary = fmt.Sprintf("Stopped %d process(es) for %s", len(stopped), formatProjectLabel(lease))
	} else {
		summary = fmt.Sprintf("Stopped %d process(es) for %s (reservation %d–%d kept intact)", len(stopped), formatProjectLabel(lease), lease.RangeStart, lease.RangeEnd)
	}
	ev := b.emitEvent(model.EventProjectStopped, actor, req.AgentName, lease.ID, targetPort, summary, map[string]any{
		"stopped":        stopped,
		"skippedForeign": skippedForeign,
		"signal":         sig,
	})
	b.broadcast(SSEEvent{Type: "handshake_event", Data: ev})

	// Schedule quick refresh so UI reflects stopped sockets promptly.
	go func() {
		time.Sleep(350 * time.Millisecond)
		_ = b.RefreshListeners(context.Background())
	}()

	return model.StopResponse{
		LeaseID:        lease.ID,
		ProjectName:    lease.Name,
		Stopped:        stopped,
		AlreadyStopped: alreadyStopped,
		SkippedForeign: skippedForeign,
		Summary:        summary,
	}, nil
}

func (b *Broker) ReleaseProject(ctx context.Context, req model.ReleaseRequest) (model.ReleaseResponse, error) {
	_ = b.RefreshListeners(ctx)

	b.claimMu.Lock()
	defer b.claimMu.Unlock()

	lease, err := b.resolveLease(req.LeaseID, req.ProjectPath)
	if err != nil {
		return model.ReleaseResponse{}, err
	}
	if lease.Locked && !req.Force {
		return model.ReleaseResponse{}, fmt.Errorf("%w: %s (use force=true to release)", ErrLeaseLocked, lease.ID)
	}

	liveCount := 0
	for _, li := range b.CachedListeners() {
		if li.Port >= lease.RangeStart && li.Port <= lease.RangeEnd {
			liveCount++
		}
	}
	if liveCount > 0 && !req.Force {
		return model.ReleaseResponse{}, fmt.Errorf("%w: %s has %d live listener(s); stop them first or pass force=true", ErrLeaseHasLive, lease.ID, liveCount)
	}

	if err := b.store.DeleteLease(lease.ID); err != nil {
		return model.ReleaseResponse{}, err
	}

	actor := orDefault(req.Actor, "cli")
	if req.AgentName != "" && req.Actor == "" {
		actor = "agent"
	}
	summary := fmt.Sprintf("Released block %d–%d from %s", lease.RangeStart, lease.RangeEnd, formatProjectLabel(lease))
	ev := b.emitEvent(model.EventLeaseReleased, actor, req.AgentName, lease.ID, lease.RangeStart, summary, nil)
	b.broadcast(SSEEvent{Type: "handshake_event", Data: ev})
	b.broadcast(SSEEvent{Type: "state_updated", Data: map[string]any{"released": lease.ID}})

	return model.ReleaseResponse{
		Released:    true,
		LeaseID:     lease.ID,
		ProjectName: lease.Name,
		RangeStart:  lease.RangeStart,
		RangeEnd:    lease.RangeEnd,
		Summary:     summary,
	}, nil
}

func (b *Broker) AdoptPort(ctx context.Context, port int, req model.AdoptRequest) (model.ClaimResponse, error) {
	_ = b.RefreshListeners(ctx)
	var target *model.LiveListener
	for _, li := range b.CachedListeners() {
		if li.Port == port {
			cp := li
			target = &cp
			break
		}
	}
	if target == nil {
		return model.ClaimResponse{}, fmt.Errorf("%w: :%d", ErrPortNotLive, port)
	}
	projPath := target.InferredProjectPath
	if projPath == "" {
		projPath = target.CWD
	}
	if projPath == "" || projPath == "/" {
		return model.ClaimResponse{}, fmt.Errorf("cannot determine project path for PID %d on :%d", target.PID, port)
	}

	resp, err := b.Claim(ctx, model.ClaimRequest{
		ProjectPath: projPath,
		Services:    []string{"web", "api"},
		Actor:       orDefault(req.Actor, "ui"),
		AgentName:   req.AgentName,
	})
	if err != nil {
		return model.ClaimResponse{}, err
	}
	ev := b.emitEvent(model.EventPortAdopted, orDefault(req.Actor, "ui"), req.AgentName, resp.LeaseID, port,
		fmt.Sprintf("Adopted :%d (%s) into block %d–%d", port, resp.ProjectName, resp.RangeStart, resp.RangeEnd), nil)
	b.broadcast(SSEEvent{Type: "handshake_event", Data: ev})
	return resp, nil
}

func (b *Broker) KillPort(ctx context.Context, port int, req model.KillRequest) error {
	_ = b.RefreshListeners(ctx)
	var target *model.LiveListener
	for _, li := range b.CachedListeners() {
		if li.Port == port {
			cp := li
			target = &cp
			break
		}
	}
	if target == nil {
		return fmt.Errorf("%w: :%d", ErrPortNotLive, port)
	}
	if req.PID > 0 && target.PID != req.PID {
		return fmt.Errorf("%w: port :%d is now PID %d, expected %d", ErrPIDMismatch, port, target.PID, req.PID)
	}
	sig := orDefault(strings.ToUpper(req.Signal), "SIGTERM")
	if err := sendProcessSignal(target.PID, target.PGID, sig, false); err != nil {
		return err
	}
	summary := fmt.Sprintf("User terminated PID %d (%s) on :%d", target.PID, orDefault(target.Framework, target.Command), port)
	ev := b.emitEvent(model.EventProjectStopped, orDefault(req.Actor, "ui"), "", target.OwnerLeaseID, port, summary, map[string]any{
		"pid":    target.PID,
		"signal": sig,
	})
	b.broadcast(SSEEvent{Type: "handshake_event", Data: ev})
	go func() {
		time.Sleep(350 * time.Millisecond)
		_ = b.RefreshListeners(context.Background())
	}()
	return nil
}

func (b *Broker) SetLocked(leaseID string, locked bool) (model.ProjectLease, error) {
	b.claimMu.Lock()
	defer b.claimMu.Unlock()
	if err := b.store.SetLeaseLocked(leaseID, locked); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return model.ProjectLease{}, ErrLeaseNotFound
		}
		return model.ProjectLease{}, err
	}
	lease, err := b.store.GetLease(leaseID)
	if err != nil {
		return model.ProjectLease{}, err
	}
	b.broadcast(SSEEvent{Type: "state_updated", Data: map[string]any{"leaseId": leaseID, "locked": locked}})
	return lease, nil
}

func (b *Broker) RegisterRun(run model.ManagedRun) error {
	if run.ID == "" {
		run.ID = shortRandID()
	}
	if run.StartedAt == "" {
		run.StartedAt = time.Now().UTC().Format(time.RFC3339)
	}
	if run.ProcStartedAt == "" && run.PID > 0 {
		if st, err := procstart.StartTime(run.PID); err == nil {
			run.ProcStartedAt = st
		}
	}
	return b.store.RecordRun(run)
}

func (b *Broker) UnregisterRun(runID string) error {
	return b.store.DeleteRun(runID)
}

// PurgeStaleRuns deletes managed_runs rows that provably no longer describe a
// live `run` child, without sending any signals. Rows whose process could not
// be looked up are kept.
func (b *Broker) PurgeStaleRuns() int {
	runs, err := b.store.ListRuns("")
	if err != nil {
		return 0
	}
	purged := 0
	for _, r := range runs {
		if checkRun(r) == runGone {
			if err := b.store.DeleteRun(r.ID); err == nil {
				purged++
			}
		}
	}
	return purged
}

type runLiveness int

const (
	// runGone: the process exited, its PID now belongs to another process, or
	// no start time was recorded so identity can never be proven. Forget the row.
	runGone runLiveness = iota
	// runVerified: PID and start time both match. Safe to signal.
	runVerified
	// runUnknown: the OS lookup failed. Neither signal nor forget.
	runUnknown
)

// procStartTime is the OS start-time lookup; tests replace it to simulate lookup failures.
var procStartTime = procstart.StartTime

func checkRun(r model.ManagedRun) runLiveness {
	if r.PID <= 0 || r.ProcStartedAt == "" {
		return runGone
	}
	got, err := procStartTime(r.PID)
	if err != nil {
		if errors.Is(err, procstart.ErrNotFound) {
			return runGone
		}
		return runUnknown
	}
	if got != r.ProcStartedAt {
		return runGone
	}
	return runVerified
}

func (b *Broker) UpdateConfig(patch model.ConfigPatch) (model.AuthorityConfig, error) {
	b.claimMu.Lock()
	defer b.claimMu.Unlock()
	cfg, err := b.store.GetConfig()
	if err != nil {
		return cfg, err
	}
	if patch.PoolStart != nil && *patch.PoolStart > 1024 && *patch.PoolStart < 65500 {
		cfg.PoolStart = *patch.PoolStart
	}
	if patch.PoolEnd != nil && *patch.PoolEnd > cfg.PoolStart && *patch.PoolEnd <= 65535 {
		cfg.PoolEnd = *patch.PoolEnd
	}
	if patch.DefaultBlockSize != nil && *patch.DefaultBlockSize >= 4 && *patch.DefaultBlockSize <= 50 {
		cfg.DefaultBlockSize = *patch.DefaultBlockSize
	}
	if patch.GuardMode != nil && isValidGuardMode(*patch.GuardMode) {
		cfg.GuardMode = *patch.GuardMode
	}
	if patch.LaunchGuardMode != nil && isValidGuardMode(*patch.LaunchGuardMode) {
		cfg.LaunchGuardMode = *patch.LaunchGuardMode
	}
	if patch.AutoWriteContracts != nil {
		cfg.AutoWriteContracts = *patch.AutoWriteContracts
	}
	if patch.ContestedDefaults != nil {
		cfg.ContestedDefaults = *patch.ContestedDefaults
		_ = b.store.SyncContestedDefaults(*patch.ContestedDefaults)
	}
	if patch.IgnoredProcesses != nil {
		cfg.IgnoredProcesses = *patch.IgnoredProcesses
	}
	if patch.PollIntervalMs != nil && *patch.PollIntervalMs >= 1000 && *patch.PollIntervalMs <= 60000 {
		cfg.PollIntervalMs = *patch.PollIntervalMs
	}
	if patch.WorktreeTTLHours != nil && *patch.WorktreeTTLHours >= 1 {
		cfg.WorktreeTTLHours = *patch.WorktreeTTLHours
	}
	if err := b.store.SaveConfig(cfg); err != nil {
		return cfg, err
	}
	b.broadcast(SSEEvent{Type: "state_updated", Data: map[string]any{"configUpdated": true}})
	return cfg, nil
}

func (b *Broker) RecordGuardEvent(kind model.HandshakeEventKind, agentName, leaseID string, port int, summary string, details map[string]any) {
	ev := b.emitEvent(kind, "hook", agentName, leaseID, port, summary, details)
	b.broadcast(SSEEvent{Type: "handshake_event", Data: ev})
}

func (b *Broker) RecordGuardFailOpen(agentName, command, reason string) {
	summary := fmt.Sprintf("Guard failed open: %s", reason)
	ev := b.emitEvent(model.EventGuardFailOpen, "hook", agentName, "", 0, summary, map[string]any{
		"command": command,
		"reason":  reason,
	})
	b.broadcast(SSEEvent{Type: "handshake_event", Data: ev})
}

func (b *Broker) resolveLease(leaseID, projectPath string) (model.ProjectLease, error) {
	if leaseID != "" {
		l, err := b.store.GetLease(leaseID)
		if err == nil {
			return l, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return model.ProjectLease{}, err
		}
	}
	if projectPath != "" {
		id, err := identity.Resolve(projectPath, nil)
		if err == nil {
			if l, err := b.store.GetLease(id.LeaseID); err == nil {
				return l, nil
			}
			if l, err := b.store.GetLeaseByWorktree(id.WorktreePath); err == nil {
				return l, nil
			}
		}
	}
	return model.ProjectLease{}, ErrLeaseNotFound
}

func (b *Broker) findFreeBlock(
	cfg model.AuthorityConfig,
	leases []model.ProjectLease,
	protected []model.ProtectedPort,
	listeners []model.LiveListener,
	blockSize int,
) (int, error) {
	stride := cfg.DefaultBlockSize
	if stride <= 0 {
		stride = blockSize
	}
	occupied := func(start, end int) bool {
		for p := start; p <= end; p++ {
			if IsDeniedPort(p) {
				return true
			}
		}
		for _, l := range leases {
			if start <= l.RangeEnd && end >= l.RangeStart {
				return true
			}
		}
		for _, pp := range protected {
			if pp.Policy == model.PortPolicyPinned && pp.Port >= start && pp.Port <= end {
				return true
			}
		}
		for _, li := range listeners {
			if li.Port >= start && li.Port <= end {
				return true
			}
		}
		return false
	}

	for start := cfg.PoolStart; start+blockSize-1 <= cfg.PoolEnd; start += stride {
		if !occupied(start, start+blockSize-1) {
			return start, nil
		}
	}
	return 0, fmt.Errorf("%w: no free contiguous block of %d ports in %d–%d", ErrPoolExhausted, blockSize, cfg.PoolStart, cfg.PoolEnd)
}

func (b *Broker) reclaimEligibleLeases(listeners []model.LiveListener, now time.Time) int {
	b.claimMu.Lock()
	defer b.claimMu.Unlock()
	leases, err := b.store.ListLeases()
	if err != nil {
		return 0
	}
	return b.reclaimEligibleLeasesLocked(leases, listeners, now)
}

func (b *Broker) reclaimEligibleLeasesLocked(leases []model.ProjectLease, listeners []model.LiveListener, now time.Time) int {
	reclaimed := 0
	for _, l := range leases {
		if l.Locked {
			continue
		}
		hasLive := false
		for _, li := range listeners {
			if (li.Port >= l.RangeStart && li.Port <= l.RangeEnd) || (li.InferredProjectPath != "" && li.InferredProjectPath == l.WorktreePath) {
				hasLive = true
				break
			}
		}
		if hasLive {
			continue
		}

		reason := ""
		if l.LeaseType == model.LeaseTypeWorktree || l.Origin == model.LeaseOriginAgent {
			if _, err := os.Stat(l.WorktreePath); os.IsNotExist(err) {
				reason = "worktree directory no longer exists"
			}
		}
		if reason == "" && l.Origin == model.LeaseOriginAgent {
			tsStr := l.LastBoundAt
			if tsStr == "" {
				tsStr = l.LastActiveAt
			}
			if tsStr == "" {
				tsStr = l.CreatedAt
			}
			if lastSeen, err := time.Parse(time.RFC3339, tsStr); err == nil && now.Sub(lastSeen) > agentLeaseIdleTTL {
				reason = "agent lease idle > 14 days"
			}
		}
		if reason == "" {
			continue
		}

		if err := b.store.DeleteLease(l.ID); err == nil {
			reclaimed++
			b.emitEvent(model.EventLeaseReleased, "daemon", "", l.ID, l.RangeStart,
				fmt.Sprintf("Reclaimed lease %s (%d–%d): %s", l.ID, l.RangeStart, l.RangeEnd, reason), nil)
		}
	}
	return reclaimed
}

func (b *Broker) emitEvent(kind model.HandshakeEventKind, actor, agentName, leaseID string, port int, summary string, details map[string]any) model.HandshakeEvent {
	ev := model.HandshakeEvent{
		ID:        shortRandID(),
		Timestamp: time.Now().UTC().Format(time.RFC3339),
		Kind:      kind,
		Actor:     actor,
		AgentName: agentName,
		LeaseID:   leaseID,
		Port:      port,
		Summary:   summary,
		Details:   details,
	}
	_ = b.store.AppendEvent(ev)
	return ev
}

func listenersForWorktree(listeners []model.LiveListener, worktreePath string) []model.LiveListener {
	if worktreePath == "" {
		return nil
	}
	cleanTarget := filepath.Clean(worktreePath)
	seenPort := map[int]bool{}
	var out []model.LiveListener
	for _, li := range listeners {
		if seenPort[li.Port] {
			continue
		}
		matched := false
		if li.InferredProjectPath != "" && filepath.Clean(li.InferredProjectPath) == cleanTarget {
			matched = true
		} else if li.InferredProjectPath == "" && li.CWD != "" && li.CWD != "/" {
			if id, err := identity.Resolve(li.CWD, nil); err == nil && filepath.Clean(id.WorktreePath) == cleanTarget {
				matched = true
			}
		}
		if matched {
			seenPort[li.Port] = true
			out = append(out, li)
		}
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Port != out[j].Port {
			return out[i].Port < out[j].Port
		}
		return out[i].PID < out[j].PID
	})
	return out
}

func mapLiveListenersToSlots(listeners []model.LiveListener) map[string]model.LiveListener {
	names := discovery.AssignObservedSlotNames(listeners)
	out := make(map[string]model.LiveListener, len(listeners))
	for i, li := range listeners {
		out[names[i]] = li
	}
	return out
}

func buildClaimV2Note(ports map[string]model.ClaimPortEntry) string {
	var running, reserved []string
	for name := range ports {
		if ports[name].State == "running" {
			running = append(running, name)
		} else {
			reserved = append(reserved, name)
		}
	}
	sort.Strings(running)
	sort.Strings(reserved)

	parts := []string{}
	if len(running) == 1 {
		n := running[0]
		parts = append(parts, fmt.Sprintf("%s is already running on %d: use it, do not start another.", n, ports[n].Port))
	} else if len(running) > 1 {
		items := make([]string, len(running))
		for i, n := range running {
			items[i] = fmt.Sprintf("%s=%d", n, ports[n].Port)
		}
		parts = append(parts, fmt.Sprintf("Already running (%s): use them, do not start duplicates.", strings.Join(items, ", ")))
	}
	if len(reserved) == 1 {
		n := reserved[0]
		parts = append(parts, fmt.Sprintf("Start %s with: port-authority run --slot %s -- <command>", n, n))
	} else if len(reserved) > 1 {
		parts = append(parts, fmt.Sprintf("Start %s with: port-authority run --slot <slot> -- <command>", strings.Join(reserved, ", ")))
	}
	return strings.Join(parts, " ")
}

var defaultSlotOffsets = map[string]int{
	"web":      0,
	"frontend": 0,
	"ui":       0,
	"api":      1,
	"backend":  1,
	"server":   1,
	"db":       2,
	"database": 2,
	"postgres": 2,
	"cache":    3,
	"redis":    3,
	"valkey":   3,
	"worker":   4,
	"queue":    4,
	"debug":    8,
	"inspect":  8,
	"test":     9,
	"e2e":      9,
}

func normalizeServices(services []string) []string {
	if len(services) == 0 {
		return []string{"web", "api"}
	}
	seen := map[string]bool{}
	out := []string{}
	for _, raw := range services {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == "" || seen[s] {
			continue
		}
		seen[s] = true
		out = append(out, s)
	}
	if len(out) == 0 {
		return []string{"web", "api"}
	}
	return out
}

func assignSlots(rangeStart, rangeSize int, existing []model.PortSlot, services []string) []model.PortSlot {
	// Slots that an older release placed on a now-denied port are moved inside
	// the block; a slot the user pinned stays where they put it.
	slots := make([]model.PortSlot, 0, len(existing))
	var rehome []model.PortSlot
	for _, sl := range existing {
		if !sl.Pinned && IsDeniedPort(sl.Port) {
			rehome = append(rehome, sl)
			continue
		}
		slots = append(slots, sl)
	}

	byName := map[string]bool{}
	usedOffsets := map[int]bool{}
	for _, sl := range slots {
		byName[strings.ToLower(sl.Name)] = true
		if sl.Offset >= 0 && sl.Offset < rangeSize {
			usedOffsets[sl.Offset] = true
		}
	}

	nextFreeOffset := func() int {
		for off := 0; off < rangeSize; off++ {
			if !usedOffsets[off] && !IsDeniedPort(rangeStart+off) {
				return off
			}
		}
		return -1
	}

	for _, sl := range rehome {
		byName[strings.ToLower(sl.Name)] = true
		if off := nextFreeOffset(); off >= 0 {
			usedOffsets[off] = true
			sl.Offset = off
			sl.Port = rangeStart + off
		}
		slots = append(slots, sl)
	}

	for _, name := range services {
		if byName[name] {
			continue
		}
		off, ok := defaultSlotOffsets[name]
		if !ok || off >= rangeSize || usedOffsets[off] || IsDeniedPort(rangeStart+off) {
			off = nextFreeOffset()
		}
		if off < 0 {
			continue
		}
		usedOffsets[off] = true
		byName[name] = true
		slots = append(slots, model.PortSlot{
			Name:   name,
			Offset: off,
			Port:   rangeStart + off,
		})
	}

	sort.Slice(slots, func(i, j int) bool {
		return slots[i].Offset < slots[j].Offset
	})
	return slots
}

func writeContractFiles(lease model.ProjectLease, cfg model.AuthorityConfig) []string {
	written := []string{}
	if _, err := os.Stat(lease.WorktreePath); err != nil {
		return written
	}

	manifest := map[string]any{
		"lease_id":     lease.ID,
		"project_name": lease.Name,
		"lease_type":   lease.LeaseType,
		"branch":       lease.Branch,
		"range_start":  lease.RangeStart,
		"range_end":    lease.RangeEnd,
		"slots":        slotMap(lease.Slots),
		"daemon_url":   fmt.Sprintf("http://%s:%d", cfg.DaemonHost, cfg.DaemonPort),
		"updated_at":   time.Now().UTC().Format(time.RFC3339),
	}
	if b, err := json.MarshalIndent(manifest, "", "  "); err == nil {
		p := filepath.Join(lease.WorktreePath, ".port-authority.json")
		if os.WriteFile(p, append(b, '\n'), 0o644) == nil {
			written = append(written, ".port-authority.json")
		}
	}

	var envBuf strings.Builder
	fmt.Fprintf(&envBuf, "# Generated by Port Authority — do not commit\n")
	fmt.Fprintf(&envBuf, "PA_PROJECT_ID=%s\n", lease.ID)
	fmt.Fprintf(&envBuf, "PA_RANGE_START=%d\n", lease.RangeStart)
	fmt.Fprintf(&envBuf, "PA_RANGE_END=%d\n", lease.RangeEnd)
	if webPort, ok := slotMap(lease.Slots)["web"]; ok {
		fmt.Fprintf(&envBuf, "PORT=%d\n", webPort)
	}
	for _, sl := range lease.Slots {
		key := strings.ToUpper(strings.ReplaceAll(sl.Name, "-", "_"))
		fmt.Fprintf(&envBuf, "PA_PORT_%s=%d\n", key, sl.Port)
	}
	envPath := filepath.Join(lease.WorktreePath, ".env.ports")
	if os.WriteFile(envPath, []byte(envBuf.String()), 0o644) == nil {
		written = append(written, ".env.ports")
	}
	return written
}

func formatClaimTerms(status string, lease model.ProjectLease, contested []int) string {
	heading := "GRANTED"
	if status == "existing" {
		heading = "RETURNED (EXISTING LEASE)"
	}
	parts := make([]string, 0, len(lease.Slots))
	for _, sl := range lease.Slots {
		parts = append(parts, fmt.Sprintf("%s=%d", sl.Name, sl.Port))
	}
	cStrs := make([]string, 0, len(contested))
	for _, p := range contested {
		cStrs = append(cStrs, fmt.Sprintf("%d", p))
	}
	return fmt.Sprintf(
		"PORT AUTHORITY HANDSHAKE — %s. Project '%s' (%s) owns contiguous range %d–%d (%s). Contested default ports (%s) are reserved away from new leases. Rules: (1) Bind services only within %d–%d with strict port binding (no silent auto-increment). (2) Do not kill or bind processes outside this range. (3) Use stop_project_ports(\"%s\") or 'pa stop' to stop this project cleanly.",
		heading, lease.Name, orDefault(lease.Branch, "primary"),
		lease.RangeStart, lease.RangeEnd, strings.Join(parts, ", "),
		strings.Join(cStrs, ", "),
		lease.RangeStart, lease.RangeEnd, lease.WorktreePath,
	)
}

func slotMap(slots []model.PortSlot) map[string]int {
	m := make(map[string]int, len(slots))
	for _, sl := range slots {
		m[sl.Name] = sl.Port
	}
	return m
}

func formatProjectLabel(lease model.ProjectLease) string {
	if lease.Branch != "" {
		return fmt.Sprintf("%s [%s]", lease.Name, lease.Branch)
	}
	return lease.Name
}

func isValidGuardMode(m model.GuardMode) bool {
	return m == model.GuardModeOff || m == model.GuardModeWarn || m == model.GuardModeBlock
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}

func shortRandID() string {
	var buf [6]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}
