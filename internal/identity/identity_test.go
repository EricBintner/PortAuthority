package identity

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EricBintner/PortAuthority/internal/model"
)

func TestResolvePrimaryGitRepoAndSubdir(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "checkout-app")
	sub := filepath.Join(repo, "apps", "web")
	mustMkdirAll(t, filepath.Join(repo, ".git"))
	mustMkdirAll(t, sub)
	mustWriteFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")

	id1, err := Resolve(repo, nil)
	if err != nil {
		t.Fatalf("Resolve(repo) failed: %v", err)
	}
	id2, err := Resolve(sub, nil)
	if err != nil {
		t.Fatalf("Resolve(sub) failed: %v", err)
	}

	if id1.LeaseID != id2.LeaseID {
		t.Fatalf("expected same LeaseID for repo and subdir, got %q vs %q", id1.LeaseID, id2.LeaseID)
	}
	if id1.LeaseType != model.LeaseTypePrimary {
		t.Fatalf("expected primary lease type, got %s", id1.LeaseType)
	}
	if id1.Branch != "main" {
		t.Fatalf("expected branch 'main', got %q", id1.Branch)
	}
	if !strings.HasPrefix(id1.LeaseID, "checkout-app:") {
		t.Fatalf("expected LeaseID prefix checkout-app:, got %q", id1.LeaseID)
	}
}

func TestResolveLinkedGitWorktree(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "checkout-app")
	wtDir := filepath.Join(root, "checkout-app-stripe")
	wtGitDir := filepath.Join(repo, ".git", "worktrees", "checkout-app-stripe")

	mustMkdirAll(t, wtGitDir)
	mustWriteFile(t, filepath.Join(repo, ".git", "HEAD"), "ref: refs/heads/main\n")
	mustWriteFile(t, filepath.Join(wtGitDir, "commondir"), "../..\n")
	mustWriteFile(t, filepath.Join(wtGitDir, "HEAD"), "ref: refs/heads/feat/stripe\n")

	mustMkdirAll(t, filepath.Join(wtDir, "src"))
	mustWriteFile(t, filepath.Join(wtDir, ".git"), "gitdir: "+wtGitDir+"\n")

	primary, err := Resolve(repo, nil)
	if err != nil {
		t.Fatalf("Resolve(primary) failed: %v", err)
	}
	wt, err := Resolve(filepath.Join(wtDir, "src"), nil)
	if err != nil {
		t.Fatalf("Resolve(worktree subdir) failed: %v", err)
	}

	if wt.LeaseType != model.LeaseTypeWorktree {
		t.Fatalf("expected worktree lease type, got %s", wt.LeaseType)
	}
	if wt.ParentLeaseID != primary.LeaseID {
		t.Fatalf("expected ParentLeaseID %q, got %q", primary.LeaseID, wt.ParentLeaseID)
	}
	if wt.RepoRoot != primary.RepoRoot {
		t.Fatalf("expected shared RepoRoot %q, got %q", primary.RepoRoot, wt.RepoRoot)
	}
	if wt.Branch != "feat/stripe" {
		t.Fatalf("expected branch 'feat/stripe', got %q", wt.Branch)
	}
	if wt.LeaseID == primary.LeaseID {
		t.Fatalf("expected distinct worktree LeaseID, got %q", wt.LeaseID)
	}
}

func TestResolveManifestAndPlainDir(t *testing.T) {
	root := t.TempDir()
	proj := filepath.Join(root, "My_API")
	nested := filepath.Join(proj, "internal", "handlers")
	mustMkdirAll(t, nested)
	mustWriteFile(t, filepath.Join(proj, "go.mod"), "module example.com/myapi\n")

	id1, err := Resolve(nested, nil)
	if err != nil {
		t.Fatalf("Resolve(manifest nested) failed: %v", err)
	}
	if id1.Source != "manifest" {
		t.Fatalf("expected manifest source, got %q", id1.Source)
	}
	if !strings.HasPrefix(id1.LeaseID, "my-api:") {
		t.Fatalf("expected slug prefix my-api:, got %q", id1.LeaseID)
	}

	plain := filepath.Join(root, "scratch")
	mustMkdirAll(t, plain)
	id2, err := Resolve(plain, nil)
	if err != nil {
		t.Fatalf("Resolve(plain) failed: %v", err)
	}
	if id2.Source != "dir" {
		t.Fatalf("expected dir source, got %q", id2.Source)
	}
}

func TestFindManifestRootStopsAtBoundaries(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)

	// Stray package.json in $HOME must not be picked up for descendants.
	mustWriteFile(t, filepath.Join(fakeHome, "package.json"), `{"name":"stray"}`)
	sub := filepath.Join(fakeHome, "workspace", "scratch")
	mustMkdirAll(t, sub)

	id, err := Resolve(sub, nil)
	if err != nil {
		t.Fatalf("Resolve(sub) failed: %v", err)
	}
	if id.Source != "dir" {
		t.Fatalf("expected source 'dir' when only $HOME has package.json, got %q (root=%q)", id.Source, id.RepoRoot)
	}
	if _, ok := findManifestRootBounded(sub, fakeHome); ok {
		t.Fatalf("expected findManifestRootBounded to stop before $HOME")
	}

	// Real manifest inside a child project under $HOME is still found.
	app := filepath.Join(fakeHome, "workspace", "real-app")
	mustMkdirAll(t, filepath.Join(app, "src"))
	mustWriteFile(t, filepath.Join(app, "package.json"), `{"name":"real-app"}`)

	appID, err := Resolve(filepath.Join(app, "src"), nil)
	if err != nil {
		t.Fatalf("Resolve(real-app/src) failed: %v", err)
	}
	wantApp, err := CanonicalizePath(app)
	if err != nil {
		t.Fatalf("CanonicalizePath(app) failed: %v", err)
	}
	if appID.Source != "manifest" || appID.RepoRoot != wantApp {
		t.Fatalf("expected manifest root %q, got source=%q root=%q", wantApp, appID.Source, appID.RepoRoot)
	}

	// Verify stop boundaries explicitly.
	for _, stop := range []string{"/", "/Users", "/Volumes", "/Volumes/ExternalSSD", "/tmp", "/private/tmp", fakeHome} {
		if !isStopBoundary(stop, fakeHome) {
			t.Fatalf("expected %q to be a stop boundary", stop)
		}
	}
	for _, nonStop := range []string{"/Volumes/ExternalSSD/repo", "/Users/alice/code", "/tmp/work/repo"} {
		if isStopBoundary(nonStop, fakeHome) {
			t.Fatalf("expected %q NOT to be a stop boundary", nonStop)
		}
	}
}

func TestResolveSystemRoots(t *testing.T) {
	fakeHome := t.TempDir()
	t.Setenv("HOME", fakeHome)
	// Even if $HOME has a .git directory (e.g. dotfiles), it resolves as system.
	mustMkdirAll(t, filepath.Join(fakeHome, ".git"))

	rootID, err := Resolve("/", nil)
	if err != nil {
		t.Fatalf("Resolve(/) failed: %v", err)
	}
	if rootID.Source != "system" {
		t.Fatalf("expected Source 'system' for '/', got %q", rootID.Source)
	}

	homeID, err := Resolve(fakeHome, nil)
	if err != nil {
		t.Fatalf("Resolve($HOME) failed: %v", err)
	}
	if homeID.Source != "system" {
		t.Fatalf("expected Source 'system' for $HOME, got %q", homeID.Source)
	}

	// Descendant without its own repo must not inherit $HOME/.git.
	plain := filepath.Join(fakeHome, "plain")
	mustMkdirAll(t, plain)
	plainID, err := Resolve(plain, nil)
	if err != nil {
		t.Fatalf("Resolve(plain) failed: %v", err)
	}
	if plainID.Source != "dir" {
		t.Fatalf("expected Source 'dir' for plain dir under $HOME/.git, got %q (root=%q)", plainID.Source, plainID.RepoRoot)
	}
}

func TestResolveGitSubmodule(t *testing.T) {
	root := t.TempDir()
	super := filepath.Join(root, "superproject")
	sub := filepath.Join(super, "sub")
	subSrc := filepath.Join(sub, "src")
	nested := filepath.Join(sub, "nested")
	modGitDir := filepath.Join(super, ".git", "modules", "sub")
	nestedModGitDir := filepath.Join(modGitDir, "modules", "nested")

	mustMkdirAll(t, nestedModGitDir)
	mustMkdirAll(t, subSrc)
	mustMkdirAll(t, nested)
	mustWriteFile(t, filepath.Join(super, ".git", "HEAD"), "ref: refs/heads/main\n")
	mustWriteFile(t, filepath.Join(modGitDir, "HEAD"), "ref: refs/heads/main\n")
	mustWriteFile(t, filepath.Join(nestedModGitDir, "HEAD"), "ref: refs/heads/main\n")
	mustWriteFile(t, filepath.Join(sub, ".git"), "gitdir: ../.git/modules/sub\n")
	mustWriteFile(t, filepath.Join(nested, ".git"), "gitdir: ../../.git/modules/sub/modules/nested\n")

	primary, err := Resolve(super, nil)
	if err != nil {
		t.Fatalf("Resolve(super) failed: %v", err)
	}

	for _, p := range []string{sub, subSrc, nested} {
		got, err := Resolve(p, nil)
		if err != nil {
			t.Fatalf("Resolve(%s) failed: %v", p, err)
		}
		if got.LeaseType != model.LeaseTypePrimary {
			t.Fatalf("Resolve(%s): expected primary lease type, got %s", p, got.LeaseType)
		}
		if got.ParentLeaseID != "" {
			t.Fatalf("Resolve(%s): expected empty ParentLeaseID, got %q", p, got.ParentLeaseID)
		}
		if got.RepoRoot != primary.RepoRoot || got.WorktreePath != primary.WorktreePath {
			t.Fatalf("Resolve(%s): expected superproject root/worktree %q, got repo=%q wt=%q", p, primary.RepoRoot, got.RepoRoot, got.WorktreePath)
		}
		if got.LeaseID != primary.LeaseID {
			t.Fatalf("Resolve(%s): expected LeaseID %q, got %q", p, primary.LeaseID, got.LeaseID)
		}
		if got.Source != "git" {
			t.Fatalf("Resolve(%s): expected Source 'git', got %q", p, got.Source)
		}
	}

	// Ensure worktrees with "modules" in repo/worktree name are not misclassified.
	if isSubmoduleGitDir("/repo/my-modules/.git/worktrees/wt1") {
		t.Fatalf("expected my-modules worktree not to be classified as submodule")
	}
	if isSubmoduleGitDir("/tmp/modules/.git/worktrees/modules-wt") {
		t.Fatalf("expected worktree named modules-wt not to be classified as submodule")
	}
	if !isSubmoduleGitDir("/repo/.git/worktrees/wt1/modules/sub") {
		t.Fatalf("expected worktree submodule gitdir to be classified as submodule")
	}
}

func mustMkdirAll(t *testing.T, path string) {
	t.Helper()
	if err := os.MkdirAll(path, 0o755); err != nil {
		t.Fatalf("mkdir %s: %v", path, err)
	}
}

func mustWriteFile(t *testing.T, path, content string) {
	t.Helper()
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatalf("write %s: %v", path, err)
	}
}
