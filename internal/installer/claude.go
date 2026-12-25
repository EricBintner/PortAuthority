package installer

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/EricBintner/PortAuthority/internal/store"
)

const (
	AgentClaudeCode = "claude-code"
	MCPServerName   = "port-authority"
	manifestVersion = 1

	preToolUseMarker   = "guard check --agent claude-code"
	sessionStartMarker = "guard session-start --agent claude-code"
)

// isVolumeReadOnly is a package-level hook so unit tests can exercise DMG rejection.
var isVolumeReadOnly = checkVolumeReadOnly

// ClaudeOptions configures Claude Code MCP and hook installation.
type ClaudeOptions struct {
	HomeDir      string
	DataDir      string
	UseClaudeCLI bool
	BinaryPath   string
	AllowDevPath bool
}

// DefaultClaudeOptions returns options with UseClaudeCLI enabled.
// HomeDir and DataDir are resolved from the environment on each call when left empty.
func DefaultClaudeOptions() ClaudeOptions {
	return ClaudeOptions{
		UseClaudeCLI: true,
	}
}

// Status reports the current Claude Code integration state derived directly from disk.
type Status struct {
	Agent           string   `json:"agent"`
	Installed       bool     `json:"installed"`
	MCPConfigured   bool     `json:"mcpConfigured"`
	HooksConfigured bool     `json:"hooksConfigured"`
	BinaryPath      string   `json:"binaryPath,omitempty"`
	Details         string   `json:"details,omitempty"`
	Warnings        []string `json:"warnings,omitempty"`
}

// FileChange describes a single file mutation planned by Preview.
type FileChange struct {
	Path   string `json:"path"`
	Action string `json:"action"` // "create" | "update" | "remove" | "noop"
	Diff   string `json:"diff,omitempty"`
}

// InstallPreview describes exact file changes before writing anything to disk.
type InstallPreview struct {
	Changes []FileChange `json:"changes"`
	Summary string       `json:"summary"`
}

// InstallResult summarizes the outcome of Install.
type InstallResult struct {
	Status       Status   `json:"status"`
	FilesTouched []string `json:"filesTouched,omitempty"`
	Backups      []string `json:"backups,omitempty"`
	UsedCLI      bool     `json:"usedCli,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
}

// UninstallResult summarizes the outcome of Uninstall.
type UninstallResult struct {
	Status       Status   `json:"status"`
	FilesTouched []string `json:"filesTouched,omitempty"`
	Restored     []string `json:"restored,omitempty"`
	Removed      []string `json:"removed,omitempty"`
	Warnings     []string `json:"warnings,omitempty"`
}

type installManifest struct {
	Version     int                   `json:"version"`
	Agent       string                `json:"agent"`
	BinaryPath  string                `json:"binaryPath"`
	InstalledAt string                `json:"installedAt"`
	UsedCLI     bool                  `json:"usedCli"`
	Files       map[string]fileRecord `json:"files"`
}

type fileRecord struct {
	Path             string       `json:"path"`
	ExistedPrior     bool         `json:"existedPrior"`
	OriginalMode     uint32       `json:"originalMode,omitempty"`
	OriginalSHA256   string       `json:"originalSha256,omitempty"`
	BackupPath       string       `json:"backupPath,omitempty"`
	InstalledSHA256  string       `json:"installedSha256"`
	InstalledEntries []entryClaim `json:"installedEntries,omitempty"`
}

type entryClaim struct {
	Kind        string `json:"kind"` // "hook:PreToolUse" | "hook:SessionStart" | "mcp:port-authority"
	Matcher     string `json:"matcher,omitempty"`
	Command     string `json:"command,omitempty"`
	ValueSHA256 string `json:"valueSha256"`
}

type resolvedOptions struct {
	homeDir        string
	dataDir        string
	settingsPath   string
	claudeJSONPath string
	backupDir      string
	manifestPath   string
	useClaudeCLI   bool
	binaryPath     string
	allowDevPath   bool
}

func resolveOptions(opts ClaudeOptions) (resolvedOptions, error) {
	home := opts.HomeDir
	if home == "" {
		var err error
		home, err = os.UserHomeDir()
		if err != nil {
			return resolvedOptions{}, fmt.Errorf("resolve home dir: %w", err)
		}
	}
	dataDir := opts.DataDir
	if dataDir == "" {
		var err error
		dataDir, err = store.DefaultDataDir()
		if err != nil {
			return resolvedOptions{}, fmt.Errorf("resolve data dir: %w", err)
		}
	}
	return resolvedOptions{
		homeDir:        home,
		dataDir:        dataDir,
		settingsPath:   filepath.Join(home, ".claude", "settings.json"),
		claudeJSONPath: filepath.Join(home, ".claude.json"),
		backupDir:      filepath.Join(dataDir, "backups"),
		manifestPath:   filepath.Join(dataDir, "install-manifest.json"),
		useClaudeCLI:   opts.UseClaudeCLI,
		binaryPath:     opts.BinaryPath,
		allowDevPath:   opts.AllowDevPath,
	}, nil
}

func resolveBinaryPath(opts resolvedOptions) (string, error) {
	bin := opts.binaryPath
	if bin == "" {
		exe, err := os.Executable()
		if err != nil {
			return "", fmt.Errorf("resolve executable path: %w", err)
		}
		bin = exe
	}
	return ValidateBinaryPath(bin, opts.allowDevPath)
}

// ValidateBinaryPath ensures binPath resolves to an existing regular executable file
// and, unless allowDevPath is true, rejects macOS AppTranslocation and mounted DMG paths.
func ValidateBinaryPath(binPath string, allowDevPath bool) (string, error) {
	if strings.TrimSpace(binPath) == "" {
		return "", errors.New("binary path is required")
	}
	for _, r := range binPath {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("binary path must not contain control characters")
		}
	}
	abs, err := filepath.Abs(binPath)
	if err != nil {
		return "", fmt.Errorf("resolve binary path %q: %w", binPath, err)
	}
	abs = filepath.Clean(abs)

	info, err := os.Stat(abs)
	if err != nil {
		return "", fmt.Errorf("binary path %q: %w", abs, err)
	}
	if !isExecutableFile(info) {
		return "", fmt.Errorf("binary path %q must be a regular executable file", abs)
	}

	if !allowDevPath {
		if err := checkForbiddenLocation(abs); err != nil {
			return "", err
		}
		if resolved, err := filepath.EvalSymlinks(abs); err == nil && resolved != abs {
			if err := checkForbiddenLocation(resolved); err != nil {
				return "", err
			}
		}
	}
	return abs, nil
}

func checkForbiddenLocation(p string) error {
	slash := filepath.ToSlash(p)
	if isAppTranslocationPath(slash) {
		return fmt.Errorf("refusing to install hook pointing to AppTranslocation path %q; move the app to /Applications first", p)
	}
	if isMountedDMGPath(slash) {
		return fmt.Errorf("refusing to install hook pointing to mounted DMG path %q; copy the app to /Applications first", p)
	}
	return nil
}

func isAppTranslocationPath(slashPath string) bool {
	return strings.Contains(slashPath, "/AppTranslocation/") &&
		(strings.HasPrefix(slashPath, "/private/var/folders/") || strings.HasPrefix(slashPath, "/var/folders/"))
}

func isMountedDMGPath(slashPath string) bool {
	if !strings.HasPrefix(slashPath, "/Volumes/") || !strings.Contains(slashPath, ".app/") {
		return false
	}
	rest := strings.TrimPrefix(slashPath, "/Volumes/")
	volName, _, ok := strings.Cut(rest, "/")
	if !ok || volName == "" {
		return false
	}
	volRoot := "/Volumes/" + volName
	if strings.HasSuffix(strings.ToLower(volName), ".dmg") {
		return true
	}
	return isVolumeReadOnly(volRoot)
}

func escapeDoubleQuoted(s string) string {
	return strings.NewReplacer(
		`\`, `\\`,
		`"`, `\"`,
		`$`, `\$`,
		"`", "\\`",
	).Replace(s)
}

// BuildPreToolUseCommand returns a fail-safe POSIX shell command for Claude Code's
// PreToolUse hook. If the binary is deleted or non-executable it exits 0 silently.
// Note: we use `[ -x ... ] || exit 0; "..."` rather than `&& ... || exit 0` so a
// blocking exit code (2) returned by `guard check` is preserved instead of swallowed.
func BuildPreToolUseCommand(absBin string) string {
	esc := escapeDoubleQuoted(absBin)
	return fmt.Sprintf(`[ -x "%s" ] || exit 0; "%s" %s`, esc, esc, preToolUseMarker)
}

// BuildSessionStartCommand returns a fail-safe POSIX shell command for Claude Code's
// SessionStart hook. If the binary is deleted or non-executable it exits 0 silently.
func BuildSessionStartCommand(absBin string) string {
	esc := escapeDoubleQuoted(absBin)
	return fmt.Sprintf(`[ -x "%s" ] || exit 0; "%s" %s`, esc, esc, sessionStartMarker)
}

// ClaudeStatus inspects ~/.claude/settings.json and ~/.claude.json directly on disk
// and reports the current Claude Code integration state.
func ClaudeStatus(opts ClaudeOptions) (Status, error) {
	ro, err := resolveOptions(opts)
	if err != nil {
		return Status{}, err
	}
	st := Status{Agent: AgentClaudeCode}

	// Inspect settings.json for hooks.
	var hasPreToolUse, hasSessionStart bool
	if data, exists, err := readOptionalFile(ro.settingsPath); err != nil {
		return Status{}, fmt.Errorf("read %s: %w", ro.settingsPath, err)
	} else if exists {
		obj, err := parseOrderedObject(data)
		if err != nil {
			st.Warnings = append(st.Warnings, fmt.Sprintf("%s is invalid JSON: %v", ro.settingsPath, err))
		} else {
			cmds, err := collectHookCommands(obj, "PreToolUse")
			if err != nil {
				st.Warnings = append(st.Warnings, fmt.Sprintf("%s: %v", ro.settingsPath, err))
			} else {
				for _, cmd := range cmds {
					if strings.Contains(cmd, preToolUseMarker) {
						hasPreToolUse = true
						if st.BinaryPath == "" {
							st.BinaryPath = extractBinaryFromHookCommand(cmd)
						}
					}
				}
			}
			cmds, err = collectHookCommands(obj, "SessionStart")
			if err != nil {
				st.Warnings = append(st.Warnings, fmt.Sprintf("%s: %v", ro.settingsPath, err))
			} else {
				for _, cmd := range cmds {
					if strings.Contains(cmd, sessionStartMarker) {
						hasSessionStart = true
						if st.BinaryPath == "" {
							st.BinaryPath = extractBinaryFromHookCommand(cmd)
						}
					}
				}
			}
		}
	}
	st.HooksConfigured = hasPreToolUse && hasSessionStart

	// Inspect .claude.json for MCP server registration.
	if data, exists, err := readOptionalFile(ro.claudeJSONPath); err != nil {
		return Status{}, fmt.Errorf("read %s: %w", ro.claudeJSONPath, err)
	} else if exists {
		obj, err := parseOrderedObject(data)
		if err != nil {
			st.Warnings = append(st.Warnings, fmt.Sprintf("%s is invalid JSON: %v", ro.claudeJSONPath, err))
		} else if rawEntry, ok, err := getMCPEntry(obj, MCPServerName); err != nil {
			st.Warnings = append(st.Warnings, fmt.Sprintf("%s: %v", ro.claudeJSONPath, err))
		} else if ok {
			cmd, args, parseErr := parseMCPEntryCommand(rawEntry)
			if parseErr == nil && hasArg(args, "mcp") {
				st.MCPConfigured = true
				if st.BinaryPath == "" {
					st.BinaryPath = cmd
				}
			} else {
				st.Warnings = append(st.Warnings, fmt.Sprintf("%s: mcpServers.%s has unexpected format", ro.claudeJSONPath, MCPServerName))
			}
		}
	}

	if st.BinaryPath != "" {
		if info, err := os.Stat(st.BinaryPath); err != nil || !isExecutableFile(info) {
			st.Warnings = append(st.Warnings, fmt.Sprintf("configured binary %q is missing or not executable", st.BinaryPath))
		}
	}

	st.Installed = st.MCPConfigured && st.HooksConfigured
	switch {
	case st.Installed:
		st.Details = "MCP server and hooks configured"
	case st.MCPConfigured && (hasPreToolUse || hasSessionStart):
		st.Details = "MCP configured; hooks partially configured"
	case st.MCPConfigured:
		st.Details = "MCP configured; hooks not configured"
	case st.HooksConfigured:
		st.Details = "hooks configured; MCP not configured"
	case hasPreToolUse || hasSessionStart:
		st.Details = "hooks partially configured; MCP not configured"
	default:
		st.Details = "not configured"
	}

	return st, nil
}

// Preview computes exact line diffs for ~/.claude/settings.json and ~/.claude.json
// without modifying anything on disk.
func Preview(opts ClaudeOptions) (InstallPreview, error) {
	ro, err := resolveOptions(opts)
	if err != nil {
		return InstallPreview{}, err
	}
	absBin, err := resolveBinaryPath(ro)
	if err != nil {
		return InstallPreview{}, err
	}
	manifest, _ := loadManifest(ro.manifestPath)

	settingsChange, _, _, err := planSettingsChange(ro.settingsPath, absBin, manifest)
	if err != nil {
		return InstallPreview{}, err
	}
	mcpChange, _, _, err := planMCPChange(ro.claudeJSONPath, absBin)
	if err != nil {
		return InstallPreview{}, err
	}

	changes := []FileChange{settingsChange, mcpChange}
	var summaryParts []string
	for _, ch := range changes {
		if ch.Action != "noop" {
			summaryParts = append(summaryParts, fmt.Sprintf("%s %s", ch.Action, filepath.Base(ch.Path)))
		}
	}
	summary := "already up to date"
	if len(summaryParts) > 0 {
		summary = strings.Join(summaryParts, ", ")
	}
	if ro.useClaudeCLI {
		if _, lookErr := exec.LookPath("claude"); lookErr == nil && mcpChange.Action != "noop" {
			summary += fmt.Sprintf(" (MCP will be registered via `claude mcp add --scope user %s -- %s mcp`)", MCPServerName, absBin)
		}
	}

	return InstallPreview{Changes: changes, Summary: summary}, nil
}

// Install validates the binary path, backs up existing config files, merges Port Authority
// hooks and MCP server configuration idempotently, and writes an uninstall manifest.
func Install(opts ClaudeOptions) (InstallResult, error) {
	ro, err := resolveOptions(opts)
	if err != nil {
		return InstallResult{}, err
	}
	absBin, err := resolveBinaryPath(ro)
	if err != nil {
		return InstallResult{}, err
	}

	manifest, manifestErr := loadManifest(ro.manifestPath)
	if manifestErr != nil && !errors.Is(manifestErr, os.ErrNotExist) {
		return InstallResult{}, fmt.Errorf("load manifest %s: %w", ro.manifestPath, manifestErr)
	}
	if manifest == nil {
		manifest = &installManifest{
			Version: manifestVersion,
			Agent:   AgentClaudeCode,
			Files:   map[string]fileRecord{},
		}
	}

	// Plan both files BEFORE mutating anything on disk so malformed JSON refuses cleanly.
	settingsPlan, settingsBytes, settingsClaims, err := planSettingsChange(ro.settingsPath, absBin, manifest)
	if err != nil {
		return InstallResult{}, err
	}
	mcpPlan, mcpBytes, mcpClaim, err := planMCPChange(ro.claudeJSONPath, absBin)
	if err != nil {
		return InstallResult{}, err
	}

	var res InstallResult
	now := time.Now().UTC()

	// 1. Apply settings.json changes if needed.
	if settingsPlan.Action != "noop" {
		rec, backupPath, err := applyFileChange(ro.settingsPath, ro.backupDir, settingsBytes, settingsClaims, now)
		if err != nil {
			return InstallResult{}, err
		}
		manifest.Files[ro.settingsPath] = rec
		res.FilesTouched = append(res.FilesTouched, ro.settingsPath)
		if backupPath != "" {
			res.Backups = append(res.Backups, backupPath)
		}
	} else {
		// Ensure manifest tracks settings.json even if already configured on disk.
		if _, ok := manifest.Files[ro.settingsPath]; !ok {
			if data, exists, rerr := readOptionalFile(ro.settingsPath); rerr == nil && exists {
				manifest.Files[ro.settingsPath] = fileRecord{
					Path:             ro.settingsPath,
					ExistedPrior:     true,
					OriginalMode:     uint32(fileModeOr(ro.settingsPath, 0o600)),
					OriginalSHA256:   sha256Hex(data),
					InstalledSHA256:  sha256Hex(data),
					InstalledEntries: settingsClaims,
				}
			}
		}
	}

	// 2. Register MCP server (prefer `claude` CLI when requested and available).
	usedCLI := false
	if mcpPlan.Action != "noop" {
		origData, origExists, err := readOptionalFile(ro.claudeJSONPath)
		if err != nil {
			return InstallResult{}, fmt.Errorf("read %s: %w", ro.claudeJSONPath, err)
		}
		origMode := fileModeOr(ro.claudeJSONPath, 0o600)
		var origHash, backupPath string
		if origExists {
			origHash = sha256Hex(origData)
			backupPath, err = writeBackup(ro.backupDir, ro.claudeJSONPath, origData, now)
			if err != nil {
				return InstallResult{}, err
			}
		}

		cliRegistered := false
		if ro.useClaudeCLI {
			if claudeBin, lookErr := exec.LookPath("claude"); lookErr == nil {
				cmd := exec.Command(claudeBin, "mcp", "add", "--scope", "user", MCPServerName, "--", absBin, "mcp")
				if out, runErr := cmd.CombinedOutput(); runErr != nil {
					res.Warnings = append(res.Warnings, fmt.Sprintf("claude mcp add failed (%v: %s); fell back to editing %s", runErr, strings.TrimSpace(string(out)), ro.claudeJSONPath))
				} else {
					cliRegistered = true
					usedCLI = true
				}
			}
		}

		if cliRegistered {
			afterData, afterExists, rerr := readOptionalFile(ro.claudeJSONPath)
			if rerr != nil {
				return InstallResult{}, fmt.Errorf("read %s after claude mcp add: %w", ro.claudeJSONPath, rerr)
			}
			claim := mcpClaim
			if afterExists {
				if obj, perr := parseOrderedObject(afterData); perr == nil {
					if raw, ok, gerr := getMCPEntry(obj, MCPServerName); gerr == nil && ok {
						if h, herr := canonicalJSONHash(raw); herr == nil {
							claim.ValueSHA256 = h
						}
					}
				}
			}
			manifest.Files[ro.claudeJSONPath] = fileRecord{
				Path:             ro.claudeJSONPath,
				ExistedPrior:     origExists,
				OriginalMode:     uint32(origMode),
				OriginalSHA256:   origHash,
				BackupPath:       backupPath,
				InstalledSHA256:  sha256Hex(afterData),
				InstalledEntries: []entryClaim{claim},
			}
			res.FilesTouched = append(res.FilesTouched, ro.claudeJSONPath)
			if backupPath != "" {
				res.Backups = append(res.Backups, backupPath)
			}
		} else {
			if err := writeFileAtomic(ro.claudeJSONPath, mcpBytes, origMode); err != nil {
				return InstallResult{}, fmt.Errorf("write %s: %w", ro.claudeJSONPath, err)
			}
			manifest.Files[ro.claudeJSONPath] = fileRecord{
				Path:             ro.claudeJSONPath,
				ExistedPrior:     origExists,
				OriginalMode:     uint32(origMode),
				OriginalSHA256:   origHash,
				BackupPath:       backupPath,
				InstalledSHA256:  sha256Hex(mcpBytes),
				InstalledEntries: []entryClaim{mcpClaim},
			}
			res.FilesTouched = append(res.FilesTouched, ro.claudeJSONPath)
			if backupPath != "" {
				res.Backups = append(res.Backups, backupPath)
			}
		}
	} else {
		usedCLI = manifest.UsedCLI
	}

	manifest.BinaryPath = absBin
	manifest.InstalledAt = now.Format(time.RFC3339Nano)
	manifest.UsedCLI = usedCLI

	if len(res.FilesTouched) > 0 || manifestErr != nil {
		if err := saveManifest(ro.manifestPath, manifest); err != nil {
			return InstallResult{}, err
		}
	}

	st, err := ClaudeStatus(opts)
	if err != nil {
		return InstallResult{}, err
	}
	res.Status = st
	res.UsedCLI = usedCLI
	res.Warnings = append(res.Warnings, st.Warnings...)
	return res, nil
}

// Uninstall removes only Port Authority's recorded hooks and MCP server entry.
// When a touched file is unchanged since install, its exact pre-install bytes are restored.
// When a user modified an unrelated key, only Port Authority's entries are removed.
// When a user modified an installed Port Authority entry, it is preserved with a warning.
func Uninstall(opts ClaudeOptions) (UninstallResult, error) {
	ro, err := resolveOptions(opts)
	if err != nil {
		return UninstallResult{}, err
	}

	manifest, manifestErr := loadManifest(ro.manifestPath)
	if manifestErr != nil && !errors.Is(manifestErr, os.ErrNotExist) {
		return UninstallResult{}, fmt.Errorf("load manifest %s: %w", ro.manifestPath, manifestErr)
	}

	var res UninstallResult
	keepManifest := false

	// Fallback when manifest is absent: inspect disk cleanly and remove only matching entries.
	if manifest == nil {
		warnings, touched, removed, err := uninstallWithoutManifest(ro)
		if err != nil {
			return UninstallResult{}, err
		}
		res.Warnings = append(res.Warnings, warnings...)
		res.FilesTouched = append(res.FilesTouched, touched...)
		res.Removed = append(res.Removed, removed...)
		st, serr := ClaudeStatus(opts)
		if serr != nil {
			return UninstallResult{}, serr
		}
		res.Status = st
		return res, nil
	}

	// 1. Handle settings.json
	if rec, ok := manifest.Files[ro.settingsPath]; ok {
		kept, warnings, touched, restored, removed, err := uninstallSettingsFile(ro.settingsPath, rec, manifest.BinaryPath)
		if err != nil {
			return UninstallResult{}, err
		}
		if kept {
			keepManifest = true
		}
		res.Warnings = append(res.Warnings, warnings...)
		if touched {
			res.FilesTouched = append(res.FilesTouched, ro.settingsPath)
		}
		if restored {
			res.Restored = append(res.Restored, ro.settingsPath)
		}
		if removed {
			res.Removed = append(res.Removed, ro.settingsPath)
		}
	}

	// 2. Handle .claude.json / MCP
	if rec, ok := manifest.Files[ro.claudeJSONPath]; ok {
		kept, warnings, touched, restored, removed, err := uninstallMCPFile(ro, rec, manifest.UsedCLI)
		if err != nil {
			return UninstallResult{}, err
		}
		if kept {
			keepManifest = true
		}
		res.Warnings = append(res.Warnings, warnings...)
		if touched {
			res.FilesTouched = append(res.FilesTouched, ro.claudeJSONPath)
		}
		if restored {
			res.Restored = append(res.Restored, ro.claudeJSONPath)
		}
		if removed {
			res.Removed = append(res.Removed, ro.claudeJSONPath)
		}
	}

	if !keepManifest {
		if err := os.Remove(ro.manifestPath); err != nil && !errors.Is(err, os.ErrNotExist) {
			return UninstallResult{}, fmt.Errorf("remove manifest %s: %w", ro.manifestPath, err)
		}
	}

	st, err := ClaudeStatus(opts)
	if err != nil {
		return UninstallResult{}, err
	}
	res.Status = st
	return res, nil
}

func planSettingsChange(path, absBin string, manifest *installManifest) (FileChange, []byte, []entryClaim, error) {
	orig, exists, err := readOptionalFile(path)
	if err != nil {
		return FileChange{}, nil, nil, fmt.Errorf("read %s: %w", path, err)
	}
	var obj *orderedObject
	if exists {
		obj, err = parseOrderedObject(orig)
		if err != nil {
			return FileChange{}, nil, nil, fmt.Errorf("refusing to modify malformed JSON in %s: %w", path, err)
		}
	} else {
		obj = newOrderedObject()
	}

	style := detectJSONStyle(orig)
	preCmd := BuildPreToolUseCommand(absBin)
	sessCmd := BuildSessionStartCommand(absBin)

	claims := []entryClaim{
		{
			Kind:        "hook:PreToolUse",
			Matcher:     "Bash",
			Command:     preCmd,
			ValueSHA256: sha256Hex([]byte(preCmd)),
		},
		{
			Kind:        "hook:SessionStart",
			Command:     sessCmd,
			ValueSHA256: sha256Hex([]byte(sessCmd)),
		},
	}

	// Track previous unmodified commands from manifest so upgrading binary path replaces them cleanly.
	var prevPre, prevSess string
	if manifest != nil {
		if rec, ok := manifest.Files[path]; ok {
			for _, e := range rec.InstalledEntries {
				switch e.Kind {
				case "hook:PreToolUse":
					if sha256Hex([]byte(e.Command)) == e.ValueSHA256 {
						prevPre = e.Command
					}
				case "hook:SessionStart":
					if sha256Hex([]byte(e.Command)) == e.ValueSHA256 {
						prevSess = e.Command
					}
				}
			}
		}
	}

	changed1, err := ensureHook(obj, "PreToolUse", "Bash", preCmd, prevPre)
	if err != nil {
		return FileChange{}, nil, nil, fmt.Errorf("%s: %w", path, err)
	}
	changed2, err := ensureHook(obj, "SessionStart", "", sessCmd, prevSess)
	if err != nil {
		return FileChange{}, nil, nil, fmt.Errorf("%s: %w", path, err)
	}

	if !changed1 && !changed2 {
		return FileChange{Path: path, Action: "noop"}, orig, claims, nil
	}

	next, err := formatOrderedJSON(obj, style)
	if err != nil {
		return FileChange{}, nil, nil, err
	}
	action := "update"
	if !exists {
		action = "create"
	}
	return FileChange{
		Path:   path,
		Action: action,
		Diff:   unifiedLineDiff(orig, next),
	}, next, claims, nil
}

func planMCPChange(path, absBin string) (FileChange, []byte, entryClaim, error) {
	orig, exists, err := readOptionalFile(path)
	if err != nil {
		return FileChange{}, nil, entryClaim{}, fmt.Errorf("read %s: %w", path, err)
	}
	var obj *orderedObject
	if exists {
		obj, err = parseOrderedObject(orig)
		if err != nil {
			return FileChange{}, nil, entryClaim{}, fmt.Errorf("refusing to modify malformed JSON in %s: %w", path, err)
		}
	} else {
		obj = newOrderedObject()
	}

	style := detectJSONStyle(orig)
	desiredEntry := map[string]any{
		"type":    "stdio",
		"command": absBin,
		"args":    []string{"mcp"},
	}
	desiredRaw, err := marshalNoEscape(desiredEntry)
	if err != nil {
		return FileChange{}, nil, entryClaim{}, err
	}
	desiredHash, err := canonicalJSONHash(desiredRaw)
	if err != nil {
		return FileChange{}, nil, entryClaim{}, err
	}
	claim := entryClaim{
		Kind:        "mcp:" + MCPServerName,
		ValueSHA256: desiredHash,
	}

	serversObj, err := getOrCreateSubObject(obj, "mcpServers", false)
	if err != nil {
		return FileChange{}, nil, entryClaim{}, fmt.Errorf("%s: %w", path, err)
	}
	if serversObj != nil {
		if existingRaw, ok := serversObj.get(MCPServerName); ok {
			existingCmd, existingArgs, perr := parseMCPEntryCommand(existingRaw)
			if perr == nil && existingCmd == absBin && len(existingArgs) == 1 && existingArgs[0] == "mcp" {
				if h, herr := canonicalJSONHash(existingRaw); herr == nil {
					claim.ValueSHA256 = h
				}
				return FileChange{Path: path, Action: "noop"}, orig, claim, nil
			}
		}
	}

	serversObj, err = getOrCreateSubObject(obj, "mcpServers", true)
	if err != nil {
		return FileChange{}, nil, entryClaim{}, fmt.Errorf("%s: %w", path, err)
	}
	serversObj.setRaw(MCPServerName, desiredRaw)
	if err := obj.setValue("mcpServers", serversObj); err != nil {
		return FileChange{}, nil, entryClaim{}, err
	}

	next, err := formatOrderedJSON(obj, style)
	if err != nil {
		return FileChange{}, nil, entryClaim{}, err
	}
	action := "update"
	if !exists {
		action = "create"
	}
	return FileChange{
		Path:   path,
		Action: action,
		Diff:   unifiedLineDiff(orig, next),
	}, next, claim, nil
}

func applyFileChange(path, backupDir string, next []byte, claims []entryClaim, now time.Time) (fileRecord, string, error) {
	orig, exists, err := readOptionalFile(path)
	if err != nil {
		return fileRecord{}, "", fmt.Errorf("read %s: %w", path, err)
	}
	mode := fileModeOr(path, 0o600)
	var origHash, backupPath string
	if exists {
		origHash = sha256Hex(orig)
		backupPath, err = writeBackup(backupDir, path, orig, now)
		if err != nil {
			return fileRecord{}, "", err
		}
	}
	if err := writeFileAtomic(path, next, mode); err != nil {
		return fileRecord{}, "", fmt.Errorf("write %s: %w", path, err)
	}
	return fileRecord{
		Path:             path,
		ExistedPrior:     exists,
		OriginalMode:     uint32(mode),
		OriginalSHA256:   origHash,
		BackupPath:       backupPath,
		InstalledSHA256:  sha256Hex(next),
		InstalledEntries: claims,
	}, backupPath, nil
}

func uninstallSettingsFile(path string, rec fileRecord, manifestBin string) (kept bool, warnings []string, touched, restored, removed bool, err error) {
	cur, exists, err := readOptionalFile(path)
	if err != nil {
		return true, nil, false, false, false, fmt.Errorf("read %s: %w", path, err)
	}
	if !exists {
		return false, nil, false, false, false, nil
	}

	// Fast exact-restore path: file was untouched since install.
	if rec.InstalledSHA256 != "" && sha256Hex(cur) == rec.InstalledSHA256 {
		if !rec.ExistedPrior {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return true, nil, false, false, false, fmt.Errorf("remove %s: %w", path, err)
			}
			return false, nil, true, false, true, nil
		}
		if rec.BackupPath != "" {
			bak, berr := os.ReadFile(rec.BackupPath)
			if berr == nil && sha256Hex(bak) == rec.OriginalSHA256 {
				mode := os.FileMode(rec.OriginalMode)
				if mode == 0 {
					mode = fileModeOr(path, 0o600)
				}
				if err := writeFileAtomic(path, bak, mode); err != nil {
					return true, nil, false, false, false, fmt.Errorf("restore %s: %w", path, err)
				}
				return false, nil, true, true, false, nil
			}
		}
	}

	// Surgical JSON removal path (file was modified since install).
	obj, perr := parseOrderedObject(cur)
	if perr != nil {
		return true, []string{fmt.Sprintf("%s is invalid JSON and was left untouched: %v", path, perr)}, false, false, false, nil
	}
	style := detectJSONStyle(cur)
	changed := false

	for _, claim := range rec.InstalledEntries {
		var event, marker string
		switch claim.Kind {
		case "hook:PreToolUse":
			event, marker = "PreToolUse", preToolUseMarker
		case "hook:SessionStart":
			event, marker = "SessionStart", sessionStartMarker
		default:
			continue
		}
		didRemove, didKeep, warn, rerr := removeHookEntry(obj, event, claim.Command, claim.ValueSHA256, marker, manifestBin)
		if rerr != nil {
			kept = true
			warnings = append(warnings, fmt.Sprintf("%s: %v", path, rerr))
			continue
		}
		if didRemove {
			changed = true
		}
		if didKeep {
			kept = true
			warnings = append(warnings, warn)
		}
	}

	if !changed {
		return kept, warnings, false, false, false, nil
	}
	if !rec.ExistedPrior && obj.len() == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return true, warnings, false, false, false, fmt.Errorf("remove %s: %w", path, err)
		}
		return kept, warnings, true, false, true, nil
	}

	next, err := formatOrderedJSON(obj, style)
	if err != nil {
		return true, warnings, false, false, false, err
	}
	mode := fileModeOr(path, 0o600)
	if err := writeFileAtomic(path, next, mode); err != nil {
		return true, warnings, false, false, false, fmt.Errorf("write %s: %w", path, err)
	}
	return kept, warnings, true, false, false, nil
}

func uninstallMCPFile(ro resolvedOptions, rec fileRecord, usedCLI bool) (kept bool, warnings []string, touched, restored, removed bool, err error) {
	path := ro.claudeJSONPath
	cur, exists, err := readOptionalFile(path)
	if err != nil {
		return true, nil, false, false, false, fmt.Errorf("read %s: %w", path, err)
	}
	if !exists {
		return false, nil, false, false, false, nil
	}

	var mcpClaim *entryClaim
	for i := range rec.InstalledEntries {
		if rec.InstalledEntries[i].Kind == "mcp:"+MCPServerName {
			c := rec.InstalledEntries[i]
			mcpClaim = &c
			break
		}
	}

	// Detect if the user edited mcpServers["port-authority"] since install.
	if mcpClaim != nil {
		if obj, perr := parseOrderedObject(cur); perr == nil {
			if raw, ok, gerr := getMCPEntry(obj, MCPServerName); gerr == nil && ok {
				h, herr := canonicalJSONHash(raw)
				if herr != nil || h != mcpClaim.ValueSHA256 {
					warn := fmt.Sprintf("kept modified mcpServers.%s in %s (value changed since install)", MCPServerName, path)
					return true, []string{warn}, false, false, false, nil
				}
			}
		}
	}

	// If installed via `claude` CLI and CLI use is enabled, remove via CLI.
	if usedCLI && ro.useClaudeCLI {
		if claudeBin, lookErr := exec.LookPath("claude"); lookErr == nil {
			cmd := exec.Command(claudeBin, "mcp", "remove", "--scope", "user", MCPServerName)
			if out, runErr := cmd.CombinedOutput(); runErr != nil {
				warnings = append(warnings, fmt.Sprintf("claude mcp remove failed (%v: %s); falling back to surgical removal in %s", runErr, strings.TrimSpace(string(out)), path))
			} else {
				return false, warnings, true, false, false, nil
			}
		}
	}

	// Fast exact-restore path: file was untouched since install.
	if rec.InstalledSHA256 != "" && sha256Hex(cur) == rec.InstalledSHA256 {
		if !rec.ExistedPrior {
			if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
				return true, warnings, false, false, false, fmt.Errorf("remove %s: %w", path, err)
			}
			return false, warnings, true, false, true, nil
		}
		if rec.BackupPath != "" {
			bak, berr := os.ReadFile(rec.BackupPath)
			if berr == nil && sha256Hex(bak) == rec.OriginalSHA256 {
				mode := os.FileMode(rec.OriginalMode)
				if mode == 0 {
					mode = fileModeOr(path, 0o600)
				}
				if err := writeFileAtomic(path, bak, mode); err != nil {
					return true, warnings, false, false, false, fmt.Errorf("restore %s: %w", path, err)
				}
				return false, warnings, true, true, false, nil
			}
		}
	}

	// Surgical removal path (file was modified since install).
	obj, perr := parseOrderedObject(cur)
	if perr != nil {
		warnings = append(warnings, fmt.Sprintf("%s is invalid JSON and was left untouched: %v", path, perr))
		return true, warnings, false, false, false, nil
	}
	style := detectJSONStyle(cur)
	serversObj, serr := getOrCreateSubObject(obj, "mcpServers", false)
	if serr != nil {
		warnings = append(warnings, fmt.Sprintf("%s: %v", path, serr))
		return true, warnings, false, false, false, nil
	}
	if serversObj == nil {
		return false, warnings, false, false, false, nil
	}
	raw, ok := serversObj.get(MCPServerName)
	if !ok {
		return false, warnings, false, false, false, nil
	}
	if mcpClaim != nil {
		h, herr := canonicalJSONHash(raw)
		if herr != nil || h != mcpClaim.ValueSHA256 {
			warnings = append(warnings, fmt.Sprintf("kept modified mcpServers.%s in %s (value changed since install)", MCPServerName, path))
			return true, warnings, false, false, false, nil
		}
	}

	serversObj.delete(MCPServerName)
	if serversObj.len() == 0 {
		obj.delete("mcpServers")
	} else {
		if err := obj.setValue("mcpServers", serversObj); err != nil {
			return true, warnings, false, false, false, err
		}
	}

	if !rec.ExistedPrior && obj.len() == 0 {
		if err := os.Remove(path); err != nil && !errors.Is(err, os.ErrNotExist) {
			return true, warnings, false, false, false, fmt.Errorf("remove %s: %w", path, err)
		}
		return false, warnings, true, false, true, nil
	}

	next, err := formatOrderedJSON(obj, style)
	if err != nil {
		return true, warnings, false, false, false, err
	}
	mode := fileModeOr(path, 0o600)
	if err := writeFileAtomic(path, next, mode); err != nil {
		return true, warnings, false, false, false, fmt.Errorf("write %s: %w", path, err)
	}
	return false, warnings, true, false, false, nil
}

func uninstallWithoutManifest(ro resolvedOptions) (warnings []string, touched []string, removed []string, err error) {
	// Clean matching Port Authority hook commands from settings.json if present.
	if cur, exists, rerr := readOptionalFile(ro.settingsPath); rerr != nil {
		return nil, nil, nil, fmt.Errorf("read %s: %w", ro.settingsPath, rerr)
	} else if exists {
		obj, perr := parseOrderedObject(cur)
		if perr != nil {
			warnings = append(warnings, fmt.Sprintf("%s is invalid JSON and was left untouched: %v", ro.settingsPath, perr))
		} else {
			style := detectJSONStyle(cur)
			changed := false
			for _, spec := range []struct{ event, marker string }{
				{"PreToolUse", preToolUseMarker},
				{"SessionStart", sessionStartMarker},
			} {
				didRemove, cerr := removeHookByMarker(obj, spec.event, spec.marker)
				if cerr != nil {
					warnings = append(warnings, fmt.Sprintf("%s: %v", ro.settingsPath, cerr))
					continue
				}
				if didRemove {
					changed = true
				}
			}
			if changed {
				next, ferr := formatOrderedJSON(obj, style)
				if ferr != nil {
					return warnings, touched, removed, ferr
				}
				if err := writeFileAtomic(ro.settingsPath, next, fileModeOr(ro.settingsPath, 0o600)); err != nil {
					return warnings, touched, removed, err
				}
				touched = append(touched, ro.settingsPath)
			}
		}
	}

	// Clean matching mcpServers["port-authority"] from .claude.json if present.
	if cur, exists, rerr := readOptionalFile(ro.claudeJSONPath); rerr != nil {
		return warnings, touched, removed, fmt.Errorf("read %s: %w", ro.claudeJSONPath, rerr)
	} else if exists {
		obj, perr := parseOrderedObject(cur)
		if perr != nil {
			warnings = append(warnings, fmt.Sprintf("%s is invalid JSON and was left untouched: %v", ro.claudeJSONPath, perr))
		} else if serversObj, serr := getOrCreateSubObject(obj, "mcpServers", false); serr != nil {
			warnings = append(warnings, fmt.Sprintf("%s: %v", ro.claudeJSONPath, serr))
		} else if serversObj != nil {
			if raw, ok := serversObj.get(MCPServerName); ok {
				cmd, args, cerr := parseMCPEntryCommand(raw)
				matchesPA := cerr == nil && hasArg(args, "mcp") && (cmd == ro.binaryPath || strings.HasSuffix(filepath.Base(cmd), "pa") || strings.Contains(strings.ToLower(cmd), "port-authority"))
				if matchesPA {
					style := detectJSONStyle(cur)
					serversObj.delete(MCPServerName)
					if serversObj.len() == 0 {
						obj.delete("mcpServers")
					} else if err := obj.setValue("mcpServers", serversObj); err != nil {
						return warnings, touched, removed, err
					}
					next, ferr := formatOrderedJSON(obj, style)
					if ferr != nil {
						return warnings, touched, removed, ferr
					}
					if err := writeFileAtomic(ro.claudeJSONPath, next, fileModeOr(ro.claudeJSONPath, 0o600)); err != nil {
						return warnings, touched, removed, err
					}
					touched = append(touched, ro.claudeJSONPath)
				} else {
					warnings = append(warnings, fmt.Sprintf("kept unrecognized mcpServers.%s in %s (no manifest present)", MCPServerName, ro.claudeJSONPath))
				}
			}
		}
	}

	return warnings, touched, removed, nil
}

// --- JSON Hook / MCP helpers ---

func getOrCreateSubObject(parent *orderedObject, key string, create bool) (*orderedObject, error) {
	raw, ok := parent.get(key)
	if !ok {
		if !create {
			return nil, nil
		}
		return newOrderedObject(), nil
	}
	sub, err := parseOrderedObject(raw)
	if err != nil {
		return nil, fmt.Errorf("field %q must be a JSON object: %w", key, err)
	}
	return sub, nil
}

func getMCPEntry(root *orderedObject, name string) (json.RawMessage, bool, error) {
	serversObj, err := getOrCreateSubObject(root, "mcpServers", false)
	if err != nil || serversObj == nil {
		return nil, false, err
	}
	raw, ok := serversObj.get(name)
	return raw, ok, nil
}

func parseMCPEntryCommand(raw json.RawMessage) (string, []string, error) {
	var entry struct {
		Command string   `json:"command"`
		Args    []string `json:"args"`
	}
	if err := json.Unmarshal(raw, &entry); err != nil {
		return "", nil, err
	}
	return entry.Command, entry.Args, nil
}

func hasArg(args []string, target string) bool {
	for _, a := range args {
		if a == target {
			return true
		}
	}
	return false
}

func collectHookCommands(root *orderedObject, event string) ([]string, error) {
	hooksObj, err := getOrCreateSubObject(root, "hooks", false)
	if err != nil || hooksObj == nil {
		return nil, err
	}
	rawList, ok := hooksObj.get(event)
	if !ok {
		return nil, nil
	}
	var groups []json.RawMessage
	if err := json.Unmarshal(rawList, &groups); err != nil {
		return nil, fmt.Errorf("hooks.%s must be a JSON array: %w", event, err)
	}
	var cmds []string
	for _, gRaw := range groups {
		gObj, err := parseOrderedObject(gRaw)
		if err != nil {
			continue
		}
		innerRaw, ok := gObj.get("hooks")
		if !ok {
			continue
		}
		var inner []json.RawMessage
		if err := json.Unmarshal(innerRaw, &inner); err != nil {
			continue
		}
		for _, hRaw := range inner {
			var h struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			}
			if err := json.Unmarshal(hRaw, &h); err == nil && h.Type == "command" && h.Command != "" {
				cmds = append(cmds, h.Command)
			}
		}
	}
	return cmds, nil
}

func ensureHook(root *orderedObject, event, matcher, targetCmd, previousCmd string) (bool, error) {
	hooksObj, err := getOrCreateSubObject(root, "hooks", true)
	if err != nil {
		return false, err
	}

	var groups []*orderedObject
	if rawList, ok := hooksObj.get(event); ok {
		var rawGroups []json.RawMessage
		if err := json.Unmarshal(rawList, &rawGroups); err != nil {
			return false, fmt.Errorf("hooks.%s must be a JSON array: %w", event, err)
		}
		for _, gRaw := range rawGroups {
			gObj, err := parseOrderedObject(gRaw)
			if err != nil {
				return false, fmt.Errorf("hooks.%s entries must be JSON objects: %w", event, err)
			}
			groups = append(groups, gObj)
		}
	}

	// Check if targetCmd is already present (strict idempotency).
	for _, g := range groups {
		innerRaw, ok := g.get("hooks")
		if !ok {
			continue
		}
		var inner []json.RawMessage
		if err := json.Unmarshal(innerRaw, &inner); err != nil {
			continue
		}
		for _, hRaw := range inner {
			var h struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			}
			if err := json.Unmarshal(hRaw, &h); err == nil && h.Type == "command" && h.Command == targetCmd {
				return false, nil
			}
		}
	}

	// If upgrading an unmodified previously installed command, replace it in place.
	if previousCmd != "" && previousCmd != targetCmd {
		for _, g := range groups {
			innerRaw, ok := g.get("hooks")
			if !ok {
				continue
			}
			var inner []json.RawMessage
			if err := json.Unmarshal(innerRaw, &inner); err != nil {
				continue
			}
			for i, hRaw := range inner {
				var h struct {
					Type    string `json:"type"`
					Command string `json:"command"`
				}
				if err := json.Unmarshal(hRaw, &h); err == nil && h.Type == "command" && h.Command == previousCmd {
					updated, err := marshalNoEscape(map[string]string{"type": "command", "command": targetCmd})
					if err != nil {
						return false, err
					}
					inner[i] = updated
					if err := g.setValue("hooks", inner); err != nil {
						return false, err
					}
					if err := hooksObj.setValue(event, groups); err != nil {
						return false, err
					}
					if err := root.setValue("hooks", hooksObj); err != nil {
						return false, err
					}
					return true, nil
				}
			}
		}
	}

	// Append a new matcher group entry.
	newGroup := newOrderedObject()
	if matcher != "" {
		if err := newGroup.setValue("matcher", matcher); err != nil {
			return false, err
		}
	}
	hookEntry := []map[string]string{
		{"type": "command", "command": targetCmd},
	}
	if err := newGroup.setValue("hooks", hookEntry); err != nil {
		return false, err
	}
	groups = append(groups, newGroup)

	if err := hooksObj.setValue(event, groups); err != nil {
		return false, err
	}
	if err := root.setValue("hooks", hooksObj); err != nil {
		return false, err
	}
	return true, nil
}

func removeHookEntry(root *orderedObject, event, expectedCmd, expectedHash, marker, manifestBin string) (removed bool, kept bool, warning string, err error) {
	hooksObj, err := getOrCreateSubObject(root, "hooks", false)
	if err != nil || hooksObj == nil {
		return false, false, "", err
	}
	rawList, ok := hooksObj.get(event)
	if !ok {
		return false, false, "", nil
	}
	var rawGroups []json.RawMessage
	if err := json.Unmarshal(rawList, &rawGroups); err != nil {
		return false, false, "", fmt.Errorf("hooks.%s must be a JSON array: %w", event, err)
	}

	var keptGroups []*orderedObject
	foundModified := false

	for _, gRaw := range rawGroups {
		gObj, perr := parseOrderedObject(gRaw)
		if perr != nil {
			return false, false, "", fmt.Errorf("hooks.%s entries must be JSON objects: %w", event, perr)
		}
		innerRaw, ok := gObj.get("hooks")
		if !ok {
			keptGroups = append(keptGroups, gObj)
			continue
		}
		var inner []json.RawMessage
		if err := json.Unmarshal(innerRaw, &inner); err != nil {
			keptGroups = append(keptGroups, gObj)
			continue
		}
		var keptInner []json.RawMessage
		for _, hRaw := range inner {
			var h struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			}
			if err := json.Unmarshal(hRaw, &h); err != nil || h.Type != "command" {
				keptInner = append(keptInner, hRaw)
				continue
			}
			if h.Command == expectedCmd && sha256Hex([]byte(h.Command)) == expectedHash {
				removed = true
				continue
			}
			if looksLikeModifiedPAHook(h.Command, marker, manifestBin) {
				foundModified = true
			}
			keptInner = append(keptInner, hRaw)
		}
		if len(keptInner) == 0 && len(inner) > 0 {
			continue
		}
		if len(keptInner) != len(inner) {
			if err := gObj.setValue("hooks", keptInner); err != nil {
				return false, false, "", err
			}
		}
		keptGroups = append(keptGroups, gObj)
	}

	if removed {
		if len(keptGroups) == 0 {
			hooksObj.delete(event)
		} else if err := hooksObj.setValue(event, keptGroups); err != nil {
			return false, false, "", err
		}
		if hooksObj.len() == 0 {
			root.delete("hooks")
		} else if err := root.setValue("hooks", hooksObj); err != nil {
			return false, false, "", err
		}
	} else if foundModified {
		kept = true
		warning = fmt.Sprintf("kept modified hooks.%s entry (command changed since install)", event)
	}

	return removed, kept, warning, nil
}

func removeHookByMarker(root *orderedObject, event, marker string) (bool, error) {
	hooksObj, err := getOrCreateSubObject(root, "hooks", false)
	if err != nil || hooksObj == nil {
		return false, err
	}
	rawList, ok := hooksObj.get(event)
	if !ok {
		return false, nil
	}
	var rawGroups []json.RawMessage
	if err := json.Unmarshal(rawList, &rawGroups); err != nil {
		return false, fmt.Errorf("hooks.%s must be a JSON array: %w", event, err)
	}
	var keptGroups []json.RawMessage
	removed := false
	for _, gRaw := range rawGroups {
		gObj, perr := parseOrderedObject(gRaw)
		if perr != nil {
			keptGroups = append(keptGroups, gRaw)
			continue
		}
		innerRaw, ok := gObj.get("hooks")
		if !ok {
			keptGroups = append(keptGroups, gRaw)
			continue
		}
		var inner []json.RawMessage
		if err := json.Unmarshal(innerRaw, &inner); err != nil {
			keptGroups = append(keptGroups, gRaw)
			continue
		}
		var keptInner []json.RawMessage
		groupChanged := false
		for _, hRaw := range inner {
			var h struct {
				Type    string `json:"type"`
				Command string `json:"command"`
			}
			if err := json.Unmarshal(hRaw, &h); err == nil && h.Type == "command" && strings.Contains(h.Command, marker) {
				removed = true
				groupChanged = true
				continue
			}
			keptInner = append(keptInner, hRaw)
		}
		if !groupChanged {
			keptGroups = append(keptGroups, gRaw)
			continue
		}
		if len(keptInner) == 0 {
			continue
		}
		if err := gObj.setValue("hooks", keptInner); err != nil {
			return false, err
		}
		updatedGroup, err := marshalNoEscape(gObj)
		if err != nil {
			return false, err
		}
		keptGroups = append(keptGroups, updatedGroup)
	}
	if !removed {
		return false, nil
	}
	if len(keptGroups) == 0 {
		hooksObj.delete(event)
	} else if err := hooksObj.setValue(event, keptGroups); err != nil {
		return false, err
	}
	if hooksObj.len() == 0 {
		root.delete("hooks")
	} else if err := root.setValue("hooks", hooksObj); err != nil {
		return false, err
	}
	return true, nil
}

func looksLikeModifiedPAHook(cmd, marker, manifestBin string) bool {
	if strings.Contains(cmd, marker) {
		return true
	}
	if manifestBin != "" && strings.Contains(cmd, manifestBin) {
		return true
	}
	if strings.Contains(cmd, "guard check") && strings.Contains(cmd, "claude-code") {
		return true
	}
	if strings.Contains(cmd, "guard session-start") && strings.Contains(cmd, "claude-code") {
		return true
	}
	return false
}

func extractBinaryFromHookCommand(cmd string) string {
	// Expected format: [ -x "<esc>" ] || exit 0; "<esc>" guard ...
	const prefix = `[ -x "`
	if !strings.HasPrefix(cmd, prefix) {
		return ""
	}
	rest := cmd[len(prefix):]
	var b strings.Builder
	escaped := false
	for i := 0; i < len(rest); i++ {
		c := rest[i]
		if escaped {
			b.WriteByte(c)
			escaped = false
			continue
		}
		if c == '\\' {
			escaped = true
			continue
		}
		if c == '"' {
			return b.String()
		}
		b.WriteByte(c)
	}
	return ""
}

// --- Filesystem, backup, and manifest helpers ---

func readOptionalFile(path string) ([]byte, bool, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}
	return data, true, nil
}

func fileModeOr(path string, fallback os.FileMode) os.FileMode {
	info, err := os.Stat(path)
	if err != nil {
		return fallback
	}
	return info.Mode().Perm()
}

func writeBackup(backupDir, origPath string, data []byte, now time.Time) (string, error) {
	if err := os.MkdirAll(backupDir, 0o700); err != nil {
		return "", fmt.Errorf("create backup dir %s: %w", backupDir, err)
	}
	_ = os.Chmod(backupDir, 0o700)
	name := fmt.Sprintf("%s.%s.bak", filepath.Base(origPath), now.UTC().Format("20060102T150405.000000000Z"))
	bakPath := filepath.Join(backupDir, name)
	if err := writeFileAtomic(bakPath, data, 0o600); err != nil {
		return "", fmt.Errorf("write backup %s: %w", bakPath, err)
	}
	return bakPath, nil
}

func writeFileAtomic(path string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(path)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	tmp, err := os.CreateTemp(dir, ".pa-tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, path); err != nil {
		return err
	}
	cleanup = false
	return nil
}

func loadManifest(path string) (*installManifest, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, err
	}
	var m installManifest
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	if m.Files == nil {
		m.Files = map[string]fileRecord{}
	}
	return &m, nil
}

func saveManifest(path string, m *installManifest) error {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(m); err != nil {
		return fmt.Errorf("encode manifest: %w", err)
	}
	if err := writeFileAtomic(path, buf.Bytes(), 0o600); err != nil {
		return fmt.Errorf("write manifest %s: %w", path, err)
	}
	return nil
}

func sha256Hex(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}
