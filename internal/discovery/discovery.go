package discovery

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/EricBintner/PortAuthority/internal/identity"
	"github.com/EricBintner/PortAuthority/internal/model"
)

// Scanner inspects live listening TCP sockets from the operating system.
type Scanner interface {
	Scan(ctx context.Context) ([]model.LiveListener, error)
}

// ReconcileResult contains grouped project views, services, other listeners, and alerts/conflicts.
type ReconcileResult struct {
	ActiveProjects []model.ProjectGroup
	IdleProjects   []model.ProjectGroup
	Unmanaged      []model.UnmanagedGroup
	Alerts         []model.DriftAlert
	Conflicts      []model.DriftAlert
	Services       []model.ServiceGroup
	OtherListeners []model.LiveListener
	SystemPorts    []model.LiveListener
	Listeners      []model.LiveListener
}

// Reconcile combines persistent leases with live OS listeners and builds UI/API groups and drift alerts.
func Reconcile(
	leases []model.ProjectLease,
	rawListeners []model.LiveListener,
	protected []model.ProtectedPort,
	cfg model.AuthorityConfig,
	showSystem bool,
	daemonPID int,
) ReconcileResult {
	now := time.Now().UTC().Format(time.RFC3339)

	ignoredSet := make(map[string]struct{}, len(cfg.IgnoredProcesses))
	for _, p := range cfg.IgnoredProcesses {
		ignoredSet[strings.ToLower(strings.TrimSpace(p))] = struct{}{}
	}
	protectedMap := make(map[int]model.ProtectedPort, len(protected))
	for _, pp := range protected {
		protectedMap[pp.Port] = pp
	}
	contestedSet := make(map[int]struct{}, len(cfg.ContestedDefaults))
	for _, p := range cfg.ContestedDefaults {
		contestedSet[p] = struct{}{}
	}
	for port, pp := range protectedMap {
		if pp.Policy == model.PortPolicyContested {
			contestedSet[port] = struct{}{}
		}
	}

	leaseByID := make(map[string]model.ProjectLease, len(leases))
	leaseByPort := make(map[int]model.ProjectLease, len(leases)*10)
	leaseByWorktree := make(map[string]model.ProjectLease, len(leases))
	leaseByRepoRoot := make(map[string]model.ProjectLease, len(leases))
	for _, l := range leases {
		leaseByID[l.ID] = l
		leaseByWorktree[l.WorktreePath] = l
		if l.LeaseType == model.LeaseTypePrimary {
			leaseByRepoRoot[l.RepoRoot] = l
		} else if _, exists := leaseByRepoRoot[l.RepoRoot]; !exists {
			leaseByRepoRoot[l.RepoRoot] = l
		}
		for p := l.RangeStart; p <= l.RangeEnd; p++ {
			if p > 0 {
				leaseByPort[p] = l
			}
		}
		for _, sl := range l.Slots {
			if sl.Pinned {
				leaseByPort[sl.Port] = l
			}
		}
	}

	homeDir, _ := os.UserHomeDir()
	cleanHome := ""
	if homeDir != "" {
		cleanHome = filepath.Clean(homeDir)
	}

	// Copy listeners so callers don't observe unexpected aliasing, and keep ALL listeners per port.
	listeners := make([]model.LiveListener, 0, len(rawListeners))
	liveByPort := make(map[int][]model.LiveListener, len(rawListeners))
	for _, li := range rawListeners {
		liCopy := li
		if liCopy.Protocol == "" {
			liCopy.Protocol = "tcp"
		}
		// Tag Port Authority's own daemon socket as system so it never flags itself as drift.
		if liCopy.Port == cfg.DaemonPort || (daemonPID > 0 && liCopy.PID == daemonPID) {
			liCopy.Policy = model.PortPolicySystem
			liCopy.Framework = "port-authority"
		} else if pp, ok := protectedMap[liCopy.Port]; ok {
			liCopy.Policy = pp.Policy
			if pp.LeaseID != "" {
				liCopy.OwnerLeaseID = pp.LeaseID
			}
		}
		if liCopy.Policy == "" {
			liCopy.Policy = model.PortPolicySystem
		}
		listeners = append(listeners, liCopy)
		liveByPort[liCopy.Port] = append(liveByPort[liCopy.Port], liCopy)
	}

	// Map matched listeners by (leaseID, port) keeping all listeners on the same port.
	slotListeners := make(map[string]map[int][]model.LiveListener)
	driftedByLease := make(map[string][]driftedEntry)
	squatBySlot := make(map[string]map[int]string)

	var systemPorts []model.LiveListener
	var alerts []model.DriftAlert
	var conflicts []model.DriftAlert

	// Detect split-bind conflicts across distinct non-ignored PIDs listening on the same port with overlapping or localhost-splitting bind addresses.
	splitBindAlerts := detectSplitBindConflicts(liveByPort, cfg.DaemonPort, ignoredSet, now)
	alerts = append(alerts, splitBindAlerts...)
	conflicts = append(conflicts, splitBindAlerts...)

	// Observed git projects (no persistent lease).
	type observedBucket struct {
		id        identity.Identity
		listeners []observedEntry
	}
	observedMap := map[string]*observedBucket{}
	serviceMap := map[string]*model.ServiceGroup{}
	otherListeners := []model.LiveListener{}

	matchInferredLease := func(li model.LiveListener) (model.ProjectLease, bool) {
		if li.InferredProjectPath != "" {
			if l, ok := leaseByWorktree[li.InferredProjectPath]; ok {
				return l, true
			}
			if l, ok := leaseByRepoRoot[li.InferredProjectPath]; ok {
				return l, true
			}
		}
		if li.CWD != "" {
			bestLen := -1
			var best model.ProjectLease
			for _, l := range leases {
				if isPathInside(li.CWD, l.WorktreePath) && len(l.WorktreePath) > bestLen {
					bestLen = len(l.WorktreePath)
					best = l
				}
			}
			if bestLen >= 0 {
				return best, true
			}
		}
		return model.ProjectLease{}, false
	}

	// Cache identity resolution by directory within a single Reconcile call.
	idCache := map[string]struct {
		id identity.Identity
		ok bool
	}{}
	resolveGitRepo := func(li model.LiveListener) (identity.Identity, bool) {
		candidate := li.CWD
		if candidate == "" {
			candidate = li.InferredProjectPath
		}
		if candidate == "" || candidate == "/" || candidate == string(filepath.Separator) {
			return identity.Identity{}, false
		}
		clean := filepath.Clean(candidate)
		if cleanHome != "" && clean == cleanHome {
			return identity.Identity{}, false
		}
		if cached, hit := idCache[clean]; hit {
			return cached.id, cached.ok
		}
		id, err := identity.Resolve(clean, nil)
		ok := err == nil && (id.Source == "git" || id.Source == "git-worktree")
		idCache[clean] = struct {
			id identity.Identity
			ok bool
		}{id: id, ok: ok}
		return id, ok
	}

	for i := range listeners {
		li := &listeners[i]

		// Always ignore our own daemon port in drift/project views.
		if li.Port == cfg.DaemonPort || (daemonPID > 0 && li.PID == daemonPID) {
			if showSystem {
				systemPorts = append(systemPorts, *li)
			}
			continue
		}

		// Case 1: Port falls inside a leased block or pinned slot.
		if ownerLease, ok := leaseByPort[li.Port]; ok {
			li.Policy = model.PortPolicyLeased
			li.OwnerLeaseID = ownerLease.ID
			for _, sl := range ownerLease.Slots {
				if sl.Port == li.Port {
					li.SlotName = sl.Name
					break
				}
			}
			if slotListeners[ownerLease.ID] == nil {
				slotListeners[ownerLease.ID] = map[int][]model.LiveListener{}
			}
			slotListeners[ownerLease.ID][li.Port] = append(slotListeners[ownerLease.ID][li.Port], *li)

			// Check if process belongs to a *different* leased project (cross-project squat).
			if inferred, hasInferred := matchInferredLease(*li); hasInferred && inferred.ID != ownerLease.ID {
				sameProject := inferred.WorktreePath == ownerLease.WorktreePath
				if !sameProject {
					if squatBySlot[ownerLease.ID] == nil {
						squatBySlot[ownerLease.ID] = map[int]string{}
					}
					squatBySlot[ownerLease.ID][li.Port] = inferred.Name
					alert := model.DriftAlert{
						ID:                  fmt.Sprintf("squat:%d:%d", li.Port, li.PID),
						Kind:                model.DriftCrossProjectSquat,
						Severity:            "error",
						Port:                li.Port,
						PID:                 li.PID,
						DetectedProjectPath: inferred.WorktreePath,
						DetectedProjectName: inferred.Name,
						ExpectedLeaseID:     ownerLease.ID,
						ExpectedRange:       fmt.Sprintf("%d-%d", ownerLease.RangeStart, ownerLease.RangeEnd),
						Message: fmt.Sprintf(
							"Project '%s' (PID %d, %s) is binding port :%d, which is reserved for '%s' (%d-%d).",
							inferred.Name, li.PID, displayFramework(*li), li.Port,
							ownerLease.Name, ownerLease.RangeStart, ownerLease.RangeEnd,
						),
						DetectedAt: now,
					}
					alerts = append(alerts, alert)
					conflicts = append(conflicts, alert)
				}
			}
			continue
		}

		// Case 2: Pinned protected port owned by a specific lease outside its block.
		if pp, ok := protectedMap[li.Port]; ok && pp.Policy == model.PortPolicyPinned && pp.LeaseID != "" {
			if ownerLease, exists := leaseByID[pp.LeaseID]; exists {
				li.Policy = model.PortPolicyPinned
				li.OwnerLeaseID = ownerLease.ID
				if slotListeners[ownerLease.ID] == nil {
					slotListeners[ownerLease.ID] = map[int][]model.LiveListener{}
				}
				slotListeners[ownerLease.ID][li.Port] = append(slotListeners[ownerLease.ID][li.Port], *li)
				continue
			}
		}

		// Skip macOS system noise unless explicitly requested.
		if isIgnoredProcess(li.Command, ignoredSet) {
			li.Policy = model.PortPolicySystem
			if showSystem {
				systemPorts = append(systemPorts, *li)
			}
			continue
		}

		// Check if port is a contested default.
		_, isContested := contestedSet[li.Port]
		if isContested {
			li.Policy = model.PortPolicyContested
		} else {
			li.Policy = model.PortPolicySystem
		}

		projPath := li.InferredProjectPath
		projName := li.InferredProjectName
		if projPath == "" {
			if li.CWD != "" && li.CWD != "/" {
				projPath = li.CWD
				projName = filepath.Base(li.CWD)
			} else {
				projPath = "pid:" + li.Command
				projName = displayFramework(*li)
			}
		}

		expectedLeaseID := ""
		expectedRange := ""
		driftNote := ""

		// Case 3: Drifted listener belonging to an existing leased project.
		inferredLease, hasLease := matchInferredLease(*li)
		if hasLease {
			li.OwnerLeaseID = inferredLease.ID
			expectedLeaseID = inferredLease.ID
			expectedRange = fmt.Sprintf("%d-%d", inferredLease.RangeStart, inferredLease.RangeEnd)
			projName = inferredLease.Name
			projPath = inferredLease.WorktreePath

			alerts = append(alerts, model.DriftAlert{
				ID:                  fmt.Sprintf("drift:%d:%d", li.Port, li.PID),
				Kind:                model.DriftPortDrift,
				Severity:            "warning",
				Port:                li.Port,
				PID:                 li.PID,
				DetectedProjectPath: inferredLease.WorktreePath,
				DetectedProjectName: inferredLease.Name,
				ExpectedLeaseID:     inferredLease.ID,
				ExpectedRange:       expectedRange,
				Message: fmt.Sprintf(
					"Project '%s' is leased %s, but %s (PID %d) is listening on :%d outside its range.",
					inferredLease.Name, expectedRange, displayFramework(*li), li.PID, li.Port,
				),
				DetectedAt: now,
			})
		}

		if origin, suspected := suspectedAutoIncrement(li.Port, contestedSet, liveByPort, li.PID); suspected {
			driftNote = fmt.Sprintf("drifted from :%d", origin)
			alerts = append(alerts, model.DriftAlert{
				ID:                  fmt.Sprintf("autoinc:%d:%d", li.Port, li.PID),
				Kind:                model.DriftAutoIncrementSuspected,
				Severity:            "warning",
				Port:                li.Port,
				PID:                 li.PID,
				DetectedProjectPath: projPath,
				DetectedProjectName: projName,
				ExpectedLeaseID:     expectedLeaseID,
				ExpectedRange:       expectedRange,
				Message: fmt.Sprintf(
					"Suspected auto-increment from :%d to :%d (%s, PID %d).",
					origin, li.Port, displayFramework(*li), li.PID,
				),
				DetectedAt: now,
			})
		} else if isContested && !hasLease {
			alerts = append(alerts, model.DriftAlert{
				ID:                  fmt.Sprintf("contested:%d:%d", li.Port, li.PID),
				Kind:                model.DriftContestedDefault,
				Severity:            "warning",
				Port:                li.Port,
				PID:                 li.PID,
				DetectedProjectPath: projPath,
				DetectedProjectName: projName,
				Message: fmt.Sprintf(
					"Unleased %s (PID %d) is listening on contested default port :%d.",
					displayFramework(*li), li.PID, li.Port,
				),
				DetectedAt: now,
			})
		}

		if hasLease {
			driftedByLease[inferredLease.ID] = append(driftedByLease[inferredLease.ID], driftedEntry{
				listener:  *li,
				driftNote: driftNote,
			})
			continue
		}

		// Case 4: Unleased listener inside a git repository or linked worktree -> observed ProjectGroup.
		if id, isGit := resolveGitRepo(*li); isGit {
			li.InferredProjectPath = id.WorktreePath
			li.InferredProjectName = id.Name
			ob, exists := observedMap[id.LeaseID]
			if !exists {
				ob = &observedBucket{id: id}
				observedMap[id.LeaseID] = ob
			}
			ob.listeners = append(ob.listeners, observedEntry{
				listener:  *li,
				driftNote: driftNote,
			})
			continue
		}

		// Case 5: Known local infrastructure service -> quiet Services bucket.
		if svcKey, svcName, svcCat, isSvc := classifyService(*li); isSvc {
			sg, exists := serviceMap[svcKey]
			if !exists {
				sg = &model.ServiceGroup{
					Key:       svcKey,
					Name:      svcName,
					Category:  svcCat,
					Listeners: []model.LiveListener{},
				}
				serviceMap[svcKey] = sg
			}
			sg.Listeners = append(sg.Listeners, *li)
			continue
		}

		// Case 6: Remaining non-repo, non-service, non-ignored listeners.
		otherListeners = append(otherListeners, *li)
	}

	// Build ProjectGroup nodes for leased projects.
	groupByID := make(map[string]*model.ProjectGroup, len(leases)+len(observedMap))
	allGroups := make([]*model.ProjectGroup, 0, len(leases)+len(observedMap))
	for _, l := range leases {
		matched := slotListeners[l.ID]
		squats := squatBySlot[l.ID]
		drifted := driftedByLease[l.ID]
		slots := make([]model.SlotView, 0, len(l.Slots)+len(matched)+len(drifted))
		seenPorts := map[int]bool{}
		liveCount := 0
		for _, sl := range l.Slots {
			seenPorts[sl.Port] = true
			sv := model.SlotView{
				Name:        sl.Name,
				Offset:      sl.Offset,
				Port:        sl.Port,
				Status:      "reserved",
				URL:         fmt.Sprintf("http://localhost:%d", sl.Port),
				Description: sl.Description,
				Pinned:      sl.Pinned,
			}
			if list := matched[sl.Port]; len(list) > 0 {
				liCopy := list[0]
				sv.Status = "live"
				sv.Listener = &liCopy
				liveCount++
			}
			if sq, ok := squats[sl.Port]; ok {
				sv.SquattedBy = sq
			}
			slots = append(slots, sv)
		}
		// Include any live listeners inside the project's leased range that aren't mapped to a named slot yet.
		var extraPorts []int
		for p := range matched {
			if !seenPorts[p] {
				extraPorts = append(extraPorts, p)
			}
		}
		sort.Ints(extraPorts)
		for _, p := range extraPorts {
			liCopy := matched[p][0]
			offset := p - l.RangeStart
			if offset < 0 {
				offset = -1
			}
			sv := model.SlotView{
				Name:     fmt.Sprintf("port-%d", p),
				Offset:   offset,
				Port:     p,
				Status:   "live",
				URL:      fmt.Sprintf("http://localhost:%d", p),
				Listener: &liCopy,
			}
			if sq, ok := squats[p]; ok {
				sv.SquattedBy = sq
			}
			slots = append(slots, sv)
			liveCount++
		}
		// Include drifted listeners owned by this leased project as quiet live slots.
		if len(drifted) > 0 {
			drifted = dedupObservedEntries(drifted)
			usedNames := make(map[string]int, len(slots))
			for _, sv := range slots {
				usedNames[sv.Name]++
			}
			for _, d := range drifted {
				liCopy := d.listener
				base := SlotNameForListener(liCopy)
				name := disambiguateSlotName(base, usedNames)
				slots = append(slots, model.SlotView{
					Name:      name,
					Offset:    -1,
					Port:      liCopy.Port,
					Status:    "live",
					URL:       fmt.Sprintf("http://localhost:%d", liCopy.Port),
					Listener:  &liCopy,
					DriftNote: d.driftNote,
				})
				liveCount++
			}
		}

		status := "idle"
		if liveCount > 0 {
			status = "active"
		}
		origin := l.Origin
		if origin == "" {
			origin = model.LeaseOriginUser
		}
		pg := &model.ProjectGroup{
			Lease:    l,
			Status:   status,
			Origin:   origin,
			Live:     liveCount,
			Slots:    slots,
			Children: []model.ProjectGroup{},
		}
		groupByID[l.ID] = pg
		allGroups = append(allGroups, pg)
	}

	// Build ProjectGroup nodes for observed git repos/worktrees (no lease allocated).
	for _, ob := range observedMap {
		// Skip if a leased group already owns this ID (defensive).
		if _, exists := groupByID[ob.id.LeaseID]; exists {
			continue
		}
		ob.listeners = dedupObservedEntries(ob.listeners)
		rawSlice := make([]model.LiveListener, len(ob.listeners))
		for i, entry := range ob.listeners {
			rawSlice[i] = entry.listener
		}
		slotNames := AssignObservedSlotNamesForWorktree(ob.id.WorktreePath, rawSlice)
		slots := make([]model.SlotView, 0, len(ob.listeners))
		for i, entry := range ob.listeners {
			liCopy := entry.listener
			slots = append(slots, model.SlotView{
				Name:      slotNames[i],
				Offset:    -1,
				Port:      liCopy.Port,
				Status:    "live",
				URL:       fmt.Sprintf("http://localhost:%d", liCopy.Port),
				Listener:  &liCopy,
				DriftNote: entry.driftNote,
			})
		}
		observedLease := model.ProjectLease{
			ID:            ob.id.LeaseID,
			Name:          ob.id.Name,
			RepoRoot:      ob.id.RepoRoot,
			WorktreePath:  ob.id.WorktreePath,
			Branch:        ob.id.Branch,
			LeaseType:     ob.id.LeaseType,
			ParentLeaseID: ob.id.ParentLeaseID,
			RangeStart:    0,
			RangeEnd:      0,
			RangeSize:     0,
			Origin:        model.LeaseOriginObserved,
		}
		pg := &model.ProjectGroup{
			Lease:    observedLease,
			Status:   "active",
			Origin:   model.LeaseOriginObserved,
			Live:     len(slots),
			Slots:    slots,
			Children: []model.ProjectGroup{},
		}
		groupByID[ob.id.LeaseID] = pg
		allGroups = append(allGroups, pg)
	}

	// Nest linked worktrees (both leased and observed) beneath their primary repo (leased or observed).
	var topLevel []*model.ProjectGroup
	for _, pg := range allGroups {
		if pg.Lease.LeaseType == model.LeaseTypeWorktree && pg.Lease.ParentLeaseID != "" {
			if parent, ok := groupByID[pg.Lease.ParentLeaseID]; ok && parent.Lease.ID != pg.Lease.ID {
				parent.Children = append(parent.Children, *pg)
				continue
			}
		}
		topLevel = append(topLevel, pg)
	}

	// Re-evaluate parent activity if any child worktree is live.
	activeProjects := []model.ProjectGroup{}
	idleProjects := []model.ProjectGroup{}
	for _, pg := range topLevel {
		sort.Slice(pg.Children, func(i, j int) bool {
			li, lj := pg.Children[i].Lease, pg.Children[j].Lease
			liObs := pg.Children[i].Origin == model.LeaseOriginObserved
			ljObs := pg.Children[j].Origin == model.LeaseOriginObserved
			if liObs != ljObs {
				return !liObs
			}
			if li.RangeStart != lj.RangeStart {
				return li.RangeStart < lj.RangeStart
			}
			if li.Name != lj.Name {
				return li.Name < lj.Name
			}
			return li.ID < lj.ID
		})
		hasLiveChild := false
		for _, ch := range pg.Children {
			if ch.Live > 0 {
				hasLiveChild = true
				break
			}
		}
		if pg.Live > 0 || hasLiveChild || pg.Origin == model.LeaseOriginObserved {
			pg.Status = "active"
			activeProjects = append(activeProjects, *pg)
		} else {
			idleProjects = append(idleProjects, *pg)
		}
	}

	sort.Slice(activeProjects, func(i, j int) bool {
		iObs := activeProjects[i].Origin == model.LeaseOriginObserved
		jObs := activeProjects[j].Origin == model.LeaseOriginObserved
		if iObs != jObs {
			return !iObs
		}
		if activeProjects[i].Lease.RangeStart != activeProjects[j].Lease.RangeStart {
			return activeProjects[i].Lease.RangeStart < activeProjects[j].Lease.RangeStart
		}
		if activeProjects[i].Lease.Name != activeProjects[j].Lease.Name {
			return activeProjects[i].Lease.Name < activeProjects[j].Lease.Name
		}
		return activeProjects[i].Lease.ID < activeProjects[j].Lease.ID
	})
	sort.Slice(idleProjects, func(i, j int) bool {
		return idleProjects[i].Lease.LastActiveAt > idleProjects[j].Lease.LastActiveAt
	})

	services := make([]model.ServiceGroup, 0, len(serviceMap))
	for _, sg := range serviceMap {
		sg.Listeners = finalizeServiceListeners(sg.Listeners)
		services = append(services, *sg)
	}
	sort.Slice(services, func(i, j int) bool {
		return services[i].Name < services[j].Name
	})

	sort.Slice(otherListeners, func(i, j int) bool {
		if otherListeners[i].Port != otherListeners[j].Port {
			return otherListeners[i].Port < otherListeners[j].Port
		}
		return otherListeners[i].PID < otherListeners[j].PID
	})

	sort.Slice(systemPorts, func(i, j int) bool {
		return systemPorts[i].Port < systemPorts[j].Port
	})

	return ReconcileResult{
		ActiveProjects: activeProjects,
		IdleProjects:   idleProjects,
		Unmanaged:      []model.UnmanagedGroup{},
		Alerts:         alerts,
		Conflicts:      conflicts,
		Services:       services,
		OtherListeners: otherListeners,
		SystemPorts:    systemPorts,
		Listeners:      listeners,
	}
}

type driftedEntry = observedEntry

type observedEntry struct {
	listener  model.LiveListener
	driftNote string
}

func isPreferredListener(cand, cur model.LiveListener) bool {
	candGeneric := strings.HasPrefix(SlotNameForListener(cand), "port-")
	curGeneric := strings.HasPrefix(SlotNameForListener(cur), "port-")
	if candGeneric != curGeneric {
		return !candGeneric
	}
	candSpecific := cand.Framework != "" && !strings.EqualFold(cand.Framework, cand.Command)
	curSpecific := cur.Framework != "" && !strings.EqualFold(cur.Framework, cur.Command)
	if candSpecific != curSpecific {
		return candSpecific
	}
	return cand.PID < cur.PID
}

func dedupObservedEntries(entries []observedEntry) []observedEntry {
	if len(entries) <= 1 {
		return entries
	}
	byPort := make(map[int]observedEntry, len(entries))
	for _, e := range entries {
		p := e.listener.Port
		cur, exists := byPort[p]
		if !exists {
			byPort[p] = e
			continue
		}
		winner := cur
		if isPreferredListener(e.listener, cur.listener) {
			winner.listener = e.listener
		}
		if winner.driftNote == "" {
			if e.driftNote != "" {
				winner.driftNote = e.driftNote
			} else if cur.driftNote != "" {
				winner.driftNote = cur.driftNote
			}
		}
		byPort[p] = winner
	}
	out := make([]observedEntry, 0, len(byPort))
	for _, e := range byPort {
		out = append(out, e)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].listener.Port != out[j].listener.Port {
			return out[i].listener.Port < out[j].listener.Port
		}
		return out[i].listener.PID < out[j].listener.PID
	})
	return out
}

type bindClass struct {
	hasWildcard   bool
	hasLoopbackV4 bool
	hasLoopbackV6 bool
	specificAddrs map[string]struct{}
	sig           string
}

func classifyBindAddrs(addrSet map[string]struct{}) bindClass {
	bc := bindClass{
		specificAddrs: map[string]struct{}{},
	}
	addrs := make([]string, 0, len(addrSet))
	for a := range addrSet {
		addrs = append(addrs, a)
		switch {
		case a == "*" || a == "0.0.0.0" || a == "::":
			bc.hasWildcard = true
		case a == "127.0.0.1" || strings.HasPrefix(a, "127.") || a == "localhost":
			bc.hasLoopbackV4 = true
		case a == "::1" || a == "fe80::1%lo0":
			bc.hasLoopbackV6 = true
		default:
			bc.specificAddrs[a] = struct{}{}
		}
	}
	sort.Strings(addrs)
	bc.sig = strings.Join(addrs, "+")
	return bc
}

func setsIntersect(a, b map[string]struct{}) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if len(a) > len(b) {
		a, b = b, a
	}
	for k := range a {
		if _, ok := b[k]; ok {
			return true
		}
	}
	return false
}

func bindClassesConflict(a, b bindClass) bool {
	if a.sig == b.sig {
		return false
	}
	if a.hasWildcard || b.hasWildcard {
		return true
	}
	if (a.hasLoopbackV4 || a.hasLoopbackV6) && (b.hasLoopbackV4 || b.hasLoopbackV6) {
		return true
	}
	return setsIntersect(a.specificAddrs, b.specificAddrs)
}

func detectSplitBindConflicts(liveByPort map[int][]model.LiveListener, daemonPort int, ignoredSet map[string]struct{}, now string) []model.DriftAlert {
	var ports []int
	for port, list := range liveByPort {
		if port == daemonPort || len(list) < 2 {
			continue
		}
		ports = append(ports, port)
	}
	sort.Ints(ports)

	var out []model.DriftAlert
	for _, port := range ports {
		list := liveByPort[port]
		addrSetByPID := map[int]map[string]struct{}{}
		firstPID := 0
		var pids []int
		for _, li := range list {
			if li.Port == daemonPort || isIgnoredProcess(li.Command, ignoredSet) {
				continue
			}
			if _, seen := addrSetByPID[li.PID]; !seen {
				addrSetByPID[li.PID] = map[string]struct{}{}
				pids = append(pids, li.PID)
				if firstPID == 0 {
					firstPID = li.PID
				}
			}
			addrs := li.BindAddresses
			if len(addrs) == 0 && li.BindAddress != "" {
				addrs = []string{li.BindAddress}
			}
			if len(addrs) == 0 {
				addrs = []string{"*"}
			}
			for _, a := range addrs {
				addrSetByPID[li.PID][normalizeBindAddr(a)] = struct{}{}
			}
		}
		if len(pids) < 2 {
			continue
		}
		sort.Ints(pids)

		classes := make([]bindClass, len(pids))
		parts := make([]string, len(pids))
		for i, pid := range pids {
			classes[i] = classifyBindAddrs(addrSetByPID[pid])
			parts[i] = fmt.Sprintf("PID %d (%s)", pid, classes[i].sig)
		}
		hasConflict := false
		for i := 0; i < len(classes) && !hasConflict; i++ {
			for j := i + 1; j < len(classes); j++ {
				if bindClassesConflict(classes[i], classes[j]) {
					hasConflict = true
					break
				}
			}
		}
		if !hasConflict {
			continue
		}
		out = append(out, model.DriftAlert{
			ID:       fmt.Sprintf("splitbind:%d", port),
			Kind:     model.DriftSplitBindConflict,
			Severity: "error",
			Port:     port,
			PID:      firstPID,
			Message: fmt.Sprintf(
				"Split-bind conflict on :%d: %s.",
				port, strings.Join(parts, " vs "),
			),
			DetectedAt: now,
		})
	}
	return out
}

func normalizeBindAddr(raw string) string {
	a := strings.TrimSpace(strings.ToLower(raw))
	a = strings.TrimPrefix(a, "[")
	a = strings.TrimSuffix(a, "]")
	if a == "" {
		return "*"
	}
	return a
}

func suspectedAutoIncrement(port int, contestedSet map[int]struct{}, liveByPort map[int][]model.LiveListener, pid int) (int, bool) {
	// Common base dev ports that frameworks auto-increment from.
	baseDefaults := []int{3000, 4000, 5173, 8000, 8080}
	for _, base := range baseDefaults {
		if port > base && port <= base+5 {
			for _, other := range liveByPort[base] {
				if other.PID != pid {
					return base, true
				}
			}
			// Even if base isn't currently live, flag 3001/5174 if contested.
			if _, isContested := contestedSet[port]; isContested && (port == base+1) {
				return base, true
			}
		}
	}
	return 0, false
}

func isIgnoredProcess(cmd string, ignored map[string]struct{}) bool {
	if cmd == "" {
		return false
	}
	_, ok := ignored[strings.ToLower(strings.TrimSpace(cmd))]
	return ok
}

func isPathInside(child, parent string) bool {
	if child == "" || parent == "" {
		return false
	}
	rel, err := filepath.Rel(parent, child)
	if err != nil {
		return false
	}
	return rel == "." || (!strings.HasPrefix(rel, ".."+string(filepath.Separator)) && rel != "..")
}

func displayFramework(li model.LiveListener) string {
	if li.Framework != "" {
		return li.Framework
	}
	if li.Command != "" {
		return li.Command
	}
	return "process"
}

// SlotNameForFramework maps a framework identifier to a concise observed slot name,
// falling back to "port-<N>".
func SlotNameForFramework(framework string, port int) string {
	switch strings.ToLower(strings.TrimSpace(framework)) {
	case "vite", "next-server", "astro", "nuxt", "remix", "python-http":
		return "web"
	case "storybook":
		return "storybook"
	case "docs":
		return "docs"
	case "wrangler":
		return "worker"
	case "prisma-studio":
		return "studio"
	case "uvicorn", "gunicorn", "flask", "fastapi", "rails", "python-api":
		return "api"
	case "postgres":
		return "db"
	case "redis":
		return "cache"
	default:
		return fmt.Sprintf("port-%d", port)
	}
}

// SlotNameForListener derives the base slot name for a live listener.
func SlotNameForListener(li model.LiveListener) string {
	fw := li.Framework
	if fw == "" {
		fw = InferFramework(li.Command, li.Args)
	}
	return SlotNameForFramework(fw, li.Port)
}

// AssignObservedSlotNames returns disambiguated slot names matching listeners in order.
func AssignObservedSlotNames(listeners []model.LiveListener) []string {
	return AssignObservedSlotNamesForWorktree("", listeners)
}

// AssignObservedSlotNamesForWorktree returns disambiguated slot names for observed listeners
// in a repo/worktree, deriving sub-app directory slugs when multiple listeners share a base slot name.
func AssignObservedSlotNamesForWorktree(worktreePath string, listeners []model.LiveListener) []string {
	bases := make([]string, len(listeners))
	baseCounts := make(map[string]int, len(listeners))
	for i, li := range listeners {
		b := SlotNameForListener(li)
		bases[i] = b
		baseCounts[b]++
	}

	cleanRoot := ""
	if worktreePath != "" {
		cleanRoot = resolveCleanPath(worktreePath)
	}
	for i, li := range listeners {
		if baseCounts[bases[i]] <= 1 || cleanRoot == "" || li.CWD == "" {
			continue
		}
		cleanCWD := resolveCleanPath(li.CWD)
		if cleanCWD == cleanRoot || !isPathInside(cleanCWD, cleanRoot) {
			continue
		}
		dir := cleanCWD
		for dir != cleanRoot && isPathInside(dir, cleanRoot) {
			if !isGenericSubdir(strings.ToLower(filepath.Base(dir))) {
				break
			}
			parent := filepath.Dir(dir)
			if parent == dir {
				break
			}
			dir = parent
		}
		if dir != cleanRoot && isPathInside(dir, cleanRoot) {
			if slug := sanitizeSlotSlug(filepath.Base(dir)); slug != "" {
				bases[i] = slug
			}
		}
	}

	used := make(map[string]int, len(listeners))
	names := make([]string, len(listeners))
	for i, base := range bases {
		names[i] = disambiguateSlotName(base, used)
	}
	return names
}

func resolveCleanPath(p string) string {
	if p == "" {
		return ""
	}
	c := filepath.Clean(p)
	if r, err := filepath.EvalSymlinks(c); err == nil {
		return filepath.Clean(r)
	}
	return c
}

func isGenericSubdir(name string) bool {
	switch name {
	case "src", "app", "public", "dist", "build", "cmd":
		return true
	default:
		return false
	}
}

func sanitizeSlotSlug(name string) string {
	lower := strings.ToLower(strings.TrimSpace(name))
	var b strings.Builder
	b.Grow(len(lower))
	lastDash := false
	for i := 0; i < len(lower); i++ {
		c := lower[i]
		if (c >= 'a' && c <= 'z') || (c >= '0' && c <= '9') {
			b.WriteByte(c)
			lastDash = false
		} else if !lastDash && b.Len() > 0 {
			b.WriteByte('-')
			lastDash = true
		}
	}
	return strings.TrimRight(b.String(), "-")
}

func disambiguateSlotName(base string, used map[string]int) string {
	if used[base] == 0 {
		used[base] = 1
		return base
	}
	n := used[base] + 1
	for {
		cand := fmt.Sprintf("%s-%d", base, n)
		if used[cand] == 0 {
			used[base] = n
			used[cand] = 1
			return cand
		}
		n++
	}
}

type serviceRule struct {
	match    string
	key      string
	name     string
	category string
	scanArgs bool
}

var serviceRules = []serviceRule{
	{match: "claude-code-router", key: "claude-code-router", name: "Claude Code Router", category: "ai", scanArgs: true},
	{match: "lm studio", key: "lm-studio", name: "LM Studio", category: "ai", scanArgs: true},
	{match: "lm-studio", key: "lm-studio", name: "LM Studio", category: "ai", scanArgs: true},
	{match: "lmstudio", key: "lm-studio", name: "LM Studio", category: "ai", scanArgs: true},
	{match: "ollama", key: "ollama", name: "Ollama", category: "ai"},
	{match: "llama-server", key: "llama-cpp", name: "llama.cpp", category: "ai"},
	{match: "mlx_lm", key: "mlx-lm", name: "MLX LM", category: "ai", scanArgs: true},
	{match: "vllm", key: "vllm", name: "vLLM", category: "ai", scanArgs: true},
	{match: "litellm", key: "litellm", name: "LiteLLM", category: "ai", scanArgs: true},
	{match: "postgres", key: "postgres", name: "Postgres", category: "database"},
	{match: "valkey", key: "valkey", name: "Valkey", category: "database"},
	{match: "redis", key: "redis", name: "Redis", category: "database"},
	{match: "mysqld", key: "mysql", name: "MySQL", category: "database"},
	{match: "mariadbd", key: "mariadb", name: "MariaDB", category: "database"},
	{match: "mongod", key: "mongodb", name: "MongoDB", category: "database"},
	{match: "qdrant", key: "qdrant", name: "Qdrant", category: "database"},
	{match: "meilisearch", key: "meilisearch", name: "Meilisearch", category: "database"},
	{match: "nats-server", key: "nats", name: "NATS", category: "messaging"},
	{match: "rabbitmq", key: "rabbitmq", name: "RabbitMQ", category: "messaging"},
	{match: "mailpit", key: "mailpit", name: "Mailpit", category: "mail"},
	{match: "mailhog", key: "mailhog", name: "MailHog", category: "mail"},
	{match: "com.docker", key: "docker", name: "Docker", category: "container"},
	{match: "docker", key: "docker", name: "Docker", category: "container"},
	{match: "orbstack", key: "orbstack", name: "OrbStack", category: "container"},
	{match: "caddy", key: "caddy", name: "Caddy", category: "proxy"},
	{match: "nginx", key: "nginx", name: "nginx", category: "proxy"},
	{match: "minio", key: "minio", name: "MinIO", category: "storage"},
}

func finalizeServiceListeners(listeners []model.LiveListener) []model.LiveListener {
	if len(listeners) == 0 {
		return listeners
	}
	byPort := make(map[int]model.LiveListener, len(listeners))
	hasPrimaryPort := false
	for _, li := range listeners {
		if li.Port < 40000 {
			hasPrimaryPort = true
		}
		if cur, exists := byPort[li.Port]; !exists || li.PID < cur.PID {
			byPort[li.Port] = li
		}
	}
	out := make([]model.LiveListener, 0, len(byPort))
	for _, li := range byPort {
		if hasPrimaryPort && li.Port >= 40000 {
			continue
		}
		out = append(out, li)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Port != out[j].Port {
			return out[i].Port < out[j].Port
		}
		return out[i].PID < out[j].PID
	})
	return out
}

func classifyService(li model.LiveListener) (key, name, category string, ok bool) {
	lc := strings.ToLower(li.Command)
	lf := strings.ToLower(li.Framework)
	la := strings.ToLower(li.Args)
	for _, r := range serviceRules {
		if strings.Contains(lc, r.match) || strings.Contains(lf, r.match) {
			return r.key, r.name, r.category, true
		}
		if r.scanArgs && strings.Contains(la, r.match) {
			return r.key, r.name, r.category, true
		}
	}
	return "", "", "", false
}

// InferFramework attempts to identify the dev server/runtime from binary name and command line.
func InferFramework(command, args string) string {
	lc := strings.ToLower(command)
	la := strings.ToLower(args)
	switch {
	case strings.Contains(la, "storybook"):
		return "storybook"
	case strings.Contains(la, "docusaurus") || strings.Contains(la, "mkdocs") || strings.Contains(la, "mintlify") || strings.Contains(la, "vitepress"):
		return "docs"
	case strings.Contains(la, "wrangler") || strings.Contains(la, "workerd") || strings.Contains(lc, "workerd") || strings.Contains(la, "miniflare"):
		return "wrangler"
	case strings.Contains(la, "prisma") && strings.Contains(la, "studio"):
		return "prisma-studio"
	case strings.Contains(la, "next-server") || strings.Contains(la, "/next ") || strings.Contains(la, "next dev") || strings.Contains(la, "next start"):
		return "next-server"
	case strings.Contains(la, "vite"):
		return "vite"
	case strings.Contains(la, "astro"):
		return "astro"
	case strings.Contains(la, "nuxt"):
		return "nuxt"
	case strings.Contains(la, "remix"):
		return "remix"
	case strings.Contains(la, "uvicorn"):
		return "uvicorn"
	case strings.Contains(la, "gunicorn"):
		return "gunicorn"
	case strings.Contains(la, "flask"):
		return "flask"
	case strings.Contains(la, "fastapi"):
		return "fastapi"
	case strings.Contains(la, "rails"):
		return "rails"
	case strings.Contains(la, "http.server"):
		return "python-http"
	case strings.Contains(lc, "postgres"):
		return "postgres"
	case strings.Contains(lc, "redis") || strings.Contains(lc, "valkey"):
		return "redis"
	case strings.Contains(lc, "docker") || strings.Contains(lc, "com.docker"):
		return "docker"
	case strings.Contains(la, "webpack"):
		return "webpack"
	case strings.Contains(la, "esbuild"):
		return "esbuild"
	case strings.HasPrefix(lc, "python") && (strings.Contains(la, " -m ") || strings.Contains(la, "serve") || strings.Contains(la, "server") || strings.Contains(la, "api")):
		return "python-api"
	default:
		if command != "" {
			return command
		}
		return ""
	}
}

// AnnotateProjectPath fills inferred project identity from cwd, ignoring root, home, and macOS container directories.
func AnnotateProjectPath(cwd string) (projPath, projName string) {
	if cwd == "" || cwd == "/" {
		return "", ""
	}
	if strings.Contains(cwd, "/Library/Containers/") || strings.Contains(cwd, "/Library/Group Containers/") {
		return "", ""
	}
	home, _ := os.UserHomeDir()
	if home != "" && filepath.Clean(cwd) == filepath.Clean(home) {
		return "", ""
	}
	id, err := identity.Resolve(cwd, nil)
	if err != nil {
		return cwd, filepath.Base(cwd)
	}
	if id.Source == "system" {
		return "", ""
	}
	if id.Source == "git" || id.Source == "git-worktree" || id.Source == "manifest" {
		return id.WorktreePath, id.Name
	}
	return cwd, filepath.Base(cwd)
}
