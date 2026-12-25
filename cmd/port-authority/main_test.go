package main

import (
	"bytes"
	"context"
	"encoding/json"
	"flag"
	"io"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/EricBintner/PortAuthority/internal/broker"
	"github.com/EricBintner/PortAuthority/internal/model"
)

func TestPermuteArgs(t *testing.T) {
	tests := []struct {
		name string
		args []string
		want []string
	}{
		{
			name: "claim path before flags",
			args: []string{"./my-app", "--services", "web,api", "--json"},
			want: []string{"--services", "web,api", "--json", "./my-app"},
		},
		{
			name: "inspect port before json",
			args: []string{"4100", "--json"},
			want: []string{"--json", "4100"},
		},
		{
			name: "stop path before slot and equals flag",
			args: []string{"./my-app", "--slot=api", "--signal", "SIGKILL"},
			want: []string{"--slot=api", "--signal", "SIGKILL", "./my-app"},
		},
		{
			name: "release path before force",
			args: []string{"./my-app", "--force"},
			want: []string{"--force", "./my-app"},
		},
		{
			name: "terminator preserved",
			args: []string{"./my-app", "--json", "--", "--not-a-flag"},
			want: []string{"--json", "./my-app", "--", "--not-a-flag"},
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			fs := flag.NewFlagSet("test", flag.ContinueOnError)
			fs.String("services", "", "")
			fs.String("slot", "", "")
			fs.String("signal", "", "")
			fs.Bool("json", false, "")
			fs.Bool("force", false, "")

			got := permuteArgs(fs, tc.args)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("permuteArgs(%v) = %v, want %v", tc.args, got, tc.want)
			}
			if err := fs.Parse(got); err != nil {
				t.Fatalf("fs.Parse(%v) failed: %v", got, err)
			}
		})
	}
}

func TestQuoteCommandPathSpaces(t *testing.T) {
	p := "/Applications/Port Authority.app/Contents/MacOS/pa"
	got := quoteCommandPath(p)
	if !strings.HasPrefix(got, `"`) || !strings.HasSuffix(got, `"`) {
		t.Fatalf("expected quoted path for spaces, got %q", got)
	}
	if quoteCommandPath("pa") != "pa" {
		t.Fatalf("expected bare 'pa' to stay unquoted")
	}
}

func TestIsLoopbackHost(t *testing.T) {
	for _, h := range []string{"127.0.0.1", "localhost", "::1", "[::1]"} {
		if !isLoopbackHost(h) {
			t.Errorf("expected %q to be loopback", h)
		}
	}
	for _, h := range []string{"0.0.0.0", "192.168.1.5", "evil.example"} {
		if isLoopbackHost(h) {
			t.Errorf("expected %q NOT to be loopback", h)
		}
	}
}

func TestWritePreToolUseContext(t *testing.T) {
	var buf bytes.Buffer
	if err := writePreToolUseContext(&buf, "Use port-authority run instead"); err != nil {
		t.Fatalf("writePreToolUseContext: %v", err)
	}
	var out struct {
		HookSpecificOutput struct {
			HookEventName      string `json:"hookEventName"`
			PermissionDecision string `json:"permissionDecision"`
			AdditionalContext  string `json:"additionalContext"`
		} `json:"hookSpecificOutput"`
	}
	if err := json.Unmarshal(buf.Bytes(), &out); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	if out.HookSpecificOutput.HookEventName != "PreToolUse" ||
		out.HookSpecificOutput.PermissionDecision != "allow" ||
		out.HookSpecificOutput.AdditionalContext != "Use port-authority run instead" {
		t.Fatalf("unexpected hook output: %+v", out)
	}
}

func TestFindProjectGroupByWorktreeAndSanitizeEnv(t *testing.T) {
	groups := []model.ProjectGroup{
		{
			Lease: model.ProjectLease{Name: "parent", WorktreePath: "/tmp/parent"},
			Children: []model.ProjectGroup{
				{
					Lease: model.ProjectLease{Name: "wt", WorktreePath: "/tmp/parent-wt"},
				},
			},
		},
	}
	found := findProjectGroupByWorktree(groups, "/tmp/parent-wt")
	if found == nil || found.Lease.Name != "wt" {
		t.Fatalf("expected child worktree match, got %+v", found)
	}
	if got := sanitizeEnvSlotName("api-v2"); got != "API_V2" {
		t.Fatalf("sanitizeEnvSlotName(api-v2) = %q, want API_V2", got)
	}
	if got := sanitizeEnvSlotName("web.app"); got != "WEB_APP" {
		t.Fatalf("sanitizeEnvSlotName(web.app) = %q, want WEB_APP", got)
	}
}

func TestWriteTokenFileMode(t *testing.T) {
	dir := t.TempDir()
	tok, err := generateTokenHex(32)
	if err != nil {
		t.Fatalf("generateTokenHex: %v", err)
	}
	if len(tok) != 64 {
		t.Fatalf("expected 64 hex chars for 32 bytes, got %d", len(tok))
	}
	if err := writeTokenFile(dir, tok); err != nil {
		t.Fatalf("writeTokenFile: %v", err)
	}
	info, err := os.Stat(filepath.Join(dir, "dashboard.token"))
	if err != nil {
		t.Fatalf("stat token: %v", err)
	}
	if runtime.GOOS != "windows" && info.Mode().Perm() != 0o600 {
		t.Fatalf("expected token file mode 0600, got %o", info.Mode().Perm())
	}
}

func TestShouldStartTCPAtBoot(t *testing.T) {
	tests := []struct {
		name           string
		goos           string
		webFlag        bool
		portFlagPassed bool
		envWeb         string
		envPort        string
		want           bool
	}{
		{name: "darwin default UDS-only", goos: "darwin", want: false},
		{name: "linux default UDS-only", goos: "linux", want: false},
		{name: "darwin --web", goos: "darwin", webFlag: true, want: true},
		{name: "darwin --port passed", goos: "darwin", portFlagPassed: true, want: true},
		{name: "darwin PA_DAEMON_WEB=1", goos: "darwin", envWeb: "1", want: true},
		{name: "darwin PA_DAEMON_PORT set", goos: "darwin", envPort: "4555", want: true},
		{name: "darwin PA_DAEMON_WEB=0", goos: "darwin", envWeb: "0", want: false},
		{name: "windows always TCP", goos: "windows", want: true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := shouldStartTCPAtBoot(tc.goos, tc.webFlag, tc.portFlagPassed, tc.envWeb, tc.envPort)
			if got != tc.want {
				t.Fatalf("shouldStartTCPAtBoot(%+v) = %v, want %v", tc, got, tc.want)
			}
		})
	}
}

func TestWatchBoundPortWithSchedule(t *testing.T) {
	fastDelays := []time.Duration{1 * time.Millisecond, 1 * time.Millisecond, 1 * time.Millisecond}

	t.Run("warns once on wrong port on second tick and stops", func(t *testing.T) {
		var calls int
		var buf bytes.Buffer
		doneCh := make(chan struct{})
		watchBoundPortWithSchedule(doneCh, 4242, "web", 4100, fastDelays, func(context.Context) ([]model.LiveListener, error) {
			calls++
			if calls == 1 {
				return nil, nil
			}
			return []model.LiveListener{{Port: 5174, PID: 9999, PGID: 4242}}, nil
		}, &buf)
		if calls != 2 {
			t.Fatalf("expected 2 scans before early return, got %d", calls)
		}
		got := buf.String()
		if strings.Count(got, "\n") != 1 || !strings.Contains(got, "expected port 4100") || !strings.Contains(got, "port 5174") {
			t.Fatalf("unexpected warning output: %q", got)
		}
	})

	t.Run("expected port on second tick returns silently", func(t *testing.T) {
		var calls int
		var buf bytes.Buffer
		doneCh := make(chan struct{})
		watchBoundPortWithSchedule(doneCh, 4242, "web", 4100, fastDelays, func(context.Context) ([]model.LiveListener, error) {
			calls++
			if calls == 1 {
				return nil, nil
			}
			return []model.LiveListener{{Port: 4100, PID: 4242}}, nil
		}, &buf)
		if calls != 2 {
			t.Fatalf("expected 2 scans, got %d", calls)
		}
		if buf.Len() != 0 {
			t.Fatalf("expected no warning, got %q", buf.String())
		}
	})

	t.Run("never bound exhausts schedule silently", func(t *testing.T) {
		var calls int
		var buf bytes.Buffer
		doneCh := make(chan struct{})
		watchBoundPortWithSchedule(doneCh, 4242, "web", 4100, fastDelays, func(context.Context) ([]model.LiveListener, error) {
			calls++
			return []model.LiveListener{{Port: 9999, PID: 1111, PGID: 1111}}, nil
		}, &buf)
		if calls != 3 {
			t.Fatalf("expected 3 scans, got %d", calls)
		}
		if buf.Len() != 0 {
			t.Fatalf("expected no warning, got %q", buf.String())
		}
	})

	t.Run("scan timeout allows slow lsof scans", func(t *testing.T) {
		if watchScanTimeout < 5*time.Second {
			t.Fatalf("watchScanTimeout = %v, want >= 5s", watchScanTimeout)
		}
		var gotRemaining time.Duration
		doneCh := make(chan struct{})
		watchBoundPortWithSchedule(doneCh, 4242, "web", 4100, []time.Duration{1 * time.Millisecond}, func(ctx context.Context) ([]model.LiveListener, error) {
			dl, ok := ctx.Deadline()
			if !ok {
				t.Fatalf("expected scanCtx to have a deadline")
			}
			gotRemaining = time.Until(dl)
			return []model.LiveListener{{Port: 4100, PID: 4242}}, nil
		}, nil)
		if gotRemaining < 5*time.Second {
			t.Fatalf("scanCtx deadline remaining = %v, want >= 5s", gotRemaining)
		}
	})

	t.Run("cancels immediately on doneCh", func(t *testing.T) {
		var calls int
		var buf bytes.Buffer
		doneCh := make(chan struct{})
		close(doneCh)
		watchBoundPortWithSchedule(doneCh, 4242, "web", 4100, []time.Duration{5 * time.Second}, func(context.Context) ([]model.LiveListener, error) {
			calls++
			return nil, nil
		}, &buf)
		if calls != 0 {
			t.Fatalf("expected 0 scans when doneCh closed, got %d", calls)
		}
	})
}

func TestCmdGuardSessionStartUsesCachedState(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test skipped on windows")
	}

	dir, err := os.MkdirTemp("/tmp", "pa-ss-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(dir)

	realRepo := filepath.Join(dir, "repo")
	if err := os.MkdirAll(filepath.Join(realRepo, ".git"), 0o755); err != nil {
		t.Fatalf("mkdir repo: %v", err)
	}
	linkRepo := filepath.Join(dir, "repo-link")
	if err := os.Symlink(realRepo, linkRepo); err != nil {
		t.Fatalf("symlink repo: %v", err)
	}
	canonicalRepo, err := filepath.EvalSymlinks(realRepo)
	if err != nil {
		t.Fatalf("EvalSymlinks: %v", err)
	}

	envFile := filepath.Join(dir, "claude.env")
	t.Setenv("PA_DATA_DIR", dir)
	t.Setenv("PA_DAEMON_PORT", "")
	t.Setenv("PA_DAEMON_HOST", "")
	t.Setenv("CLAUDE_ENV_FILE", envFile)

	var gotRefresh atomic.Bool
	var gotRequests atomic.Int32
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/state", func(w http.ResponseWriter, r *http.Request) {
		gotRequests.Add(1)
		if r.URL.Query().Get("refresh") != "" {
			gotRefresh.Store(true)
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(model.StateSnapshot{
			ActiveProjects: []model.ProjectGroup{
				{
					Lease: model.ProjectLease{Name: "repo", WorktreePath: canonicalRepo},
					Slots: []model.SlotView{{Name: "web", Port: 4100, Status: "reserved"}},
				},
			},
		})
	})

	sockPath := filepath.Join(dir, "daemon.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	defer srv.Close()

	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	cmdErr := cmdGuardSessionStart(context.Background(), []string{"--cwd", linkRepo})
	_ = w.Close()
	os.Stdout = origStdout
	outBytes, _ := io.ReadAll(r)
	_ = r.Close()

	if cmdErr != nil {
		t.Fatalf("cmdGuardSessionStart failed: %v", cmdErr)
	}
	if gotRequests.Load() != 1 {
		t.Fatalf("expected 1 /api/state request, got %d", gotRequests.Load())
	}
	if gotRefresh.Load() {
		t.Fatalf("expected SessionStart to call /api/state without refresh=1")
	}
	envContent, err := os.ReadFile(envFile)
	if err != nil {
		t.Fatalf("read CLAUDE_ENV_FILE: %v", err)
	}
	if !strings.Contains(string(envContent), "export PA_PORT_WEB=4100\n") {
		t.Fatalf("unexpected CLAUDE_ENV_FILE content: %q", string(envContent))
	}
	if !strings.Contains(string(outBytes), `"additionalContext"`) || !strings.Contains(string(outBytes), "web=4100") {
		t.Fatalf("unexpected SessionStart stdout: %q", string(outBytes))
	}
}

func TestCmdOpenFlags(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix socket test skipped on windows")
	}

	dir, err := os.MkdirTemp("/tmp", "pa-open-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(dir)

	t.Setenv("PA_DATA_DIR", dir)
	t.Setenv("PA_DAEMON_PORT", "")
	t.Setenv("PA_DAEMON_HOST", "")

	var enableCalls atomic.Int32
	const wantURL = "http://127.0.0.1:51234/?token=testtok"

	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/health", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "version": broker.Version})
	})
	mux.HandleFunc("POST /api/web/enable", func(w http.ResponseWriter, _ *http.Request) {
		enableCalls.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"ok": true, "url": wantURL, "addr": "127.0.0.1:51234"})
	})

	sockPath := filepath.Join(dir, "daemon.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()
	srv := &http.Server{Handler: mux}
	go srv.Serve(ln)
	defer srv.Close()

	// Capture stdout from cmdOpen --print-url --no-open.
	origStdout := os.Stdout
	r, w, err := os.Pipe()
	if err != nil {
		t.Fatalf("os.Pipe: %v", err)
	}
	os.Stdout = w
	cmdErr := cmdOpen(context.Background(), []string{"--print-url", "--no-open"})
	_ = w.Close()
	os.Stdout = origStdout
	outBytes, _ := io.ReadAll(r)
	_ = r.Close()

	if cmdErr != nil {
		t.Fatalf("cmdOpen failed: %v", cmdErr)
	}
	if enableCalls.Load() != 1 {
		t.Fatalf("expected 1 EnableWeb call, got %d", enableCalls.Load())
	}
	if got := strings.TrimSpace(string(outBytes)); got != wantURL {
		t.Fatalf("cmdOpen printed %q, want %q", got, wantURL)
	}

	if err := cmdOpen(context.Background(), []string{"--unknown-flag"}); err == nil {
		t.Fatalf("expected error for unknown flag")
	}
}
