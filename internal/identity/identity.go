package identity

import (
	"bufio"
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/EricBintner/PortAuthority/internal/model"
)

var manifestFiles = []string{
	"package.json",
	"pyproject.toml",
	"Cargo.toml",
	"go.mod",
	"docker-compose.yml",
	"docker-compose.yaml",
	"compose.yml",
	"compose.yaml",
}

var nonSlugRe = regexp.MustCompile(`[^a-z0-9]+`)

type Identity struct {
	LeaseID       string
	ParentLeaseID string
	Name          string
	RepoRoot      string
	WorktreePath  string
	Branch        string
	LeaseType     model.LeaseType
	Source        string // "git", "git-worktree", "manifest", "dir"
}

// Resolve computes a canonical project or linked-worktree identity from inputPath.
func Resolve(inputPath string, forceWorktree *bool) (Identity, error) {
	canonical, err := CanonicalizePath(inputPath)
	if err != nil {
		return Identity{}, err
	}

	// If inputPath points to a file, start from its parent directory.
	startDir := canonical
	if info, statErr := os.Stat(canonical); statErr == nil && !info.IsDir() {
		startDir = filepath.Dir(canonical)
	}

	homeDir := canonicalHomeDir()
	if isSystemRoot(startDir, homeDir) {
		name := filepath.Base(startDir)
		if startDir == "/" || startDir == string(filepath.Separator) {
			name = "root"
		}
		return Identity{
			LeaseID:      makePrimaryID(name, startDir),
			Name:         name,
			RepoRoot:     startDir,
			WorktreePath: startDir,
			LeaseType:    model.LeaseTypePrimary,
			Source:       "system",
		}, nil
	}

	// 1. Walk up looking for .git directory or file (linked worktree).
	if id, ok := resolveGitBounded(startDir, homeDir, forceWorktree); ok {
		return id, nil
	}

	// 2. Walk up looking for project manifest.
	if root, ok := findManifestRootBounded(startDir, homeDir); ok {
		return buildFallbackIdentity(root, startDir, "manifest", forceWorktree), nil
	}

	// 3. Final fallback: canonicalized startDir.
	return buildFallbackIdentity(startDir, startDir, "dir", forceWorktree), nil
}

// CanonicalizePath returns an absolute, symlink-resolved path when possible.
func CanonicalizePath(inputPath string) (string, error) {
	if strings.TrimSpace(inputPath) == "" {
		wd, err := os.Getwd()
		if err != nil {
			return "", err
		}
		inputPath = wd
	}
	abs, err := filepath.Abs(inputPath)
	if err != nil {
		return "", err
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(abs), nil
}

func resolveGit(startDir string, forceWorktree *bool) (Identity, bool) {
	return resolveGitBounded(startDir, canonicalHomeDir(), forceWorktree)
}

func resolveGitBounded(startDir, homeDir string, forceWorktree *bool) (Identity, bool) {
	dir := filepath.Clean(startDir)
	for {
		if isStopBoundary(dir, homeDir) {
			return Identity{}, false
		}
		dotGit := filepath.Join(dir, ".git")
		info, err := os.Lstat(dotGit)
		if err == nil {
			if info.IsDir() {
				branch := readGitBranch(filepath.Join(dotGit, "HEAD"))
				name := filepath.Base(dir)
				primaryID := makePrimaryID(name, dir)
				if forceWorktree != nil && *forceWorktree {
					wtSlug := makeWorktreeSlug(branch, dir)
					return Identity{
						LeaseID:       primaryID + ":" + wtSlug,
						ParentLeaseID: primaryID,
						Name:          name,
						RepoRoot:      dir,
						WorktreePath:  dir,
						Branch:        branch,
						LeaseType:     model.LeaseTypeWorktree,
						Source:        "git-worktree",
					}, true
				}
				return Identity{
					LeaseID:      primaryID,
					Name:         name,
					RepoRoot:     dir,
					WorktreePath: dir,
					Branch:       branch,
					LeaseType:    model.LeaseTypePrimary,
					Source:       "git",
				}, true
			}

			// .git is a file -> linked git worktree (or submodule).
			gitDir := parseGitDirFile(dotGit, dir)
			if gitDir != "" {
				if isSubmoduleGitDir(gitDir) {
					parent := filepath.Dir(dir)
					if parent == dir {
						return Identity{}, false
					}
					dir = parent
					continue
				}
				branch := readGitBranch(filepath.Join(gitDir, "HEAD"))
				repoRoot := resolveCommonRepoRoot(gitDir, dir)
				name := filepath.Base(repoRoot)
				primaryID := makePrimaryID(name, repoRoot)

				if forceWorktree != nil && !*forceWorktree {
					return Identity{
						LeaseID:      primaryID,
						Name:         name,
						RepoRoot:     repoRoot,
						WorktreePath: dir,
						Branch:       branch,
						LeaseType:    model.LeaseTypePrimary,
						Source:       "git",
					}, true
				}

				wtSlug := makeWorktreeSlug(branch, dir)
				return Identity{
					LeaseID:       primaryID + ":" + wtSlug,
					ParentLeaseID: primaryID,
					Name:          name,
					RepoRoot:      repoRoot,
					WorktreePath:  dir,
					Branch:        branch,
					LeaseType:     model.LeaseTypeWorktree,
					Source:        "git-worktree",
				}, true
			}
		}

		parent := filepath.Dir(dir)
		if parent == dir {
			return Identity{}, false
		}
		dir = parent
	}
}

func parseGitDirFile(dotGitFile, worktreeDir string) string {
	data, err := os.ReadFile(dotGitFile)
	if err != nil {
		return ""
	}
	sc := bufio.NewScanner(strings.NewReader(string(data)))
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if strings.HasPrefix(line, "gitdir:") {
			raw := strings.TrimSpace(strings.TrimPrefix(line, "gitdir:"))
			if raw == "" {
				return ""
			}
			if !filepath.IsAbs(raw) {
				raw = filepath.Join(worktreeDir, raw)
			}
			if resolved, err := filepath.EvalSymlinks(raw); err == nil {
				return filepath.Clean(resolved)
			}
			return filepath.Clean(raw)
		}
	}
	return ""
}

func resolveCommonRepoRoot(gitDir, fallbackDir string) string {
	// Linked worktrees typically contain a `commondir` file pointing at the main .git dir (e.g. `../..`).
	commonFile := filepath.Join(gitDir, "commondir")
	if data, err := os.ReadFile(commonFile); err == nil {
		raw := strings.TrimSpace(string(data))
		if raw != "" {
			if !filepath.IsAbs(raw) {
				raw = filepath.Join(gitDir, raw)
			}
			if resolved, err := filepath.EvalSymlinks(raw); err == nil {
				raw = filepath.Clean(resolved)
			} else {
				raw = filepath.Clean(raw)
			}
			if filepath.Base(raw) == ".git" {
				return filepath.Dir(raw)
			}
			return raw
		}
	}

	// Fallback: <repo>/.git/worktrees/<name>
	parent := filepath.Dir(gitDir)
	if filepath.Base(parent) == "worktrees" {
		mainGit := filepath.Dir(parent)
		if filepath.Base(mainGit) == ".git" {
			return filepath.Dir(mainGit)
		}
	}
	return fallbackDir
}

func readGitBranch(headPath string) string {
	data, err := os.ReadFile(headPath)
	if err != nil {
		return ""
	}
	line := strings.TrimSpace(string(data))
	const refPrefix = "ref: refs/heads/"
	if strings.HasPrefix(line, refPrefix) {
		return strings.TrimSpace(strings.TrimPrefix(line, refPrefix))
	}
	if len(line) >= 7 {
		return line[:7]
	}
	return line
}

func isSubmoduleGitDir(gitDir string) bool {
	cur := filepath.Clean(gitDir)
	seenModules := false
	for {
		base := filepath.Base(cur)
		if base == "modules" {
			seenModules = true
		} else if seenModules && base == ".git" {
			return true
		}
		parent := filepath.Dir(cur)
		if parent == cur {
			return false
		}
		cur = parent
	}
}

func canonicalHomeDir() string {
	home, err := os.UserHomeDir()
	if err != nil || strings.TrimSpace(home) == "" {
		return ""
	}
	abs, err := filepath.Abs(home)
	if err != nil {
		return filepath.Clean(home)
	}
	if resolved, err := filepath.EvalSymlinks(abs); err == nil {
		return filepath.Clean(resolved)
	}
	return filepath.Clean(abs)
}

func isSystemRoot(dir, homeDir string) bool {
	clean := filepath.Clean(dir)
	if clean == "/" || clean == string(filepath.Separator) {
		return true
	}
	if homeDir != "" && clean == homeDir {
		return true
	}
	return false
}

func isVolumeMountRoot(dir string) bool {
	clean := filepath.Clean(dir)
	if clean == "/Volumes" {
		return true
	}
	if strings.HasPrefix(clean, "/Volumes/") {
		rest := strings.TrimPrefix(clean, "/Volumes/")
		return rest != "" && !strings.ContainsRune(rest, filepath.Separator)
	}
	return false
}

func isStopBoundary(dir, homeDir string) bool {
	clean := filepath.Clean(dir)
	if isSystemRoot(clean, homeDir) || clean == "." {
		return true
	}
	switch clean {
	case "/Users", "/Volumes", "/tmp", "/private/tmp":
		return true
	}
	return isVolumeMountRoot(clean)
}

func findManifestRoot(startDir string) (string, bool) {
	return findManifestRootBounded(startDir, canonicalHomeDir())
}

func findManifestRootBounded(startDir, homeDir string) (string, bool) {
	dir := filepath.Clean(startDir)
	for {
		if isStopBoundary(dir, homeDir) {
			return "", false
		}
		for _, m := range manifestFiles {
			if _, err := os.Stat(filepath.Join(dir, m)); err == nil {
				return dir, true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
}

func buildFallbackIdentity(root, worktreeDir, source string, forceWorktree *bool) Identity {
	name := filepath.Base(root)
	if name == "" || name == string(filepath.Separator) || name == "." {
		name = "root"
	}
	primaryID := makePrimaryID(name, root)
	if forceWorktree != nil && *forceWorktree {
		wtSlug := makeWorktreeSlug("", worktreeDir)
		return Identity{
			LeaseID:       primaryID + ":" + wtSlug,
			ParentLeaseID: primaryID,
			Name:          name,
			RepoRoot:      root,
			WorktreePath:  worktreeDir,
			LeaseType:     model.LeaseTypeWorktree,
			Source:        source,
		}
	}
	return Identity{
		LeaseID:      primaryID,
		Name:         name,
		RepoRoot:     root,
		WorktreePath: root,
		LeaseType:    model.LeaseTypePrimary,
		Source:       source,
	}
}

func makePrimaryID(name, repoRoot string) string {
	return Slug(name) + ":" + shortHash(repoRoot, 6)
}

func makeWorktreeSlug(branch, worktreePath string) string {
	base := branch
	if base == "" {
		base = filepath.Base(worktreePath)
	}
	slug := Slug(base)
	// Always append a 4-char path hash to prevent collisions if two worktrees share a detached HEAD or similar slug.
	return slug + "-" + shortHash(worktreePath, 4)
}

func Slug(s string) string {
	s = strings.ToLower(strings.TrimSpace(s))
	s = nonSlugRe.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if s == "" {
		return "project"
	}
	if len(s) > 32 {
		s = strings.TrimRight(s[:32], "-")
	}
	return s
}

func shortHash(value string, n int) string {
	sum := sha256.Sum256([]byte(value))
	h := hex.EncodeToString(sum[:])
	if n > len(h) {
		return h
	}
	return h[:n]
}
