package client

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/EricBintner/PortAuthority/internal/broker"
	"github.com/EricBintner/PortAuthority/internal/model"
	"github.com/EricBintner/PortAuthority/internal/store"
)

type Client struct {
	BaseURL string
	Token   string
	HTTP    *http.Client
	isUnix  bool
}

func DefaultBaseURL() string {
	host := os.Getenv("PA_DAEMON_HOST")
	if host == "" {
		host = "127.0.0.1"
	}
	port := os.Getenv("PA_DAEMON_PORT")
	if port == "" {
		port = "4040"
	}
	return fmt.Sprintf("http://%s:%s", host, port)
}

// DefaultSocketPath returns <dataDir>/daemon.sock (respecting PA_DATA_DIR / XDG_DATA_HOME).
func DefaultSocketPath() string {
	dir, err := store.DefaultDataDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "daemon.sock")
}

// DefaultTokenPath returns <dataDir>/dashboard.token (respecting PA_DATA_DIR / XDG_DATA_HOME).
func DefaultTokenPath() string {
	dir, err := store.DefaultDataDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "dashboard.token")
}

// ReadDashboardToken reads the per-launch dashboard token from disk if present.
func ReadDashboardToken() string {
	p := DefaultTokenPath()
	if p == "" {
		return ""
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(data))
}

func newUnixClient(sockPath string) *Client {
	dialer := &net.Dialer{Timeout: 2 * time.Second}
	tr := &http.Transport{
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "unix", sockPath)
		},
	}
	return &Client{
		BaseURL: "http://localhost",
		HTTP: &http.Client{
			Timeout:   8 * time.Second,
			Transport: tr,
		},
		isUnix: true,
	}
}

func New(baseURL string) *Client {
	if baseURL != "" {
		return &Client{
			BaseURL: strings.TrimRight(baseURL, "/"),
			HTTP:    &http.Client{Timeout: 8 * time.Second},
		}
	}

	if runtime.GOOS != "windows" && os.Getenv("PA_DAEMON_PORT") == "" && os.Getenv("PA_DAEMON_HOST") == "" {
		if sockPath := DefaultSocketPath(); sockPath != "" {
			return newUnixClient(sockPath)
		}
	}

	return &Client{
		BaseURL: strings.TrimRight(DefaultBaseURL(), "/"),
		Token:   ReadDashboardToken(),
		HTTP:    &http.Client{Timeout: 8 * time.Second},
	}
}

// NewUnix returns a client bound explicitly to the given Unix domain socket path.
func NewUnix(sockPath string) *Client {
	return newUnixClient(sockPath)
}

func (c *Client) Health(ctx context.Context) (model.HealthResponse, error) {
	var out model.HealthResponse
	err := c.get(ctx, "/api/health", &out)
	return out, err
}

// EnsureDaemon pings /api/health, restarts on version skew, and spawns the current binary
// as a detached daemon if unreachable.
func (c *Client) EnsureDaemon(ctx context.Context) error {
	checkCtx, cancel := context.WithTimeout(ctx, 400*time.Millisecond)
	health, err := c.Health(checkCtx)
	cancel()
	if err == nil {
		if health.Version == broker.Version {
			return nil
		}
		if rerr := c.stopMismatchedDaemon(ctx, health); rerr != nil {
			return rerr
		}
	} else if c.isUnix {
		// Handle upgrade from older daemon that only listened on TCP (no daemon.sock).
		tcpClient := &Client{
			BaseURL: strings.TrimRight(DefaultBaseURL(), "/"),
			Token:   ReadDashboardToken(),
			HTTP:    &http.Client{Timeout: 500 * time.Millisecond},
		}
		tctx, tcancel := context.WithTimeout(ctx, 250*time.Millisecond)
		tcpHealth, terr := tcpClient.Health(tctx)
		tcancel()
		if terr == nil && tcpHealth.Version != broker.Version {
			_ = tcpClient.stopMismatchedDaemon(ctx, tcpHealth)
		}
	}

	exe, err := os.Executable()
	if err != nil {
		return err
	}
	args := []string{"daemon"}
	if port := os.Getenv("PA_DAEMON_PORT"); port != "" {
		if _, err := strconv.Atoi(port); err == nil {
			args = append(args, "--port", port)
		}
	}
	if dataDir := os.Getenv("PA_DATA_DIR"); dataDir != "" {
		args = append(args, "--data-dir", dataDir)
	}
	cmd := exec.Command(exe, args...)
	cmd.Stdin = nil
	cmd.Stdout = nil
	cmd.Stderr = nil
	detachProcess(cmd)
	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start daemon: %w", err)
	}
	_ = cmd.Process.Release()

	deadline := time.Now().Add(4 * time.Second)
	for time.Now().Before(deadline) {
		pctx, pcancel := context.WithTimeout(ctx, 300*time.Millisecond)
		_, herr := c.Health(pctx)
		pcancel()
		if herr == nil {
			if !c.isUnix {
				if tok := ReadDashboardToken(); tok != "" {
					c.Token = tok
				}
			}
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return fmt.Errorf("daemon did not become ready at %s", c.BaseURL)
}

func (c *Client) stopMismatchedDaemon(ctx context.Context, health model.HealthResponse) error {
	shCtx, shCancel := context.WithTimeout(ctx, 1*time.Second)
	shErr := c.Shutdown(shCtx)
	shCancel()
	if shErr != nil && health.DaemonPID > 1 {
		_ = signalTermPID(health.DaemonPID)
	}
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		pctx, pcancel := context.WithTimeout(ctx, 200*time.Millisecond)
		_, err := c.Health(pctx)
		pcancel()
		if err != nil {
			return nil
		}
		time.Sleep(80 * time.Millisecond)
	}
	// Last resort on Unix if daemon ignored graceful shutdown.
	if health.DaemonPID > 1 {
		_ = signalTermPID(health.DaemonPID)
		time.Sleep(150 * time.Millisecond)
	}
	return nil
}

func (c *Client) State(ctx context.Context, showSystem bool) (model.StateSnapshot, error) {
	path := "/api/state?refresh=1"
	if showSystem {
		path += "&show_system=1"
	}
	var out model.StateSnapshot
	err := c.get(ctx, path, &out)
	return out, err
}

// StateCached fetches GET /api/state without forcing a live refresh scan.
func (c *Client) StateCached(ctx context.Context, showSystem bool) (model.StateSnapshot, error) {
	path := "/api/state"
	if showSystem {
		path += "?show_system=1"
	}
	var out model.StateSnapshot
	err := c.get(ctx, path, &out)
	return out, err
}

func (c *Client) Claim(ctx context.Context, req model.ClaimRequest) (model.ClaimResponse, error) {
	var out model.ClaimResponse
	err := c.post(ctx, "/api/projects/claim", req, &out)
	return out, err
}

func (c *Client) ClaimV2(ctx context.Context, req model.ClaimRequest) (model.ClaimV2Response, error) {
	var out model.ClaimV2Response
	err := c.post(ctx, "/api/projects/claim-v2", req, &out)
	return out, err
}

func (c *Client) Inspect(ctx context.Context, port int) (model.InspectResponse, error) {
	var out model.InspectResponse
	err := c.get(ctx, fmt.Sprintf("/api/ports/%d", port), &out)
	return out, err
}

func (c *Client) Stop(ctx context.Context, leaseID string, req model.StopRequest) (model.StopResponse, error) {
	path := "/api/projects/stop"
	if leaseID != "" {
		path = fmt.Sprintf("/api/projects/%s/stop", url.PathEscape(leaseID))
	}
	var out model.StopResponse
	err := c.post(ctx, path, req, &out)
	return out, err
}

func (c *Client) Release(ctx context.Context, leaseID string, req model.ReleaseRequest) (model.ReleaseResponse, error) {
	path := "/api/projects/release"
	if leaseID != "" {
		path = fmt.Sprintf("/api/projects/%s/release", url.PathEscape(leaseID))
	}
	var out model.ReleaseResponse
	err := c.post(ctx, path, req, &out)
	return out, err
}

func (c *Client) RegisterRun(ctx context.Context, leaseID string, run model.ManagedRun) error {
	return c.post(ctx, fmt.Sprintf("/api/projects/%s/runs", url.PathEscape(leaseID)), run, nil)
}

func (c *Client) UnregisterRun(ctx context.Context, leaseID, runID string) error {
	return c.delete(ctx, fmt.Sprintf("/api/projects/%s/runs/%s", url.PathEscape(leaseID), url.PathEscape(runID)))
}

func (c *Client) GuardCheck(ctx context.Context, req model.GuardCheckRequest) (model.GuardCheckResponse, error) {
	var out model.GuardCheckResponse
	err := c.post(ctx, "/api/guard/check", req, &out)
	return out, err
}

func (c *Client) RecordGuardFailOpen(ctx context.Context, agentName, command, reason string) error {
	return c.post(ctx, "/api/guard/fail-open", map[string]string{
		"agentName": agentName,
		"command":   command,
		"reason":    reason,
	}, nil)
}

func (c *Client) Shutdown(ctx context.Context) error {
	return c.post(ctx, "/api/daemon/shutdown", map[string]any{}, nil)
}

// EnableWeb starts the daemon's lazy loopback HTTP web dashboard listener over a trusted
// local socket and returns the authenticated dashboard URL.
func (c *Client) EnableWeb(ctx context.Context) (string, error) {
	var out struct {
		OK   bool   `json:"ok"`
		URL  string `json:"url"`
		Addr string `json:"addr"`
	}
	if err := c.post(ctx, "/api/web/enable", map[string]any{}, &out); err != nil {
		return "", err
	}
	if out.URL == "" {
		return "", fmt.Errorf("daemon returned empty web dashboard URL")
	}
	return out.URL, nil
}

func (c *Client) Export(ctx context.Context) ([]byte, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+"/api/export", nil)
	if err != nil {
		return nil, err
	}
	c.attachAuth(httpReq)
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	return body, nil
}

func (c *Client) attachAuth(req *http.Request) {
	if c.Token != "" {
		req.Header.Set("X-PA-Token", c.Token)
	}
}

func (c *Client) get(ctx context.Context, path string, out any) error {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	c.attachAuth(httpReq)
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return decodeResponse(resp, out)
}

func (c *Client) post(ctx context.Context, path string, payload, out any) error {
	b, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.BaseURL+path, bytes.NewReader(b))
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	c.attachAuth(httpReq)
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return decodeResponse(resp, out)
}

func (c *Client) delete(ctx context.Context, path string) error {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodDelete, c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	httpReq.Header.Set("Content-Type", "application/json")
	c.attachAuth(httpReq)
	resp, err := c.HTTP.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	return decodeResponse(resp, nil)
}

func decodeResponse(resp *http.Response, out any) error {
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		var errObj struct {
			Error string `json:"error"`
		}
		if json.Unmarshal(body, &errObj) == nil && errObj.Error != "" {
			return fmt.Errorf("%s", errObj.Error)
		}
		return fmt.Errorf("HTTP %d: %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	if out == nil || len(bytes.TrimSpace(body)) == 0 {
		return nil
	}
	return json.Unmarshal(body, out)
}
