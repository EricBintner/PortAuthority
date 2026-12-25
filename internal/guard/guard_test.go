package guard

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/EricBintner/PortAuthority/internal/broker"
	"github.com/EricBintner/PortAuthority/internal/model"
	"github.com/EricBintner/PortAuthority/internal/store"
)

type staticScanner struct {
	listeners []model.LiveListener
}

func (s *staticScanner) Scan(ctx context.Context) ([]model.LiveListener, error) {
	return s.listeners, nil
}

func TestNeedsCheckFastPath(t *testing.T) {
	for _, cmd := range []string{"git status", "ls -la", "go test ./...", "cat README.md"} {
		if NeedsCheck(cmd) {
			t.Errorf("expected NeedsCheck(%q) == false", cmd)
		}
	}
	for _, cmd := range []string{
		"lsof -ti:3000 | xargs kill -9",
		"npx kill-port 4100",
		"kill-port 3000 4100",
		"pkill node",
		"npm run dev",
		"npx vite",
		"vite --port 5173",
		"PORT=3000 next dev",
	} {
		if !NeedsCheck(cmd) {
			t.Errorf("expected NeedsCheck(%q) == true", cmd)
		}
	}
}

func TestGuardBlocksForeignKillAndWarnsLaunch(t *testing.T) {
	root := t.TempDir()
	repoA := filepath.Join(root, "checkout-app")
	repoB := filepath.Join(root, "marketing-site")
	_ = os.MkdirAll(filepath.Join(repoA, ".git"), 0o755)
	_ = os.MkdirAll(filepath.Join(repoB, ".git"), 0o755)

	st, err := store.Open(filepath.Join(root, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	sc := &staticScanner{}
	b := broker.New(st, sc)
	ctx := context.Background()

	claimA, err := b.Claim(ctx, model.ClaimRequest{ProjectPath: repoA})
	if err != nil {
		t.Fatalf("claimA: %v", err)
	}
	claimB, err := b.Claim(ctx, model.ClaimRequest{ProjectPath: repoB})
	if err != nil {
		t.Fatalf("claimB: %v", err)
	}

	sc.listeners = []model.LiveListener{
		{
			Port:                claimA.Slots["web"],
			PID:                 48122,
			Command:             "node",
			Framework:           "next-server",
			CWD:                 repoA,
			InferredProjectPath: repoA,
			InferredProjectName: "checkout-app",
		},
	}

	// Foreign kill by port from repoB -> BLOCK.
	res, err := Evaluate(ctx, b, model.GuardCheckRequest{
		CWD:       repoB,
		Command:   "lsof -ti:4100 | xargs kill -9",
		AgentName: "claude-code",
	})
	if err != nil {
		t.Fatalf("Evaluate foreign port kill: %v", err)
	}
	if res.Decision != "block" || !strings.Contains(res.Reason, "checkout-app") {
		t.Fatalf("expected block naming checkout-app, got %+v", res)
	}

	// Broad blind kill from repoB -> BLOCK.
	broad, err := Evaluate(ctx, b, model.GuardCheckRequest{
		CWD:     repoB,
		Command: "pkill node",
	})
	if err != nil || broad.Decision != "block" {
		t.Fatalf("expected broad kill block, got %+v err=%v", broad, err)
	}

	// Same-project kill from repoA -> ALLOW.
	own, err := Evaluate(ctx, b, model.GuardCheckRequest{
		CWD:     repoA,
		Command: "lsof -ti:4100 | xargs kill",
	})
	if err != nil || own.Decision != "allow" {
		t.Fatalf("expected same-project kill allowed, got %+v err=%v", own, err)
	}

	// Contested default launch from repoB -> WARN (default launchGuardMode).
	launch, err := Evaluate(ctx, b, model.GuardCheckRequest{
		CWD:     repoB,
		Command: "npx vite --port 3000",
	})
	if err != nil || launch.Decision != "warn" || !strings.Contains(launch.SuggestedCommand, "pa run") {
		t.Fatalf("expected warn with pa run suggestion, got %+v err=%v", launch, err)
	}

	// Launch wrapped in `pa run` -> ALLOW.
	wrapped, err := Evaluate(ctx, b, model.GuardCheckRequest{
		CWD:     repoB,
		Command: "pa run --slot web -- npm run dev",
	})
	if err != nil || wrapped.Decision != "allow" {
		t.Fatalf("expected pa run allowed, got %+v err=%v", wrapped, err)
	}

	// npx kill-port targeting foreign port -> BLOCK.
	kp, err := Evaluate(ctx, b, model.GuardCheckRequest{
		CWD:     repoB,
		Command: "npx kill-port 4100",
	})
	if err != nil || kp.Decision != "block" || !strings.Contains(kp.Reason, "checkout-app") {
		t.Fatalf("expected npx kill-port 4100 blocked, got %+v err=%v", kp, err)
	}

	// Multi-port kill-port hitting foreign port -> BLOCK.
	mkp, err := Evaluate(ctx, b, model.GuardCheckRequest{
		CWD:     repoB,
		Command: "kill-port 3000 4100",
	})
	if err != nil || mkp.Decision != "block" || mkp.TargetPort != 4100 {
		t.Fatalf("expected multi-port kill-port blocked on 4100, got %+v err=%v", mkp, err)
	}

	// Bare `npx vite` inside leased project -> WARN.
	bareVite, err := Evaluate(ctx, b, model.GuardCheckRequest{
		CWD:     repoB,
		Command: "npx vite",
	})
	if err != nil || bareVite.Decision != "warn" {
		t.Fatalf("expected bare npx vite warned, got %+v err=%v", bareVite, err)
	}

	// Timestamp inside unrelated kill command must not false-match port :34 or :56.
	tsKill, err := Evaluate(ctx, b, model.GuardCheckRequest{
		CWD:     repoB,
		Command: "kill -0 99999 # 12:34:56",
	})
	if err != nil || tsKill.Decision != "allow" {
		t.Fatalf("expected timestamp comment not to false-match port, got %+v err=%v", tsKill, err)
	}

	_ = claimB
}
