package runner

import (
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
)

type packageJSON struct {
	Scripts map[string]string `json:"scripts"`
}

var frameworkWordRe = map[string]*regexp.Regexp{
	"vite":    regexp.MustCompile(`(?:^|[\s/;&|])vite(?:$|[\s;&|])`),
	"astro":   regexp.MustCompile(`(?:^|[\s/;&|])astro(?:$|[\s;&|])`),
	"nuxt":    regexp.MustCompile(`(?:^|[\s/;&|])nuxt(?:$|[\s;&|])`),
	"next":    regexp.MustCompile(`(?:^|[\s/;&|])next(?:$|[\s;&|])`),
	"uvicorn": regexp.MustCompile(`(?:^|[\s/;&|])uvicorn(?:$|[\s;&|])`),
	"fastapi": regexp.MustCompile(`(?:^|[\s/;&|])fastapi(?:$|[\s;&|])`),
	"flask":   regexp.MustCompile(`(?:^|[\s/;&|])flask(?:$|[\s;&|])`),
}

var frameworkOrder = []string{"vite", "astro", "nuxt", "next", "uvicorn", "fastapi", "flask"}

// BuildLaunchArgs inspects cmdArgs (and package.json scripts when invoking npm/pnpm/yarn/bun)
// to detect the framework and inject the appropriate port flags / env vars for slotPort.
// If --port, -p, or --port= is already present in cmdArgs, no flags are duplicated.
func BuildLaunchArgs(workDir string, slotPort int, cmdArgs []string) (finalArgs []string, extraEnv []string, framework string) {
	if len(cmdArgs) == 0 {
		return nil, nil, ""
	}
	finalArgs = make([]string, len(cmdArgs))
	copy(finalArgs, cmdArgs)

	pm, scriptName, needsNpmSep := parsePackageManagerScript(cmdArgs)
	framework = detectFramework(cmdArgs, workDir, pm, scriptName)
	if framework == "" || slotPort <= 0 {
		return finalArgs, nil, framework
	}

	if hasPortFlag(cmdArgs) {
		return finalArgs, nil, framework
	}

	portStr := strconv.Itoa(slotPort)
	hasDoubleDash := containsDoubleDash(cmdArgs)

	switch framework {
	case "vite":
		if needsNpmSep && !hasDoubleDash {
			finalArgs = append(finalArgs, "--", "--port", portStr, "--strictPort")
		} else {
			finalArgs = append(finalArgs, "--port", portStr, "--strictPort")
		}
	case "astro", "nuxt":
		if needsNpmSep && !hasDoubleDash {
			finalArgs = append(finalArgs, "--", "--port", portStr)
		} else {
			finalArgs = append(finalArgs, "--port", portStr)
		}
	case "uvicorn", "fastapi":
		finalArgs = append(finalArgs, "--port", portStr)
	case "flask":
		extraEnv = []string{"FLASK_RUN_PORT=" + portStr}
	case "next":
		// Next.js honors PORT env var directly; do not duplicate --port.
	}

	return finalArgs, extraEnv, framework
}

func parsePackageManagerScript(cmdArgs []string) (pm string, scriptName string, needsNpmSep bool) {
	if len(cmdArgs) == 0 {
		return "", "", false
	}
	base := strings.ToLower(filepath.Base(cmdArgs[0]))
	switch base {
	case "npm", "pnpm", "yarn", "bun":
		pm = base
	default:
		return "", "", false
	}

	i := 1
	for i < len(cmdArgs) {
		tok := cmdArgs[i]
		if tok == "--" {
			break
		}
		if strings.HasPrefix(tok, "-") {
			switch tok {
			case "--filter", "-F", "--dir", "-C", "--prefix", "--cwd", "--workspace", "-w":
				i += 2
				continue
			}
			i++
			continue
		}
		if tok == "run" || tok == "run-script" {
			i++
			continue
		}
		// Skip exec (handled as direct invocation).
		if tok == "exec" || (pm == "bun" && tok == "x") {
			return "", "", false
		}
		scriptName = tok
		break
	}
	if scriptName == "" {
		return "", "", false
	}
	return pm, scriptName, pm == "npm"
}

func detectFramework(cmdArgs []string, workDir, pm, scriptName string) string {
	// 1. Inspect cmdArgs directly.
	if fw := detectFrameworkInArgs(cmdArgs); fw != "" {
		return fw
	}

	// 2. If running an npm/pnpm/yarn/bun script, inspect package.json scripts[scriptName].
	if pm != "" && scriptName != "" && workDir != "" {
		scriptCmd := readPackageScript(workDir, scriptName)
		if scriptCmd != "" {
			if fw := detectFrameworkInScript(scriptCmd); fw != "" {
				return fw
			}
		}
	}
	return ""
}

func detectFrameworkInArgs(cmdArgs []string) string {
	for i, arg := range cmdArgs {
		// Stop before literal `--` separator? No, some wrappers like `uv run -- uvicorn` put cmd after `--`.
		if strings.HasPrefix(arg, "-") {
			continue
		}
		base := strings.ToLower(filepath.Base(arg))
		switch base {
		case "vite", "astro", "nuxt", "next", "uvicorn", "fastapi", "flask":
			return base
		}
		// Handle `python -m uvicorn|fastapi|flask`.
		if arg == "-m" || (i > 0 && cmdArgs[i-1] == "-m") {
			switch strings.ToLower(arg) {
			case "uvicorn", "fastapi", "flask":
				return strings.ToLower(arg)
			}
		}
	}
	return ""
}

func detectFrameworkInScript(script string) string {
	lower := strings.ToLower(strings.TrimSpace(script))
	for _, fw := range frameworkOrder {
		if re := frameworkWordRe[fw]; re != nil && re.MatchString(lower) {
			return fw
		}
	}
	return ""
}

func readPackageScript(workDir, scriptName string) string {
	data, err := os.ReadFile(filepath.Join(workDir, "package.json"))
	if err != nil {
		return ""
	}
	var pkg packageJSON
	if err := json.Unmarshal(data, &pkg); err != nil {
		return ""
	}
	return pkg.Scripts[scriptName]
}

func hasPortFlag(cmdArgs []string) bool {
	for _, arg := range cmdArgs {
		if arg == "--port" || arg == "-p" || strings.HasPrefix(arg, "--port=") {
			return true
		}
	}
	return false
}

func containsDoubleDash(cmdArgs []string) bool {
	for _, arg := range cmdArgs {
		if arg == "--" {
			return true
		}
	}
	return false
}
