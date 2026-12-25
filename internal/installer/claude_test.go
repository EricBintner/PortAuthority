package installer

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

func makeFakeBinary(t *testing.T, dir, name, script string) string {
	t.Helper()
	p := filepath.Join(dir, name)
	if script == "" {
		script = "#!/bin/sh\nexit 0\n"
	}
	if err := os.WriteFile(p, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}
	return p
}

func testOpts(t *testing.T) (ClaudeOptions, string, string, string) {
	t.Helper()
	home := t.TempDir()
	data := t.TempDir()
	binDir := t.TempDir()
	bin := makeFakeBinary(t, binDir, "pa", "")
	opts := ClaudeOptions{
		HomeDir:      home,
		DataDir:      data,
		UseClaudeCLI: false,
		BinaryPath:   bin,
		AllowDevPath: true,
	}
	return opts, home, data, bin
}

func TestInstallAndUninstallByteIdenticalRestore(t *testing.T) {
	opts, home, data, bin := testOpts(t)
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	claudeJSONPath := filepath.Join(home, ".claude.json")

	origSettings := []byte(`{
  "theme": "dark",
  "permissions": {
    "allow": ["Read", "Edit"]
  },
  "hooks": {
    "PostToolUse": [
      {
        "matcher": "Write",
        "hooks": [
          {
            "type": "command",
            "command": "echo formatted"
          }
        ]
      }
    ],
    "PreToolUse": [
      {
        "matcher": "Bash",
        "hooks": [
          {
            "type": "command",
            "command": "echo existing-pre"
          }
        ]
      }
    ]
  },
  "customFlag": 42
}
`)
	origClaudeJSON := []byte("{\n    \"numStartups\": 7,\n    \"mcpServers\": {\n        \"other-server\": {\n            \"type\": \"stdio\",\n            \"command\": \"/usr/local/bin/other\",\n            \"args\": [\"serve\"]\n        }\n    },\n    \"extra\": true\n}\n")

	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, origSettings, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeJSONPath, origClaudeJSON, 0o600); err != nil {
		t.Fatal(err)
	}

	// Verify status before install.
	st, err := ClaudeStatus(opts)
	if err != nil {
		t.Fatalf("status before install: %v", err)
	}
	if st.Installed || st.MCPConfigured || st.HooksConfigured {
		t.Fatalf("expected clean status before install, got %+v", st)
	}

	// Install.
	res, err := Install(opts)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !res.Status.Installed || !res.Status.MCPConfigured || !res.Status.HooksConfigured {
		t.Fatalf("expected installed status, got %+v", res.Status)
	}
	if res.Status.BinaryPath != bin {
		t.Fatalf("expected binaryPath %q, got %q", bin, res.Status.BinaryPath)
	}
	if len(res.Backups) != 2 {
		t.Fatalf("expected 2 backups, got %v", res.Backups)
	}

	// Check backup dir and file permissions on unix.
	if runtime.GOOS != "windows" {
		bakDirInfo, err := os.Stat(filepath.Join(data, "backups"))
		if err != nil {
			t.Fatal(err)
		}
		if bakDirInfo.Mode().Perm() != 0o700 {
			t.Fatalf("expected backup dir 0700, got %o", bakDirInfo.Mode().Perm())
		}
		for _, bp := range res.Backups {
			info, err := os.Stat(bp)
			if err != nil {
				t.Fatal(err)
			}
			if info.Mode().Perm() != 0o600 {
				t.Fatalf("expected backup file 0600, got %o", info.Mode().Perm())
			}
		}
		mInfo, err := os.Stat(filepath.Join(data, "install-manifest.json"))
		if err != nil {
			t.Fatal(err)
		}
		if mInfo.Mode().Perm() != 0o600 {
			t.Fatalf("expected manifest 0600, got %o", mInfo.Mode().Perm())
		}
	}

	// Verify existing keys and hooks survived.
	afterSettings, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(afterSettings), "echo existing-pre") ||
		!strings.Contains(string(afterSettings), "echo formatted") ||
		!strings.Contains(string(afterSettings), `"customFlag": 42`) {
		t.Fatalf("existing settings content lost:\n%s", afterSettings)
	}

	// Verify existing MCP server survived.
	afterClaudeJSON, err := os.ReadFile(claudeJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(afterClaudeJSON), "other-server") ||
		!strings.Contains(string(afterClaudeJSON), `"numStartups": 7`) {
		t.Fatalf("existing .claude.json content lost:\n%s", afterClaudeJSON)
	}

	// Uninstall must restore BOTH files byte-identically!
	ures, err := Uninstall(opts)
	if err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if len(ures.Warnings) != 0 {
		t.Fatalf("unexpected uninstall warnings: %v", ures.Warnings)
	}
	if ures.Status.Installed || ures.Status.MCPConfigured || ures.Status.HooksConfigured {
		t.Fatalf("expected uninstalled status, got %+v", ures.Status)
	}

	restoredSettings, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restoredSettings, origSettings) {
		t.Fatalf("settings.json not byte-identical after uninstall:\n--- want ---\n%s\n--- got ---\n%s", origSettings, restoredSettings)
	}

	restoredClaudeJSON, err := os.ReadFile(claudeJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(restoredClaudeJSON, origClaudeJSON) {
		t.Fatalf(".claude.json not byte-identical after uninstall:\n--- want ---\n%s\n--- got ---\n%s", origClaudeJSON, restoredClaudeJSON)
	}

	// Manifest must be removed after clean uninstall.
	if _, err := os.Stat(filepath.Join(data, "install-manifest.json")); !os.IsNotExist(err) {
		t.Fatalf("expected manifest removed, stat err=%v", err)
	}
}

func TestInstallFreshFilesThenUninstallRemovesThem(t *testing.T) {
	opts, home, data, _ := testOpts(t)
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	claudeJSONPath := filepath.Join(home, ".claude.json")

	if _, err := Install(opts); err != nil {
		t.Fatalf("install on fresh home: %v", err)
	}
	if _, err := os.Stat(settingsPath); err != nil {
		t.Fatalf("expected settings.json created: %v", err)
	}
	if _, err := os.Stat(claudeJSONPath); err != nil {
		t.Fatalf("expected .claude.json created: %v", err)
	}

	ures, err := Uninstall(opts)
	if err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if len(ures.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", ures.Warnings)
	}
	if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
		t.Fatalf("expected settings.json removed, err=%v", err)
	}
	if _, err := os.Stat(claudeJSONPath); !os.IsNotExist(err) {
		t.Fatalf("expected .claude.json removed, err=%v", err)
	}
	if _, err := os.Stat(filepath.Join(data, "install-manifest.json")); !os.IsNotExist(err) {
		t.Fatalf("expected manifest removed, err=%v", err)
	}
}

func TestUninstallPreservesUnrelatedUserEdits(t *testing.T) {
	opts, home, _, _ := testOpts(t)
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	claudeJSONPath := filepath.Join(home, ".claude.json")

	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(settingsPath, []byte("{\n  \"theme\": \"light\"\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(claudeJSONPath, []byte("{\n  \"existing\": true\n}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Install(opts); err != nil {
		t.Fatalf("install: %v", err)
	}

	// Simulate user editing unrelated keys in BOTH files after install.
	sData, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	sEdited := strings.Replace(string(sData), `"theme": "light"`, "\"theme\": \"solarized\",\n  \"userNote\": \"keep me\"", 1)
	if err := os.WriteFile(settingsPath, []byte(sEdited), 0o600); err != nil {
		t.Fatal(err)
	}

	cData, err := os.ReadFile(claudeJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	cEdited := strings.Replace(string(cData), `"existing": true`, "\"existing\": false,\n  \"otherFlag\": \"stay\"", 1)
	if err := os.WriteFile(claudeJSONPath, []byte(cEdited), 0o600); err != nil {
		t.Fatal(err)
	}

	ures, err := Uninstall(opts)
	if err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if len(ures.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", ures.Warnings)
	}
	if ures.Status.Installed || ures.Status.MCPConfigured || ures.Status.HooksConfigured {
		t.Fatalf("expected all PA entries removed, got %+v", ures.Status)
	}

	finalSettings, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(finalSettings), `"solarized"`) || !strings.Contains(string(finalSettings), `"keep me"`) {
		t.Fatalf("unrelated settings edit lost:\n%s", finalSettings)
	}
	if strings.Contains(string(finalSettings), `"hooks"`) {
		t.Fatalf("expected empty hooks container cleaned up:\n%s", finalSettings)
	}

	finalClaude, err := os.ReadFile(claudeJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(finalClaude), `"existing": false`) || !strings.Contains(string(finalClaude), `"stay"`) {
		t.Fatalf("unrelated .claude.json edit lost:\n%s", finalClaude)
	}
	if strings.Contains(string(finalClaude), `"mcpServers"`) {
		t.Fatalf("expected empty mcpServers container cleaned up:\n%s", finalClaude)
	}
}

func TestUninstallKeepsModifiedPortAuthorityHookWithWarning(t *testing.T) {
	opts, home, data, _ := testOpts(t)
	settingsPath := filepath.Join(home, ".claude", "settings.json")

	if _, err := Install(opts); err != nil {
		t.Fatalf("install: %v", err)
	}

	// User customizes Port Authority's installed PreToolUse hook command.
	sData, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	modified := strings.Replace(
		string(sData),
		"guard check --agent claude-code",
		"guard check --agent claude-code --custom-flag",
		1,
	)
	if modified == string(sData) {
		t.Fatal("failed to locate hook command to modify")
	}
	if err := os.WriteFile(settingsPath, []byte(modified), 0o600); err != nil {
		t.Fatal(err)
	}

	ures, err := Uninstall(opts)
	if err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if len(ures.Warnings) == 0 {
		t.Fatalf("expected warning about modified hook, got none")
	}
	if !strings.Contains(strings.Join(ures.Warnings, "\n"), "PreToolUse") {
		t.Fatalf("expected warning mentioning PreToolUse, got %v", ures.Warnings)
	}

	finalSettings, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(finalSettings), "--custom-flag") {
		t.Fatalf("modified PreToolUse hook should have been kept:\n%s", finalSettings)
	}
	if strings.Contains(string(finalSettings), "guard session-start --agent claude-code") {
		t.Fatalf("unmodified SessionStart hook should have been removed:\n%s", finalSettings)
	}
	// Manifest stays when an entry was kept with warning.
	if _, err := os.Stat(filepath.Join(data, "install-manifest.json")); err != nil {
		t.Fatalf("expected manifest preserved when warnings kept entries: %v", err)
	}
}

func TestInstallIsIdempotent(t *testing.T) {
	opts, home, _, _ := testOpts(t)
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	claudeJSONPath := filepath.Join(home, ".claude.json")

	if _, err := Install(opts); err != nil {
		t.Fatalf("first install: %v", err)
	}
	s1, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	c1, err := os.ReadFile(claudeJSONPath)
	if err != nil {
		t.Fatal(err)
	}

	res2, err := Install(opts)
	if err != nil {
		t.Fatalf("second install: %v", err)
	}
	if len(res2.FilesTouched) != 0 {
		t.Fatalf("expected second install to touch 0 files, got %v", res2.FilesTouched)
	}
	s2, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	c2, err := os.ReadFile(claudeJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(s1, s2) || !bytes.Equal(c1, c2) {
		t.Fatalf("second install mutated files")
	}

	var parsed struct {
		Hooks map[string][]json.RawMessage `json:"hooks"`
	}
	if err := json.Unmarshal(s2, &parsed); err != nil {
		t.Fatal(err)
	}
	if len(parsed.Hooks["PreToolUse"]) != 1 || len(parsed.Hooks["SessionStart"]) != 1 {
		t.Fatalf("expected exactly 1 PreToolUse and 1 SessionStart group, got pre=%d sess=%d",
			len(parsed.Hooks["PreToolUse"]), len(parsed.Hooks["SessionStart"]))
	}
}

func TestFailSafeHookCommands(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX sh test")
	}

	// 1. Deleted/nonexistent binary exits 0 with no stderr.
	missingBin := filepath.Join(t.TempDir(), "does-not-exist", "pa")
	for name, cmdStr := range map[string]string{
		"PreToolUse":   BuildPreToolUseCommand(missingBin),
		"SessionStart": BuildSessionStartCommand(missingBin),
	} {
		cmd := exec.Command("sh", "-c", cmdStr)
		var stdout, stderr bytes.Buffer
		cmd.Stdout = &stdout
		cmd.Stderr = &stderr
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s with missing binary exited non-zero (%v), stderr=%q", name, err, stderr.String())
		}
		if stderr.Len() != 0 {
			t.Fatalf("%s with missing binary wrote to stderr: %q", name, stderr.String())
		}
	}

	// 2. Existing binary returning exit code 2 MUST preserve exit code 2 (not swallow it!).
	dir := t.TempDir()
	blockingBin := makeFakeBinary(t, dir, "pa", "#!/bin/sh\necho blocked >&2\nexit 2\n")
	cmd := exec.Command("sh", "-c", BuildPreToolUseCommand(blockingBin))
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	err := cmd.Run()
	exitErr, ok := err.(*exec.ExitError)
	if !ok || exitErr.ExitCode() != 2 {
		t.Fatalf("expected exit code 2 preserved from guard check, got err=%v", err)
	}
	if strings.TrimSpace(stderr.String()) != "blocked" {
		t.Fatalf("expected stderr 'blocked', got %q", stderr.String())
	}

	// 3. Special characters (spaces, $, backtick, quotes, backslash) are safely escaped.
	specialDir := filepath.Join(t.TempDir(), `dir with space $HOME "q"`)
	if err := os.MkdirAll(specialDir, 0o755); err != nil {
		t.Fatal(err)
	}
	specialBin := makeFakeBinary(t, specialDir, "pa", "#!/bin/sh\necho ok\nexit 0\n")
	cmd = exec.Command("sh", "-c", BuildSessionStartCommand(specialBin))
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("special-char path failed (%v): %s", err, out)
	}
	if strings.TrimSpace(string(out)) != "ok" {
		t.Fatalf("expected 'ok', got %q", out)
	}
}

func TestMalformedSettingsRefusedWithoutTouchingFile(t *testing.T) {
	opts, home, _, _ := testOpts(t)
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	if err := os.MkdirAll(filepath.Dir(settingsPath), 0o700); err != nil {
		t.Fatal(err)
	}
	corrupt := []byte(`{"hooks": [broken`)
	if err := os.WriteFile(settingsPath, corrupt, 0o600); err != nil {
		t.Fatal(err)
	}

	if _, err := Install(opts); err == nil {
		t.Fatalf("expected error on malformed settings.json")
	}

	after, err := os.ReadFile(settingsPath)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, corrupt) {
		t.Fatalf("malformed settings.json was mutated: %q", after)
	}
}

func TestValidateBinaryPathAppTranslocationAndDMG(t *testing.T) {
	base := t.TempDir()
	translocDir := filepath.Join(base, "private", "var", "folders", "xx", "AppTranslocation", "ABC123", "d", "Port Authority.app", "Contents", "MacOS")
	if err := os.MkdirAll(translocDir, 0o755); err != nil {
		t.Fatal(err)
	}
	fakeBin := makeFakeBinary(t, translocDir, "pa", "")

	// Direct helper checks for canonical macOS AppTranslocation paths.
	if !isAppTranslocationPath("/private/var/folders/ab/cd/AppTranslocation/1234/d/Port Authority.app/Contents/MacOS/pa") {
		t.Fatal("expected /private/var/folders AppTranslocation path detected")
	}
	if !isAppTranslocationPath("/var/folders/ab/cd/AppTranslocation/1234/d/Port Authority.app/Contents/MacOS/pa") {
		t.Fatal("expected /var/folders AppTranslocation path detected")
	}

	// Test real ValidateBinaryPath via symlink check or direct rejection when under /var/folders/.../AppTranslocation/.
	if runtime.GOOS == "darwin" && strings.Contains(fakeBin, "/var/folders/") {
		if _, err := ValidateBinaryPath(fakeBin, false); err == nil {
			t.Fatalf("expected AppTranslocation path %q rejected when AllowDevPath=false", fakeBin)
		}
		if got, err := ValidateBinaryPath(fakeBin, true); err != nil {
			t.Fatalf("expected AppTranslocation path allowed when AllowDevPath=true, got %v", err)
		} else if got == "" {
			t.Fatal("expected non-empty validated path")
		}
	} else {
		// Still exercise checkForbiddenLocation directly on non-darwin/custom TMPDIR.
		if err := checkForbiddenLocation("/private/var/folders/xx/AppTranslocation/ABC/d/Port Authority.app/Contents/MacOS/pa"); err == nil {
			t.Fatal("expected AppTranslocation rejected")
		}
		if _, err := ValidateBinaryPath(fakeBin, true); err != nil {
			t.Fatalf("expected AllowDevPath=true to pass, got %v", err)
		}
	}

	// DMG detection test with stubbed read-only check.
	origCheck := isVolumeReadOnly
	defer func() { isVolumeReadOnly = origCheck }()
	isVolumeReadOnly = func(volRoot string) bool {
		return volRoot == "/Volumes/PortAuthority"
	}
	if !isMountedDMGPath("/Volumes/PortAuthority/Port Authority.app/Contents/MacOS/pa") {
		t.Fatal("expected read-only /Volumes/*.app path detected as DMG")
	}
	if isMountedDMGPath("/Volumes/DevSSD/Port Authority.app/Contents/MacOS/pa") {
		t.Fatal("expected writable external SSD .app path allowed")
	}
}

func TestPreviewDoesNotMutateDisk(t *testing.T) {
	opts, home, data, _ := testOpts(t)
	settingsPath := filepath.Join(home, ".claude", "settings.json")
	claudeJSONPath := filepath.Join(home, ".claude.json")

	preview, err := Preview(opts)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	if len(preview.Changes) != 2 {
		t.Fatalf("expected 2 changes, got %d", len(preview.Changes))
	}
	for _, ch := range preview.Changes {
		if ch.Action != "create" {
			t.Fatalf("expected create action for %s, got %q", ch.Path, ch.Action)
		}
		if !strings.Contains(ch.Diff, "+ ") {
			t.Fatalf("expected '+' lines in diff for %s, got:\n%s", ch.Path, ch.Diff)
		}
	}
	if _, err := os.Stat(settingsPath); !os.IsNotExist(err) {
		t.Fatalf("preview created settings.json")
	}
	if _, err := os.Stat(claudeJSONPath); !os.IsNotExist(err) {
		t.Fatalf("preview created .claude.json")
	}
	if _, err := os.Stat(filepath.Join(data, "install-manifest.json")); !os.IsNotExist(err) {
		t.Fatalf("preview created manifest")
	}
}

func TestInstallAndUninstallWithClaudeCLI(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("POSIX fake claude CLI test")
	}
	home := t.TempDir()
	data := t.TempDir()
	binDir := t.TempDir()
	paBin := makeFakeBinary(t, binDir, "pa", "")

	logFile := filepath.Join(t.TempDir(), "claude-cli.log")
	claudeJSON := filepath.Join(home, ".claude.json")
	fakeClaude := makeFakeBinary(t, binDir, "claude", `#!/bin/sh
echo "$@" >> "`+logFile+`"
if [ "$1" = "mcp" ] && [ "$2" = "add" ]; then
  printf '{\n  "mcpServers": {\n    "port-authority": {\n      "type": "stdio",\n      "command": "%s",\n      "args": ["mcp"]\n    }\n  }\n}\n' "$7" > "`+claudeJSON+`"
  exit 0
fi
if [ "$1" = "mcp" ] && [ "$2" = "remove" ]; then
  printf '{}\n' > "`+claudeJSON+`"
  exit 0
fi
exit 1
`)
	_ = fakeClaude

	origPath := os.Getenv("PATH")
	t.Setenv("PATH", binDir+string(os.PathListSeparator)+origPath)

	opts := ClaudeOptions{
		HomeDir:      home,
		DataDir:      data,
		UseClaudeCLI: true,
		BinaryPath:   paBin,
		AllowDevPath: true,
	}

	res, err := Install(opts)
	if err != nil {
		t.Fatalf("install via cli: %v", err)
	}
	if !res.UsedCLI {
		t.Fatalf("expected UsedCLI=true")
	}
	if !res.Status.Installed {
		t.Fatalf("expected installed=true, got %+v", res.Status)
	}

	ures, err := Uninstall(opts)
	if err != nil {
		t.Fatalf("uninstall via cli: %v", err)
	}
	if len(ures.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", ures.Warnings)
	}

	logBytes, err := os.ReadFile(logFile)
	if err != nil {
		t.Fatal(err)
	}
	logText := string(logBytes)
	wantAdd := "mcp add --scope user port-authority -- " + paBin + " mcp"
	wantRm := "mcp remove --scope user port-authority"
	if !strings.Contains(logText, wantAdd) {
		t.Fatalf("expected claude CLI call %q in log:\n%s", wantAdd, logText)
	}
	if !strings.Contains(logText, wantRm) {
		t.Fatalf("expected claude CLI call %q in log:\n%s", wantRm, logText)
	}
}

func TestUninstallKeepsModifiedMCPEntryWithWarning(t *testing.T) {
	opts, home, data, bin := testOpts(t)
	claudeJSON := filepath.Join(home, ".claude.json")

	if _, err := Install(opts); err != nil {
		t.Fatalf("install: %v", err)
	}

	// User adds a custom env block to mcpServers["port-authority"].
	cData, err := os.ReadFile(claudeJSON)
	if err != nil {
		t.Fatal(err)
	}
	modified := strings.Replace(string(cData), `"args": [`, `"env": {"PA_CUSTOM": "1"},`+"\n      "+`"args": [`, 1)
	if modified == string(cData) {
		t.Fatalf("failed to locate args in .claude.json:\n%s", cData)
	}
	if err := os.WriteFile(claudeJSON, []byte(modified), 0o600); err != nil {
		t.Fatal(err)
	}

	ures, err := Uninstall(opts)
	if err != nil {
		t.Fatalf("uninstall: %v", err)
	}
	if len(ures.Warnings) == 0 || !strings.Contains(strings.Join(ures.Warnings, "\n"), MCPServerName) {
		t.Fatalf("expected warning about modified MCP entry, got %v", ures.Warnings)
	}
	after, err := os.ReadFile(claudeJSON)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(after), "PA_CUSTOM") || !strings.Contains(string(after), bin) {
		t.Fatalf("modified MCP entry should have been kept:\n%s", after)
	}
	if _, err := os.Stat(filepath.Join(data, "install-manifest.json")); err != nil {
		t.Fatalf("expected manifest preserved when MCP entry kept: %v", err)
	}
}

func TestUninstallWithoutManifestCleansMatchingEntries(t *testing.T) {
	opts, home, data, _ := testOpts(t)
	if _, err := Install(opts); err != nil {
		t.Fatalf("install: %v", err)
	}
	if err := os.Remove(filepath.Join(data, "install-manifest.json")); err != nil {
		t.Fatal(err)
	}
	ures, err := Uninstall(opts)
	if err != nil {
		t.Fatalf("uninstall without manifest: %v", err)
	}
	if len(ures.Warnings) != 0 {
		t.Fatalf("unexpected warnings: %v", ures.Warnings)
	}
	if ures.Status.Installed || ures.Status.MCPConfigured || ures.Status.HooksConfigured {
		t.Fatalf("expected clean status after manifest-less uninstall, got %+v", ures.Status)
	}
	settingsData, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json"))
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(settingsData), "guard check") || strings.Contains(string(settingsData), "guard session-start") {
		t.Fatalf("expected PA hooks removed without manifest:\n%s", settingsData)
	}
}

func TestOrderedJSONPreservesKeyOrder(t *testing.T) {
	input := []byte("{\n  \"zebra\": 1,\n  \"alpha\": {\n    \"z\": 2,\n    \"a\": 3\n  },\n  \"middle\": true\n}\n")
	obj, err := parseOrderedObject(input)
	if err != nil {
		t.Fatal(err)
	}
	out, err := formatOrderedJSON(obj, detectJSONStyle(input))
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(input, out) {
		t.Fatalf("ordered JSON round-trip altered key order or formatting:\nwant:\n%s\ngot:\n%s", input, out)
	}
}

func TestLargeClaudeJSONSurgicalDiffAndNoHTMLEscape(t *testing.T) {
	opts, home, _, bin := testOpts(t)
	claudeJSONPath := filepath.Join(home, ".claude.json")

	// Build a 1,500+ line .claude.json containing <block>, >, & strings and compact untouched values.
	var sb strings.Builder
	sb.WriteString("{\n")
	sb.WriteString("  \"numStartups\": 42,\n")
	sb.WriteString("  \"compactArr\": [1, 2, 3],\n")
	sb.WriteString("  \"projects\": {\n")
	const entries = 375 // 375 * 4 lines = 1,500 lines inside "projects"
	for i := 0; i < entries; i++ {
		comma := ","
		if i == entries-1 {
			comma = ""
		}
		fmt.Fprintf(&sb, "    \"/code/project-%03d\": {\n", i)
		fmt.Fprintf(&sb, "      \"history\": \"keep <block-%d> & tag > literal\",\n", i)
		fmt.Fprintf(&sb, "      \"lastSession\": %d\n", i)
		fmt.Fprintf(&sb, "    }%s\n", comma)
	}
	sb.WriteString("  },\n")
	sb.WriteString("  \"userTheme\": \"dark\"\n")
	sb.WriteString("}\n")
	orig := []byte(sb.String())

	if lineCount := strings.Count(string(orig), "\n"); lineCount < 1500 {
		t.Fatalf("expected >= 1500 lines in fixture, got %d", lineCount)
	}
	if err := os.WriteFile(claudeJSONPath, orig, 0o600); err != nil {
		t.Fatal(err)
	}

	preview, err := Preview(opts)
	if err != nil {
		t.Fatalf("preview: %v", err)
	}
	var mcpChange FileChange
	for _, ch := range preview.Changes {
		if ch.Path == claudeJSONPath {
			mcpChange = ch
			break
		}
	}
	if mcpChange.Action != "update" {
		t.Fatalf("expected update action for .claude.json, got %+v", mcpChange)
	}
	diffLinesCount := len(strings.Split(mcpChange.Diff, "\n"))
	if diffLinesCount >= 25 {
		t.Fatalf("expected compact diff (< 25 lines), got %d lines:\n%s", diffLinesCount, mcpChange.Diff)
	}
	if strings.Contains(mcpChange.Diff, `\u003c`) || strings.Contains(mcpChange.Diff, `\u003e`) || strings.Contains(mcpChange.Diff, `\u0026`) {
		t.Fatalf("diff HTML-escaped characters unexpectedly:\n%s", mcpChange.Diff)
	}

	res, err := Install(opts)
	if err != nil {
		t.Fatalf("install: %v", err)
	}
	if !res.Status.MCPConfigured {
		t.Fatalf("expected MCPConfigured=true, got %+v", res.Status)
	}
	after, err := os.ReadFile(claudeJSONPath)
	if err != nil {
		t.Fatal(err)
	}
	afterStr := string(after)
	if strings.Contains(afterStr, `\u003c`) || strings.Contains(afterStr, `\u003e`) || strings.Contains(afterStr, `\u0026`) {
		t.Fatalf(".claude.json contains HTML-escaped sequences after install")
	}
	if !strings.Contains(afterStr, `"keep <block-0> & tag > literal"`) {
		t.Fatalf(".claude.json did not preserve <block-0> verbatim")
	}
	if !strings.Contains(afterStr, `"compactArr": [1, 2, 3]`) {
		t.Fatalf(".claude.json reformatted untouched compactArr entry")
	}
	if !strings.Contains(afterStr, bin) {
		t.Fatalf(".claude.json missing installed binary path %q", bin)
	}
}

func TestDiffLinesPatienceAnchorsOnLargeMultiHunkFile(t *testing.T) {
	const total = 1500
	a := make([]string, total)
	b := make([]string, total)
	for i := 0; i < total; i++ {
		line := fmt.Sprintf("  \"line_%04d\": %d,", i, i)
		a[i] = line
		b[i] = line
	}
	// Modify both near the top and near the bottom so ma*mb >> 250000.
	b[5] = `  "line_0005": 99999,`
	b[total-6] = `  "line_1494": 88888,`

	diff := unifiedLineDiff([]byte(strings.Join(a, "\n")+"\n"), []byte(strings.Join(b, "\n")+"\n"))
	lines := strings.Split(diff, "\n")
	if len(lines) >= 25 {
		t.Fatalf("expected patience-anchored diff (< 25 lines) for two tiny edits in 1500 lines, got %d lines:\n%s", len(lines), diff)
	}
	if !strings.Contains(diff, `-   "line_0005": 5,`) || !strings.Contains(diff, `+   "line_0005": 99999,`) {
		t.Fatalf("missing top hunk in diff:\n%s", diff)
	}
	if !strings.Contains(diff, `-   "line_1494": 1494,`) || !strings.Contains(diff, `+   "line_1494": 88888,`) {
		t.Fatalf("missing bottom hunk in diff:\n%s", diff)
	}
}

func TestOrderedJSONMinifiedFallback(t *testing.T) {
	input := []byte(`{"b":1,"a":"<tag>&x"}`)
	obj, err := parseOrderedObject(input)
	if err != nil {
		t.Fatal(err)
	}
	if err := obj.setValue("c", "<new>"); err != nil {
		t.Fatal(err)
	}
	out, err := formatOrderedJSON(obj, detectJSONStyle(input))
	if err != nil {
		t.Fatal(err)
	}
	want := "{\n  \"b\": 1,\n  \"a\": \"<tag>&x\",\n  \"c\": \"<new>\"\n}"
	if string(out) != want {
		t.Fatalf("minified fallback mismatch:\nwant:\n%q\ngot:\n%q", want, string(out))
	}
}

func TestValidateBinaryPathRejectsControlChars(t *testing.T) {
	for _, tc := range []struct {
		name string
		path string
	}{
		{"newline", "/usr/local/bin/port-authority\nrm -rf /"},
		{"carriage_return", "/usr/local/bin/port-authority\rbad"},
		{"nul", "/usr/local/bin/port-authority\x00bad"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := ValidateBinaryPath(tc.path, true); err == nil {
				t.Fatalf("expected error for %s in binary path, got nil", tc.name)
			}
		})
	}
}
