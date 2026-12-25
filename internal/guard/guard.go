package guard

import (
	"context"
	"fmt"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/EricBintner/PortAuthority/internal/broker"
	"github.com/EricBintner/PortAuthority/internal/identity"
	"github.com/EricBintner/PortAuthority/internal/model"
)

const maxParseDepth = 4

// fastTriggerWords lets NeedsCheck return false in nanoseconds for unrelated commands.
var fastTriggerWords = []string{
	"kill", "fkill", "fuser", "lsof", "pgrep",
	"npm", "pnpm", "yarn", "bun", "npx", "pnpx", "bunx",
	"turbo", "nx", "ng", "make", "node", "python", "rails",
	"go ", "cargo", "uvicorn", "gunicorn", "flask", "fastapi",
	"vite", "next", "nuxt", "astro", "remix", "docker",
	"--port", "-p", "PORT=",
}

// NeedsCheck is the ultra-fast pre-filter that lets non-matching shell commands exit 0 in <10ms.
func NeedsCheck(command string) bool {
	if strings.TrimSpace(command) == "" {
		return false
	}
	lower := strings.ToLower(command)
	hit := false
	for _, kw := range fastTriggerWords {
		if kw == "PORT=" {
			if strings.Contains(command, kw) {
				hit = true
				break
			}
			continue
		}
		if strings.Contains(lower, kw) {
			hit = true
			break
		}
	}
	if !hit {
		return false
	}
	parsed := parseShellCommand(command)
	return parsedNeedsKillCheck(parsed, 0) || parsedNeedsLaunchCheck(parsed, nil, 0)
}

func parsedNeedsKillCheck(parsed parsedCommand, depth int) bool {
	if depth > maxParseDepth {
		return false
	}
	for _, seg := range parsed.segments {
		if seg.isRemote || seg.nonExec {
			continue
		}
		if isKillCommand(seg) {
			return true
		}
		if isShellWrapper(seg) {
			if inner := shellWrapperCommand(seg); inner != "" {
				if parsedNeedsKillCheck(parseShellCommand(inner), depth+1) {
					return true
				}
			}
		}
		for _, sub := range seg.subCmds {
			if parsedNeedsKillCheck(parseShellCommand(sub), depth+1) {
				return true
			}
		}
	}
	return false
}

func parsedNeedsLaunchCheck(parsed parsedCommand, contestedSet map[int]bool, depth int) bool {
	if depth > maxParseDepth {
		return false
	}
	for _, seg := range parsed.segments {
		if seg.isRemote || seg.nonExec || seg.wrappedPA {
			continue
		}
		if isLaunchSegment(seg) {
			return true
		}
		if findContestedPortInSegment(seg, contestedSet) > 0 {
			return true
		}
		if isShellWrapper(seg) {
			if inner := shellWrapperCommand(seg); inner != "" {
				if parsedNeedsLaunchCheck(parseShellCommand(inner), contestedSet, depth+1) {
					return true
				}
			}
		}
	}
	return false
}

// Evaluate inspects a shell command against active leases and live OS listeners.
func Evaluate(ctx context.Context, b *broker.Broker, req model.GuardCheckRequest) (model.GuardCheckResponse, error) {
	cmd := strings.TrimSpace(req.Command)
	if !NeedsCheck(cmd) {
		return model.GuardCheckResponse{Decision: "allow"}, nil
	}

	listeners, _ := b.FreshListeners(ctx, 2*time.Second)
	if listeners == nil {
		listeners = b.CachedListeners()
	}
	cfg, err := b.Store().GetConfig()
	if err != nil {
		return model.GuardCheckResponse{Decision: "allow"}, err
	}
	leases, err := b.Store().ListLeases()
	if err != nil {
		return model.GuardCheckResponse{Decision: "allow"}, err
	}
	runs, _ := b.Store().ListRuns("")

	// Resolve caller project/lease (if known).
	var callerLease *model.ProjectLease
	callerName := "this project"
	callerPath := req.CWD
	if req.CWD != "" {
		if id, err := identity.Resolve(req.CWD, nil); err == nil {
			callerName = id.Name
			callerPath = id.WorktreePath
			for i := range leases {
				if leases[i].ID == id.LeaseID || leases[i].WorktreePath == id.WorktreePath {
					cp := leases[i]
					callerLease = &cp
					break
				}
			}
		}
	}

	parsed := parseShellCommand(cmd)
	contestedSet := make(map[int]bool, len(cfg.ContestedDefaults))
	for _, p := range cfg.ContestedDefaults {
		contestedSet[p] = true
	}

	// 1. Check destructive kill commands first.
	if cfg.GuardMode != model.GuardModeOff {
		ec := evalContext{
			b:           b,
			cfg:         cfg,
			leases:      leases,
			listeners:   listeners,
			runs:        runs,
			callerLease: callerLease,
			callerName:  callerName,
			callerPath:  callerPath,
			req:         req,
			cmd:         cmd,
			envSubCmds:  map[string]string{},
		}
		ec.buildIndexes()
		if resp, hit := ec.evaluateKills(parsed, 0); hit {
			return resp, nil
		}
	}

	// 2. Check server launch / hardcoded contested default port commands.
	if cfg.LaunchGuardMode != model.GuardModeOff {
		if resp, hit := evaluateLaunch(b, cfg, callerLease, callerName, callerPath, req, cmd, parsed, contestedSet, 0); hit {
			return resp, nil
		}
	}

	return model.GuardCheckResponse{Decision: "allow"}, nil
}

type evalContext struct {
	b               *broker.Broker
	cfg             model.AuthorityConfig
	leases          []model.ProjectLease
	listeners       []model.LiveListener
	runs            []model.ManagedRun
	callerLease     *model.ProjectLease
	callerName      string
	callerPath      string
	req             model.GuardCheckRequest
	cmd             string
	envSubCmds      map[string]string
	leaseByID       map[string]model.ProjectLease
	leaseByPort     map[int]model.ProjectLease
	listenersByPort map[int][]model.LiveListener
	listenerByPID   map[int]model.LiveListener
	listenersByPGID map[int][]model.LiveListener
	runByPID        map[int]model.ManagedRun
	runsByPGID      map[int][]model.ManagedRun
}

func (ec *evalContext) buildIndexes() {
	ec.leaseByID = make(map[string]model.ProjectLease, len(ec.leases))
	ec.leaseByPort = make(map[int]model.ProjectLease, len(ec.leases)*10)
	for _, l := range ec.leases {
		ec.leaseByID[l.ID] = l
		for p := l.RangeStart; p <= l.RangeEnd; p++ {
			ec.leaseByPort[p] = l
		}
		for _, sl := range l.Slots {
			if sl.Pinned {
				ec.leaseByPort[sl.Port] = l
			}
		}
	}
	ec.listenersByPort = make(map[int][]model.LiveListener, len(ec.listeners))
	ec.listenerByPID = make(map[int]model.LiveListener, len(ec.listeners))
	ec.listenersByPGID = make(map[int][]model.LiveListener, len(ec.listeners))
	for _, li := range ec.listeners {
		ec.listenersByPort[li.Port] = append(ec.listenersByPort[li.Port], li)
		ec.listenerByPID[li.PID] = li
		if li.PGID > 0 {
			ec.listenersByPGID[li.PGID] = append(ec.listenersByPGID[li.PGID], li)
		}
	}
	ec.runByPID = make(map[int]model.ManagedRun, len(ec.runs))
	ec.runsByPGID = make(map[int][]model.ManagedRun, len(ec.runs))
	for _, r := range ec.runs {
		if r.PID > 0 {
			ec.runByPID[r.PID] = r
		}
		if r.PGID > 0 {
			ec.runsByPGID[r.PGID] = append(ec.runsByPGID[r.PGID], r)
		}
	}
}

func (ec *evalContext) isCallerOwned(ownerID, inferredPath string) bool {
	if ec.callerLease != nil && ownerID != "" && ownerID == ec.callerLease.ID {
		return true
	}
	if ec.callerLease != nil && inferredPath != "" && inferredPath == ec.callerLease.WorktreePath {
		return true
	}
	if ec.callerLease == nil && ec.callerPath != "" && inferredPath != "" && inferredPath == ec.callerPath {
		return true
	}
	return false
}

func (ec *evalContext) blockOrWarn(reason, suggested, ownerID, ownerName string, port, pid int) (model.GuardCheckResponse, bool) {
	decision := string(ec.cfg.GuardMode)
	evKind := model.EventGuardBlocked
	if decision == "warn" {
		evKind = model.EventGuardWarned
	}
	ec.b.RecordGuardEvent(evKind, ec.req.AgentName, ownerID, port, reason, map[string]any{
		"command":          ec.cmd,
		"callerCwd":        ec.callerPath,
		"decision":         decision,
		"suggestedCommand": suggested,
		"targetPid":        pid,
	})
	return model.GuardCheckResponse{
		Decision:         decision,
		Reason:           reason,
		SuggestedCommand: suggested,
		OwnerLeaseID:     ownerID,
		OwnerProjectName: ownerName,
		TargetPort:       port,
		TargetPID:        pid,
	}, true
}

func (ec *evalContext) suggestedStop() string {
	if ec.callerPath != "" {
		return fmt.Sprintf("stop_ports(\"%s\") or 'port-authority stop'", ec.callerPath)
	}
	return "stop_ports or 'port-authority stop'"
}

func (ec *evalContext) evaluateKills(parsed parsedCommand, depth int) (model.GuardCheckResponse, bool) {
	if depth > maxParseDepth {
		return model.GuardCheckResponse{}, false
	}

	// Track simple variable-to-command-substitution mappings across segments (e.g. PIDS=$(lsof -ti:3000); kill $PIDS).
	for _, pipe := range parsed.pipelines {
		for _, seg := range pipe {
			for k, sub := range seg.envSubCmds {
				ec.envSubCmds[k] = sub
			}
			if seg.isRemote || seg.nonExec {
				continue
			}
			if isShellWrapper(seg) {
				if inner := shellWrapperCommand(seg); inner != "" {
					if resp, hit := ec.evaluateKills(parseShellCommand(inner), depth+1); hit {
						return resp, true
					}
				}
			}
			// Recurse into command substitutions inside non-kill segments too (e.g. echo $(kill 48122)).
			if !isKillCommand(seg) {
				for _, sub := range seg.subCmds {
					if resp, hit := ec.evaluateKills(parseShellCommand(sub), depth+1); hit {
						return resp, true
					}
				}
				continue
			}

			// Evaluate this kill segment semantically.
			if resp, hit := ec.evaluateKillSegment(pipe, seg, depth); hit {
				return resp, true
			}
		}
	}
	return model.GuardCheckResponse{}, false
}

type killTargets struct {
	ports         []int
	pids          []int
	pgids         []int
	patterns      []string
	hasSignalZero bool
	listOnly      bool
	unresolved    bool
	seenPort      map[int]bool
}

func newKillTargets() *killTargets {
	return &killTargets{seenPort: map[int]bool{}}
}

func (kt *killTargets) addPort(p int) {
	if p <= 0 || p > 65535 || kt.seenPort[p] {
		return
	}
	kt.seenPort[p] = true
	kt.ports = append(kt.ports, p)
}

func (kt *killTargets) hasAnyStatic() bool {
	return len(kt.ports) > 0 || len(kt.pids) > 0 || len(kt.pgids) > 0 || len(kt.patterns) > 0
}

func (ec *evalContext) evaluateKillSegment(pipe []shellSegment, seg shellSegment, depth int) (model.GuardCheckResponse, bool) {
	kt := newKillTargets()

	switch seg.cmdName {
	case "fuser":
		for _, p := range extractFuserPorts(seg.args) {
			kt.addPort(p)
		}
		if seg.viaXargs && !kt.hasAnyStatic() {
			ec.collectUpstreamTargets(pipe, seg.pipeIndex, kt, depth)
		}
	case "kill-port":
		ports, _, _, unresolved := extractPortKillTargets(seg.cmdName, seg.args)
		for _, p := range ports {
			kt.addPort(p)
		}
		if unresolved {
			kt.unresolved = true
		}
		if seg.viaXargs && !kt.hasAnyStatic() {
			ec.collectUpstreamTargets(pipe, seg.pipeIndex, kt, depth)
		}
	case "fkill", "fkill-cli":
		ports, pids, patterns, unresolved := extractPortKillTargets(seg.cmdName, seg.args)
		for _, p := range ports {
			kt.addPort(p)
		}
		kt.pids = append(kt.pids, pids...)
		kt.patterns = append(kt.patterns, patterns...)
		if unresolved {
			kt.unresolved = true
		}
		if seg.viaXargs && !kt.hasAnyStatic() {
			ec.collectUpstreamTargets(pipe, seg.pipeIndex, kt, depth)
		}
	case "pkill", "killall":
		patterns, unresolved := extractPatternTargets(seg.cmdName, seg.args)
		kt.patterns = append(kt.patterns, patterns...)
		if unresolved {
			kt.unresolved = true
		}
		if seg.viaXargs && !kt.hasAnyStatic() {
			ec.collectUpstreamTargets(pipe, seg.pipeIndex, kt, depth)
		}
	case "kill":
		extractKillTargets(seg.args, kt)
		if kt.listOnly || kt.hasSignalZero {
			return model.GuardCheckResponse{}, false
		}
		// Resolve any command substitutions inside kill's args (e.g., `kill $(lsof -ti:3000)` or `kill -9 $(pgrep -f vite)`).
		for _, a := range seg.args {
			for _, sub := range a.substitutions {
				if !ec.resolveSubstitutionIntoTargets(sub, kt, depth+1) {
					kt.unresolved = true
				}
			}
			// Resolve tracked variable references like `PIDS=$(lsof -ti:3000); kill $PIDS`.
			for _, vn := range a.varNames {
				if sub, ok := ec.envSubCmds[vn]; ok {
					if !ec.resolveSubstitutionIntoTargets(sub, kt, depth+1) {
						kt.unresolved = true
					}
				} else if !kt.hasAnyStatic() {
					kt.unresolved = true
				}
			}
		}
		// Also check upstream pipeline segments when invoked via xargs (`lsof -ti:3000 | xargs kill -9`, `pgrep -f vite | xargs kill`).
		if seg.viaXargs && seg.hasPipeIn {
			ec.collectUpstreamTargets(pipe, seg.pipeIndex, kt, depth)
			if !kt.hasAnyStatic() {
				kt.unresolved = true
			}
		}
	}

	// First check all statically resolved targets (ports, PIDs, PGIDs, patterns).
	for _, port := range kt.ports {
		if resp, hit := ec.checkTargetPort(port); hit {
			return resp, true
		}
	}
	for _, pid := range kt.pids {
		if resp, hit := ec.checkTargetPID(pid); hit {
			return resp, true
		}
	}
	for _, pgid := range kt.pgids {
		if resp, hit := ec.checkTargetPGID(pgid); hit {
			return resp, true
		}
	}
	for _, pat := range kt.patterns {
		if resp, hit := ec.checkTargetPattern(pat); hit {
			return resp, true
		}
	}

	// If a kill command has unresolvable dynamic targets (unknown $(...) or unknown pipe -> xargs kill),
	// deny and point the agent to stop_ports / port-authority stop.
	if kt.unresolved {
		suggested := ec.suggestedStop()
		reason := fmt.Sprintf(
			"PORT AUTHORITY — %s. Command refused: `%s` uses dynamic or unresolvable kill targets that Port Authority cannot verify as belonging to '%s'. Use %s instead of killing dynamically.",
			strings.ToUpper(string(ec.cfg.GuardMode)),
			ec.cmd,
			ec.callerName,
			suggested,
		)
		return ec.blockOrWarn(reason, suggested, "", "", 0, 0)
	}

	return model.GuardCheckResponse{}, false
}

// resolveSubstitutionIntoTargets evaluates a $(...) or `...` inner command and populates kt.
// Returns true if the substitution was recognized as a static port/pattern/PID resolver.
func (ec *evalContext) resolveSubstitutionIntoTargets(sub string, kt *killTargets, depth int) bool {
	if depth > maxParseDepth || strings.TrimSpace(sub) == "" {
		return false
	}
	subParsed := parseShellCommand(sub)
	if len(subParsed.segments) == 0 {
		return false
	}
	resolved := false
	for _, s := range subParsed.segments {
		if s.isRemote || s.nonExec {
			continue
		}
		switch s.cmdName {
		case "lsof":
			ports := extractLsofPorts(s.args)
			if len(ports) > 0 {
				for _, p := range ports {
					kt.addPort(p)
				}
				resolved = true
			}
		case "pgrep":
			pats, unres := extractPatternTargets(s.cmdName, s.args)
			if len(pats) > 0 && !unres {
				kt.patterns = append(kt.patterns, pats...)
				resolved = true
			}
		case "fuser":
			ports := extractFuserPorts(s.args)
			if len(ports) > 0 {
				for _, p := range ports {
					kt.addPort(p)
				}
				resolved = true
			}
		}
	}
	return resolved
}

func (ec *evalContext) collectUpstreamTargets(pipe []shellSegment, upTo int, kt *killTargets, depth int) {
	for i := 0; i < upTo; i++ {
		s := pipe[i]
		if s.isRemote || s.nonExec {
			continue
		}
		switch s.cmdName {
		case "lsof":
			for _, p := range extractLsofPorts(s.args) {
				kt.addPort(p)
			}
		case "pgrep":
			pats, unres := extractPatternTargets(s.cmdName, s.args)
			if unres {
				kt.unresolved = true
			}
			kt.patterns = append(kt.patterns, pats...)
		case "fuser":
			for _, p := range extractFuserPorts(s.args) {
				kt.addPort(p)
			}
		}
		for _, sub := range s.subCmds {
			ec.resolveSubstitutionIntoTargets(sub, kt, depth+1)
		}
	}
}

func (ec *evalContext) checkTargetPort(port int) (model.GuardCheckResponse, bool) {
	liveList := ec.listenersByPort[port]
	ownerLease, hasOwner := ec.leaseByPort[port]
	if len(liveList) == 0 && !hasOwner {
		return model.GuardCheckResponse{}, false
	}
	baseOwnerID := ""
	baseOwnerName := ""
	ownerRange := ""
	ownerBranch := ""
	if hasOwner {
		baseOwnerID = ownerLease.ID
		baseOwnerName = ownerLease.Name
		ownerRange = fmt.Sprintf("%d–%d", ownerLease.RangeStart, ownerLease.RangeEnd)
		ownerBranch = ownerLease.Branch
	}
	if len(liveList) == 0 {
		if ec.isCallerOwned(baseOwnerID, "") {
			return model.GuardCheckResponse{}, false
		}
		suggested := ec.suggestedStop()
		reason := fmt.Sprintf(
			"PORT AUTHORITY — %s. Command refused: `%s` targets port :%d, which is owned by '%s'%s. Do not kill another project's session. To stop '%s', use %s.",
			strings.ToUpper(string(ec.cfg.GuardMode)),
			ec.cmd, port,
			baseOwnerName,
			branchRangeFragment(ownerBranch, ownerRange),
			ec.callerName,
			suggested,
		)
		return ec.blockOrWarn(reason, suggested, baseOwnerID, baseOwnerName, port, 0)
	}
	for _, li := range liveList {
		ownerID := baseOwnerID
		ownerName := baseOwnerName
		if ownerName == "" {
			ownerName = orDefault(li.InferredProjectName, "another process")
		}
		if ec.isCallerOwned(ownerID, li.InferredProjectPath) {
			continue
		}
		suggested := ec.suggestedStop()
		reason := fmt.Sprintf(
			"PORT AUTHORITY — %s. Command refused: `%s` targets port :%d%s, which is owned by '%s'%s%s. Do not kill another project's session. To stop '%s', use %s.",
			strings.ToUpper(string(ec.cfg.GuardMode)),
			ec.cmd, port,
			pidFragment(li.PID),
			ownerName,
			branchRangeFragment(ownerBranch, ownerRange),
			frameworkFragment(orDefault(li.Framework, li.Command)),
			ec.callerName,
			suggested,
		)
		return ec.blockOrWarn(reason, suggested, ownerID, ownerName, port, li.PID)
	}
	return model.GuardCheckResponse{}, false
}

func (ec *evalContext) checkTargetPID(pid int) (model.GuardCheckResponse, bool) {
	if li, ok := ec.listenerByPID[pid]; ok {
		ownerLease, hasOwner := ec.leaseByPort[li.Port]
		ownerID := ""
		ownerName := orDefault(li.InferredProjectName, "another process")
		ownerRange := ""
		ownerBranch := ""
		if hasOwner {
			ownerID = ownerLease.ID
			ownerName = ownerLease.Name
			ownerRange = fmt.Sprintf("%d–%d", ownerLease.RangeStart, ownerLease.RangeEnd)
			ownerBranch = ownerLease.Branch
		}
		if !ec.isCallerOwned(ownerID, li.InferredProjectPath) {
			suggested := ec.suggestedStop()
			reason := fmt.Sprintf(
				"PORT AUTHORITY — %s. Command refused: `%s` targets PID %d on port :%d, which is owned by '%s'%s%s. To stop '%s', use %s.",
				strings.ToUpper(string(ec.cfg.GuardMode)),
				ec.cmd, pid, li.Port, ownerName,
				branchRangeFragment(ownerBranch, ownerRange),
				frameworkFragment(orDefault(li.Framework, li.Command)),
				ec.callerName, suggested,
			)
			return ec.blockOrWarn(reason, suggested, ownerID, ownerName, li.Port, pid)
		}
	}
	if r, ok := ec.runByPID[pid]; ok {
		return ec.checkManagedRun(r, fmt.Sprintf("PID %d", pid), pid)
	}
	return model.GuardCheckResponse{}, false
}

func (ec *evalContext) checkTargetPGID(pgid int) (model.GuardCheckResponse, bool) {
	for _, li := range ec.listenersByPGID[pgid] {
		ownerLease, hasOwner := ec.leaseByPort[li.Port]
		ownerID := ""
		ownerName := orDefault(li.InferredProjectName, "another process")
		ownerRange := ""
		ownerBranch := ""
		if hasOwner {
			ownerID = ownerLease.ID
			ownerName = ownerLease.Name
			ownerRange = fmt.Sprintf("%d–%d", ownerLease.RangeStart, ownerLease.RangeEnd)
			ownerBranch = ownerLease.Branch
		}
		if !ec.isCallerOwned(ownerID, li.InferredProjectPath) {
			suggested := ec.suggestedStop()
			reason := fmt.Sprintf(
				"PORT AUTHORITY — %s. Command refused: `%s` targets PGID %d (PID %d) on port :%d, which is owned by '%s'%s%s. To stop '%s', use %s.",
				strings.ToUpper(string(ec.cfg.GuardMode)),
				ec.cmd, pgid, li.PID, li.Port, ownerName,
				branchRangeFragment(ownerBranch, ownerRange),
				frameworkFragment(orDefault(li.Framework, li.Command)),
				ec.callerName, suggested,
			)
			return ec.blockOrWarn(reason, suggested, ownerID, ownerName, li.Port, li.PID)
		}
	}
	// If a listener has PGID unset (0) and PID == pgid, treat it as a process group leader.
	if li, ok := ec.listenerByPID[pgid]; ok && li.PGID == 0 {
		return ec.checkTargetPID(pgid)
	}
	for _, r := range ec.runsByPGID[pgid] {
		if resp, hit := ec.checkManagedRun(r, fmt.Sprintf("PGID %d", pgid), r.PID); hit {
			return resp, true
		}
	}
	return model.GuardCheckResponse{}, false
}

func (ec *evalContext) checkManagedRun(r model.ManagedRun, label string, targetPID int) (model.GuardCheckResponse, bool) {
	lease, hasLease := ec.leaseByID[r.LeaseID]
	ownerID := r.LeaseID
	ownerName := r.LeaseID
	ownerPath := ""
	ownerRange := ""
	ownerBranch := ""
	if hasLease {
		ownerName = lease.Name
		ownerPath = lease.WorktreePath
		ownerRange = fmt.Sprintf("%d–%d", lease.RangeStart, lease.RangeEnd)
		ownerBranch = lease.Branch
	}
	if ec.isCallerOwned(ownerID, ownerPath) {
		return model.GuardCheckResponse{}, false
	}
	suggested := ec.suggestedStop()
	reason := fmt.Sprintf(
		"PORT AUTHORITY — %s. Command refused: `%s` targets %s belonging to managed run '%s' of project '%s'%s (port :%d). To stop '%s', use %s.",
		strings.ToUpper(string(ec.cfg.GuardMode)),
		ec.cmd, label, r.Command, ownerName,
		branchRangeFragment(ownerBranch, ownerRange),
		r.Port, ec.callerName, suggested,
	)
	return ec.blockOrWarn(reason, suggested, ownerID, ownerName, r.Port, targetPID)
}

func (ec *evalContext) checkTargetPattern(pattern string) (model.GuardCheckResponse, bool) {
	needle := strings.ToLower(strings.TrimSpace(pattern))
	if needle == "" {
		return model.GuardCheckResponse{}, false
	}
	var patRe *regexp.Regexp
	if strings.ContainsAny(pattern, "|.*+?[]()^$") {
		if re, err := regexp.Compile("(?i)" + pattern); err == nil {
			patRe = re
		}
	}
	matchesListener := func(li model.LiveListener) bool {
		if patRe != nil {
			return patRe.MatchString(li.Command) || patRe.MatchString(li.Args) || patRe.MatchString(li.Framework)
		}
		lc := strings.ToLower(li.Command)
		la := strings.ToLower(li.Args)
		lf := strings.ToLower(li.Framework)
		return strings.Contains(lc, needle) || strings.Contains(la, needle) || strings.Contains(lf, needle)
	}

	var collateral []string
	firstOwnerID := ""
	firstOwnerName := ""
	firstPort := 0
	firstPID := 0
	for _, li := range ec.listeners {
		if li.Port == ec.cfg.DaemonPort {
			continue
		}
		if !matchesListener(li) {
			continue
		}
		ownerLease, hasOwner := ec.leaseByPort[li.Port]
		ownerID := ""
		ownerName := orDefault(li.InferredProjectName, li.Command)
		if hasOwner {
			ownerID = ownerLease.ID
			ownerName = ownerLease.Name
		}
		if ec.isCallerOwned(ownerID, li.InferredProjectPath) {
			continue
		}
		if firstPID == 0 {
			firstOwnerID = ownerID
			firstOwnerName = ownerName
			firstPort = li.Port
			firstPID = li.PID
		}
		collateral = append(collateral, fmt.Sprintf("%s (:%d, PID %d)", ownerName, li.Port, li.PID))
	}
	if len(collateral) > 0 {
		suggested := ec.suggestedStop()
		reason := fmt.Sprintf(
			"PORT AUTHORITY — %s. Broad kill `%s` would terminate other active project listener(s): %s. Use %s to stop only '%s'.",
			strings.ToUpper(string(ec.cfg.GuardMode)),
			ec.cmd,
			strings.Join(collateral, ", "),
			suggested,
			ec.callerName,
		)
		return ec.blockOrWarn(reason, suggested, firstOwnerID, firstOwnerName, firstPort, firstPID)
	}
	return model.GuardCheckResponse{}, false
}

// --- Command-specific semantic extractors ---

func isKillCommand(seg shellSegment) bool {
	switch seg.cmdName {
	case "kill", "pkill", "killall", "fkill", "fkill-cli", "kill-port":
		return true
	case "fuser":
		return seg.isFuserKill
	}
	return false
}

func isShellWrapper(seg shellSegment) bool {
	switch seg.cmdName {
	case "sh", "bash", "zsh":
		for _, a := range seg.args {
			if a.text == "-c" {
				return true
			}
			if strings.HasPrefix(a.text, "-") && !strings.HasPrefix(a.text, "--") && strings.ContainsRune(a.text[1:], 'c') {
				return true
			}
			if !strings.HasPrefix(a.text, "-") {
				break
			}
		}
	}
	return false
}

func shellWrapperCommand(seg shellSegment) string {
	for i, a := range seg.args {
		if a.text == "-c" || (strings.HasPrefix(a.text, "-") && !strings.HasPrefix(a.text, "--") && strings.ContainsRune(a.text[1:], 'c')) {
			if i+1 < len(seg.args) {
				return seg.args[i+1].text
			}
			return ""
		}
		if !strings.HasPrefix(a.text, "-") {
			return ""
		}
	}
	return ""
}

var lsofPortSpecRe = regexp.MustCompile(`(?i)(?:[46])?(?:tcp|udp)?(?:@[^:,\s]+)?:(\d{1,5})(?:-(\d{1,5}))?$`)

func extractLsofPorts(args []shellWord) []int {
	var ports []int
	seen := map[int]bool{}
	add := func(p int) {
		if p > 0 && p <= 65535 && !seen[p] {
			seen[p] = true
			ports = append(ports, p)
		}
	}
	parseSpec := func(spec string) {
		spec = strings.TrimSpace(spec)
		if spec == "" {
			return
		}
		for _, part := range strings.Split(spec, ",") {
			part = strings.TrimSpace(part)
			if m := lsofPortSpecRe.FindStringSubmatch(part); len(m) >= 2 {
				start, err := strconv.Atoi(m[1])
				if err != nil {
					continue
				}
				if m[2] != "" {
					end, err2 := strconv.Atoi(m[2])
					if err2 == nil && end >= start && end-start <= 20 {
						for p := start; p <= end; p++ {
							add(p)
						}
						continue
					}
				}
				add(start)
			}
		}
	}

	for i := 0; i < len(args); i++ {
		t := args[i].text
		if t == "--" {
			break
		}
		if !strings.HasPrefix(t, "-") || t == "-" || strings.HasPrefix(t, "--") {
			continue
		}
		flags := t[1:]
		for j := 0; j < len(flags); j++ {
			f := flags[j]
			if f == 'i' {
				rest := flags[j+1:]
				if rest != "" {
					parseSpec(rest)
				} else if i+1 < len(args) && !strings.HasPrefix(args[i+1].text, "-") {
					i++
					parseSpec(args[i].text)
				}
				break
			}
			// Options taking an attached or following argument (skip so e.g. `-sTCP:LISTEN` or `-p 1234` isn't misread).
			if f == 's' || f == 'c' || f == 'u' || f == 'p' || f == 'g' || f == 'd' ||
				f == 'F' || f == 'o' || f == 'r' || f == 'R' || f == 'k' || f == 'A' || f == 'D' {
				if j+1 >= len(flags) && i+1 < len(args) && !strings.HasPrefix(args[i+1].text, "-") {
					i++
				}
				break
			}
		}
	}
	return ports
}

func extractFuserPorts(args []shellWord) []int {
	var ports []int
	seen := map[int]bool{}
	add := func(p int) {
		if p > 0 && p <= 65535 && !seen[p] {
			seen[p] = true
			ports = append(ports, p)
		}
	}
	afterDD := false
	for i := 0; i < len(args); i++ {
		t := args[i].text
		if !afterDD && t == "--" {
			afterDD = true
			continue
		}
		if !afterDD && strings.HasPrefix(t, "-") && len(t) > 1 {
			if t == "-n" || t == "--namespace" {
				// Skip namespace value (e.g. `-n tcp 3000`).
				if i+1 < len(args) {
					i++
				}
				continue
			}
			if t == "-signal" || t == "-s" {
				if i+1 < len(args) {
					i++
				}
				continue
			}
			continue
		}
		// Match `3000/tcp`, `3000/udp`, or `3000`.
		raw := t
		if slash := strings.IndexByte(raw, '/'); slash > 0 {
			raw = raw[:slash]
		}
		if p, err := strconv.Atoi(raw); err == nil {
			add(p)
		}
	}
	return ports
}

func extractPortKillTargets(cmdName string, args []shellWord) (ports []int, pids []int, patterns []string, unresolved bool) {
	isKillPort := cmdName == "kill-port"
	afterDD := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		t := a.text
		if len(a.substitutions) > 0 {
			unresolved = true
			continue
		}
		if !afterDD && t == "--" {
			afterDD = true
			continue
		}
		if !afterDD && strings.HasPrefix(t, "--port=") {
			if p, err := strconv.Atoi(strings.TrimPrefix(t, "--port=")); err == nil && p > 0 && p <= 65535 {
				ports = append(ports, p)
			}
			continue
		}
		if !afterDD && (t == "--port" || t == "-p") {
			if i+1 < len(args) {
				i++
				if p, err := strconv.Atoi(args[i].text); err == nil && p > 0 && p <= 65535 {
					ports = append(ports, p)
				}
			}
			continue
		}
		if !afterDD && strings.HasPrefix(t, "-") && len(t) > 1 {
			switch t {
			case "-m", "--method", "-s", "--signal", "--force-after-timeout":
				if i+1 < len(args) {
					i++
				}
			}
			continue
		}
		if strings.HasPrefix(t, ":") {
			if p, err := strconv.Atoi(strings.TrimPrefix(t, ":")); err == nil && p > 0 && p <= 65535 {
				ports = append(ports, p)
			}
			continue
		}
		if num, err := strconv.Atoi(t); err == nil && num > 0 {
			if isKillPort {
				if num <= 65535 {
					ports = append(ports, num)
				}
			} else {
				// fkill accepts both PIDs and port numbers.
				pids = append(pids, num)
				if num <= 65535 {
					ports = append(ports, num)
				}
			}
			continue
		}
		if t != "" && !isKillPort {
			patterns = append(patterns, t)
		}
	}
	return ports, pids, patterns, unresolved
}

func extractKillTargets(args []shellWord, kt *killTargets) {
	afterDD := false
	sawSignal := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		t := a.text
		if !afterDD && t == "--" {
			afterDD = true
			continue
		}
		if !afterDD && !sawSignal {
			if t == "-l" || t == "--list" || t == "-L" {
				kt.listOnly = true
				return
			}
			if t == "-s" || t == "--signal" {
				sawSignal = true
				if i+1 < len(args) {
					i++
					if args[i].text == "0" {
						kt.hasSignalZero = true
					}
				}
				continue
			}
			if strings.HasPrefix(t, "--signal=") {
				sawSignal = true
				if strings.TrimPrefix(t, "--signal=") == "0" {
					kt.hasSignalZero = true
				}
				continue
			}
			if strings.HasPrefix(t, "-s") && len(t) > 2 {
				sawSignal = true
				if t[2:] == "0" {
					kt.hasSignalZero = true
				}
				continue
			}
			if strings.HasPrefix(t, "-") && len(t) > 1 {
				sig := t[1:]
				if sig == "0" {
					kt.hasSignalZero = true
				}
				sawSignal = true
				continue
			}
		}
		if len(a.substitutions) > 0 || a.hasVar {
			// Handled by caller which inspects substitutions & envSubCmds.
			continue
		}
		if num, err := strconv.Atoi(t); err == nil {
			if num > 0 {
				kt.pids = append(kt.pids, num)
			} else if num < -1 {
				kt.pgids = append(kt.pgids, -num)
			}
		}
	}
}

func extractPatternTargets(cmdName string, args []shellWord) (patterns []string, unresolved bool) {
	afterDD := false
	for i := 0; i < len(args); i++ {
		a := args[i]
		t := a.text
		if !afterDD && t == "--" {
			afterDD = true
			continue
		}
		if !afterDD && strings.HasPrefix(t, "-") && len(t) > 1 {
			if cmdName == "killall" {
				switch t {
				case "-u", "-t", "-s", "-o", "-y", "-m", "-signal":
					if i+1 < len(args) {
						i++
					}
				}
				continue
			}
			// pgrep / pkill flags.
			flags := t[1:]
			for j := 0; j < len(flags); j++ {
				f := flags[j]
				if f == 'u' || f == 'U' || f == 'g' || f == 'G' || f == 'P' ||
					f == 's' || f == 't' || f == 'd' || f == 'F' || f == 'M' || f == 'N' {
					if j+1 >= len(flags) && i+1 < len(args) {
						i++
					}
					break
				}
			}
			continue
		}
		if len(a.substitutions) > 0 {
			unresolved = true
			continue
		}
		if strings.TrimSpace(t) != "" {
			patterns = append(patterns, t)
		}
	}
	return patterns, unresolved
}

// --- Dev-server launch detection ---

func isLaunchSegment(seg shellSegment) bool {
	if seg.isRemote || seg.nonExec || seg.wrappedPA || seg.cmdIndex < 0 {
		return false
	}
	name := seg.cmdName
	args := seg.args

	// Package manager scripts: npm/pnpm/yarn/bun (run) dev|start|preview|serve, pnpm --filter <pkg> dev.
	switch name {
	case "npm", "pnpm", "yarn", "bun":
		return isPMScriptLaunch(args)
	case "turbo":
		return hasSubcommand(args, "dev", "start", "preview", "serve")
	case "nx":
		return isNxLaunch(args)
	case "ng":
		return hasSubcommand(args, "serve", "s")
	case "make":
		return hasSubcommand(args, "dev", "start", "serve", "run-dev")
	case "node":
		return isNodeScriptLaunch(args)
	case "python", "python3":
		return isPythonLaunch(args)
	case "rails":
		return hasSubcommand(args, "server", "s")
	case "bundle":
		if len(args) >= 3 && args[0].text == "exec" && normalizeCmdName(args[1].text) == "rails" {
			return hasSubcommand(args[2:], "server", "s")
		}
		return false
	case "go":
		return len(args) > 0 && args[0].text == "run"
	case "cargo":
		return isCargoRun(args)
	case "uvicorn", "gunicorn", "flask", "fastapi":
		return true
	case "vite", "next", "nuxt", "astro", "remix":
		if seg.viaNPX {
			return true
		}
		// Bare `vite`, or `vite|next|nuxt|astro|remix dev|start|preview`.
		if len(args) == 0 || strings.HasPrefix(args[0].text, "-") {
			return true
		}
		return hasSubcommand(args[:1], "dev", "start", "preview", "serve")
	case "docker":
		return len(args) >= 2 && args[0].text == "compose" && hasSubcommand(args[1:], "up")
	case "docker-compose":
		return hasSubcommand(args, "up")
	}
	return false
}

func isPMScriptLaunch(args []shellWord) bool {
	i := 0
	for i < len(args) {
		t := args[i].text
		if t == "--" {
			break
		}
		if strings.HasPrefix(t, "-") {
			switch t {
			case "--filter", "-F", "--dir", "-C", "--prefix", "--cwd", "--workspace", "-w":
				i += 2
				continue
			}
			i++
			continue
		}
		if t == "run" || t == "run-script" {
			i++
			continue
		}
		switch t {
		case "dev", "start", "preview", "serve":
			return true
		}
		return false
	}
	return false
}

func isNxLaunch(args []shellWord) bool {
	for i := 0; i < len(args); i++ {
		t := args[i].text
		if strings.HasPrefix(t, "-") {
			continue
		}
		if t == "serve" || t == "dev" || t == "start" || t == "preview" {
			return true
		}
		if t == "run" && i+1 < len(args) {
			target := args[i+1].text
			if strings.HasSuffix(target, ":serve") || strings.HasSuffix(target, ":dev") || strings.HasSuffix(target, ":preview") {
				return true
			}
		}
		return false
	}
	return false
}

func isNodeScriptLaunch(args []shellWord) bool {
	for _, a := range args {
		t := a.text
		if t == "-e" || t == "--eval" || t == "-p" || t == "--print" || t == "-c" || t == "--check" || t == "-v" || t == "--version" {
			return false
		}
		if strings.HasPrefix(t, "-") {
			continue
		}
		lower := strings.ToLower(t)
		return strings.HasSuffix(lower, ".js") || strings.HasSuffix(lower, ".mjs") || strings.HasSuffix(lower, ".cjs")
	}
	return false
}

func isPythonLaunch(args []shellWord) bool {
	for i := 0; i < len(args); i++ {
		t := args[i].text
		if t == "-c" {
			return false
		}
		if t == "-m" && i+1 < len(args) {
			mod := args[i+1].text
			if mod == "http.server" || mod == "uvicorn" || mod == "gunicorn" || mod == "flask" || mod == "fastapi" {
				return true
			}
			return false
		}
		if strings.HasPrefix(t, "-") {
			continue
		}
		base := strings.ToLower(filepath.Base(t))
		if base == "manage.py" && i+1 < len(args) && args[i+1].text == "runserver" {
			return true
		}
		return false
	}
	return false
}

func isCargoRun(args []shellWord) bool {
	for _, a := range args {
		t := a.text
		if strings.HasPrefix(t, "-") {
			continue
		}
		return t == "run"
	}
	return false
}

func hasSubcommand(args []shellWord, wanted ...string) bool {
	for _, a := range args {
		t := a.text
		if t == "--" {
			break
		}
		if strings.HasPrefix(t, "-") {
			continue
		}
		for _, w := range wanted {
			if t == w {
				return true
			}
		}
		return false
	}
	return false
}

func extractPortFlagsFromSegment(seg shellSegment) []int {
	var ports []int
	seen := map[int]bool{}
	add := func(raw string) {
		if p, err := strconv.Atoi(raw); err == nil && p > 0 && p <= 65535 && !seen[p] {
			seen[p] = true
			ports = append(ports, p)
		}
	}
	if v, ok := seg.envAssigns["PORT"]; ok {
		add(v)
	}
	for i := 0; i < len(seg.args); i++ {
		t := seg.args[i].text
		if strings.HasPrefix(t, "--port=") {
			add(strings.TrimPrefix(t, "--port="))
			continue
		}
		if strings.HasPrefix(t, "-p=") {
			add(strings.TrimPrefix(t, "-p="))
			continue
		}
		if t == "--port" || t == "-p" {
			if i+1 < len(seg.args) {
				i++
				add(seg.args[i].text)
			}
			continue
		}
	}
	return ports
}

func findContestedPortInSegment(seg shellSegment, contestedSet map[int]bool) int {
	// Never inspect remote or non-server commands like `ssh -p 2222` or `mkdir -p`.
	if seg.isRemote || seg.nonExec || seg.wrappedPA {
		return 0
	}
	// Leading PORT=<contested> always qualifies.
	if v, ok := seg.envAssigns["PORT"]; ok {
		if p, err := strconv.Atoi(v); err == nil && isContestedPort(p, contestedSet) {
			return p
		}
	}
	if !isLaunchSegment(seg) {
		return 0
	}
	for _, p := range extractPortFlagsFromSegment(seg) {
		if isContestedPort(p, contestedSet) {
			return p
		}
	}
	return 0
}

func isContestedPort(p int, contestedSet map[int]bool) bool {
	if contestedSet != nil {
		return contestedSet[p]
	}
	switch p {
	case 3000, 3001, 4000, 5173, 5174, 8000, 8080, 8888, 9000:
		return true
	}
	return false
}

func evaluateLaunch(
	b *broker.Broker,
	cfg model.AuthorityConfig,
	callerLease *model.ProjectLease,
	callerName, callerPath string,
	req model.GuardCheckRequest,
	cmd string,
	parsed parsedCommand,
	contestedSet map[int]bool,
	depth int,
) (model.GuardCheckResponse, bool) {
	if depth > maxParseDepth {
		return model.GuardCheckResponse{}, false
	}

	for _, pipe := range parsed.pipelines {
		isMulti := parsed.isCompound || len(pipe) > 1
		for _, seg := range pipe {
			if seg.isRemote || seg.nonExec || seg.wrappedPA {
				continue
			}
			if isShellWrapper(seg) {
				if inner := shellWrapperCommand(seg); inner != "" {
					if resp, hit := evaluateLaunch(b, cfg, callerLease, callerName, callerPath, req, cmd, parseShellCommand(inner), contestedSet, depth+1); hit {
						return resp, true
					}
				}
				continue
			}

			launchHit := isLaunchSegment(seg)
			contestedPort := findContestedPortInSegment(seg, contestedSet)
			if !launchHit && contestedPort == 0 {
				continue
			}

			// 1. Contested default port explicitly requested.
			if contestedPort > 0 {
				suggested := ""
				var reason string
				ownerID := ""
				if !isMulti {
					suggested = fmt.Sprintf("pa run --slot web -- %s", cmd)
				}
				if callerLease != nil {
					ownerID = callerLease.ID
					webPort := callerLease.RangeStart
					for _, sl := range callerLease.Slots {
						if sl.Name == "web" {
							webPort = sl.Port
							break
						}
					}
					if isMulti {
						reason = fmt.Sprintf(
							"PORT AUTHORITY — %s. Port :%d is a contested default. Project '%s' is leased %d–%d (web=%d). Run the server step separately with `pa run --slot web -- <command>` or bind explicitly inside %d–%d.",
							strings.ToUpper(string(cfg.LaunchGuardMode)), contestedPort, callerLease.Name,
							callerLease.RangeStart, callerLease.RangeEnd, webPort,
							callerLease.RangeStart, callerLease.RangeEnd,
						)
					} else {
						reason = fmt.Sprintf(
							"PORT AUTHORITY — %s. Port :%d is a contested default. Project '%s' is leased %d–%d (web=%d). Prefer `%s` or bind explicitly inside %d–%d.",
							strings.ToUpper(string(cfg.LaunchGuardMode)), contestedPort, callerLease.Name,
							callerLease.RangeStart, callerLease.RangeEnd, webPort, suggested,
							callerLease.RangeStart, callerLease.RangeEnd,
						)
					}
				} else {
					if isMulti {
						reason = fmt.Sprintf(
							"PORT AUTHORITY — %s. Port :%d is a contested default. Claim a block first (`pa claim` or MCP `claim_ports`) and run the server step separately via `pa run --slot web -- <command>`.",
							strings.ToUpper(string(cfg.LaunchGuardMode)), contestedPort,
						)
					} else {
						reason = fmt.Sprintf(
							"PORT AUTHORITY — %s. Port :%d is a contested default. Claim a block first (`pa claim` or MCP `claim_ports`) and launch via `%s`.",
							strings.ToUpper(string(cfg.LaunchGuardMode)), contestedPort, suggested,
						)
					}
				}
				evKind := model.EventGuardWarned
				if cfg.LaunchGuardMode == model.GuardModeBlock {
					evKind = model.EventGuardBlocked
				}
				b.RecordGuardEvent(evKind, req.AgentName, ownerID, contestedPort, reason, map[string]any{
					"command":          cmd,
					"decision":         cfg.LaunchGuardMode,
					"suggestedCommand": suggested,
				})
				return model.GuardCheckResponse{
					Decision:         string(cfg.LaunchGuardMode),
					Reason:           reason,
					SuggestedCommand: suggested,
					OwnerLeaseID:     ownerID,
					OwnerProjectName: callerName,
					TargetPort:       contestedPort,
				}, true
			}

			// 2. Caller has a lease and runs a dev server without passing a leased port.
			if callerLease != nil && launchHit {
				inRange := false
				for _, p := range extractPortFlagsFromSegment(seg) {
					if p >= callerLease.RangeStart && p <= callerLease.RangeEnd {
						inRange = true
						break
					}
				}
				if inRange {
					return model.GuardCheckResponse{Decision: "allow"}, true
				}
				suggested := ""
				var reason string
				if isMulti {
					reason = fmt.Sprintf(
						"PORT AUTHORITY — %s. Project '%s' is leased %d–%d, and `%s` does not pass a leased port. Because this is a compound command, run the server step separately via `pa run --slot web -- <command>` to inject port %d and track its process group.",
						strings.ToUpper(string(cfg.LaunchGuardMode)), callerLease.Name,
						callerLease.RangeStart, callerLease.RangeEnd, cmd, callerLease.RangeStart,
					)
				} else {
					suggested = fmt.Sprintf("pa run --slot web -- %s", cmd)
					reason = fmt.Sprintf(
						"PORT AUTHORITY — %s. Project '%s' is leased %d–%d, and `%s` does not pass a leased port. Run via `%s` to inject PORT=%d and track its process group.",
						strings.ToUpper(string(cfg.LaunchGuardMode)), callerLease.Name,
						callerLease.RangeStart, callerLease.RangeEnd, cmd, suggested, callerLease.RangeStart,
					)
				}
				evKind := model.EventGuardWarned
				if cfg.LaunchGuardMode == model.GuardModeBlock {
					evKind = model.EventGuardBlocked
				}
				b.RecordGuardEvent(evKind, req.AgentName, callerLease.ID, callerLease.RangeStart, reason, map[string]any{
					"command":          cmd,
					"decision":         cfg.LaunchGuardMode,
					"suggestedCommand": suggested,
				})
				return model.GuardCheckResponse{
					Decision:         string(cfg.LaunchGuardMode),
					Reason:           reason,
					SuggestedCommand: suggested,
					OwnerLeaseID:     callerLease.ID,
					OwnerProjectName: callerLease.Name,
					TargetPort:       callerLease.RangeStart,
				}, true
			}
		}
	}

	_ = callerPath
	return model.GuardCheckResponse{}, false
}

func pidFragment(pid int) string {
	if pid <= 0 {
		return ""
	}
	return fmt.Sprintf(" (PID %d)", pid)
}

func branchRangeFragment(branch, rng string) string {
	var parts []string
	if branch != "" {
		parts = append(parts, branch)
	}
	if rng != "" {
		parts = append(parts, "range "+rng)
	}
	if len(parts) == 0 {
		return ""
	}
	return " (" + strings.Join(parts, ", ") + ")"
}

func frameworkFragment(fw string) string {
	if fw == "" {
		return ""
	}
	return " [" + fw + "]"
}

func orDefault(v, fallback string) string {
	if v == "" {
		return fallback
	}
	return v
}
