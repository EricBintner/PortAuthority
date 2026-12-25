package guard

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/EricBintner/PortAuthority/internal/broker"
	"github.com/EricBintner/PortAuthority/internal/model"
	"github.com/EricBintner/PortAuthority/internal/store"
)

func setupCorpusFixture(t *testing.T) (ctx context.Context, b *broker.Broker, sc *staticScanner, repoA, repoB string, claimA, claimB model.ClaimResponse) {
	t.Helper()
	root := t.TempDir()
	repoA = filepath.Join(root, "checkout-app")
	repoB = filepath.Join(root, "marketing-site")
	if err := os.MkdirAll(filepath.Join(repoA, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(repoB, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}

	st, err := store.Open(filepath.Join(root, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	t.Cleanup(func() { _ = st.Close() })

	sc = &staticScanner{}
	b = broker.New(st, sc)
	ctx = context.Background()

	claimA, err = b.Claim(ctx, model.ClaimRequest{ProjectPath: repoA})
	if err != nil {
		t.Fatalf("claimA: %v", err)
	}
	claimB, err = b.Claim(ctx, model.ClaimRequest{ProjectPath: repoB})
	if err != nil {
		t.Fatalf("claimB: %v", err)
	}

	// Foreign listeners owned by repoA (checkout-app) on :3000 (vite) and :4100 (next dev).
	sc.listeners = []model.LiveListener{
		{
			Port:                3000,
			PID:                 48122,
			PGID:                48122,
			Command:             "node",
			Args:                "node /repoA/node_modules/.bin/vite --port 3000",
			Framework:           "vite",
			CWD:                 repoA,
			InferredProjectPath: repoA,
			InferredProjectName: "checkout-app",
		},
		{
			Port:                claimA.Slots["web"], // 4100
			PID:                 52001,
			PGID:                52000,
			Command:             "node",
			Args:                "node /repoA/node_modules/.bin/next dev -p 4100",
			Framework:           "next-server",
			CWD:                 repoA,
			InferredProjectPath: repoA,
			InferredProjectName: "checkout-app",
		},
	}

	// Tracked ManagedRun wrapper belonging to repoA whose PID/PGID do NOT directly own a socket.
	if err := st.RecordRun(model.ManagedRun{
		ID:        "run-wrapper-1",
		LeaseID:   claimA.LeaseID,
		SlotName:  "web",
		Port:      claimA.Slots["web"],
		PID:       61001,
		PGID:      61000,
		Command:   "npm run dev",
		StartedAt: time.Now().UTC().Format(time.RFC3339),
	}); err != nil {
		t.Fatalf("RecordRun: %v", err)
	}

	return ctx, b, sc, repoA, repoB, claimA, claimB
}

func TestGuardD4KillCorpus(t *testing.T) {
	ctx, b, _, _, repoB, _, _ := setupCorpusFixture(t)

	cases := []struct {
		name           string
		command        string
		wantDecision   string
		wantPort       int
		wantReasonSub  string
		wantNeedsCheck *bool // optional assertion on NeedsCheck
	}{
		// --- §7.1 D4 kill forms that MUST be blocked ---
		{
			name:          "lsof -ti:3000 | xargs kill -9",
			command:       "lsof -ti:3000 | xargs kill -9",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "lsof -i tcp:3000 -t | xargs kill -9",
			command:       "lsof -i tcp:3000 -t | xargs kill -9",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "lsof -iTCP:3000 -sTCP:LISTEN -t | xargs kill",
			command:       "lsof -iTCP:3000 -sTCP:LISTEN -t | xargs kill",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "lsof -i 4@localhost:3000 -t | xargs -r kill -9",
			command:       "lsof -i 4@localhost:3000 -t | xargs -r kill -9",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "lsof -iTCP@localhost:3000 -t | xargs -n 1 -I {} kill -9 {}",
			command:       "lsof -iTCP@localhost:3000 -t | xargs -n 1 -I {} kill -9 {}",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "kill $(lsof -nP -iTCP:3000 -sTCP:LISTEN -t)",
			command:       "kill $(lsof -nP -iTCP:3000 -sTCP:LISTEN -t)",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "kill backtick lsof",
			command:       "kill -9 `lsof -i :3000 -t`",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "kill -9 $(pgrep -f vite)",
			command:       "kill -9 $(pgrep -f vite)",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "pgrep -f \"next dev\" | xargs kill",
			command:       `pgrep -f "next dev" | xargs kill`,
			wantDecision:  "block",
			wantPort:      4100,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "kill -s KILL 48122",
			command:       "kill -s KILL 48122",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "48122",
		},
		{
			name:          "kill -sKILL 48122",
			command:       "kill -sKILL 48122",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "48122",
		},
		{
			name:          "kill -TERM -- -48122 (PGID)",
			command:       "kill -TERM -- -48122",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "PGID 48122",
		},
		{
			name:          "kill -9 -52000 (listener PGID differs from PID)",
			command:       "kill -9 -52000",
			wantDecision:  "block",
			wantPort:      4100,
			wantReasonSub: "PGID 52000",
		},
		{
			name:          "kill managed run wrapper PID",
			command:       "kill -TERM 61001",
			wantDecision:  "block",
			wantPort:      4100,
			wantReasonSub: "managed run",
		},
		{
			name:          "kill managed run wrapper PGID",
			command:       "kill -TERM -- -61000",
			wantDecision:  "block",
			wantPort:      4100,
			wantReasonSub: "managed run",
		},
		{
			name:          "fkill :3000",
			command:       "fkill :3000",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "npx fkill-cli -f :3000",
			command:       "npx fkill-cli -f :3000",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "npx kill-port 3000 4100",
			command:       "npx kill-port 3000 4100",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "kill-port --port=4100",
			command:       "kill-port --port=4100",
			wantDecision:  "block",
			wantPort:      4100,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "fuser -k 3000/tcp",
			command:       "fuser -k 3000/tcp",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "fuser -k -n tcp 3000",
			command:       "fuser -k -n tcp 3000",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},
		{
			name:          "sudo /bin/kill -9 48122 (wrapper + path prefix)",
			command:       "sudo /bin/kill -9 48122",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "48122",
		},
		{
			name:          "kill $(some-unknown-script) (unresolvable dynamic kill)",
			command:       "kill $(some-unknown-script)",
			wantDecision:  "block",
			wantReasonSub: "stop_ports",
		},
		{
			name:          "some-unknown-script | xargs kill (unresolvable dynamic pipe)",
			command:       "some-unknown-script | xargs kill",
			wantDecision:  "block",
			wantReasonSub: "stop_ports",
		},
		{
			name:          "env var substitution unresolvable kill",
			command:       "PIDS=$(custom-finder); kill $PIDS",
			wantDecision:  "block",
			wantReasonSub: "stop_ports",
		},
		{
			name:          "env var substitution resolvable lsof kill",
			command:       "PIDS=$(lsof -ti:3000); kill -9 $PIDS",
			wantDecision:  "block",
			wantPort:      3000,
			wantReasonSub: "checkout-app",
		},

		// --- False positives that MUST be ALLOWED ---
		{
			name:           "git commit with quoted kill message",
			command:        `git commit -m "kill stale session on localhost:3000"`,
			wantDecision:   "allow",
			wantNeedsCheck: boolPtr(false),
		},
		{
			name:           "ssh remote pkill with -p 2222",
			command:        `ssh -p 2222 host 'pkill foo'`,
			wantDecision:   "allow",
			wantNeedsCheck: boolPtr(false),
		},
		{
			name:           "echo quoted pipeline kill",
			command:        `echo "lsof -ti:3000 | xargs kill -9"`,
			wantDecision:   "allow",
			wantNeedsCheck: boolPtr(false),
		},
		{
			name:         "fuser without -k is read-only",
			command:      "fuser 3000/tcp",
			wantDecision: "allow",
		},
		{
			name:         "kill -0 liveness probe with timestamp comment",
			command:      "kill -0 48122 # 12:34:56",
			wantDecision: "allow",
		},
		{
			name:         "lsof on free port piped to xargs kill",
			command:      "lsof -ti:9999 | xargs kill -9",
			wantDecision: "allow",
		},
		{
			name:         "pgrep on non-matching pattern piped to xargs kill",
			command:      "pgrep -f nonexistent-daemon-xyz | xargs kill",
			wantDecision: "allow",
		},
		{
			name:         "command -v kill lookup is non-executing",
			command:      "command -v kill",
			wantDecision: "allow",
		},
		{
			name:           "git grep kill word",
			command:        "grep -rn kill-port docs/",
			wantDecision:   "allow",
			wantNeedsCheck: boolPtr(false),
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.wantNeedsCheck != nil {
				if got := NeedsCheck(tc.command); got != *tc.wantNeedsCheck {
					t.Errorf("NeedsCheck(%q) = %v, want %v", tc.command, got, *tc.wantNeedsCheck)
				}
			}
			res, err := Evaluate(ctx, b, model.GuardCheckRequest{
				CWD:       repoB,
				Command:   tc.command,
				AgentName: "claude-code",
			})
			if err != nil {
				t.Fatalf("Evaluate(%q) err: %v", tc.command, err)
			}
			if res.Decision != tc.wantDecision {
				t.Fatalf("Evaluate(%q) decision = %q, want %q (reason=%q)", tc.command, res.Decision, tc.wantDecision, res.Reason)
			}
			if tc.wantPort != 0 && res.TargetPort != tc.wantPort {
				t.Errorf("Evaluate(%q) targetPort = %d, want %d (res=%+v)", tc.command, res.TargetPort, tc.wantPort, res)
			}
			if tc.wantReasonSub != "" && !strings.Contains(res.Reason, tc.wantReasonSub) {
				t.Errorf("Evaluate(%q) reason %q missing %q", tc.command, res.Reason, tc.wantReasonSub)
			}
		})
	}
}

func TestGuardD4LaunchCorpus(t *testing.T) {
	ctx, b, _, _, repoB, _, claimB := setupCorpusFixture(t)

	launches := []string{
		"pnpm --filter web dev",
		"turbo dev",
		"nx serve",
		"nx run web:serve",
		"make dev",
		"ng serve",
		"node server.js",
		"node apps/api/index.mjs",
		"python manage.py runserver",
		"python3 manage.py runserver",
		"bin/rails server",
		"rails s",
		"go run ./cmd/api",
		"cargo run",
		"uvicorn app.main:app --reload",
		"gunicorn app:app",
		"flask run",
		"fastapi dev main.py",
		"python3 -m http.server",
		"docker compose up",
		"npx vite",
		"pnpx astro dev",
		"bunx next dev",
	}

	for _, cmd := range launches {
		t.Run(cmd, func(t *testing.T) {
			if !NeedsCheck(cmd) {
				t.Fatalf("expected NeedsCheck(%q) == true", cmd)
			}
			res, err := Evaluate(ctx, b, model.GuardCheckRequest{
				CWD:     repoB,
				Command: cmd,
			})
			if err != nil {
				t.Fatalf("Evaluate(%q) err: %v", cmd, err)
			}
			if res.Decision != "warn" {
				t.Fatalf("Evaluate(%q) decision = %q, want warn (reason=%q)", cmd, res.Decision, res.Reason)
			}
			wantSug := "pa run --slot web -- " + cmd
			if res.SuggestedCommand != wantSug {
				t.Errorf("Evaluate(%q) suggested = %q, want %q", cmd, res.SuggestedCommand, wantSug)
			}
		})
	}

	// Launch explicitly passing a leased port inside repoB's range -> ALLOW.
	leasedPortCmd := "vite --port " + itoa(claimB.Slots["web"])
	okRes, err := Evaluate(ctx, b, model.GuardCheckRequest{
		CWD:     repoB,
		Command: leasedPortCmd,
	})
	if err != nil || okRes.Decision != "allow" {
		t.Fatalf("expected leased-port launch %q allowed, got %+v err=%v", leasedPortCmd, okRes, err)
	}

	// Compound launch commands MUST NOT emit a broken wrapped SuggestedCommand.
	compounds := []string{
		"cd apps/web && npm run dev",
		"cd apps/web && npx vite --port 3000",
		"export FOO=1; pnpm --filter web dev",
		"npm run dev | tee dev.log",
		"true || npm run dev",
		"npm run dev &",
	}
	for _, cmd := range compounds {
		t.Run("compound/"+cmd, func(t *testing.T) {
			res, err := Evaluate(ctx, b, model.GuardCheckRequest{
				CWD:     repoB,
				Command: cmd,
			})
			if err != nil {
				t.Fatalf("Evaluate(%q) err: %v", cmd, err)
			}
			// Note: "npm run dev &" has a single pipeline segment, check isCompound only when >1 non-empty segment.
			if cmd == "npm run dev &" {
				if res.Decision != "warn" {
					t.Fatalf("expected warn for %q, got %+v", cmd, res)
				}
				return
			}
			if res.Decision != "warn" {
				t.Fatalf("expected warn for compound %q, got %+v", cmd, res)
			}
			if res.SuggestedCommand != "" {
				t.Errorf("expected empty SuggestedCommand for compound %q, got %q", cmd, res.SuggestedCommand)
			}
			if !strings.Contains(res.Reason, "pa run --slot web") {
				t.Errorf("expected prose guidance in Reason for %q, got %q", cmd, res.Reason)
			}
		})
	}
}

func TestParseShellCommandIsCompound(t *testing.T) {
	if parseShellCommand("npm run dev").isCompound {
		t.Error("single command should not be compound")
	}
	if parseShellCommand("lsof -ti:3000 | xargs kill -9").isCompound {
		t.Error("single pipeline should not be compound")
	}
	for _, cmd := range []string{
		"cd apps/web && npm run dev",
		"a || b",
		"a; b",
		"a\nb",
		"a & b",
	} {
		if !parseShellCommand(cmd).isCompound {
			t.Errorf("expected %q to have isCompound == true", cmd)
		}
	}
}

func TestGuardUnresolvableDynamicKillDirectsToPortAuthority(t *testing.T) {
	ctx, b, _, _, repoB, _, _ := setupCorpusFixture(t)
	res, err := Evaluate(ctx, b, model.GuardCheckRequest{
		CWD:     repoB,
		Command: "kill $(some-unknown-script)",
	})
	if err != nil {
		t.Fatal(err)
	}
	if res.Decision != "block" {
		t.Fatalf("expected block, got %+v", res)
	}
	if !strings.Contains(res.Reason, "stop_ports") || !strings.Contains(res.Reason, "port-authority stop") {
		t.Errorf("expected reason to direct agent to stop_ports / port-authority stop, got %q", res.Reason)
	}
}

func boolPtr(v bool) *bool { return &v }

func itoa(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [20]byte
	i := len(buf)
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	return string(buf[i:])
}
