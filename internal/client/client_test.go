package client

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"testing"
	"time"

	"github.com/EricBintner/PortAuthority/internal/api"
	"github.com/EricBintner/PortAuthority/internal/broker"
	"github.com/EricBintner/PortAuthority/internal/model"
	"github.com/EricBintner/PortAuthority/internal/store"
)

type emptyScanner struct{}

func (emptyScanner) Scan(ctx context.Context) ([]model.LiveListener, error) {
	return []model.LiveListener{}, nil
}

func TestDefaultPathsAndToken(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("PA_DATA_DIR", dir)

	if got, want := DefaultSocketPath(), filepath.Join(dir, "daemon.sock"); got != want {
		t.Fatalf("DefaultSocketPath() = %q, want %q", got, want)
	}
	if got, want := DefaultTokenPath(), filepath.Join(dir, "dashboard.token"); got != want {
		t.Fatalf("DefaultTokenPath() = %q, want %q", got, want)
	}
	if tok := ReadDashboardToken(); tok != "" {
		t.Fatalf("expected empty token when missing, got %q", tok)
	}
	if err := os.WriteFile(DefaultTokenPath(), []byte("abc123\n"), 0o600); err != nil {
		t.Fatalf("write token: %v", err)
	}
	if tok := ReadDashboardToken(); tok != "abc123" {
		t.Fatalf("ReadDashboardToken() = %q, want %q", tok, "abc123")
	}
}

func TestUnixClientMethods(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("unix domain sockets not used on windows")
	}

	dir, err := os.MkdirTemp("/tmp", "pa-cli-test-*")
	if err != nil {
		t.Fatalf("MkdirTemp: %v", err)
	}
	defer os.RemoveAll(dir)

	repo := filepath.Join(dir, "app")
	_ = os.MkdirAll(filepath.Join(repo, ".git"), 0o755)
	st, err := store.Open(filepath.Join(dir, "registry.db"))
	if err != nil {
		t.Fatalf("store.Open: %v", err)
	}
	defer st.Close()

	b := broker.New(st, emptyScanner{})
	shutdownCh := make(chan struct{}, 1)
	apiSrv := api.NewServerWithOptions(b, api.ServerOptions{
		DashboardToken: "super-secret-token",
		EnableWebFn: func(_ context.Context) (string, string, error) {
			return "http://127.0.0.1:51234/?token=super-secret-token", "127.0.0.1:51234", nil
		},
		ShutdownFn: func() {
			select {
			case shutdownCh <- struct{}{}:
			default:
			}
		},
	})

	sockPath := filepath.Join(dir, "daemon.sock")
	ln, err := net.Listen("unix", sockPath)
	if err != nil {
		t.Fatalf("listen unix: %v", err)
	}
	defer ln.Close()

	httpSrv := &http.Server{
		Handler: apiSrv.Handler(),
		ConnContext: func(ctx context.Context, _ net.Conn) context.Context {
			return api.WithTrustedConn(ctx, true)
		},
	}
	go httpSrv.Serve(ln)
	defer httpSrv.Close()

	c := NewUnix(sockPath)
	ctx := context.Background()

	// Health over trusted unix socket returns full storePath even when DashboardToken is set.
	health, err := c.Health(ctx)
	if err != nil {
		t.Fatalf("Health: %v", err)
	}
	if !health.OK || health.StorePath == "" {
		t.Fatalf("expected full health over unix socket, got %+v", health)
	}

	// ClaimV2.
	c2, err := c.ClaimV2(ctx, model.ClaimRequest{
		ProjectPath: repo,
		Services:    []string{"web"},
		Actor:       "agent",
		AgentName:   "test",
	})
	if err != nil {
		t.Fatalf("ClaimV2: %v", err)
	}
	if c2.LeaseID == "" || c2.Ports["web"].Port == 0 {
		t.Fatalf("unexpected ClaimV2: %+v", c2)
	}

	// RegisterRun + UnregisterRun.
	if err := c.RegisterRun(ctx, c2.LeaseID, model.ManagedRun{
		ID:       "r1",
		SlotName: "web",
		Port:     c2.Ports["web"].Port,
		PID:      os.Getpid(),
		PGID:     os.Getpid(),
	}); err != nil {
		t.Fatalf("RegisterRun: %v", err)
	}
	if err := c.UnregisterRun(ctx, c2.LeaseID, "r1"); err != nil {
		t.Fatalf("UnregisterRun: %v", err)
	}
	if runs, _ := st.ListRuns(c2.LeaseID); len(runs) != 0 {
		t.Fatalf("expected 0 runs after UnregisterRun, got %d", len(runs))
	}

	// RecordGuardFailOpen.
	if err := c.RecordGuardFailOpen(ctx, "claude-code", "lsof -ti:3000 | xargs kill", "timeout"); err != nil {
		t.Fatalf("RecordGuardFailOpen: %v", err)
	}

	// EnableWeb over trusted Unix socket.
	webURL, err := c.EnableWeb(ctx)
	if err != nil {
		t.Fatalf("EnableWeb: %v", err)
	}
	if webURL != "http://127.0.0.1:51234/?token=super-secret-token" {
		t.Fatalf("unexpected EnableWeb URL: %q", webURL)
	}

	// Shutdown.
	if err := c.Shutdown(ctx); err != nil {
		t.Fatalf("Shutdown: %v", err)
	}
	select {
	case <-shutdownCh:
	case <-time.After(1 * time.Second):
		t.Fatalf("expected ShutdownFn to be triggered")
	}
}

func TestStateCachedQueryPath(t *testing.T) {
	var gotPaths []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPaths = append(gotPaths, r.URL.RequestURI())
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{}`))
	}))
	defer srv.Close()

	c := New(srv.URL)
	ctx := context.Background()

	if _, err := c.StateCached(ctx, false); err != nil {
		t.Fatalf("StateCached(false): %v", err)
	}
	if _, err := c.StateCached(ctx, true); err != nil {
		t.Fatalf("StateCached(true): %v", err)
	}
	if _, err := c.State(ctx, false); err != nil {
		t.Fatalf("State(false): %v", err)
	}
	if _, err := c.State(ctx, true); err != nil {
		t.Fatalf("State(true): %v", err)
	}

	want := []string{
		"/api/state",
		"/api/state?show_system=1",
		"/api/state?refresh=1",
		"/api/state?refresh=1&show_system=1",
	}
	if len(gotPaths) != len(want) {
		t.Fatalf("got %d requests (%v), want %v", len(gotPaths), gotPaths, want)
	}
	for i := range want {
		if gotPaths[i] != want[i] {
			t.Fatalf("request %d = %q, want %q", i, gotPaths[i], want[i])
		}
	}
}
